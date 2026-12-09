package parity

import (
	"context"
	"time"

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
	// 执行记录归档清理：只删终态，dry_run 默认 true（先看数再删）。
	g.POST("/projects/:project_id/command-actions/cleanup", cleanupCommandActions)
}

func cleanupCommandActions(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	projectID, err := pathID(c, "project_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	var req struct {
		Before   int64    `json:"before"`
		Statuses []string `json:"statuses"`
		DryRun   *bool    `json:"dry_run"`
	}
	if err := bindJSON(c, &req); err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	// 破坏性操作默认只统计：显式传 dry_run=false 才真删。
	dryRun := true
	if req.DryRun != nil {
		dryRun = *req.DryRun
	}
	var before *time.Time
	if req.Before > 0 {
		stamp := time.Unix(req.Before, 0).UTC()
		before = &stamp
	}
	result, err := commandsvc.NewService().Cleanup(ctx, user, projectID, commandsvc.CleanupInput{
		Before: before, Statuses: req.Statuses, DryRun: dryRun,
	})
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, result)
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
