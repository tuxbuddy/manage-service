// task_query.go 统一 Task Domain 的 REST 查询/对账入口（issue #3 验收
// 第 1 条：命令、运维、仓库三类任务同一查询/状态接口列出与检索；验收
// 第 3 条：显式 Reconcile 动作）。
package parity

import (
	"context"
	"strings"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/app/server"

	tasksvc "github.com/tuxbuddy/manage-service/internal/app/task"
	apperrors "github.com/tuxbuddy/manage-service/internal/pkg/errors"
	"github.com/tuxbuddy/manage-service/internal/pkg/resp"
)

// RegisterTasks 注册统一任务查询面。
func RegisterTasks(h *server.Hertz) {
	g := h.Group("/api/v1")
	g.GET("/tasks", listTasks)
	g.GET("/tasks/:domain/:task_id", getTask)
	// 显式对账：有副作用的任务在重试/人工处置前先查节点侧真实状态并收敛。
	g.POST("/tasks/:domain/:task_id/reconcile", reconcileTask)
}

func normalizeTaskDomain(raw string) string {
	return strings.ToLower(strings.TrimSpace(raw))
}

func listTasks(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	projectID := uint64(0)
	if raw := strings.TrimSpace(c.Query("project_id")); raw != "" {
		id, err := strconvParseUint(raw)
		if err != nil {
			resp.Fail(ctx, c, err)
			return
		}
		projectID = id
	}
	items, err := S().Task.List(ctx, user, tasksvc.Filter{
		ProjectID: projectID,
		Domain:    normalizeTaskDomain(c.Query("domain")),
		State:     strings.ToLower(strings.TrimSpace(c.Query("state"))),
		Keyword:   strings.TrimSpace(c.Query("keyword")),
		Limit:     queryInt(c, "limit", 100),
		Offset:    queryInt(c, "offset", 0),
	})
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"list": items})
}

func taskPathIDs(c *app.RequestContext) (string, uint64, error) {
	domain := normalizeTaskDomain(c.Param("domain"))
	if domain != tasksvc.DomainCommand && domain != tasksvc.DomainOps &&
		domain != tasksvc.DomainRepository && domain != tasksvc.DomainDiagnosis &&
		domain != tasksvc.DomainVerification {
		return "", 0, apperrors.BadRequest(
			"domain must be command, ops, repository, diagnosis or verification")
	}
	id, err := pathID(c, "task_id")
	if err != nil {
		return "", 0, err
	}
	return domain, id, nil
}

func getTask(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	domain, id, err := taskPathIDs(c)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	item, err := S().Task.Get(ctx, user, domain, id)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"task": item})
}

// reconcileTask 显式 Reconcile（issue #3 建议方案 2）：ops 域逐目标查节点
// 侧真实状态并收敛（「已完成」→ Succeeded）；command/repository 域当前
// 以控制面行为准（迟到回传已收敛），对账返回最新视图。需要项目管理员。
func reconcileTask(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	domain, id, err := taskPathIDs(c)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	switch domain {
	case tasksvc.DomainOps:
		view, err := S().Ops.Reconcile(ctx, user, id)
		if err != nil {
			resp.Fail(ctx, c, err)
			return
		}
		resp.Success(c, map[string]any{"task": view})
	case tasksvc.DomainDiagnosis:
		// 诊断域（issue #9）：unknown/failed 重查节点侧真实状态并收敛；
		// 「探针已卸载但证据丢失」收敛 failed，禁止盲目重放。
		view, err := S().Diagnosis.Reconcile(ctx, user, id)
		if err != nil {
			resp.Fail(ctx, c, err)
			return
		}
		resp.Success(c, map[string]any{"task": view})
	default:
		item, err := S().Task.Get(ctx, user, domain, id)
		if err != nil {
			resp.Fail(ctx, c, err)
			return
		}
		resp.Success(c, map[string]any{
			"task": item,
			"note": "该域的状态以控制面行为准（迟到回传已收敛）；节点侧对账入口随 manage-agent#3 Outbox 接入",
		})
	}
}
