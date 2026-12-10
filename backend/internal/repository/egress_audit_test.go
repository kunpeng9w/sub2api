package repository

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	pkghttputil "github.com/Wei-Shaw/sub2api/internal/pkg/httputil"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

func TestEgressAuditHTTPUsesCurrentProxyNameWithoutChangingBinding(t *testing.T) {
	var calls atomic.Int64
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { calls.Add(1); _, _ = io.WriteString(w, "data: ok\n\n") }))
	defer proxy.Close()
	p := strictEgressBoundProxy(t, proxy.URL)
	p.Name = "新的IP管理名称"
	stale := *p
	stale.Name = "旧名称"
	account := &service.Account{ID: 4, Name: "上游账号", ProxyID: &p.ID, Proxy: &stale}
	s, ok := strictEgressHTTPUpstream(t, nil, &strictEgressAccounts{value: account}, &strictEgressProxies{value: p}).(*httpUpstreamService)
	require.True(t, ok)
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, "http://upstream.invalid/v1", nil)
	require.NoError(t, err)
	route, snapshot, err := s.resolveEgressSnapshot(req, p.URL(), account.ID)
	require.NoError(t, err)
	require.Equal(t, "新的IP管理名称", snapshot.Proxy.Name)
	require.Equal(t, "旧名称", account.Proxy.Name, "shared account was not mutated")
	for i := 0; i < 2; i++ {
		resp, err := s.Do(req.Clone(req.Context()), route, account.ID, 1)
		require.NoError(t, err)
		body, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		require.True(t, strings.Contains(string(body), "data: ok"))
		require.NoError(t, resp.Body.Close())
	}
	require.Equal(t, int64(2), calls.Load(), "audit must not add synchronous or probe requests")
	requireNoUpstreamInFlight(t, s)
}

func TestEgressAuditHTTPGzipCountsTransportBytes(t *testing.T) {
	sink := &upstreamEgressAuditSink{}
	previousLogger := slog.Default()
	slog.SetDefault(slog.New(sink))
	t.Cleanup(func() { slog.SetDefault(previousLogger) })
	var received atomic.Int64
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Content-Encoding") != "gzip" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		n, err := io.Copy(io.Discard, r.Body)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		received.Store(n)
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(proxy.Close)
	p := strictEgressBoundProxy(t, proxy.URL)
	account := &service.Account{ID: 4, ProxyID: &p.ID, Proxy: p}
	cfg := &config.Config{Gateway: config.GatewayConfig{UpstreamGzipRequestHosts: []string{"upstream.invalid"}}}
	s := strictEgressHTTPUpstream(t, cfg, &strictEgressAccounts{value: account}, &strictEgressProxies{value: p})
	body := gzipRepeatableJSON()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "http://upstream.invalid/v1", strings.NewReader(body))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	resp, err := s.Do(req, p.URL(), account.ID, 1)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	require.Equal(t, http.StatusNoContent, resp.StatusCode)
	require.Positive(t, received.Load())
	require.Less(t, received.Load(), int64(len(body)))
	require.Equal(t, received.Load(), sink.requestBodyBytes.Load())
	require.Equal(t, received.Load(), sink.requestContentLength.Load())
}

// This crosses the production binding check, upstream drain timer, body tracking
// and audit wrapper. Closing twice must release exactly once; a retry must check
// the current proxy again instead of using the old connection pool.
func TestEgressAuditDrainUpgradeRechecksBindingAndReleasesOnce(t *testing.T) {
	sink := &upstreamEgressAuditSink{}
	previousLogger := slog.Default()
	slog.SetDefault(slog.New(sink))
	t.Cleanup(func() { slog.SetDefault(previousLogger) })
	var calls atomic.Int64
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		_ = http.NewResponseController(w).Flush()
		ticker := time.NewTicker(5 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-r.Context().Done():
				return
			case <-ticker.C:
				_, _ = io.WriteString(w, ": ping\n\n")
				_ = http.NewResponseController(w).Flush()
			}
		}
	}))
	defer proxy.Close()
	p := strictEgressBoundProxy(t, proxy.URL)
	account := &service.Account{ID: 4, ProxyID: &p.ID, Proxy: p}
	proxies := &strictEgressProxies{value: p}
	s, ok := strictEgressHTTPUpstream(t, nil, &strictEgressAccounts{value: account}, proxies).(*httpUpstreamService)
	require.True(t, ok)
	s.audit = service.NewEgressAuditor("", nil)
	client, cancel := context.WithCancel(context.Background())
	defer cancel()
	ctx := pkghttputil.DetachUpstreamContext(client, 40*time.Millisecond)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://upstream.invalid/v1", nil)
	require.NoError(t, err)
	resp, err := s.Do(req, p.URL(), account.ID, 1)
	require.NoError(t, err)
	cancel()
	body, err := io.ReadAll(resp.Body)
	require.ErrorIs(t, err, context.Canceled)
	require.Contains(t, string(body), ": ping")
	require.NoError(t, resp.Body.Close())
	require.NoError(t, resp.Body.Close())
	requireNoUpstreamInFlight(t, s)
	s.mu.RLock()
	for _, entry := range s.clients {
		require.Zero(t, atomic.LoadInt64(&entry.inFlight), "duplicate close must not decrement below zero")
	}
	s.mu.RUnlock()
	require.EqualValues(t, 1, sink.completed.Load(), "EOF/error and repeated Close emit one completion")
	require.EqualValues(t, 1, sink.cancelledRead.Load(), "drain cancellation is attributed to response_read")
	p.Status = "disabled"
	_, err = s.Do(req.Clone(context.Background()), p.URL(), account.ID, 1)
	require.ErrorIs(t, err, service.ErrAccountProxyUnavailable)
	require.EqualValues(t, 1, calls.Load())
}

// Only counts the fixture account's final record; no asynchronous prober is used.
type upstreamEgressAuditSink struct {
	completed            atomic.Int64
	cancelledRead        atomic.Int64
	requestBodyBytes     atomic.Int64
	requestContentLength atomic.Int64
}

func (s *upstreamEgressAuditSink) Enabled(context.Context, slog.Level) bool { return true }
func (s *upstreamEgressAuditSink) WithAttrs([]slog.Attr) slog.Handler       { return s }
func (s *upstreamEgressAuditSink) WithGroup(string) slog.Handler            { return s }
func (s *upstreamEgressAuditSink) Handle(_ context.Context, record slog.Record) error {
	if record.Message != "upstream_egress_completed" {
		return nil
	}
	var account, requestBodyBytes, requestContentLength int64
	var outcome, phase, class string
	record.Attrs(func(attr slog.Attr) bool {
		switch attr.Key {
		case "account_id":
			account = attr.Value.Int64()
		case "outcome":
			outcome = attr.Value.String()
		case "last_network_error_phase":
			phase = attr.Value.String()
		case "last_network_error_class":
			class = attr.Value.String()
		case "request_body_bytes":
			requestBodyBytes = attr.Value.Int64()
		case "request_content_length":
			requestContentLength = attr.Value.Int64()
		}
		return true
	})
	if account == 4 {
		s.completed.Add(1)
		s.requestBodyBytes.Store(requestBodyBytes)
		s.requestContentLength.Store(requestContentLength)
		if outcome == "canceled" && phase == "response_read" && class == "canceled" {
			s.cancelledRead.Add(1)
		}
	}
	return nil
}
