package parity

import (
	"context"
	"strconv"
	"strings"
	"time"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/app/server"

	metricsvc "github.com/tuxbuddy/manage-service/internal/app/metric"
	toptelemetry "github.com/tuxbuddy/manage-service/internal/app/toptelemetry"
	apperrors "github.com/tuxbuddy/manage-service/internal/pkg/errors"
	"github.com/tuxbuddy/manage-service/internal/pkg/resp"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

func RegisterMetric(h *server.Hertz) {
	g := h.Group("/api/v1")
	g.POST("/agents/:agent_id/metrics", ingestMetrics)
	g.GET("/projects/:project_id/metrics", queryMetrics)
	g.GET("/projects/:project_id/metrics/names", metricNames)
	g.GET("/projects/:project_id/metrics/series", aggregateMetrics)
	g.GET("/projects/:project_id/metrics/tags", metricTagValues)
	g.GET("/agents/:agent_id/metrics/latest", latestMetrics)
	g.GET("/metrics/meta", listMetricMeta)
	g.PUT("/metrics/meta/:metric", saveMetricMeta)
	g.GET("/metrics/tag-meta", listMetricTagMeta)
	// 进程级 Top-K 指标序列（issue #54）：agent 上报快照 + 控制台 Top-K 查询。
	g.POST("/agents/:agent_id/topk", ingestTopK)
	g.GET("/projects/:project_id/metrics/topk", queryTopK)
}

// ingestTopK 进程级 Top-K 快照上报（agent 面；契约见 internal/app/toptelemetry
// 包注释：metric 带 topk. 前缀 + pid/comm/container 维度，控制面负责
// K 截断与序列基数闸门）。
func ingestTopK(ctx context.Context, c *app.RequestContext) {
	agentID, err := pathID(c, "agent_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	var snap toptelemetry.Snapshot
	if err := bindJSON(c, &snap); err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	result, err := S().TopK.Ingest(ctx, agentID, snap)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{
		"accepted": result.Accepted, "over_k": result.OverK, "dropped": result.Dropped,
	})
}

// queryTopK 进程级 Top-K 序列查询（控制台面）：按窗口聚合排序返回
// Top-K 进程序列（含时间桶点）。
func queryTopK(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	projectID, err := pathID(c, "project_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	from, to, err := queryTimeRange(c)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	agentID, err := queryAgentID(c)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	list, err := S().TopK.TopK(ctx, user, toptelemetry.Query{
		ProjectID: projectID, AgentID: agentID,
		Metric: c.Query("metric"), From: from, To: to,
	}, queryInt(c, "k", toptelemetry.DefaultTopK))
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"list": list})
}

func aggregateMetrics(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	projectID, err := pathID(c, "project_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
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
	agentID, err := queryAgentID(c)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	rows, coverage, err := S().Metric.Aggregate(ctx, user, metricsvc.Query{
		ProjectID: projectID, AgentID: agentID, Metric: c.Query("metric"), From: from, To: to,
	}, queryInt(c, "step", 60), c.Query("agg"))
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	// list 之外附带 coverage（issue #69）：窗口覆盖与截断标志显式化，
	// 前端可据此画出「数据不完整」区间，禁止静默截断。
	resp.Success(c, map[string]any{"list": rows, "coverage": coverage})
}

func metricTagValues(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	projectID, err := pathID(c, "project_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	from, to, err := queryTimeRange(c)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	agentID, err := queryAgentID(c)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	values, err := S().Metric.TagValues(ctx, user, metricsvc.Query{
		ProjectID: projectID, AgentID: agentID, Metric: c.Query("metric"), From: from, To: to,
	}, c.Query("tag"))
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"list": values})
}

func listMetricMeta(ctx context.Context, c *app.RequestContext) {
	if _, ok := requireUser(ctx, c); !ok {
		return
	}
	rows, err := S().Metric.MetricDescriptions(ctx, c.Query("metric"))
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"list": rows})
}

func saveMetricMeta(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	var req struct {
		PluginName    string `json:"plugin_name"`
		GroupName     string `json:"group_name"`
		GroupChName   string `json:"group_ch_name"`
		MetricsChName string `json:"metrics_ch_name"`
		Unit          string `json:"unit"`
		Description   string `json:"description"`
	}
	if err := bindJSON(c, &req); err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	row, err := S().Metric.SaveMetricDescription(ctx, user, &model.MetricDescription{
		PluginName: req.PluginName, MetricsName: c.Param("metric"),
		GroupName: req.GroupName, GroupChName: req.GroupChName,
		MetricsChName: req.MetricsChName, Unit: req.Unit, Description: req.Description,
	})
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"meta": row})
}

func listMetricTagMeta(ctx context.Context, c *app.RequestContext) {
	if _, ok := requireUser(ctx, c); !ok {
		return
	}
	rows, err := S().Metric.MetricTagInfos(ctx, c.Query("metric"))
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"list": rows})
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
	if err := S().Metric.Ingest(ctx, agentID, req.Samples); err != nil {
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
	agentID, err := queryAgentID(c)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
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
	rows, err := S().Metric.Query(ctx, user, metricsvc.Query{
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
	names, err := S().Metric.Names(ctx, user, projectID)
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
	rows, err := S().Metric.Latest(ctx, user, agentID)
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
