package parity

import (
	"context"
	"time"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/app/server"

	alertapp "github.com/tuxbuddy/manage-service/internal/app/alert"
	apperrors "github.com/tuxbuddy/manage-service/internal/pkg/errors"
	"github.com/tuxbuddy/manage-service/internal/pkg/paging"
	"github.com/tuxbuddy/manage-service/internal/pkg/resp"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

func registerIncidents(h *server.Hertz) {
	g := h.Group("/api/v1/projects/:project_id")
	g.GET("/telemetry-status", projectTelemetryStatus)
	g.GET("/alert-duty", getDutyPolicy)
	g.GET("/duty-weekly", getDutyWeek)
	g.PUT("/duty-weekly/review", reviewDutyItem)
	g.PUT("/alert-duty", updateDutyPolicy)
	g.POST("/alert-silences", createAlertSilence)
	g.DELETE("/alert-silences/:silence_id", cancelAlertSilence)
	g.GET("/alert-deliveries", listAlertDeliveries)
	g.GET("/event-delivery-receipts", listEventReceipts)
	g.GET("/incidents", listIncidents)
	g.GET("/incidents/:incident_id", getIncident)
	g.POST("/incidents/:incident_id/actions", applyIncidentAction)
	h.POST("/api/v1/alerts/:alert_id/incident", adoptAlertIncident)
	h.GET("/api/v1/alerts/:alert_id/investigation", investigateAlert)
}

// Keep identity and positive path-ID validation shared. Concrete handlers
// retain the request and response types used to generate the public API.
func dutyScope(ctx context.Context, c *app.RequestContext, key string) (*model.User, uint64, bool) {
	u, ok := requireUser(ctx, c)
	if !ok {
		return nil, 0, false
	}
	id, err := pathID(c, key)
	if err != nil {
		resp.Fail(ctx, c, err)
		return nil, 0, false
	}
	return u, id, true
}

func dutyQueryID(raw string) (uint64, error) {
	if raw == "" {
		return 0, nil
	}
	return strconvParseUint(raw)
}

// projectTelemetryStatus 查看存储和导出状态。仅超级管理员可查看本副本的写入、补传与流量计数。
func projectTelemetryStatus(ctx context.Context, c *app.RequestContext) {
	u, p, ok := dutyScope(ctx, c, "project_id")
	if !ok {
		return
	}
	data, err := S().Alert.TelemetryStatus(ctx, u, p)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, data)
}

// getDutyPolicy 读取项目值班策略、责任组和维护静默。
func getDutyPolicy(ctx context.Context, c *app.RequestContext) {
	u, p, ok := dutyScope(ctx, c, "project_id")
	if !ok {
		return
	}
	data, err := S().Alert.Duty(ctx, u, p)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, data)
}

// updateDutyPolicy 设置项目值班策略。编辑时提交当前 version，版本冲突返回 409。
func updateDutyPolicy(ctx context.Context, c *app.RequestContext) {
	u, p, ok := dutyScope(ctx, c, "project_id")
	if !ok {
		return
	}
	var in struct {
		DefaultGroup    string `json:"default_group"`
		EscalationGroup string `json:"escalation_group"`
		ClaimTimeoutSec int    `json:"claim_timeout_sec"`
		ExternalOnly    bool   `json:"external_only"`
		Version         uint64 `json:"version"`
	}
	if err := bindJSON(c, &in); err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	policy := model.DutyPolicy{DefaultGroup: in.DefaultGroup, EscalationGroup: in.EscalationGroup,
		ClaimTimeoutSec: in.ClaimTimeoutSec, ExternalOnly: in.ExternalOnly, Version: in.Version}
	data, err := S().Alert.SetDuty(ctx, u, p, policy)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, data)
}

// createAlertSilence 为项目创建维护静默。时间使用 RFC3339。无范围时必须显式传 confirm_all=true，指定范围时只能省略或传 false。
func createAlertSilence(ctx context.Context, c *app.RequestContext) {
	u, p, ok := dutyScope(ctx, c, "project_id")
	if !ok {
		return
	}
	var in struct {
		GroupName  string    `json:"group_name,omitempty"`
		Kind       string    `json:"kind,omitempty"`
		AgentID    uint64    `json:"agent_id,omitempty"`
		Severity   string    `json:"severity,omitempty"`
		Reason     string    `json:"reason"`
		ConfirmAll bool      `json:"confirm_all,omitempty"`
		StartsAt   time.Time `json:"starts_at"`
		EndsAt     time.Time `json:"ends_at"`
	}
	if err := bindJSON(c, &in); err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	silence := model.AlertSilence{GroupName: in.GroupName, Kind: in.Kind, AgentID: in.AgentID,
		Severity: in.Severity, Reason: in.Reason, StartsAt: in.StartsAt, EndsAt: in.EndsAt}
	data, err := S().Alert.Mute(ctx, u, p, silence, in.ConfirmAll)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, data)
}

// cancelAlertSilence 取消本项目的维护静默。
func cancelAlertSilence(ctx context.Context, c *app.RequestContext) {
	u, p, ok := dutyScope(ctx, c, "project_id")
	if !ok {
		return
	}
	id, err := pathID(c, "silence_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	err = S().Alert.Unmute(ctx, u, p, id)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, struct{}{})
}

// listEventReceipts 超级管理员查看指定项目的事件投递回执。可按 status 过滤，以 before 向前翻页。每页最多十条，不返回正文、错误详情或接收方地址。
func listEventReceipts(ctx context.Context, c *app.RequestContext) {
	u, p, ok := dutyScope(ctx, c, "project_id")
	if !ok {
		return
	}
	var q struct {
		Before string `query:"before"`
		Status string `query:"status"`
	}
	if err := c.BindQuery(&q); err != nil {
		resp.Fail(ctx, c, apperrors.BadRequest("invalid receipt filter"))
		return
	}
	before, err := dutyQueryID(q.Before)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	page, err := S().Alert.EventReceipts(ctx, u, p, before, q.Status)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, page)
}

// listAlertDeliveries 按故障或告警回查通知投递记录。before 为更早记录的 ID 游标。
func listAlertDeliveries(ctx context.Context, c *app.RequestContext) {
	u, p, ok := dutyScope(ctx, c, "project_id")
	if !ok {
		return
	}
	var q struct {
		IncidentID string `query:"incident_id"`
		AlertID    string `query:"alert_id"`
		Before     string `query:"before"`
	}
	if err := c.BindQuery(&q); err != nil {
		resp.Fail(ctx, c, apperrors.BadRequest("invalid delivery query"))
		return
	}
	id, err := dutyQueryID(q.IncidentID)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	a, err := dutyQueryID(q.AlertID)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	before, err := dutyQueryID(q.Before)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	data, err := S().Alert.Deliveries(ctx, u, p, id, a, before)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"items": data})
}

// getIncident 按故障 ID 查询交接记录、关联候选和历史事件。before 为事件 ID 游标。
func getIncident(ctx context.Context, c *app.RequestContext) {
	u, p, ok := dutyScope(ctx, c, "project_id")
	if !ok {
		return
	}
	id, err := pathID(c, "incident_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	var q struct {
		AlertID string `query:"alert_id"`
		Before  string `query:"before"`
	}
	if err := c.BindQuery(&q); err != nil {
		resp.Fail(ctx, c, apperrors.BadRequest("invalid incident query"))
		return
	}
	a, err := dutyQueryID(q.AlertID)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	before, err := dutyQueryID(q.Before)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	data, err := S().Alert.GetIncident(ctx, u, p, id, a, before)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, data)
}

// applyIncidentAction 更新故障。请求需包含当前 version，关联已有故障还需 related_version。
func applyIncidentAction(ctx context.Context, c *app.RequestContext) {
	u, p, ok := dutyScope(ctx, c, "project_id")
	if !ok {
		return
	}
	id, err := pathID(c, "incident_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	var in alertapp.DutyAction
	if err = bindJSON(c, &in); err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	data, err := S().Alert.Act(ctx, u, p, id, in)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, data)
}

// adoptAlertIncident 从原告警进入共享故障记录。
func adoptAlertIncident(ctx context.Context, c *app.RequestContext) {
	u, id, ok := dutyScope(ctx, c, "alert_id")
	if !ok {
		return
	}
	data, err := S().Alert.Adopt(ctx, u, id)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, data)
}

// investigateAlert 查询告警判断与同步曲线。window 可选 recent 或 trigger。
func investigateAlert(ctx context.Context, c *app.RequestContext) {
	u, id, ok := dutyScope(ctx, c, "alert_id")
	if !ok {
		return
	}
	var q struct {
		Window string `query:"window"`
	}
	if err := c.BindQuery(&q); err != nil {
		resp.Fail(ctx, c, apperrors.BadRequest("invalid investigation query"))
		return
	}
	data, err := S().Alert.Investigate(ctx, u, id, q.Window)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, data)
}

// listIncidents 分页查看故障及最近交接，默认每页 20 条，最多 100 条。
func listIncidents(ctx context.Context, c *app.RequestContext) {
	u, p, ok := dutyScope(ctx, c, "project_id")
	if !ok {
		return
	}
	var q struct {
		Status   string `query:"status"`
		Page     string `query:"page"`
		PageSize string `query:"page_size"`
	}
	if err := c.BindQuery(&q); err != nil {
		resp.Fail(ctx, c, apperrors.BadRequest("invalid incident list query"))
		return
	}
	page, size := paging.Normalize(queryIntOr(q.Page, 1), queryIntOr(q.PageSize, 20), 20, 100)
	rows, total, err := S().Alert.ListIncidents(ctx, u, p, q.Status, page, size)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Page(c, rows, total, page, size)
}
