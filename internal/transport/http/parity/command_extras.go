package parity

import (
	"context"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/app/server"

	commandsvc "github.com/tuxbuddy/manage-service/internal/app/command"
	"github.com/tuxbuddy/manage-service/internal/pkg/resp"
)

// RegisterCommandExtras 补齐旧 ListGlobalCmds / ListCmdTypes。
func RegisterCommandExtras(h *server.Hertz) {
	g := h.Group("/api/v1")
	g.GET("/commands/builtin", listBuiltinCommands)
	g.GET("/projects/:project_id/command-types", listCommandTypes)
}

func listBuiltinCommands(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	rows, err := commandsvc.NewService().Builtins(ctx, user)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"list": rows})
}

func listCommandTypes(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	projectID, err := pathID(c, "project_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	types, err := commandsvc.NewService().Types(ctx, user, projectID)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"list": types})
}
