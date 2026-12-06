package parity

import (
	"context"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/app/server"

	agentsvc "github.com/yi-nology/manage-service/internal/app/agent"
	"github.com/yi-nology/manage-service/internal/pkg/resp"
)

// RegisterAgentCA 暴露 agent CA 证书与 CRL（无 JWT，供节点/网关校验）。
func RegisterAgentCA(h *server.Hertz) {
	g := h.Group("/api/v1/agent-ca")
	g.GET("/cert", func(_ context.Context, c *app.RequestContext) {
		pemData := agentsvc.NewService().CACertPEM()
		if len(pemData) == 0 {
			resp.NotFound(c, "agent CA is not configured")
			return
		}
		c.SetContentType("application/x-pem-file")
		c.SetBodyString(string(pemData))
	})
	g.GET("/crl", func(ctx context.Context, c *app.RequestContext) {
		pemData, err := agentsvc.NewService().CRL(ctx)
		if err != nil {
			resp.Fail(ctx, c, err)
			return
		}
		c.SetContentType("application/pkix-crl")
		c.SetBodyString(string(pemData))
	})
}
