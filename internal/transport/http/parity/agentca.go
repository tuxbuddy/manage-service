package parity

import (
	"context"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/app/server"

	"github.com/tuxbuddy/manage-service/internal/pkg/resp"
)

// RegisterAgentCA 暴露 agent CA 证书与 CRL（无 JWT，供节点/网关校验），以及
// 控制台证书管理面（issue #30：状态查询 / 吊销，带用户 JWT，仅主监听器）。
func RegisterAgentCA(h *server.Hertz) {
	g := h.Group("/api/v1/agent-ca")
	g.GET("/cert", func(_ context.Context, c *app.RequestContext) {
		pemData := S().Agent.CACertPEM()
		if len(pemData) == 0 {
			resp.NotFound(c, "agent CA is not configured")
			return
		}
		c.SetContentType("application/x-pem-file")
		c.SetBodyString(string(pemData))
	})
	g.POST("/agents/:agent_id/cert-renew", RenewAgentCertificate)
	g.GET("/crl", func(ctx context.Context, c *app.RequestContext) {
		// 缓存读（issue #102）：该端点在鉴权豁免名单里、relay 每 30s 拉一次，
		// 每次直查都是无界 ListRevoked + 全量签名；30s 缓存 + 吊销代际比对。
		pemData, err := S().Agent.CachedCRL(ctx)
		if err != nil {
			resp.Fail(ctx, c, err)
			return
		}
		c.SetContentType("application/pkix-crl")
		c.SetBodyString(string(pemData))
	})
	// 控制台证书管理面（issue #30）：可查状态 + 幂等吊销（审计走通用
	// 审计中间件，path 即吊销动作的审计记录）。
	h.GET("/api/v1/agents/:agent_id/certificate", AgentCertificateStatus)
	h.POST("/api/v1/agents/:agent_id/revoke-certificate", RevokeAgentCertificate)
}

// AgentCertificateStatus 处理 GET /api/v1/agents/:agent_id/certificate
// （issue #30 判据 3「可查」）：CA 配置态、最近签发证书的序列号/有效期/
// 吊销态/是否活跃。项目可见性与详情接口一致。
func AgentCertificateStatus(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	agentID, err := pathID(c, "agent_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	status, err := S().Agent.CertificateStatus(ctx, user, agentID)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"certificate": status})
}

// RevokeAgentCertificate 处理 POST /api/v1/agents/:agent_id/revoke-certificate
// （issue #30 判据 1）：把该节点未吊销证书写入 CRL 并即时生效（代际失效
// CRL 缓存，下一次 TLS 握手即拒绝）。幂等——无活跃证书重复调用同样成功。
func RevokeAgentCertificate(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	agentID, err := pathID(c, "agent_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	status, err := S().Agent.RevokeCertificate(ctx, user, agentID)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"certificate": status})
}

// RenewAgentCertificate 由 agent 用接入令牌续签客户端证书。
// 双入口：agent 监听器（/api/v1/agents/:id/cert-renew，X-Agent-Token + mTLS
// 准入，ctx 无用户）；主监听器控制台入口（/api/v1/agent-ca/agents/:id/
// cert-renew，带用户 JWT）——控制台入口按项目可见性收紧，普通用户不能给
// 任意节点续签（issue #30 续签面口径）。
func RenewAgentCertificate(ctx context.Context, c *app.RequestContext) {
	agentID, err := pathID(c, "agent_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	if user, ok := currentUser(ctx); ok {
		if _, err := S().Agent.GetFor(ctx, user, agentID); err != nil {
			resp.Fail(ctx, c, err)
			return
		}
	}
	issued, err := S().Agent.IssueCert(ctx, agentID)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{
		"client_cert_pem": string(issued.CertPEM),
		"client_key_pem":  string(issued.KeyPEM),
		"ca_cert_pem":     string(issued.CAPEM),
	})
}
