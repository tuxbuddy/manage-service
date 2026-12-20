// baseline.go 安全基线 REST 入口（安全防护 epic 一期，TuxBuddy#35，
// manage-service#116）：
//   - 列表 / 概览 / 扫描历史 / 节点维度列表：只读，不受扫描开关影响；
//   - 手动触发：受 baseline.scan_enabled 门控（关闭时返回明确错误提示）。
package parity

import (
	"context"
	"strings"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/app/server"

	"github.com/tuxbuddy/manage-service/internal/pkg/resp"
)

// RegisterBaseline 注册安全基线路由。
func RegisterBaseline(h *server.Hertz) {
	g := h.Group("/api/v1")
	g.GET("/projects/:project_id/baselines", listBaselineFindings)
	g.GET("/projects/:project_id/baselines/summary", baselineSummary)
	g.GET("/projects/:project_id/baselines/scans", listBaselineScans)
	g.POST("/projects/:project_id/baselines/scan", triggerBaselineScan)
	g.GET("/agents/:agent_id/baselines", listAgentBaselineFindings)
}

func listBaselineFindings(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	projectID, err := pathID(c, "project_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	agentID := uint64(0)
	if raw := strings.TrimSpace(c.Query("agent_id")); raw != "" {
		if agentID, err = strconvParseUint(raw); err != nil {
			resp.Fail(ctx, c, err)
			return
		}
	}
	rows, total, page, pageSize, err := S().Baseline.ListFindings(ctx, user, projectID,
		strings.ToUpper(strings.TrimSpace(c.Query("severity"))),
		strings.ToLower(strings.TrimSpace(c.Query("status"))),
		strings.ToLower(strings.TrimSpace(c.Query("engine"))),
		agentID, strings.TrimSpace(c.Query("keyword")),
		queryInt(c, "page", 1), queryInt(c, "page_size", 50))
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Page(c, rows, total, page, pageSize)
}

func baselineSummary(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	projectID, err := pathID(c, "project_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	summary, err := S().Baseline.Summary(ctx, user, projectID)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, summary)
}

func listBaselineScans(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	projectID, err := pathID(c, "project_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	rows, err := S().Baseline.ListScans(ctx, user, projectID, queryInt(c, "limit", 20))
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"list": rows})
}

func triggerBaselineScan(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	projectID, err := pathID(c, "project_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	run, err := S().Baseline.TriggerScan(ctx, user, projectID)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"run": run})
}

func listAgentBaselineFindings(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	agentID, err := pathID(c, "agent_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	rows, err := S().Baseline.ListAgentFindings(ctx, user, agentID,
		strings.TrimSpace(c.Query("status")) != "all")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"list": rows})
}
