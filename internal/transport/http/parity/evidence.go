// evidence.go 统一证据查询面 REST 入口：按资源 / kind / source / evidence_id
// 聚合补丁评估、修复效果验证与诊断任务的 Evidence Contract 记录（只读）。
package parity

import (
	"context"
	"strings"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/app/server"

	evidencesvc "github.com/tuxbuddy/manage-service/internal/app/evidence"
	apperrors "github.com/tuxbuddy/manage-service/internal/pkg/errors"
	"github.com/tuxbuddy/manage-service/internal/pkg/resp"
)

// RegisterEvidence 注册证据查询路由。
func RegisterEvidence(h *server.Hertz) {
	g := h.Group("/api/v1")
	g.GET("/projects/:project_id/evidence", listEvidence)
	g.GET("/projects/:project_id/evidence/:evidence_id", getEvidence)
}

func listEvidence(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	projectID, err := pathID(c, "project_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	filter := evidencesvc.Filter{
		ResourceID: strings.TrimSpace(c.Query("resource_id")),
		EvidenceID: strings.TrimSpace(c.Query("evidence_id")),
		Kind:       strings.TrimSpace(c.Query("kind")),
		Source:     strings.TrimSpace(c.Query("source")),
		Limit:      queryInt(c, "limit", 50),
	}
	res, err := S().Evidence.List(ctx, user, projectID, filter)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"total": res.Total, "list": res.List})
}

func getEvidence(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	projectID, err := pathID(c, "project_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	evidenceID := strings.TrimSpace(c.Param("evidence_id"))
	if evidenceID == "" {
		resp.Fail(ctx, c, apperrors.BadRequest("evidence_id is required"))
		return
	}
	res, err := S().Evidence.List(ctx, user, projectID, evidencesvc.Filter{EvidenceID: evidenceID, Limit: 1})
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	if len(res.List) == 0 {
		resp.Fail(ctx, c, apperrors.NotFound("evidence not found"))
		return
	}
	resp.Success(c, map[string]any{"evidence": res.List[0]})
}
