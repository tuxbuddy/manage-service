// engine.go 告警评估引擎（issue #10）：周期评估启用规则 → 命中判定 →
// 去重/冷却防风暴 → 建告警 → 自动诊断联动（双门控 + 并发上限 + 节点
// 可用性预检）→ Webhook 通知 → 联动任务完成回写。
package alert

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"gorm.io/gorm"

	bpftelemetry "github.com/tuxbuddy/manage-service/internal/app/bpftelemetry"
	diagnosisapp "github.com/tuxbuddy/manage-service/internal/app/diagnosis"
	taskpkg "github.com/tuxbuddy/manage-service/internal/app/task"
	"github.com/tuxbuddy/manage-service/internal/conf"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"

	"github.com/oekit/pkg/stringx"
)

// Logger 评估引擎对日志的最小依赖（对齐 bpftelemetry.RunRetention 形态）。
type Logger interface {
	Info(msg string, args ...any)
	Warn(msg string, args ...any)
}

// bpfQuerier 遥测查询薄封装：评估引擎走免用户上下文的内部查询面
// （agent 集合由引擎按规则所属项目圈定；见 bpftelemetry 对应方法注释）。
type bpfQuerier struct{ svc *bpftelemetry.Service }

// evalInterval 评估周期（秒），收敛到 [10, 3600]。
func evalInterval(cfg conf.AlertConfig) time.Duration {
	sec := cfg.EvalIntervalSec
	if sec <= 0 {
		sec = 60
	}
	if sec < 10 {
		sec = 10
	}
	if sec > 3600 {
		sec = 3600
	}
	return time.Duration(sec) * time.Second
}

// slicesForDuration 持续窗口的时间片数（每片约 60s，收敛到 [1, 10]）：
// 「P99 > 阈值持续 5m」= 5 个 60s 片全部命中（无遥测数据的片不算证据）。
func slicesForDuration(durationSec int) int {
	if durationSec <= 0 {
		durationSec = defaultDurationSec
	}
	slices := durationSec / 60
	if slices < 1 {
		slices = 1
	}
	if slices > 10 {
		slices = 10
	}
	return slices
}

// minEvidenceSlices 证据充分性下限：至少一半时间片有数据才允许判定
// 「持续成立」——遥测断链时宁可漏报也不凭空确认。
func minEvidenceSlices(slices int) int { return (slices + 1) / 2 }

// EvaluateOnce 全量评估一轮：先回写已完成联动任务的告警状态，再逐规则
// 评估。返回本轮新建的告警数（供日志与测试断言）。
func (s *Service) EvaluateOnce(ctx context.Context) (int, error) {
	s.syncDiagnosingAlerts(ctx)
	rules, err := s.rules.ListEnabledRules(ctx, 500)
	if err != nil {
		return 0, fmt.Errorf("list alert rules: %w", err)
	}
	fired := 0
	for _, rule := range rules {
		agents, err := s.agents.ListByProject(ctx, rule.ProjectID)
		if err != nil {
			continue // 单规则失败不拖垮整轮
		}
		if len(agents) == 0 {
			continue
		}
		ids := make([]uint64, 0, len(agents))
		byID := map[uint64]*model.Agent{}
		for _, agent := range agents {
			ids = append(ids, agent.ID)
			byID[agent.ID] = agent
		}
		now := s.now()
		var breaches []breach
		switch rule.Source {
		case model.AlertSourceEvent:
			breaches = s.evalEventRule(ctx, rule, ids, now)
		case model.AlertSourceHistogram:
			breaches = s.evalHistogramRule(ctx, rule, ids, now)
		}
		for _, b := range breaches {
			if created := s.fire(ctx, rule, byID[b.agentID], b); created {
				fired++
			}
		}
	}
	return fired, nil
}

// breach 一次命中判定结果。
type breach struct {
	agentID uint64
	value   float64
	// detail 触发证据快照（JSON 对象；有界）。
	detail string
	// severity 命中事件的最高严重级（事件源用；直方图源为空）。
	severity string
}

// evalEventRule 事件规则：窗口内（DurationSec，缺省 300s）按节点聚合
// kind 匹配的事件，最低严重级过滤在内存完成（dao 只支持精确匹配），
// 计数 ≥ Threshold（缺省 1）即命中。
func (s *Service) evalEventRule(ctx context.Context, rule *model.AlertRule,
	agentIDs []uint64, now time.Time,
) []breach {
	window := time.Duration(rule.DurationSec) * time.Second
	if window <= 0 {
		window = time.Duration(defaultDurationSec) * time.Second
	}
	events, err := s.bpf.svc.KernelEventsForAgents(ctx, agentIDs, rule.Kind,
		now.Add(-window), now, 1000)
	if err != nil {
		return nil // 查询失败按「本轮无证据」处理，下轮重试
	}
	rank := severityRank(rule.Severity) // -1 = 不过滤
	counts := map[uint64]int{}
	topSeverity := map[uint64]string{}
	samples := map[uint64][]*model.BPFKernelEvent{}
	for _, event := range events {
		if rank >= 0 && severityRank(event.Severity) < rank {
			continue
		}
		counts[event.AgentID]++
		if severityRank(event.Severity) > severityRank(topSeverity[event.AgentID]) {
			topSeverity[event.AgentID] = event.Severity
		}
		if len(samples[event.AgentID]) < 5 {
			samples[event.AgentID] = append(samples[event.AgentID], event)
		}
	}
	out := []breach{}
	for agentID, count := range counts {
		if float64(count) < rule.Threshold {
			continue
		}
		sampleList := []map[string]any{}
		for _, event := range samples[agentID] {
			sampleList = append(sampleList, map[string]any{
				"event_id": event.EventID, "severity": event.Severity,
				"observed_at": event.ObservedAt,
			})
		}
		detail, _ := json.Marshal(map[string]any{
			"count": count, "window_sec": int(window.Seconds()),
			"samples": sampleList,
		})
		out = append(out, breach{agentID: agentID, value: float64(count),
			detail: truncateDetail(detail), severity: topSeverity[agentID]})
	}
	return out
}

// evalHistogramRule 直方图规则：持续窗口切成 N 个 ~60s 时间片，每片做桶
// 归并分位数；「持续成立」= 有数据的片全部超阈值，且片数达到证据下限
// （至少一半有数据）。
func (s *Service) evalHistogramRule(ctx context.Context, rule *model.AlertRule,
	agentIDs []uint64, now time.Time,
) []breach {
	window := time.Duration(rule.DurationSec) * time.Second
	if window <= 0 {
		window = time.Duration(defaultDurationSec) * time.Second
	}
	slices := slicesForDuration(rule.DurationSec)
	seriesList, err := s.bpf.svc.AgentQuantileSeries(ctx, agentIDs, rule.Kind,
		now.Add(-window), now, slices)
	if err != nil {
		return nil
	}
	quantile := rule.Quantile
	if quantile == "" {
		quantile = defaultQuantile
	}
	pick := func(slice bpftelemetry.AgentQuantileSlice) float64 {
		switch quantile {
		case "p50":
			return slice.P50
		case "p95":
			return slice.P95
		default:
			return slice.P99
		}
	}
	out := []breach{}
	for _, series := range seriesList {
		breached, evidence, value, dataSlices := true, []map[string]any{}, 0.0, 0
		for _, slice := range series.Slices {
			if slice.SampleCount == 0 {
				continue // 无遥测数据的片不算证据
			}
			dataSlices++
			q := pick(slice)
			evidence = append(evidence, map[string]any{
				"slice": slice.Slice, "quantile": q, "samples": slice.SampleCount,
			})
			if q > value {
				value = q
			}
			if q <= rule.Threshold {
				breached = false
			}
		}
		if !breached || dataSlices < minEvidenceSlices(slices) {
			continue
		}
		detail, _ := json.Marshal(map[string]any{
			"quantile": quantile, "threshold": rule.Threshold,
			"window_sec": int(window.Seconds()), "slices": evidence,
		})
		out = append(out, breach{agentID: series.AgentID, value: value,
			detail: truncateDetail(detail)})
	}
	return out
}

// fire 命中处置：去重 → 冷却 → 建告警 → 自动联动 → 通知。
// 返回是否新建了告警行。
func (s *Service) fire(ctx context.Context, rule *model.AlertRule, agent *model.Agent,
	b breach,
) bool {
	now := s.now()
	// 去重：同一规则 + 节点已有开口告警 → 只刷新观测值，不建新行、
	// 不重复联动、不重复通知。
	if open, err := s.rules.LatestOpenInstance(ctx, rule.ID, agent.ID); err == nil && open != nil {
		_ = s.rules.UpdateInstance(ctx, open.ID, map[string]any{
			"value": b.value, "updated_at": now,
		})
		return false
	}
	// 冷却：终态告警关闭后的窗口内不重复建告警（静默吸收，避免每次评估
	// 周期刷审计）。
	if last, err := s.rules.LatestInstance(ctx, rule.ID, agent.ID); err == nil && last != nil &&
		now.Sub(last.FiredAt) < s.cooldownFor(rule) {
		return false
	}
	row := &model.AlertInstance{
		RuleID: rule.ID, RuleName: rule.Name,
		ProjectID: rule.ProjectID, AgentID: agent.ID,
		ResourceID: agent.AgentUUID, Kind: rule.Kind, Source: rule.Source,
		Severity: b.severity, Value: b.value, Threshold: rule.Threshold,
		State: model.AlertStateFiring, DetailJSON: b.detail,
		FiredAt: now, CreatedAt: now, UpdatedAt: now,
	}
	row.Summary = truncateSummary(fmt.Sprintf("%s（%s）在节点 %s 命中：观测值 %.4g，阈值 %.4g",
		rule.Name, rule.Kind, agentHostname(agent), b.value, rule.Threshold))
	if err := s.rules.CreateInstance(ctx, row); err != nil {
		return false
	}
	if rule.AutoDiagnose {
		s.linkDiagnosis(ctx, rule, agent, row)
	} else {
		// 显式记录「规则未允许自动联动」的原因，控制台可见。
		s.setSuppressed(ctx, row, "rule_requires_manual_diagnosis")
	}
	s.notifyAlert(ctx, row)
	s.auditAlert(ctx, nil, "fire", row, 200)
	return true
}

// linkDiagnosis L1→L2 联动：多级门控全部通过才创建限时诊断任务；
// 任何一级不通过都以抑制原因落库 + 审计（告警本身仍有效）。
//
// 门控顺序（越便宜的越先）：
//  1. 全局开关 ALERT_AUTODIAG_ENABLED（缺省 false——安全缺省）；
//  2. 模板映射与白名单（规则未指定时按异常类别缺省映射）；
//  3. 高危模板拒绝自动下发（net_path 等，必须人工确认）；
//  4. 节点本地策略兜底：节点被禁用 / 未装 agent 时不自动下发
//     （manage-agent 节点侧行为开关落地前，控制面以节点准入状态把关）；
//  5. 单节点并发上限（缺省 1）与全局并发上限（缺省 10）。
func (s *Service) linkDiagnosis(ctx context.Context, rule *model.AlertRule,
	agent *model.Agent, row *model.AlertInstance,
) {
	suppress := func(reason string) { s.setSuppressed(ctx, row, reason) }

	// 1. 全局总开关（双门控之一；另一门控是规则 AutoDiagnose 已在调用前成立）。
	if !s.cfg().AutoDiagEnabled {
		suppress("auto_diagnosis_disabled")
		return
	}
	// 2. 模板映射 + 白名单。
	template := rule.Template
	if template == "" {
		template = defaultTemplateFor(rule.Kind)
	}
	tpl := findTemplate(template)
	if tpl == nil {
		suppress("template_not_whitelisted")
		return
	}
	// 3. 高危模板：只告警，人工确认后诊断。
	if tpl.RiskLevel == model.DiagnosisRiskHigh {
		suppress("high_risk_requires_manual")
		return
	}
	// 4. 节点可用性（禁用节点 / 未装 agent 一律不自动下发）。
	if agent.Status != model.AgentStatusAllowed || !agent.AgentInstalled {
		suppress("agent_not_dispatchable")
		return
	}
	// 5. 并发上限（诊断风暴保护）。
	nodeInFlight, err := s.diag.CountInFlightByAgent(ctx, agent.ID)
	if err == nil && nodeInFlight >= int64(s.nodeConcurrency()) {
		suppress("node_concurrency_limit")
		return
	}
	globalInFlight, err := s.diag.CountInFlightGlobal(ctx)
	if err == nil && globalInFlight >= int64(s.globalConcurrency()) {
		suppress("global_concurrency_limit")
		return
	}
	taskID, err := s.link.CreateForAutomation(ctx, DiagnosisRequest{
		ProjectID: rule.ProjectID, AgentID: agent.ID,
		Template: template, DurationSec: rule.DiagnosisDurationSec,
		RuleID: rule.ID, RuleName: rule.Name,
	})
	if err != nil {
		// 诊断域拒绝（非白名单/时长超限/目标不可用等）：抑制并留痕，
		// 错误消息截断进抑制原因便于排查。
		suppress(truncateReason("diagnosis_create_failed: " + err.Error()))
		return
	}
	now := s.now()
	if err := s.rules.UpdateInstance(ctx, row.ID, map[string]any{
		"state": model.AlertStateDiagnosing, "diagnosis_task_id": taskID,
		"updated_at": now,
	}); err != nil {
		return
	}
	row.State = model.AlertStateDiagnosing
	row.DiagnosisTaskID = taskID
	// 联动决策审计：下发也留痕（诊断域 CreateSystem 另有任务级审计）。
	s.auditAlert(ctx, nil, "auto_diagnose_dispatched", row, 200)
}

// setSuppressed 记录抑制原因并写审计（联动决策全程留痕）。
func (s *Service) setSuppressed(ctx context.Context, row *model.AlertInstance, reason string) {
	if err := s.rules.UpdateInstance(ctx, row.ID, map[string]any{
		"suppressed_reason": truncateReason(reason), "updated_at": s.now(),
	}); err != nil {
		return
	}
	row.SuppressedReason = truncateReason(reason)
	s.auditAlert(ctx, nil, "auto_diagnose_suppressed", row, 200)
}

// syncDiagnosingAlerts 联动任务完成回写：diagnosing 状态的告警逐条查任务
// 快照——succeeded → resolved；failed/canceled → failed；unknown（探针可能
// 仍在采样，等待卸载确认）不收敛，保持 diagnosing 由人工或后续对账收口。
func (s *Service) syncDiagnosingAlerts(ctx context.Context) {
	rows, err := s.rules.ListInstancesByState(ctx, model.AlertStateDiagnosing, 100)
	if err != nil {
		return
	}
	for _, row := range rows {
		if row.DiagnosisTaskID == 0 {
			continue
		}
		snapshot, err := s.link.TaskSnapshot(ctx, row.DiagnosisTaskID)
		if err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				// 任务行丢失（理论上不该发生）：诚实收敛 failed。
				s.closeAlert(ctx, row, model.AlertStateFailed, "联动诊断任务丢失")
			}
			continue
		}
		switch snapshot.Status {
		case taskpkg.StateSucceeded:
			summary := row.Summary
			if snapshot.Summary != "" {
				summary = truncateSummary(summary + "；诊断完成：" + snapshot.Summary)
			}
			s.closeAlert(ctx, row, model.AlertStateResolved, summary)
		case taskpkg.StateFailed, taskpkg.StateCanceled:
			s.closeAlert(ctx, row, model.AlertStateFailed,
				truncateSummary(row.Summary+"；联动诊断未完成（"+snapshot.Status+"）"))
		default:
			// pending/leased/running/unknown：继续等待
		}
	}
}

// closeAlert 终态收敛（resolved / failed）。
func (s *Service) closeAlert(ctx context.Context, row *model.AlertInstance,
	state, summary string,
) {
	now := s.now()
	fields := map[string]any{"state": state, "resolved_at": now, "updated_at": now}
	if summary != "" {
		fields["summary"] = summary
	}
	if err := s.rules.UpdateInstance(ctx, row.ID, fields); err != nil {
		return
	}
	row.State = state
}

// notifyAlert Webhook 通知（可配置；失败不吞告警，错误留痕）。
func (s *Service) notifyAlert(ctx context.Context, row *model.AlertInstance) {
	if s.notify == nil {
		return
	}
	payload, err := json.Marshal(map[string]any{
		"alert_id": row.ID, "rule_id": row.RuleID, "rule_name": row.RuleName,
		"project_id": row.ProjectID, "agent_id": row.AgentID,
		"resource_id": row.ResourceID, "kind": row.Kind, "source": row.Source,
		"severity": row.Severity, "value": row.Value, "threshold": row.Threshold,
		"state": row.State, "diagnosis_task_id": row.DiagnosisTaskID,
		"suppressed_reason": row.SuppressedReason, "fired_at": row.FiredAt,
	})
	if err != nil {
		return
	}
	if err := s.notify.Notify(ctx, payload); err != nil {
		_ = s.rules.UpdateInstance(ctx, row.ID, map[string]any{
			"notify_error": truncateReason(err.Error()), "updated_at": s.now(),
		})
		return
	}
	now := s.now()
	_ = s.rules.UpdateInstance(ctx, row.ID, map[string]any{
		"notified_at": now, "updated_at": now,
	})
}

// RunEvaluator 周期评估循环（bootstrap 拉起，随 ctx 退出）：评估 +
// 每小时一次的终态告警保留期清理。
func (s *Service) RunEvaluator(ctx context.Context, logger Logger) {
	ticker := time.NewTicker(evalInterval(s.cfg()))
	defer ticker.Stop()
	lastRetention := s.now()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			fired, err := s.EvaluateOnce(ctx)
			if err != nil {
				logger.Warn("alert evaluation round failed", "error", err.Error())
				continue
			}
			if fired > 0 {
				logger.Info("alert evaluation fired", "alerts", fired)
			}
			// 终态告警保留期（RetainDays<=0 = 关闭）；每小时至多清一次。
			if s.now().Sub(lastRetention) < time.Hour {
				continue
			}
			lastRetention = s.now()
			days := s.cfg().RetentionDays
			if days <= 0 {
				continue
			}
			cutoff := s.now().AddDate(0, 0, -days)
			if removed, err := s.rules.DeleteInstancesBefore(ctx, cutoff); err == nil && removed > 0 {
				logger.Info("alert retention cleaned", "instances", removed)
			}
		}
	}
}

// ---- 小工具 ----

func agentHostname(agent *model.Agent) string {
	if agent.Hostname != "" {
		return agent.Hostname
	}
	return fmt.Sprintf("agent-%d", agent.ID)
}

// truncateReason 抑制原因列宽（size:128）。
func truncateReason(text string) string {
	out, _ := stringx.TruncBytes(strings.TrimSpace(text), 128)
	return out
}

// findTemplate 在诊断白名单中查找模板（告警域对诊断域唯一的类型依赖点，
// 经导出函数 Templates() 访问，不进入诊断域内部）。
func findTemplate(name string) *diagnosisapp.Template {
	for _, tpl := range diagnosisapp.Templates() {
		if tpl.Name == name {
			value := tpl
			return &value
		}
	}
	return nil
}
