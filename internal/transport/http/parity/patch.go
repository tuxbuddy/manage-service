// patch.go 补丁管理 REST 入口（Patch Center）：补丁目录 / 基线 / 评估 /
// 治理计划 / 审批 / 调度 / 风险视图。
package parity

import (
	"context"
	"strings"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/app/server"

	patchsvc "github.com/tuxbuddy/manage-service/internal/app/patch"
	"github.com/tuxbuddy/manage-service/internal/pkg/resp"
	"github.com/tuxbuddy/manage-service/internal/transport/http/middleware"
)

// RegisterPatch 注册补丁管理路由。
func RegisterPatch(h *server.Hertz) {
	g := h.Group("/api/v1")
	g.GET("/projects/:project_id/patch-catalog", listPatchCatalog)
	g.POST("/projects/:project_id/patch-catalog", createPatchCatalogEntry)
	g.POST("/projects/:project_id/patch-catalog/sync", syncPatchCatalog)
	g.GET("/projects/:project_id/patch-baselines", listPatchBaselines)
	g.POST("/projects/:project_id/patch-baselines", createPatchBaseline)
	g.DELETE("/projects/:project_id/patch-baselines/:baseline_id", deletePatchBaseline)
	g.POST("/projects/:project_id/patch-baselines/:baseline_id/assess", assessPatchBaseline)
	g.GET("/projects/:project_id/patch-assessments", listPatchAssessments)
	g.GET("/projects/:project_id/patch-assessments/:run_id", getPatchAssessment)
	g.GET("/projects/:project_id/patch-assessments/:run_id/export", exportPatchReport)
	g.GET("/projects/:project_id/patch-assessments/:run_id/assessments/:assessment_id/items", listPatchAssessmentItems)
	g.GET("/projects/:project_id/patch-plans", listPatchPlans)
	g.POST("/projects/:project_id/patch-plans", createPatchPlan)
	g.GET("/projects/:project_id/patch-plans/:plan_id", getPatchPlan)
	g.POST("/projects/:project_id/patch-plans/:plan_id/approval", grantPatchPlanApproval)
	g.POST("/projects/:project_id/patch-plans/:plan_id/execute", executePatchPlan)
	g.POST("/projects/:project_id/patch-plans/:plan_id/cancel", cancelPatchPlan)
	g.POST("/projects/:project_id/patch-plans/:plan_id/reconcile", reconcilePatchPlan)
	g.POST("/projects/:project_id/patch-plans/:plan_id/retry", retryPatchPlan)
	g.POST("/projects/:project_id/patch-plans/:plan_id/reboot-approval", grantPatchPlanRebootApproval)
	g.POST("/projects/:project_id/patch-plans/:plan_id/reboot", requestPatchPlanReboot)
	g.GET("/projects/:project_id/patch-schedules", listPatchSchedules)
	g.POST("/projects/:project_id/patch-schedules", createPatchSchedule)
	g.DELETE("/projects/:project_id/patch-schedules/:schedule_id", deletePatchSchedule)
	g.GET("/projects/:project_id/patch-risks", patchRiskSummary)
}

func exportPatchReport(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	projectID, err := pathID(c, "project_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	runID, err := pathID(c, "run_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	raw, err := S().Patch.ExportReport(ctx, user, projectID, runID)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	c.Header("Content-Disposition", `attachment; filename="patch-assessment.csv"`)
	c.Header("Cache-Control", "private, no-store")
	c.Data(200, "text/csv; charset=utf-8", raw)
}

func listPatchCatalog(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	projectID, err := pathID(c, "project_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	page, pageSize := queryInt(c, "page", 1), queryInt(c, "page_size", 50)
	rows, total, err := S().Patch.ListCatalog(ctx, user, projectID, c.Query("severity"), c.Query("keyword"), page, pageSize)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Page(c, rows, total, page, pageSize)
}

func createPatchCatalogEntry(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	projectID, err := pathID(c, "project_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	var in patchsvc.CatalogInput
	if err := bindJSON(c, &in); err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	row, err := S().Patch.CreateCatalogEntry(ctx, user, projectID, in)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"patch": row})
}

func syncPatchCatalog(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	projectID, err := pathID(c, "project_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	count, err := S().Patch.SyncCatalog(ctx, user, projectID)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"synced": count})
}

func listPatchBaselines(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	projectID, err := pathID(c, "project_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	rows, err := S().Patch.ListBaselines(ctx, user, projectID)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"list": rows})
}

func createPatchBaseline(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	projectID, err := pathID(c, "project_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	var in patchsvc.BaselineInput
	if err := bindJSON(c, &in); err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	row, err := S().Patch.CreateBaseline(ctx, user, projectID, in)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"baseline": row})
}

func deletePatchBaseline(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	projectID, err := pathID(c, "project_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	baselineID, err := pathID(c, "baseline_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	if err := S().Patch.DeleteBaseline(ctx, user, projectID, baselineID); err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"deleted": true})
}

func assessPatchBaseline(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	projectID, err := pathID(c, "project_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	baselineID, err := pathID(c, "baseline_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	run, err := S().Patch.Assess(ctx, user, projectID, baselineID, "manual")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"run": run})
}

func listPatchAssessments(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	projectID, err := pathID(c, "project_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	baselineID, _ := parseOptionalUint(c.Query("baseline_id"))
	rows, err := S().Patch.ListAssessmentRuns(ctx, user, projectID, baselineID, queryInt(c, "limit", 20))
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"list": rows})
}

func getPatchAssessment(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	projectID, err := pathID(c, "project_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	runID, err := pathID(c, "run_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	detail, err := S().Patch.GetAssessmentDetail(ctx, user, projectID, runID)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"detail": detail})
}

func listPatchAssessmentItems(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	projectID, err := pathID(c, "project_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	runID, err := pathID(c, "run_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	assessmentID, err := pathID(c, "assessment_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	rows, err := S().Patch.ListAssessmentItems(ctx, user, projectID, runID, assessmentID)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"list": rows})
}

func listPatchPlans(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	projectID, err := pathID(c, "project_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	page, pageSize := queryInt(c, "page", 1), queryInt(c, "page_size", 50)
	rows, total, err := S().Patch.ListPlans(ctx, user, projectID, c.Query("status"), page, pageSize)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Page(c, rows, total, page, pageSize)
}

func createPatchPlan(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	projectID, err := pathID(c, "project_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	var in patchsvc.PlanInput
	if err := bindJSON(c, &in); err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	// Evidence and origin can only be attached by the scoped remediation service.
	in.Origin = "manual"
	in.EvidenceRefs = nil
	row, err := S().Patch.CreatePlan(ctx, user, projectID, in)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	middleware.AuditCreatedID(c, row.ID)
	resp.Success(c, map[string]any{"plan": row})
}

func getPatchPlan(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	projectID, err := pathID(c, "project_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	planID, err := pathID(c, "plan_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	view, err := S().Patch.GetPlan(ctx, user, projectID, planID)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"plan": view})
}

func grantPatchPlanApproval(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	projectID, err := pathID(c, "project_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	planID, err := pathID(c, "plan_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	cred, err := S().Patch.GrantApproval(ctx, user, projectID, planID)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	c.Header("Cache-Control", "private, no-store")
	resp.Success(c, map[string]any{"credential": cred})
}

func executePatchPlan(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	projectID, err := pathID(c, "project_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	planID, err := pathID(c, "plan_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	var req struct {
		ApprovalToken string `json:"approval_token"`
	}
	if err := bindJSON(c, &req); err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	view, err := S().Patch.ExecutePlan(ctx, user, projectID, planID, req.ApprovalToken)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"plan": view})
}

func cancelPatchPlan(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	projectID, err := pathID(c, "project_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	planID, err := pathID(c, "plan_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	view, err := S().Patch.CancelPlan(ctx, user, projectID, planID)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"plan": view})
}

func reconcilePatchPlan(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	projectID, err := pathID(c, "project_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	planID, err := pathID(c, "plan_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	view, err := S().Patch.ReconcilePlan(ctx, user, projectID, planID)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"plan": view})
}

func retryPatchPlan(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	projectID, err := pathID(c, "project_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	planID, err := pathID(c, "plan_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	view, err := S().Patch.RetryPlan(ctx, user, projectID, planID)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	middleware.AuditCreatedID(c, view.ID)
	resp.Success(c, map[string]any{"plan": view})
}

func listPatchSchedules(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	projectID, err := pathID(c, "project_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	rows, err := S().Patch.ListSchedules(ctx, user, projectID)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"list": rows})
}

func createPatchSchedule(ctx context.Context, c *app.RequestContext) {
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
		BaselineID uint64 `json:"baseline_id"`
		Cron       string `json:"cron"`
		Timezone   string `json:"timezone"`
		Notify     bool   `json:"notify"`
	}
	if err := bindJSON(c, &req); err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	row, err := S().Patch.ScheduleAssessment(ctx, user, projectID, req.BaselineID, req.Cron, req.Timezone, req.Notify)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"schedule": row})
}

func deletePatchSchedule(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	projectID, err := pathID(c, "project_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	scheduleID, err := pathID(c, "schedule_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	if err := S().Patch.DeleteSchedule(ctx, user, projectID, scheduleID); err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"deleted": true})
}

func patchRiskSummary(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	projectID, err := pathID(c, "project_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	summary, err := S().Patch.RiskSummary(ctx, user, projectID)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"summary": summary})
}

func parseOptionalUint(raw string) (uint64, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0, nil
	}
	return strconvParseUint(raw)
}

func grantPatchPlanRebootApproval(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	projectID, err := pathID(c, "project_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	planID, err := pathID(c, "plan_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	cred, err := S().Patch.GrantRebootApproval(ctx, user, projectID, planID)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	c.Header("Cache-Control", "private, no-store")
	resp.Success(c, map[string]any{"credential": cred})
}

func requestPatchPlanReboot(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	projectID, err := pathID(c, "project_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	planID, err := pathID(c, "plan_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	var req struct {
		ApprovalToken string `json:"approval_token"`
	}
	if err := bindJSON(c, &req); err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	view, err := S().Patch.RequestReboot(ctx, user, projectID, planID, req.ApprovalToken)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"plan": view})
}
