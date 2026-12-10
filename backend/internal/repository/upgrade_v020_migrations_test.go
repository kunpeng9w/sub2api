//go:build unit

package repository

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"fmt"
	"io/fs"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/migrations"
	"github.com/stretchr/testify/require"
)

// The workflow supplies a disposable PostgreSQL service and the exact baseline
// migration tree. Each case uses a separate database, including public schema
// references made by historical migrations. No application config is loaded.
func TestUpgradeV022Migrations(t *testing.T) {
	dsn := os.Getenv("UPGRADE_TEST_DSN")
	baselinePath := os.Getenv("UPGRADE_BASELINE_MIGRATIONS")
	if dsn == "" || baselinePath == "" {
		t.Skip("requires disposable upgrade workflow database and baseline migrations")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	base, err := sql.Open("postgres", dsn)
	require.NoError(t, err)
	defer func() { _ = base.Close() }()
	for _, upgrade := range []bool{false, true} {
		t.Run(fmt.Sprintf("custom_baseline_%t", upgrade), func(t *testing.T) {
			name := fmt.Sprintf("upgrade_v020_%d", time.Now().UnixNano())
			_, err := base.ExecContext(ctx, "CREATE DATABASE "+name)
			require.NoError(t, err)
			db, err := sql.Open("postgres", dsn+" dbname="+name)
			require.NoError(t, err)
			t.Cleanup(func() {
				_ = db.Close()
				_, _ = base.ExecContext(context.Background(), "DROP DATABASE "+name+" WITH (FORCE)")
			})
			if upgrade {
				require.NoError(t, applyMigrationsFS(ctx, db, os.DirFS(baselinePath)))
				_, err = db.ExecContext(ctx, `
INSERT INTO users (id,email,password_hash) VALUES (901,'upgrade@example.invalid','fixture');
INSERT INTO proxies (id,name,protocol,host,port) VALUES (902,'upgrade-proxy','http','proxy.invalid',8080);
INSERT INTO channel_monitors (id,name,provider,endpoint,api_key_encrypted,primary_model,interval_seconds,created_by,auto_check_enabled,visibility,proxy_id,sort_order)
VALUES (903,'upgrade-monitor','openai','https://upstream.invalid','fixture-encrypted','fixture-model',60,901,false,'selected',902,17);
INSERT INTO channel_monitor_users(monitor_id,user_id) VALUES(903,901);`)
				require.NoError(t, err)
			}
			for restart := 0; restart < 3; restart++ {
				require.NoError(t, ApplyMigrations(ctx, db), "startup %d", restart)
				for _, file := range []string{
					"243_ollama_cloud_channel_monitor_provider.sql",
					"249_channel_monitor_manual_access.sql",
					"249_mcp_oauth.sql",
					"249_add_usage_logs_api_key_cost_index_notx.sql",
					"250_channel_monitor_sort_order.sql",
					"250_openai_cache_write_ttl.sql",
					"251_group_force_openai_ultrafast.sql",
					"251_group_usage_rollup_nonblocking_build.sql",
					"252_channel_pricing_ultrafast_multiplier.sql",
				} {
					content, err := fs.ReadFile(migrations.FS, file)
					require.NoError(t, err)
					digest := sha256.Sum256([]byte(strings.TrimSpace(string(content))))
					var checksum string
					require.NoError(t, db.QueryRowContext(ctx, "SELECT checksum FROM schema_migrations WHERE filename=$1", file).Scan(&checksum))
					require.Equal(t, hex.EncodeToString(digest[:]), checksum)
				}
				// Check the actual schema/defaults, not only migration ledger rows.
				for _, table := range []string{"channel_monitors", "channel_monitor_request_templates"} {
					var constraint string
					require.NoError(t, db.QueryRowContext(ctx, `
SELECT pg_get_constraintdef(oid) FROM pg_constraint
WHERE conrelid = $1::regclass AND conname = $2 AND convalidated`, table, table+"_provider_check").Scan(&constraint))
					require.Contains(t, constraint, "'ollama_cloud'")
				}
				var multiplierType, multiplierNullable, multiplierConstraint string
				require.NoError(t, db.QueryRowContext(ctx, "SELECT data_type,is_nullable FROM information_schema.columns WHERE table_name='channel_model_pricing' AND column_name='ultrafast_multiplier'").Scan(&multiplierType, &multiplierNullable))
				require.Equal(t, "numeric", multiplierType)
				require.Equal(t, "YES", multiplierNullable)
				require.NoError(t, db.QueryRowContext(ctx, "SELECT pg_get_constraintdef(oid) FROM pg_constraint WHERE conname='channel_model_pricing_ultrafast_multiplier_positive' AND conrelid='channel_model_pricing'::regclass").Scan(&multiplierConstraint))
				require.Contains(t, multiplierConstraint, "ultrafast_multiplier >")
				var ultrafastDefault, expiredDefault string
				require.NoError(t, db.QueryRowContext(ctx, "SELECT column_default FROM information_schema.columns WHERE table_name='groups' AND column_name='force_openai_ultrafast'").Scan(&ultrafastDefault))
				require.Equal(t, "false", ultrafastDefault)
				require.NoError(t, db.QueryRowContext(ctx, "SELECT column_default FROM information_schema.columns WHERE table_name='usage_group_rollup_state' AND column_name='expired_before'").Scan(&expiredDefault))
				require.Contains(t, expiredDefault, "1970-01-01")
				var rollupColumns int
				require.NoError(t, db.QueryRowContext(ctx, "SELECT count(*) FROM information_schema.columns WHERE table_name='usage_group_rollup_state' AND column_name IN ('expired_before','building_until','build_dirty_from')").Scan(&rollupColumns))
				require.Equal(t, 3, rollupColumns)
				// Exercise invalidation across the expiry boundary while a rebuild runs.
				tx, err := db.BeginTx(ctx, nil)
				require.NoError(t, err)
				_, err = tx.ExecContext(ctx, `UPDATE usage_group_rollup_state SET closed_before='2026-11-17', expired_before='2026-11-10T00:00:00Z', building_until='2026-11-18', build_dirty_from=NULL WHERE id=1;
SELECT invalidate_group_usage_rollups_at('2026-11-01T00:00:00Z','UTC');`)
				require.NoError(t, err)
				var closed, dirty string
				require.NoError(t, tx.QueryRowContext(ctx, "SELECT closed_before::text,build_dirty_from::text FROM usage_group_rollup_state WHERE id=1").Scan(&closed, &dirty))
				require.Equal(t, "2026-11-10", closed)
				require.Equal(t, "2026-11-10", dirty)
				require.NoError(t, tx.Rollback())
				var grants int
				require.NoError(t, db.QueryRowContext(ctx, "SELECT count(*) FROM mcp_oauth_grants").Scan(&grants))
				require.Zero(t, grants)
				if upgrade {
					var name, visibility, endpoint, secret, model string
					var auto bool
					var proxy, order, viewers int
					require.NoError(t, db.QueryRowContext(ctx, `SELECT name,visibility,endpoint,api_key_encrypted,primary_model,auto_check_enabled,proxy_id,sort_order FROM channel_monitors WHERE id=903`).Scan(&name, &visibility, &endpoint, &secret, &model, &auto, &proxy, &order))
					require.Equal(t, "upgrade-monitor", name)
					require.Equal(t, "selected", visibility)
					require.Equal(t, "https://upstream.invalid", endpoint)
					require.Equal(t, "fixture-encrypted", secret)
					require.Equal(t, "fixture-model", model)
					require.False(t, auto)
					require.Equal(t, 902, proxy)
					require.Equal(t, 17, order)
					require.NoError(t, db.QueryRowContext(ctx, "SELECT count(*) FROM channel_monitor_users WHERE monitor_id=903 AND user_id=901").Scan(&viewers))
					require.Equal(t, 1, viewers)
				}
			}
		})
	}
}
