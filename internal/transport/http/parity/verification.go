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
	apperrors "github.com/tuxbuddy/manage-service/internal/pkg/errors"
	"github.com/tuxbuddy/manage-service/internal/pkg/paging"
	"github.com/tuxbuddy/manage-service/internal/pkg/resp"
)

// RegisterVerification 注册验证任务控制台路由。
func RegisterVerification(h *server.Hertz) {
	g := h.Group("/api/v1")
	g.POST("/projects/:project_id/verification-tasks", createVerificationTask)
	g.GET("/projects/:project_id/verification-tasks", listVerificationTasks)
	g.GET("/projects/:project_id/verification-tasks/:task_id/sample-comparison", compareVerificationSamples)
	g.GET("/verification-tasks/:task_id", getVerificationTask)
	g.GET("/alerts/:alert_id/verifications", listAlertVerifications)
	g.POST("/verification-tasks/:task_id/cancel", cancelVerificationTask)
	g.POST("/verification-tasks/:task_id/retry", retryVerificationTask)
}

type createVerificationReq struct {
	Action            string                `json:"action"`
	AgentID           uint64                `json:"agent_id"`
	CaseRef           string                `json:"case_ref"`
	DiagnosisTaskID   uint64                `json:"diagnosis_task_id"`
	BaselineWindowSec int                   `json:"baseline_window_sec"`
	VerifyWindowSec   int                   `json:"verify_window_sec"`
	VerifyAfterSec    int                   `json:"verify_after_sec"`
	Selectors         []verifyapp.Selector  `json:"selectors"`
	Thresholds        []verifyapp.Threshold `json:"thresholds"`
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
		Action: req.Action, AgentID: req.AgentID, CaseRef: req.CaseRef, DiagnosisTaskID: req.DiagnosisTaskID,
		BaselineWindowSec: req.BaselineWindowSec, VerifyWindowSec: req.VerifyWindowSec,
		VerifyAfterSec: req.VerifyAfterSec,
		Selectors:      req.Selectors, Thresholds: req.Thresholds,
	})
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"task": view})
}

// listVerificationTasks 按项目和状态分页查询验证任务。默认每页 20 条，最多 100 条。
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
	var q struct {
		Status   string `query:"status"`
		Page     string `query:"page"`
		PageSize string `query:"page_size"`
	}
	if err := c.BindQuery(&q); err != nil {
		resp.Fail(ctx, c, apperrors.BadRequest("invalid verification filters"))
		return
	}
	page, pageSize := paging.Normalize(queryIntOr(q.Page, 1), queryIntOr(q.PageSize, 20), 20, 100)
	views, total, err := S().Verify.List(ctx, user, projectID,
		q.Status, page, pageSize)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Page(c, views, total, page, pageSize)
}

func compareVerificationSamples(ctx context.Context, c *app.RequestContext) {
	c.Header("Cache-Control", "private, no-store")
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	projectID, err := pathID(c, "project_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	taskID, err := pathID(c, "task_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	var q struct {
		AttemptID  int    `query:"attempt_id,required"`
		EvidenceID string `query:"evidence_id,required"`
	}
	args := c.QueryArgs()
	if len(args.PeekAll("attempt_id")) != 1 || len(args.PeekAll("evidence_id")) != 1 || c.BindQuery(&q) != nil || q.AttemptID <= 0 || q.EvidenceID == "" {
		resp.Fail(ctx, c, apperrors.BadRequest("attempt_id and evidence_id required"))
		return
	}
	comparison, err := S().Verify.CompareSamples(ctx, user, projectID, taskID, q.AttemptID, q.EvidenceID)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"comparison": comparison})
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
		Message   string `json:"message"`
		AttemptID int    `json:"attempt_id"`
	}
	if err := bindJSON(c, &req); err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	view, err := S().Verify.CancelAttempt(ctx, user, taskID, req.AttemptID, req.Message)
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
	var req struct {
		AttemptID int    `json:"attempt_id"`
		Action    string `json:"action"`
	}
	if len(c.Request.Body()) != 0 {
		if err := bindJSON(c, &req); err != nil {
			resp.Fail(ctx, c, err)
			return
		}
	}
	view, err := S().Verify.RetryAttempt(ctx, user, taskID, req.AttemptID, req.Action)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"task": view})
}

// listAlertVerifications 查询原告警下所有可见验证尝试，按最近一次优先分页。
func listAlertVerifications(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	id, err := pathID(c, "alert_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	var q struct {
		Page     string `query:"page"`
		PageSize string `query:"page_size"`
	}
	if err := c.BindQuery(&q); err != nil {
		resp.Fail(ctx, c, apperrors.BadRequest("invalid verification history query"))
		return
	}
	page, size := paging.Normalize(queryIntOr(q.Page, 1), queryIntOr(q.PageSize, 20), 20, 100)
	views, total, err := S().Verify.History(ctx, user, id, page, size)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Page(c, views, total, page, size)
}
