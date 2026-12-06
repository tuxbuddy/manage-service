package parity

import (
	"context"
	"strconv"
	"strings"
	"time"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/app/server"

	metricsvc "github.com/yi-nology/manage-service/internal/app/metric"
	apperrors "github.com/yi-nology/manage-service/internal/pkg/errors"
	"github.com/yi-nology/manage-service/internal/pkg/resp"
)

func RegisterMetric(h *server.Hertz) {
	g := h.Group("/api/v1")
	g.POST("/agents/:agent_id/metrics", ingestMetrics)
	g.GET("/projects/:project_id/metrics", queryMetrics)
	g.GET("/projects/:project_id/metrics/names", metricNames)
	g.GET("/agents/:agent_id/metrics/latest", latestMetrics)
}

func ingestMetrics(ctx context.Context, c *app.RequestContext) {
	agentID, err := pathID(c, "agent_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	var req struct {
		Samples []metricsvc.Sample `json:"samples"`
	}
	if err := bindJSON(c, &req); err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	if err := metricsvc.NewService().Ingest(ctx, agentID, req.Samples); err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"accepted": len(req.Samples)})
}

func queryMetrics(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	projectID, err := pathID(c, "project_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	agentID, _ := strconv.ParseUint(strings.TrimSpace(c.Query("agent_id")), 10, 64)
	from, err := parseTime(c.Query("from"))
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	to, err := parseTime(c.Query("to"))
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	rows, err := metricsvc.NewService().Query(ctx, user, metricsvc.Query{
		ProjectID: projectID, AgentID: agentID, Metric: c.Query("metric"),
		From: from, To: to, Limit: queryInt(c, "limit", 2000),
	})
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"list": rows})
}

func metricNames(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	projectID, err := pathID(c, "project_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	names, err := metricsvc.NewService().Names(ctx, user, projectID)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"list": names})
}

func latestMetrics(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	agentID, err := pathID(c, "agent_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	rows, err := metricsvc.NewService().Latest(ctx, user, agentID)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"list": rows})
}

func parseTime(raw string) (time.Time, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return time.Time{}, nil
	}
	if seconds, err := strconv.ParseInt(raw, 10, 64); err == nil {
		return time.Unix(seconds, 0).UTC(), nil
	}
	parsed, err := time.Parse(time.RFC3339, raw)
	if err != nil {
		return time.Time{}, apperrors.BadRequest("time must be unix seconds or RFC3339")
	}
	return parsed.UTC(), nil
}

// IngestMetrics 是 agent 专用监听器使用的导出入口。
func IngestMetrics(ctx context.Context, c *app.RequestContext) { ingestMetrics(ctx, c) }
