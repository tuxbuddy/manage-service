// verification.go 修复效果验证任务的 REST 入口（issue #31，闭环第 8 阶段）：
//   - 创建：绑定指标选择集 + 阈值 + 验证窗口（可关联 incident case 与诊断任务）；
//   - 查询：列表 / 详情（可见性与诊断域同规则）；
//   - 取消 / 再次取证：失败验证回到闭环第 3 阶段（判据 3）。
package parity

import (
	"context"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/app/server"

	verifyapp "github.com/tuxbuddy/manage-service/internal/app/verify"
	"github.com/tuxbuddy/manage-service/internal/pkg/resp"
)

// RegisterVerification 注册验证任务控制台路由。
func RegisterVerification(h *server.Hertz) {
	g := h.Group("/api/v1")
	g.POST("/projects/:project_id/verification-tasks", createVerificationTask)
	g.GET("/projects/:project_id/verification-tasks", listVerificationTasks)
	g.GET("/verification-tasks/:task_id", getVerificationTask)
	g.POST("/verification-tasks/:task_id/cancel", cancelVerificationTask)
	g.POST("/verification-tasks/:task_id/retry", retryVerificationTask)
}

type createVerificationReq struct {
	AgentID           uint64                  `json:"agent_id"`
	CaseRef           string                  `json:"case_ref"`
	DiagnosisTaskID   uint64                  `json:"diagnosis_task_id"`
	BaselineWindowSec int                     `json:"baseline_window_sec"`
	VerifyWindowSec   int                     `json:"verify_window_sec"`
	VerifyAfterSec    int                     `json:"verify_after_sec"`
	Selectors         []verifyapp.Selector    `json:"selectors"`
	Thresholds        []verifyapp.Threshold   `json:"thresholds"`
}

func createVerificationTask(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	projectID, err := pathID(c, "project_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	var req createVerificationReq
	if err := bindJSON(c, &req); err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	view, err := S().Verify.Create(ctx, user, projectID, verifyapp.CreateInput{
		AgentID: req.AgentID, CaseRef: req.CaseRef, DiagnosisTaskID: req.DiagnosisTaskID,
		BaselineWindowSec: req.BaselineWindowSec, VerifyWindowSec: req.VerifyWindowSec,
		VerifyAfterSec: req.VerifyAfterSec,
		Selectors: req.Selectors, Thresholds: req.Thresholds,
	})
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"task": view})
}

func listVerificationTasks(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	projectID, err := pathID(c, "project_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	views, total, err := S().Verify.List(ctx, user, projectID,
		c.Query("status"), queryInt(c, "page", 1), queryInt(c, "page_size", 20))
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Page(c, views, total, queryInt(c, "page", 1), queryInt(c, "page_size", 20))
}

func getVerificationTask(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	taskID, err := pathID(c, "task_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	view, err := S().Verify.Get(ctx, user, taskID)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"task": view})
}

func cancelVerificationTask(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	taskID, err := pathID(c, "task_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	var req struct {
		Message string `json:"message"`
	}
	if err := bindJSON(c, &req); err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	view, err := S().Verify.Cancel(ctx, user, taskID, req.Message)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"task": view})
}

// retryVerificationTask 失败/不确定验证再次触发取证（判据 3）。
func retryVerificationTask(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	taskID, err := pathID(c, "task_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	view, err := S().Verify.Retry(ctx, user, taskID)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"task": view})
}
