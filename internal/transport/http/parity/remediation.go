// remediation.go 处置（Remediation）REST 入口：待修复清单 / 从清单生成计划 /
// 计划详情。TuxBuddy 原生「证据 → 处置 → 验证」闭环的对外入口，底层复用 patch 域。
package parity

import (
	"context"
	"strings"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/app/server"

	remediationsvc "github.com/tuxbuddy/manage-service/internal/app/remediation"
	apperrors "github.com/tuxbuddy/manage-service/internal/pkg/errors"
	"github.com/tuxbuddy/manage-service/internal/pkg/resp"
	"github.com/tuxbuddy/manage-service/internal/transport/http/middleware"
)

// RegisterRemediation 注册处置域路由。
func RegisterRemediation(h *server.Hertz) {
	g := h.Group("/api/v1")
	g.GET("/projects/:project_id/remediation/backlog", remediationBacklog)
	g.POST("/projects/:project_id/remediation/plans", createRemediationPlan)
	g.GET("/projects/:project_id/remediation/plans/:plan_id", getRemediationPlan)
	g.GET("/projects/:project_id/remediation/suggestions", remediationSuggestion)
}

func remediationBacklog(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	projectID, err := pathID(c, "project_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	backlog, err := S().Remediation.Backlog(ctx, user, projectID)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"backlog": backlog})
}

func createRemediationPlan(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	projectID, err := pathID(c, "project_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	var in remediationsvc.CreatePlanInput
	if err := bindJSON(c, &in); err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	view, err := S().Remediation.CreatePlan(ctx, user, projectID, in)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	middleware.AuditCreatedID(c, view.ID)
	resp.Success(c, map[string]any{"plan": view})
}

func getRemediationPlan(ctx context.Context, c *app.RequestContext) {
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
	view, err := S().Remediation.GetPlan(ctx, user, projectID, planID)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"plan": view})
}

func remediationSuggestion(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	projectID, err := pathID(c, "project_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	diagnosis := strings.TrimSpace(c.Query("diagnosis_task_id"))
	alert := strings.TrimSpace(c.Query("alert_id"))
	if (diagnosis == "") == (alert == "") {
		resp.Fail(ctx, c, apperrors.BadRequest("supply either diagnosis_task_id or alert_id"))
		return
	}
	var sug *remediationsvc.DiagnosisSuggestion
	id, err := strconvParseUint(alert + diagnosis)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	if alert != "" {
		sug, err = S().Remediation.SuggestFromAlert(ctx, user, projectID, id)
	} else {
		sug, err = S().Remediation.SuggestFromDiagnosis(ctx, user, projectID, id)
	}
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"suggestion": sug})
}
