// alerts.go 内核异常告警的 REST 入口（issue #10）：
//   - 规则面：创建 / 列表 / 更新 / 删除（项目管理员）+ 缺省模板映射目录；
//   - 告警面：项目维度列表 / 详情 / 确认（ack）/ 人工关闭（resolve）。
package parity

import (
	"context"
	"strings"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/app/server"

	alertapp "github.com/tuxbuddy/manage-service/internal/app/alert"
	"github.com/tuxbuddy/manage-service/internal/pkg/resp"
)

// RegisterAlerts 注册告警规则与告警实例路由。
func RegisterAlerts(h *server.Hertz) {
	registerIncidents(h)
	g := h.Group("/api/v1")
	// 规则面
	g.GET("/alert-template-mappings", listAlertTemplateMappings)
	g.POST("/projects/:project_id/alert-rules", createAlertRule)
	g.GET("/projects/:project_id/alert-rules", listAlertRules)
	g.PUT("/alert-rules/:rule_id", updateAlertRule)
	g.DELETE("/alert-rules/:rule_id", deleteAlertRule)
	// 告警实例面
	g.GET("/projects/:project_id/alerts", listAlerts)
	g.GET("/alerts/:alert_id", getAlert)
	g.POST("/alerts/:alert_id/ack", ackAlert)
	g.POST("/alerts/:alert_id/resolve", resolveAlert)
	// 外部告警入站面（issue #38：共享令牌鉴权，见 alert_inbound.go）
	RegisterAlertInbound(h)
	// 告警中心补充面：通知渠道 CRUD/测试 + 规则模板
	RegisterAlertCenter(h)
}

func listAlertTemplateMappings(ctx context.Context, c *app.RequestContext) {
	if _, ok := requireUser(ctx, c); !ok {
		return
	}
	resp.Success(c, map[string]any{"list": alertapp.TemplateMappings()})
}

type alertRuleReq struct {
	GroupBy              string  `json:"group_by,omitempty"`
	Name                 string  `json:"name"`
	Source               string  `json:"source"`
	Kind                 string  `json:"kind"`
	Severity             string  `json:"severity"`
	Quantile             string  `json:"quantile"`
	Comparator           string  `json:"comparator"`
	EvidenceKind         string  `json:"evidence_kind"`
	Threshold            float64 `json:"threshold"`
	DurationSec          int     `json:"duration_sec"`
	AutoDiagnose         bool    `json:"auto_diagnose"`
	Template             string  `json:"template"`
	DiagnosisDurationSec int     `json:"diagnosis_duration_sec"`
	CooldownSec          int     `json:"cooldown_sec"`
	Enabled              *bool   `json:"enabled"`
}

func (r alertRuleReq) toInput() alertapp.RuleInput {
	return alertapp.RuleInput{
		Name: r.Name, Source: r.Source, GroupBy: r.GroupBy, Kind: r.Kind, Severity: r.Severity,
		Quantile: r.Quantile, Comparator: r.Comparator, EvidenceKind: r.EvidenceKind,
		Threshold: r.Threshold, DurationSec: r.DurationSec,
		AutoDiagnose: r.AutoDiagnose, Template: r.Template,
		DiagnosisDurationSec: r.DiagnosisDurationSec, CooldownSec: r.CooldownSec,
		Enabled: r.Enabled,
	}
}

func createAlertRule(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	projectID, err := pathID(c, "project_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	var req alertRuleReq
	if err := bindJSON(c, &req); err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	rule, err := S().Alert.CreateRule(ctx, user, projectID, req.toInput())
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"rule": rule})
}

func listAlertRules(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	projectID, err := pathID(c, "project_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	result, err := S().Alert.ListRulePage(ctx, user, projectID,
		queryInt(c, "page", 1), queryInt(c, "page_size", 20))
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, result)
}

func updateAlertRule(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	ruleID, err := pathID(c, "rule_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	var req alertRuleReq
	if err := bindJSON(c, &req); err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	rule, err := S().Alert.UpdateRule(ctx, user, ruleID, req.toInput())
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"rule": rule})
}

func deleteAlertRule(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	ruleID, err := pathID(c, "rule_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	if err := S().Alert.DeleteRule(ctx, user, ruleID); err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"ok": true})
}

func listAlerts(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	projectID, err := pathID(c, "project_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	agentID := uint64(0)
	if raw := strings.TrimSpace(c.Query("agent_id")); raw != "" {
		if agentID, err = strconvParseUint(raw); err != nil {
			resp.Fail(ctx, c, err)
			return
		}
	}
	alerts, total, page, pageSize, err := S().Alert.ListAlerts(ctx, user, projectID,
		queryInt(c, "page", 1), queryInt(c, "page_size", 20),
		strings.ToLower(strings.TrimSpace(c.Query("state"))), agentID)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Page(c, alerts, total, page, pageSize)
}

func getAlert(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	alertID, err := pathID(c, "alert_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	row, err := S().Alert.GetAlert(ctx, user, alertID)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"alert": row})
}

func ackAlert(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	alertID, err := pathID(c, "alert_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	row, err := S().Alert.AckAlert(ctx, user, alertID)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"alert": row})
}

func resolveAlert(ctx context.Context, c *app.RequestContext) {
	user, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	alertID, err := pathID(c, "alert_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	var req struct {
		Reason string `json:"reason,omitempty"`
	}
	if err := bindOptionalJSON(c, &req); err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	row, err := S().Alert.CloseAlert(ctx, user, alertID, req.Reason)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"alert": row})
}
