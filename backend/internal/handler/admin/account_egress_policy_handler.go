package admin

import (
	"github.com/Wei-Shaw/sub2api/internal/pkg/claudedomain"
	"github.com/Wei-Shaw/sub2api/internal/pkg/response"
	"github.com/gin-gonic/gin"
)

func (h *AccountHandler) GetEgressPolicy(c *gin.Context) {
	enabled := h.cfg != nil && h.cfg.Gateway.ClaudeEgress.Enabled
	response.Success(c, gin.H{"claude_egress_enabled": enabled, "strict_proxy_binding": true, "official_domains": claudedomain.Domains()})
}
