// inbound.go 外部告警入站接入契约（issue #38）：Alertmanager webhook /
// Prometheus 告警推送 → 统一告警实例（source=external），按 fingerprint
// 幂等（firing→update，resolved→resolve），并通过既有双门控接入 L1→L2
// 诊断联动。
//
// 归一化后的入站形态（两种线格式共用）：
//   - Fingerprint：AM 提供；缺失时由 labels 确定性计算（同 labels 同指纹）。
//   - Status：firing（缺省）| resolved。
//   - 项目绑定：labels/annotations 的 project_id → 配置缺省
//     ALERT_INBOUND_PROJECT_ID → 都缺则该条拒绝（原因回显在入站响应）。
//   - 节点绑定：labels 的 agent_id（须属该项目）→ instance/hostname 匹配
//     项目内节点；都缺则 agent_id=0（告警仍入库，仅不联动诊断）。
package alert

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"gorm.io/gorm"

	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"

	"github.com/oekit/pkg/stringx"
)

// InboundAlert 外部平台推送的单条告警（两种线格式归一后的形态）。
type InboundAlert struct {
	Fingerprint string
	// Status firing（缺省）| resolved；其余值按 firing 处理。
	Status       string
	Labels       map[string]string
	Annotations  map[string]string
	StartsAt     time.Time // 零值 = 入站时刻
	EndsAt       time.Time
	GeneratorURL string
	Source       string // alertmanager | prometheus（审计标注）
}

// IngestResult 单条入站告警的处置结果（响应回显，便于对接方排障）。
type IngestResult struct {
	Fingerprint string `json:"fingerprint"`
	Action      string `json:"action"` // created / updated / resolved / skipped / rejected
	AlertID     uint64 `json:"alert_id,omitempty"`
	Reason      string `json:"reason,omitempty"`
}

// IngestSummary 一批入站告警的汇总。
type IngestSummary struct {
	Created  int            `json:"created"`
	Updated  int            `json:"updated"`
	Resolved int            `json:"resolved"`
	Skipped  int            `json:"skipped"`
	Rejected int            `json:"rejected"`
	Results  []IngestResult `json:"results"`
}

// fingerprintOf 缺省指纹：对 labels 排序后做稳定哈希（同 labels 必得同指纹，
// 保证重复推送幂等；不追求与 AM 的 xxhash 算法逐位一致——AM webhook 自带
// fingerprint 字段，仅 Prometheus 推送走本计算）。
func fingerprintOf(labels map[string]string) string {
	keys := make([]string, 0, len(labels))
	for k := range labels {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	h := sha256.New()
	for _, k := range keys {
		_, _ = fmt.Fprintf(h, "%s=%s\n", k, labels[k])
	}
	return hex.EncodeToString(h.Sum(nil))[:16]
}

// IngestExternal 批量入站外部告警。逐条独立处置：单条失败（项目缺失等）
// 不拖垮整批，结果逐条回显；系统性错误（查询失败）才返回 err。
func (s *Service) IngestExternal(ctx context.Context, alerts []InboundAlert) (IngestSummary, error) {
	summary := IngestSummary{Results: make([]IngestResult, 0, len(alerts))}
	for _, alert := range alerts {
		result, err := s.ingestOne(ctx, alert)
		if err != nil {
			return summary, err // 系统性错误（DB 等）中止整批
		}
		switch result.Action {
		case "created":
			summary.Created++
		case "updated":
			summary.Updated++
		case "resolved":
			summary.Resolved++
		case "rejected":
			summary.Rejected++
		default:
			summary.Skipped++
		}
		summary.Results = append(summary.Results, result)
	}
	return summary, nil
}

// ingestOne 单条入站处置：项目/节点解析 → 幂等去重 → 建/更/收敛告警 →
// 联动与通知。
func (s *Service) ingestOne(ctx context.Context, in InboundAlert) (IngestResult, error) {
	fingerprint := strings.TrimSpace(in.Fingerprint)
	if fingerprint == "" {
		fingerprint = fingerprintOf(in.Labels)
	}
	result := IngestResult{Fingerprint: fingerprint}

	// 项目绑定：labels → annotations → 配置缺省；都缺则拒绝该条。
	projectID := parseUint(labelOrAnnotation(in, "project_id"))
	if projectID == 0 {
		projectID = s.cfg().InboundProjectID
	}
	if projectID == 0 {
		result.Action = "rejected"
		result.Reason = "project_id label required (or set ALERT_INBOUND_PROJECT_ID)"
		return result, nil
	}
	if _, err := dao.NewProjectRepository().GetByID(ctx, projectID); err != nil {
		result.Action = "rejected"
		result.Reason = fmt.Sprintf("project %d not found", projectID)
		return result, nil
	}

	alertname := strings.TrimSpace(in.Labels["alertname"])
	if alertname == "" {
		alertname = "external"
	}
	kind, _ := stringx.TruncBytes(alertname, 64)
	agent := s.resolveInboundAgent(ctx, projectID, in.Labels)
	agentID := uint64(0)
	resourceID := ""
	if agent != nil {
		agentID = agent.ID
		resourceID = agent.AgentUUID
	} else if inst := strings.TrimSpace(in.Labels["instance"]); inst != "" {
		resourceID, _ = stringx.TruncBytes(inst, 64)
	}
	severity := externalSeverity(in.Labels)
	summary := externalSummary(in, alertname)
	detail := externalDetail(in, fingerprint)
	firedAt := in.StartsAt
	if firedAt.IsZero() {
		firedAt = s.now()
	}
	status := strings.ToLower(strings.TrimSpace(in.Status))

	open, err := s.rules.LatestOpenInstanceByFingerprint(ctx, projectID, fingerprint)
	if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		return result, err
	}
	if status == "resolved" {
		// A delayed delivery for an older occurrence cannot resolve a new alert.
		if open == nil || !in.EndsAt.IsZero() && in.EndsAt.Before(open.FiredAt) ||
			!in.StartsAt.IsZero() && in.StartsAt.Unix() < open.FiredAt.Unix() {
			result.Action = "skipped"
			return result, nil
		}
		result.AlertID = open.ID
		result.Action, err = s.resolveExternal(ctx, open, summary)
		return result, err
	}
	// AM retries update existing instances only within the same project.
	if open != nil {
		if err := s.rules.UpdateInstance(ctx, open.ID, map[string]any{
			"summary": summary, "detail_json": detail, "severity": severity,
			"updated_at": s.now(),
		}); err != nil {
			return result, fmt.Errorf("update external alert: %w", err)
		}
		result.Action = "updated"
		result.AlertID = open.ID
		return result, nil
	}

	now := s.now()
	row := &model.AlertInstance{
		RuleID: 0, RuleName: "external:" + alertname,
		ProjectID: projectID, AgentID: agentID,
		ResourceID: resourceID, Kind: kind, Source: model.AlertSourceExternal,
		Severity: severity, Value: externalValue(in.Annotations), Threshold: 0,
		State: model.AlertStateFiring, Fingerprint: fingerprint,
		Summary: summary, DetailJSON: detail,
		FiredAt: firedAt, CreatedAt: now, UpdatedAt: now,
	}
	if err := s.rules.CreateInstance(ctx, row); err != nil {
		return result, fmt.Errorf("create external alert: %w", err)
	}
	result.Action = "created"
	result.AlertID = row.ID

	// L1→L2 联动（issue #38 判据 3）：双门控 = 全局 ALERT_AUTODIAG_ENABLED
	// （linkDiagnosis 内）+ 入站显式授权 ALERT_INBOUND_AUTODIAG（此处）。
	if agent == nil {
		s.setSuppressed(ctx, row, "external_agent_unresolved")
	} else if !s.cfg().InboundAutoDiag {
		s.setSuppressed(ctx, row, "inbound_requires_manual_diagnosis")
	} else {
		s.linkDiagnosis(ctx, syntheticExternalRule(projectID, kind, in.Labels, in.Annotations),
			agent, row)
	}
	s.notifyAlert(ctx, row)
	s.auditAlert(ctx, nil, "ingest", row, 200)
	return result, nil
}

// resolveExternal accepts only the matching upstream recovery event.
func (s *Service) resolveExternal(ctx context.Context, open *model.AlertInstance, summary string) (string, error) {
	now := s.now()
	ok, err := s.closeWithDiagnosis(ctx, open, "external",
		fmt.Sprintf("外部告警 #%d 已恢复，联动诊断取消", open.ID), map[string]any{
			"state": model.AlertStateResolved, "resolution_reason": "upstream", "resolved_at": now, "summary": summary, "updated_at": now,
		})
	if err != nil || !ok {
		return "skipped", err
	}
	open.State, open.ResolutionReason, open.ResolvedAt, open.Summary = model.AlertStateResolved, "upstream", &now, summary
	s.notifyAlert(ctx, open)
	s.auditAlert(ctx, nil, "resolve", open, 200)
	return "resolved", nil
}

// syntheticExternalRule 入站告警的联动规则视图（不落库）：模板优先取
// labels/annotations 的 template（白名单在 linkDiagnosis 二次校验），缺省按
// alertname 走异常类别映射。
func syntheticExternalRule(projectID uint64, kind string,
	labels, annotations map[string]string,
) *model.AlertRule {
	template := strings.ToLower(strings.TrimSpace(firstNonEmpty(
		labels["template"], annotations["template"])))
	return &model.AlertRule{
		ProjectID: projectID, Kind: kind, Template: template,
		AutoDiagnose: true, DiagnosisDurationSec: defaultAutoDiagSec,
		Name: "external:" + kind,
	}
}

// resolveInboundAgent 节点绑定：agent_id（须属该项目）→ instance/hostname
// 匹配项目内节点；都缺返回 nil（告警仍入库，仅不联动诊断）。
func (s *Service) resolveInboundAgent(ctx context.Context, projectID uint64,
	labels map[string]string,
) *model.Agent {
	if raw := strings.TrimSpace(labels["agent_id"]); raw != "" {
		if id, err := strconv.ParseUint(raw, 10, 64); err == nil && id > 0 {
			if agent, err := s.agents.GetByID(ctx, id); err == nil &&
				agent.ProjectID == projectID {
				return agent
			}
			return nil // 显式给了 agent_id 但不存在/不属该项目：不回落模糊匹配
		}
	}
	target := strings.ToLower(strings.TrimSpace(firstNonEmpty(
		labels["instance"], labels["hostname"])))
	if target == "" {
		return nil
	}
	host, _, _ := strings.Cut(target, ":") // instance 常带端口（host:port）
	agents, err := s.agents.ListBriefByProject(ctx, projectID)
	if err != nil {
		return nil
	}
	for _, agent := range agents {
		hn := strings.ToLower(agent.Hostname)
		ip := strings.ToLower(agent.IP)
		if hn != "" && (hn == target || hn == host) {
			return agent
		}
		if ip != "" && (ip == target || ip == host) {
			return agent
		}
	}
	return nil
}

// labelOrAnnotation 取 labels 优先、annotations 回落的入站字段。
func labelOrAnnotation(in InboundAlert, key string) string {
	return firstNonEmpty(in.Labels[key], in.Annotations[key])
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

func parseUint(raw string) uint64 {
	v, err := strconv.ParseUint(strings.TrimSpace(raw), 10, 64)
	if err != nil {
		return 0
	}
	return v
}

// externalSeverity AM 约定的 severity 标签归一到 info/warning/critical；
// 缺省/未知取 warning（外部告警缺级别时不静默降为 info）。
func externalSeverity(labels map[string]string) string {
	switch strings.ToLower(strings.TrimSpace(labels["severity"])) {
	case "info":
		return "info"
	case "critical", "page":
		return "critical"
	case "warning", "warn":
		return "warning"
	default:
		return "warning"
	}
}

// externalValue 尝试从 annotations 取观测值（AM 常用 value 注解）；取不到为 0。
func externalValue(annotations map[string]string) float64 {
	v, err := strconv.ParseFloat(strings.TrimSpace(annotations["value"]), 64)
	if err != nil {
		return 0
	}
	return v
}

// externalSummary 告警摘要：annotations 的 summary/description 优先，缺省
// 按 alertname + 状态生成。
func externalSummary(in InboundAlert, alertname string) string {
	if s := strings.TrimSpace(in.Annotations["summary"]); s != "" {
		return s
	}
	if s := strings.TrimSpace(in.Annotations["description"]); s != "" {
		return s
	}
	return truncateSummary(fmt.Sprintf("外部告警 %s（%s）", alertname,
		strings.ToLower(in.Status)))
}

// externalDetail 触发快照：labels + annotations + 时间线 + 生成器 URL（有界）。
func externalDetail(in InboundAlert, fingerprint string) string {
	detail := map[string]any{
		"fingerprint": fingerprint, "source": in.Source,
		"labels": in.Labels, "annotations": in.Annotations,
	}
	if !in.StartsAt.IsZero() {
		detail["starts_at"] = in.StartsAt.UTC().Format(time.RFC3339)
	}
	if !in.EndsAt.IsZero() {
		detail["ends_at"] = in.EndsAt.UTC().Format(time.RFC3339)
	}
	if in.GeneratorURL != "" {
		detail["generator_url"] = in.GeneratorURL
	}
	raw, _ := json.Marshal(detail)
	return truncateDetail(raw)
}
