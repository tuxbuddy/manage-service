// bpf_telemetry.go bpf-event/v1 遥测查询面（issue #8 验收第 2 条）：
// 直方图分位数 / 桶分布与内核事件列表的 REST 端点（/api/v1 下 hz 路由）。
package parity

import (
	"context"
	"strings"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/app/server"

	bpfsvc "github.com/tuxbuddy/manage-service/internal/app/bpftelemetry"
	apperrors "github.com/tuxbuddy/manage-service/internal/pkg/errors"
	"github.com/tuxbuddy/manage-service/internal/pkg/resp"
)

// RegisterBPFTelemetry 注册 bpf 遥测查询路由。
func RegisterBPFTelemetry(h *server.Hertz) {
	g := h.Group("/api/v1")
	g.GET("/projects/:project_id/bpf/histograms", queryBPFHistograms)
	g.GET("/projects/:project_id/bpf/kernel-events", queryBPFKernelEvents)
	g.GET("/projects/:project_id/bpf/kinds", listBPFKinds)
}

// Repeated parameters and comma-separated pairs both mean conjunction.
// Retain malformed entries so the application can reject the whole filter.
func bpfLabelFilters(values []string) []string {
	if len(values) == 1 && values[0] == "" {
		return nil
	}
	var filters []string
	for _, value := range values {
		filters = append(filters, strings.Split(value, ",")...)
	}
	return filters
}

// queryBPFHistograms 查询直方图。from 和 to 接受 Unix 秒或 RFC3339。label 支持以逗号分隔的键值对，只匹配留存原始批次。
func queryBPFHistograms(ctx context.Context, c *app.RequestContext) {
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
		AgentID    string   `query:"agent_id"`
		ResourceID string   `query:"resource_id"`
		Kind       string   `query:"kind"`
		Label      []string `query:"label"`
		Limit      string   `query:"limit"`
		From       string   `query:"from"`
		To         string   `query:"to"`
	}
	if err := c.BindQuery(&q); err != nil {
		resp.Fail(ctx, c, apperrors.BadRequest("invalid histogram query"))
		return
	}
	from, err := parseTime(q.From)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	to, err := parseTime(q.To)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	agentID, err := parseAgentIDQuery(q.AgentID)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	distributions, err := S().BPF.QueryHistograms(ctx, user, bpfsvc.HistogramQuery{
		ProjectID: projectID, AgentID: agentID, ResourceID: strings.TrimSpace(q.ResourceID),
		Kind: strings.TrimSpace(q.Kind), LabelFilters: bpfLabelFilters(q.Label),
		From: from, To: to, Limit: queryIntOr(q.Limit, 500),
	})
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"list": distributions})
}

func queryBPFKernelEvents(ctx context.Context, c *app.RequestContext) {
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
	events, err := S().BPF.QueryKernelEvents(ctx, user, bpfsvc.EventQuery{
		ProjectID: projectID, AgentID: agentID, ResourceID: strings.TrimSpace(c.Query("resource_id")),
		Kind: strings.TrimSpace(c.Query("kind")), Severity: strings.TrimSpace(c.Query("severity")),
		Quality: strings.TrimSpace(c.Query("quality")),
		From:    from, To: to, Limit: queryInt(c, "limit", 500),
	})
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"list": events})
}

func listBPFKinds(ctx context.Context, c *app.RequestContext) {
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
	kinds, err := S().BPF.Kinds(ctx, user, projectID, from, to)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"list": kinds})
}
