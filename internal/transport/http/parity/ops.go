package parity

import (
	"context"
	"encoding/json"
	"time"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/app/server"

	"github.com/tuxbuddy/manage-service/internal/pkg/resp"
)

func RegisterOps(h *server.Hertz) {
	g := h.Group("/api/v1")
	g.POST("/projects/:project_id/ops-tasks", createOpsTask)
	g.GET("/projects/:project_id/ops-tasks", listOpsTasks)
	g.GET("/ops-tasks/:task_id", getOpsTask)
	g.POST("/ops-tasks/:task_id/cancel", cancelOpsTask)
	g.POST("/ops-tasks/:task_id/retry", retryOpsTask)

	// 运维任务归档清理：只删终态任务及其 target，dry_run 默认 true。
	g.POST("/projects/:project_id/ops-tasks/cleanup", cleanupOpsTasks)
	g.GET("/agents/:agent_id/ops-tasks", pullAgentOpsTasks)
	g.POST("/agents/:agent_id/ops-tasks/:target_id/result", reportAgentOpsTask)
}

type createOpsTaskReq struct {
	Action   string          `json:"action"`
	AgentIDs []uint64        `json:"agent_ids"`
	Payload  json.RawMessage `json:"payload"`
}

func createOpsTask(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	projectID, err := pathID(c, "project_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	var req createOpsTaskReq
	if err := bindJSON(c, &req); err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	if len(req.Payload) == 0 {
		req.Payload = json.RawMessage(`{}`)
	}
	view, err := S().Ops.Create(ctx, user, projectID, req.Action, req.AgentIDs, req.Payload)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"task": view})
}

func cleanupOpsTasks(ctx context.Context, c *app.RequestContext) {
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
	dryRun := true
	if req.DryRun != nil {
		dryRun = *req.DryRun
	}
	var before *time.Time
	if req.Before > 0 {
		stamp := time.Unix(req.Before, 0).UTC()
		before = &stamp
	}
	matched, deleted, statuses, err := S().Ops.Cleanup(
		ctx, user, projectID, before, req.Statuses, dryRun)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{
		"matched": matched, "deleted": deleted, "dry_run": dryRun, "statuses": statuses,
	})
}

func listOpsTasks(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	projectID, err := pathID(c, "project_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	agentID, err := queryAgentID(c)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	views, total, page, pageSize, err := S().Ops.List(ctx, user, projectID,
		queryInt(c, "page", 1), queryInt(c, "page_size", 20), c.Query("status"), c.Query("action"),
		agentID)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Page(c, views, total, page, pageSize)
}

func getOpsTask(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	taskID, err := pathID(c, "task_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	view, err := S().Ops.Get(ctx, user, taskID)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"task": view})
}

func cancelOpsTask(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	taskID, err := pathID(c, "task_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	view, err := S().Ops.Cancel(ctx, user, taskID)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"task": view})
}

func retryOpsTask(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	taskID, err := pathID(c, "task_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	view, err := S().Ops.Retry(ctx, user, taskID)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"task": view})
}

func pullAgentOpsTasks(ctx context.Context, c *app.RequestContext) {
	agentID, err := pathID(c, "agent_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	tasks, err := S().Ops.PullWithManifest(ctx, agentID, queryInt(c, "limit", 5), string(c.QueryArgs().Peek("workflow_capabilities")))
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"list": tasks})
}

func reportAgentOpsTask(ctx context.Context, c *app.RequestContext) {
	agentID, err := pathID(c, "agent_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	targetID, err := pathID(c, "target_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	var req struct {
		Status  string          `json:"status"`
		Message string          `json:"message"`
		Result  json.RawMessage `json:"result"`
	}
	if err := bindJSON(c, &req); err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	if err := S().Ops.Report(ctx, agentID, targetID, req.Status, req.Message, req.Result); err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"ok": true})
}

// PullAgentOpsTasks 是 agent 专用监听器使用的导出入口。
func PullAgentOpsTasks(ctx context.Context, c *app.RequestContext) { pullAgentOpsTasks(ctx, c) }

// ReportAgentOpsTask 是 agent 专用监听器使用的导出入口。
func ReportAgentOpsTask(ctx context.Context, c *app.RequestContext) { reportAgentOpsTask(ctx, c) }
