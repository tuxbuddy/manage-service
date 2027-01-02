// jobs.go 作业中心 REST 入口（Job Center）：脚本库 / Playbook / 目标选择器 /
// 调度 / 执行 / 危险规则 / 审批签发。
package parity

import (
	"context"
	"strings"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/app/server"

	jobsvc "github.com/tuxbuddy/manage-service/internal/app/job"
	"github.com/tuxbuddy/manage-service/internal/pkg/resp"
	"github.com/tuxbuddy/manage-service/internal/transport/http/middleware"
)

// RegisterJobs 注册作业中心路由。
func RegisterJobs(h *server.Hertz) {
	g := h.Group("/api/v1")
	g.GET("/projects/:project_id/job-scripts", listJobScripts)
	g.POST("/projects/:project_id/job-scripts", createJobScript)
	g.GET("/projects/:project_id/job-scripts/:script_id", getJobScript)
	g.PATCH("/projects/:project_id/job-scripts/:script_id", updateJobScript)
	g.POST("/projects/:project_id/job-scripts/:script_id/versions", publishJobScriptVersion)
	g.POST("/projects/:project_id/job-scripts/:script_id/render", renderJobScript)

	g.GET("/projects/:project_id/job-playbooks", listJobPlaybooks)
	g.POST("/projects/:project_id/job-playbooks", createJobPlaybook)
	g.GET("/projects/:project_id/job-playbooks/:playbook_id", getJobPlaybook)
	g.POST("/projects/:project_id/job-playbooks/:playbook_id/versions", publishJobPlaybookVersion)
	g.POST("/projects/:project_id/job-playbooks/:playbook_id/validate", validateJobPlaybook)

	g.POST("/projects/:project_id/job-targets/preview", previewJobTargets)
	g.GET("/projects/:project_id/job-selectors", listJobSelectors)
	g.POST("/projects/:project_id/job-selectors", createJobSelector)
	g.DELETE("/projects/:project_id/job-selectors/:selector_id", deleteJobSelector)

	g.GET("/projects/:project_id/job-schedules", listJobSchedules)
	g.POST("/projects/:project_id/job-schedules", createJobSchedule)
	g.POST("/projects/:project_id/job-schedules/:schedule_id/pause", pauseJobSchedule)
	g.POST("/projects/:project_id/job-schedules/:schedule_id/resume", resumeJobSchedule)
	g.DELETE("/projects/:project_id/job-schedules/:schedule_id", deleteJobSchedule)

	g.GET("/projects/:project_id/job-executions", listJobExecutions)
	g.POST("/projects/:project_id/job-executions", createJobExecution)
	g.POST("/projects/:project_id/job-executions/approvals", grantJobApproval)
	g.POST("/projects/:project_id/job-executions/preview", previewJobExecution)
	g.GET("/projects/:project_id/job-executions/:execution_id", getJobExecution)
	g.POST("/projects/:project_id/job-executions/:execution_id/cancel", cancelJobExecution)
	g.POST("/projects/:project_id/job-executions/:execution_id/reconcile", reconcileJobExecution)

	g.POST("/projects/:project_id/job-executions/:execution_id/retry", retryJobExecution)
	g.GET("/projects/:project_id/job-danger-rules", listJobDangerRules)
	g.POST("/projects/:project_id/job-danger-rules", createJobDangerRule)
	g.DELETE("/projects/:project_id/job-danger-rules/:rule_id", deleteJobDangerRule)
}

func listJobScripts(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	projectID, err := pathID(c, "project_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	rows, total, err := S().Job.ListScripts(ctx, user, projectID, c.Query("keyword"), c.Query("status"),
		queryInt(c, "page", 1), queryInt(c, "page_size", 50))
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Page(c, rows, total, queryInt(c, "page", 1), queryInt(c, "page_size", 50))
}

func createJobScript(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	projectID, err := pathID(c, "project_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	var in jobsvc.ScriptInput
	if err := bindJSON(c, &in); err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	view, err := S().Job.CreateScript(ctx, user, projectID, in)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"script": view})
}

func getJobScript(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	projectID, err := pathID(c, "project_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	scriptID, err := pathID(c, "script_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	view, err := S().Job.GetScript(ctx, user, projectID, scriptID)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"script": view})
}

func updateJobScript(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	projectID, err := pathID(c, "project_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	scriptID, err := pathID(c, "script_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	var req struct {
		Name        *string `json:"name"`
		Description *string `json:"description"`
		RiskLevel   *string `json:"risk_level"`
	}
	if err := bindJSON(c, &req); err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	view, err := S().Job.UpdateScriptMeta(ctx, user, projectID, scriptID, req.Name, req.Description, req.RiskLevel)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"script": view})
}

func publishJobScriptVersion(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	projectID, err := pathID(c, "project_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	scriptID, err := pathID(c, "script_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	var in jobsvc.ScriptInput
	if err := bindJSON(c, &in); err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	view, err := S().Job.PublishScriptVersion(ctx, user, projectID, scriptID, in)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"script": view})
}

func renderJobScript(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	projectID, err := pathID(c, "project_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	scriptID, err := pathID(c, "script_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	var req struct {
		Version int            `json:"version"`
		Params  map[string]any `json:"params"`
	}
	if err := bindJSON(c, &req); err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	result, err := S().Job.RenderScript(ctx, user, projectID, scriptID, req.Version, req.Params)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"render": result})
}

func listJobPlaybooks(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	projectID, err := pathID(c, "project_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	rows, total, err := S().Job.ListPlaybooks(ctx, user, projectID, c.Query("keyword"),
		queryInt(c, "page", 1), queryInt(c, "page_size", 50))
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Page(c, rows, total, queryInt(c, "page", 1), queryInt(c, "page_size", 50))
}

func createJobPlaybook(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	projectID, err := pathID(c, "project_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	var in jobsvc.PlaybookInput
	if err := bindJSON(c, &in); err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	view, err := S().Job.CreatePlaybook(ctx, user, projectID, in)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"playbook": view})
}

func getJobPlaybook(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	projectID, err := pathID(c, "project_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	playbookID, err := pathID(c, "playbook_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	view, err := S().Job.GetPlaybook(ctx, user, projectID, playbookID)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"playbook": view})
}

func publishJobPlaybookVersion(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	projectID, err := pathID(c, "project_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	playbookID, err := pathID(c, "playbook_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	var in jobsvc.PlaybookInput
	if err := bindJSON(c, &in); err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	view, err := S().Job.PublishPlaybookVersion(ctx, user, projectID, playbookID, in)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"playbook": view})
}

func validateJobPlaybook(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	projectID, err := pathID(c, "project_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	var in jobsvc.PlaybookInput
	if err := bindJSON(c, &in); err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	risk, err := S().Job.ValidatePlaybook(ctx, user, projectID, in)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"valid": true, "risk_level": risk})
}

func previewJobTargets(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	projectID, err := pathID(c, "project_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	var selector jobsvc.TargetSelector
	if err := bindJSON(c, &selector); err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	preview, err := S().Job.PreviewTargets(ctx, user, projectID, selector)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"preview": preview})
}

func listJobSelectors(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	projectID, err := pathID(c, "project_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	rows, err := S().Job.ListSelectors(ctx, user, projectID)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"list": rows})
}

func createJobSelector(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	projectID, err := pathID(c, "project_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	var in jobsvc.SelectorInput
	if err := bindJSON(c, &in); err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	row, err := S().Job.CreateSelector(ctx, user, projectID, in)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"selector": row})
}

func deleteJobSelector(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	projectID, err := pathID(c, "project_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	selectorID, err := pathID(c, "selector_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	if err := S().Job.DeleteSelector(ctx, user, projectID, selectorID); err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"deleted": true})
}

func listJobSchedules(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	projectID, err := pathID(c, "project_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	rows, err := S().Job.ListSchedules(ctx, user, projectID)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"list": rows})
}

func createJobSchedule(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	projectID, err := pathID(c, "project_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	var in jobsvc.ScheduleInput
	if err := bindJSON(c, &in); err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	row, err := S().Job.CreateSchedule(ctx, user, projectID, in)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	middleware.AuditCreatedID(c, row.ID)
	resp.Success(c, map[string]any{"schedule": row})
}

func pauseJobSchedule(ctx context.Context, c *app.RequestContext) {
	setJobScheduleEnabled(ctx, c, false)
}
func resumeJobSchedule(ctx context.Context, c *app.RequestContext) {
	setJobScheduleEnabled(ctx, c, true)
}

func setJobScheduleEnabled(ctx context.Context, c *app.RequestContext, enabled bool) {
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
	row, err := S().Job.SetScheduleEnabled(ctx, user, projectID, scheduleID, enabled)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"schedule": row})
}

func deleteJobSchedule(ctx context.Context, c *app.RequestContext) {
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
	if err := S().Job.DeleteSchedule(ctx, user, projectID, scheduleID); err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"deleted": true})
}

func listJobExecutions(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	projectID, err := pathID(c, "project_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	rows, total, err := S().Job.ListExecutions(ctx, user, projectID, c.Query("status"), c.Query("job_type"),
		queryInt(c, "page", 1), queryInt(c, "page_size", 50))
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Page(c, rows, total, queryInt(c, "page", 1), queryInt(c, "page_size", 50))
}

func createJobExecution(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	projectID, err := pathID(c, "project_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	var in jobsvc.ExecutionInput
	if err := bindJSON(c, &in); err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	view, err := S().Job.CreateExecution(ctx, user, projectID, in)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	middleware.AuditCreatedID(c, view.ID)
	resp.Success(c, map[string]any{"execution": view})
}

func previewJobExecution(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	project, err := pathID(c, "project_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	var in jobsvc.ExecutionInput
	if err := bindJSON(c, &in); err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	preview, err := S().Job.PreviewExecution(ctx, user, project, in)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"preview": preview})
}

func grantJobApproval(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	projectID, err := pathID(c, "project_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	var in jobsvc.ApprovalGrantInput
	if err := bindJSON(c, &in); err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	cred, err := S().Job.GrantApproval(ctx, user, projectID, in)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	c.Header("Cache-Control", "private, no-store")
	middleware.AuditCreatedID(c, cred.ID)
	resp.Success(c, map[string]any{"credential": cred})
}

func getJobExecution(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	projectID, err := pathID(c, "project_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	executionID, err := pathID(c, "execution_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	view, err := S().Job.GetExecution(ctx, user, projectID, executionID)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"execution": view})
}

func cancelJobExecution(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	projectID, err := pathID(c, "project_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	executionID, err := pathID(c, "execution_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	view, err := S().Job.CancelExecution(ctx, user, projectID, executionID)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"execution": view})
}

func reconcileJobExecution(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	projectID, err := pathID(c, "project_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	executionID, err := pathID(c, "execution_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	view, err := S().Job.ReconcileExecution(ctx, user, projectID, executionID)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"execution": view})
}

func retryJobExecution(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	projectID, err := pathID(c, "project_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	id, err := pathID(c, "execution_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	var in struct {
		Token        string `json:"approval_token"`
		ExpectedHash string `json:"expected_hash"`
	}
	if err := bindJSON(c, &in); err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	view, err := S().Job.RetryExecution(ctx, user, projectID, id, in.Token, in.ExpectedHash)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	middleware.AuditCreatedID(c, view.ID)
	resp.Success(c, map[string]any{"execution": view})
}

func listJobDangerRules(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	projectID, err := pathID(c, "project_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	rows, err := S().Job.ListDangerRules(ctx, user, projectID)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"list": rows})
}

func createJobDangerRule(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	projectID, err := pathID(c, "project_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	var in jobsvc.DangerRuleInput
	if err := bindJSON(c, &in); err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	row, err := S().Job.CreateDangerRule(ctx, user, projectID, in)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"rule": row})
}

func deleteJobDangerRule(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	projectID, err := pathID(c, "project_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	ruleID, err := pathID(c, "rule_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	if err := S().Job.DeleteDangerRule(ctx, user, projectID, ruleID); err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"deleted": true})
}

var _ = strings.TrimSpace
