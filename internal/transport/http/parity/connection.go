package parity

import (
	"context"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/app/server"

	agentsvc "github.com/yi-nology/manage-service/internal/app/agent"
	apperrors "github.com/yi-nology/manage-service/internal/pkg/errors"
	"github.com/yi-nology/manage-service/internal/pkg/resp"
	tcpgw "github.com/yi-nology/manage-service/internal/transport/tcp"
)

func RegisterConnection(h *server.Hertz) {
	g := h.Group("/api/v1")
	g.GET("/agents/:agent_id/connection", agentConnection)
	g.POST("/agents/:agent_id/kick", kickAgent)
	g.GET("/agents/connections", listConnections)
}

func agentConnection(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	agentID, err := pathID(c, "agent_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	if _, err := agentsvc.NewService().GetFor(ctx, user, agentID); err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"connected": tcpgw.Active.Connected(agentID)})
}

func kickAgent(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	if !user.IsSuperAdmin {
		resp.Fail(ctx, c, apperrors.Forbidden("super admin required"))
		return
	}
	agentID, err := pathID(c, "agent_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	if err := tcpgw.Active.Kick(agentID); err != nil {
		resp.Fail(ctx, c, apperrors.BadRequest(err.Error()))
		return
	}
	resp.Success(c, map[string]any{"ok": true})
}

func listConnections(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	if !user.IsSuperAdmin {
		resp.Fail(ctx, c, apperrors.Forbidden("super admin required"))
		return
	}
	resp.Success(c, map[string]any{"list": tcpgw.Active.IDs()})
}
