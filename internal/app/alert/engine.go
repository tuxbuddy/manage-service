// engine.go 告警评估引擎（issue #10）：周期评估启用规则 → 命中判定 →
// 去重/冷却防风暴 → 建告警 → 自动诊断联动（双门控 + 并发上限 + 节点
// 可用性预检）→ Webhook 通知 → 联动任务完成回写。
package alert

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"gorm.io/gorm"

	bpftelemetry "github.com/tuxbuddy/manage-service/internal/app/bpftelemetry"
	diagnosisapp "github.com/tuxbuddy/manage-service/internal/app/diagnosis"
	metricsvc "github.com/tuxbuddy/manage-service/internal/app/metric"

	"github.com/tuxbuddy/manage-service/internal/conf"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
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

// metricQuerier 指标查询薄封装（issue #37/#94）：metric 规则一律走 metric 服务的
// 存储感知内部面（AgentMetricAggregates / AgentMetricBoundaries / AgentSeries）——
// ClickHouse 启用时走 CH，否则走关系库聚合下推，避免 CH 部署下误查空的关系库表。
type metricQuerier struct {
	svc *metricsvc.Service
}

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

// breach 一次命中判定结果。
type breach struct {
	label, targetValue string
	sampleUnix         int64
	agentID            uint64
	value              float64
	// detail 触发证据快照（JSON 对象；有界）。
	detail string
	// severity 命中事件的最高严重级（事件源用；直方图源为空）。
	severity string
	// evidence 结构化证据回溯引用（JSON 对象；issue #37：指标样本 + 关联
	// 内核证据事件的 event_id / artifact_ref，空串 = 无证据可挂）。
	evidence string
}

// evalEventRule 事件规则：窗口内（DurationSec，缺省 300s）按节点聚合
// kind 匹配的事件，最低严重级过滤在内存完成（dao 只支持精确匹配），
// 计数 ≥ Threshold（缺省 1）即命中。
func (s *Service) evalEventRule(ctx context.Context, rule *model.AlertRule,
	agentIDs []uint64, now time.Time, result *ruleResult,
) error {
	window := time.Duration(rule.DurationSec) * time.Second
	if window <= 0 {
		window = time.Duration(defaultDurationSec) * time.Second
	}
	latest := map[uint64]int64{}
	rank := severityRank(rule.Severity) // -1 = 不过滤
	counts := map[uint64]int{}
	topSeverity := map[uint64]string{}
	samples := map[uint64][]*model.BPFKernelEvent{}
	err := s.bpf.svc.WalkValidEvents(ctx, agentIDs, rule.Kind, now.Add(-window), now, func(event *model.BPFKernelEvent) {
		if rank >= 0 && severityRank(event.Severity) < rank {
			return
		}
		counts[event.AgentID]++
		latest[event.AgentID] = max(latest[event.AgentID], event.ObservedAt.Unix())
		if severityRank(event.Severity) > severityRank(topSeverity[event.AgentID]) {
			topSeverity[event.AgentID] = event.Severity
		}
		if len(samples[event.AgentID]) < 5 {
			samples[event.AgentID] = append(samples[event.AgentID], event)
		}
	})
	if err != nil {
		return err
	}
	out := []breach{}
	for agentID, count := range counts {
		if float64(count) < rule.Threshold {
			result.record(target{agentID: agentID}, evalHealthy, latest[agentID])
			continue
		}
		result.record(target{agentID: agentID}, evalBreached, latest[agentID])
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
		out = append(out, breach{agentID: agentID, value: float64(count), sampleUnix: latest[agentID],
			detail: truncateDetail(detail), severity: topSeverity[agentID],
			evidence: truncateDetail(eventEvidence(samples[agentID]))})
	}
	result.breaches = out
	return nil
}

// eventEvidence 事件规则的结构化证据回溯（issue #37）：命中窗口内的内核
// 事件 event_id + artifact_ref（有界 5 条，与 detail 快照同源）。
func eventEvidence(events []*model.BPFKernelEvent) []byte {
	refs := []map[string]any{}
	for _, event := range events {
		refs = append(refs, map[string]any{
			"event_id": event.EventID, "kind": event.Kind,
			"artifact_ref": event.ArtifactRef, "severity": event.Severity,
			"observed_at": event.ObservedAt,
		})
	}
	raw, _ := json.Marshal(map[string]any{"events": refs})
	return raw
}

// evalHistogramRule 直方图规则：持续窗口切成 N 个 ~60s 时间片，每片做桶
// 归并分位数；「持续成立」= 有数据的片全部超阈值，且片数达到证据下限
// （至少一半有数据）。
func (s *Service) evalHistogramRule(ctx context.Context, rule *model.AlertRule,
	agentIDs []uint64, now time.Time, result *ruleResult,
) error {
	window := time.Duration(rule.DurationSec) * time.Second
	if window <= 0 {
		window = time.Duration(defaultDurationSec) * time.Second
	}
	slices := slicesForDuration(rule.DurationSec)
	seriesList, err := s.bpf.svc.AgentQuantileSeries(ctx, agentIDs, rule.Kind,
		now.Add(-window), now, slices)
	if err != nil {
		return err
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
		var last int64
		clean := true
		breached, evidence, value, dataSlices := true, []map[string]any{}, 0.0, 0
		incomplete := false
		for _, slice := range series.Slices {
			if slice.Incomplete {
				incomplete = true
				break
			}
			if slice.SampleCount == 0 || slice.TotalCount == 0 {
				continue // 无遥测数据的片不算证据
			}
			dataSlices++
			last = max(last, slice.LastUnix)
			q := pick(slice)
			evidence = append(evidence, map[string]any{
				"slice": slice.Slice, "quantile": q, "samples": slice.SampleCount, "observations": slice.TotalCount,
			})
			if q > value {
				value = q
			}
			if q <= rule.Threshold {
				breached = false
			} else {
				clean = false
			}
		}
		key := target{agentID: series.AgentID}
		if incomplete {
			result.record(key, evalInsufficient, last)
			continue
		}
		if dataSlices < minEvidenceSlices(slices) || !breached {
			status := evalInsufficient
			if clean && dataSlices >= minEvidenceSlices(slices) && last >= now.Add(-window/time.Duration(slices)).Unix() {
				status = evalHealthy
			}
			result.record(key, status, last)
			continue
		}
		result.record(key, evalBreached, last)
		detail, _ := json.Marshal(map[string]any{
			"quantile": quantile, "threshold": rule.Threshold,
			"window_sec": int(window.Seconds()), "slices": evidence,
		})
		out = append(out, breach{agentID: series.AgentID, value: value, sampleUnix: last,
			detail: truncateDetail(detail)})
	}
	result.breaches = out
	return nil
}

// maxMetricEvidenceAgents 单条规则单轮最多回查命中证据的节点数（#94：证据
// 只对命中节点回查且总量有界；全机群命中风暴时不放大为一千次点查）。
const maxMetricEvidenceAgents = 20

// Only retain the last aggregate in this page. Adjacent rules may use
// different thresholds on identical samples; each rule still evaluates its
// own condition, evidence, notification and cooldown.
type metricAggregateWindow struct {
	projectID     uint64
	kind, groupBy string
	window        time.Duration
	rows          []dao.MetricAgentAggregate
	groups        map[target]*targetWindow
	targets       []target
}

func (w *metricAggregateWindow) matches(rule *model.AlertRule, window time.Duration) bool {
	return w.projectID == rule.ProjectID && w.kind == rule.Kind && w.groupBy == rule.GroupBy && w.window == window
}

// evalMetricRule 指标阈值规则（issue #37）：窗口内对 metric_samples 序列按
// Comparator 判定——
//   - above：窗口最大值 > 阈值（超阈；如 SMART 不可纠正扇区、kmsg IO error 突增）；
//   - below：窗口最小值 < 阈值（跌破下界；如温度下限）；
//   - growth：（末样本 − 首样本）> 阈值（净增长；如 Pending 增长）。
//
// #94：判定下推到 SQL 聚合（GROUP BY agent_id，行数 = 节点数，走覆盖索引
// idx_metric_epoch_cover）——旧行数上限 10000 会静默缩短评估窗口、超限节点
// 整轮漏评，本实现窗口内全部样本参与、无行数上限。开启
// ALERT_METRIC_RULE_SUSTAINED 后 above/below 要求「持续成立」（above=窗口内
// 全部样本超阈 ⇔ min > 阈值；below ⇔ max < 阈值；缺省关闭 = 任一样本命中，
// 旧行为）。证据只对命中节点回查（每节点窗口内最新 5 个样本 + 证据事件），
// 单轮回查节点数有界。
func (s *Service) evalMetricRule(ctx context.Context, rule *model.AlertRule,
	agentIDs []uint64, now time.Time, result *ruleResult, cache *metricAggregateWindow,
) error {
	window := time.Duration(rule.DurationSec) * time.Second
	if window <= 0 {
		window = time.Duration(defaultDurationSec) * time.Second
	}
	from := now.Add(-window)
	// 判定下推：一次 GROUP BY 得到全节点 max/min/count（与采样密度无关）；
	// 由 metric 服务按当前写入存储选路（ClickHouse / 关系库），两库不混读。
	if !cache.matches(rule, window) {
		rows, err := s.metrics.svc.AgentMetricAggregates(ctx, agentIDs, rule.Kind, from, now)
		if err != nil {
			return err
		}
		*cache = metricAggregateWindow{projectID: rule.ProjectID, kind: rule.Kind, window: window, rows: rows}
	}
	aggs := cache.rows
	comparator := rule.Comparator
	if comparator == "" {
		comparator = model.AlertComparatorAbove
	}
	// growth 需要首/末样本值：一次 JOIN 取回全部节点的边界值（每节点 ≤2 行）。
	var err error
	var boundaries map[uint64][2]float64
	if comparator == model.AlertComparatorGrowth {
		if boundaries, err = s.metrics.svc.AgentMetricBoundaries(ctx, agentIDs, rule.Kind, from, now); err != nil {
			return err
		}
	}
	// 关联证据事件一次查询（仅命中判定需要，配置了 evidence_kind 才查）。
	evidenceByAgent := map[uint64][]*model.BPFKernelEvent{}
	if rule.EvidenceKind != "" {
		if events, err := s.bpf.svc.KernelEventsForAgents(ctx, agentIDs, rule.EvidenceKind,
			from, now, 500); err == nil {
			for _, event := range events {
				if len(evidenceByAgent[event.AgentID]) < 5 {
					evidenceByAgent[event.AgentID] = append(evidenceByAgent[event.AgentID], event)
				}
			}
		}
	}
	out := []breach{}
	evidenceAgentsSeen := make(map[uint64]bool, maxMetricEvidenceAgents)
	for _, agg := range aggs {
		if agg.Count == 0 {
			continue
		}
		boundary, ok := boundaries[agg.AgentID]
		value, status := s.metricVerdict(rule, agg.MinValue, agg.MaxValue, boundary, ok && agg.Count >= 2 && agg.FirstUnix < agg.LastUnix)
		result.record(target{agentID: agg.AgentID}, status, agg.LastUnix)
		if status != evalBreached {
			continue
		}
		detail, _ := json.Marshal(map[string]any{
			"metric": rule.Kind, "comparator": comparator, "threshold": rule.Threshold,
			"window_sec": int(window.Seconds()), "samples": agg.Count,
			"max": agg.MaxValue, "min": agg.MinValue,
			"evaluation": "pushdown",
		})
		b := breach{agentID: agg.AgentID, value: value, sampleUnix: agg.LastUnix, detail: truncateDetail(detail),
			severity: ruleSeverity(rule)}
		// 证据回查：只对命中节点、总量有界（不含 growth 的边界样本已在
		// boundary 中，明细同源）。
		if len(evidenceAgentsSeen) < maxMetricEvidenceAgents {
			evidenceAgentsSeen[agg.AgentID] = true
			if series, err := s.metrics.svc.AgentSeries(ctx, []uint64{agg.AgentID},
				rule.Kind, from, now, 5); err == nil {
				b.evidence = truncateDetail(metricEvidence(rule, series, evidenceByAgent[agg.AgentID]))
			}
		}
		out = append(out, b)
	}
	result.breaches = out
	return nil
}

// metricEvidence 组装指标规则的结构化证据：窗口内最近 5 个指标样本 +
// 关联内核证据事件（event_id / artifact_ref / severity / observed_at）。
func metricEvidence(rule *model.AlertRule, series []*model.MetricSample,
	events []*model.BPFKernelEvent,
) []byte {
	samples := []map[string]any{}
	start := 0
	if len(series) > 5 {
		start = len(series) - 5
	}
	for _, sample := range series[start:] {
		entry := map[string]any{"metric": sample.Metric, "value": sample.Value, "ts": sample.TS}
		labels := map[string]string{}
		for _, label := range []string{"container_id", "pod_uid", "name", "device"} {
			if v := metricsvc.TargetValue(sample.Tags, label); v != "" {
				labels[label] = v
			}
		}
		if len(labels) > 0 {
			entry["tags"] = labels
		}
		samples = append(samples, entry)
	}
	eventRefs := []map[string]any{}
	for _, event := range events {
		eventRefs = append(eventRefs, map[string]any{
			"event_id": event.EventID, "kind": event.Kind,
			"artifact_ref": event.ArtifactRef, "severity": event.Severity,
			"observed_at": event.ObservedAt,
		})
	}
	raw, _ := json.Marshal(map[string]any{"samples": samples, "events": eventRefs})
	return raw
}

// ruleSeverity 规则静态严重级（metric 源）：校验期已回填缺省 warning。
func ruleSeverity(rule *model.AlertRule) string {
	if rule.Severity != "" {
		return rule.Severity
	}
	return "warning"
}

// fire 命中处置：去重 → 冷却 → 建告警 → 自动联动 → 通知。
// 返回新建的告警行（nil = 去重/冷却未新建）与错误。
func (s *Service) fire(ctx context.Context, rule *model.AlertRule, agent *model.Agent,
	b breach,
) (*model.AlertInstance, error) {
	now := s.now()
	// 去重：同一规则 + 节点 + 目标已有开口告警 → 只刷新观测值，不建新行、
	// 不重复联动、不重复通知。
	open, err := s.rules.LatestTargetInstance(ctx, rule, agent, b.label, b.targetValue, true)
	if err == nil {
		fields := map[string]any{}
		if open.Value != b.value {
			fields["value"] = b.value
		}
		if open.MissRounds != 0 {
			fields["miss_rounds"] = 0
		}
		if strings.HasSuffix(open.Summary, dataMissingSuffix) {
			fields["summary"] = stripDataMissing(open.Summary)
		}
		if open.EvaluationStatus != evalBreached {
			fields["evaluation_status"] = evalBreached
		}
		if len(fields) > 0 {
			fields["updated_at"] = now
		}
		if b.sampleUnix > open.LastSampleUnix {
			fields["last_sample_unix"] = b.sampleUnix
		}
		if len(fields) > 0 {
			_, err = s.rules.Transition(ctx, open, fields)
		}
		return nil, err
	}
	if !errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, err
	}
	last, err := s.rules.LatestTargetInstance(ctx, rule, agent, b.label, b.targetValue, false)
	if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, err
	}
	if last != nil && now.Sub(last.FiredAt) < s.cooldownFor(rule) {
		return nil, nil
	}
	row := &model.AlertInstance{
		RuleID: rule.ID, RuleName: rule.Name, ConditionVersion: rule.ConditionVersion, TargetLabel: b.label, TargetValue: b.targetValue, EvaluationStatus: evalBreached, LastSampleUnix: b.sampleUnix,
		ProjectID: rule.ProjectID, AgentID: agent.ID,
		ResourceID: agent.AgentUUID, Kind: rule.Kind, Source: rule.Source,
		Severity: b.severity, Value: b.value, Threshold: rule.Threshold,
		State: model.AlertStateFiring, DetailJSON: b.detail,
		EvidenceJSON: b.evidence,
		FiredAt:      now, CreatedAt: now, UpdatedAt: now,
	}
	row.Summary = truncateSummary(fmt.Sprintf("%s（%s）在节点 %s 命中：观测值 %.4g，阈值 %.4g",
		rule.Name, rule.Kind, agentHostname(agent)+targetDescription(b.label, b.targetValue), b.value, rule.Threshold))
	if err := s.openDuty(ctx, row, agent, nil); err != nil {
		return nil, err
	}
	if rule.AutoDiagnose {
		s.linkDiagnosis(ctx, rule, agent, row)
	} else {
		// 显式记录「规则未允许自动联动」的原因，控制台可见。
		s.setSuppressed(ctx, row, "rule_requires_manual_diagnosis")
	}
	if !s.notifyAsync || !s.notifyAggregate {
		s.notifyAlert(ctx, row)
	}
	s.auditAlert(ctx, nil, "fire", row, 200)
	return row, nil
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
	if ok, err := s.rules.Transition(ctx, row, map[string]any{
		"state": model.AlertStateDiagnosing, "diagnosis_status": "pending", "diagnosis_task_id": taskID,
		"updated_at": now,
	}); err != nil || !ok {
		_ = s.link.CancelTask(ctx, taskID, "system", "alert no longer open")
		return
	}
	row.DiagnosisStatus = "pending"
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

// notifyAlert Webhook 通知（可配置；失败不吞告警，错误留痕）。
func (s *Service) notifyAlert(ctx context.Context, row *model.AlertInstance) {
	if s.notify == nil {
		s.planNotifications(ctx, []*model.AlertInstance{row}, nil)
		return
	}
	payload, err := alertPayload(row)
	if err != nil {
		return
	}
	s.sendCustom(ctx, row, payload)
}

func alertPayload(row *model.AlertInstance) ([]byte, error) {
	return json.Marshal(map[string]any{
		"alert_id": row.ID, "rule_id": row.RuleID, "rule_name": row.RuleName,
		"project_id": row.ProjectID, "agent_id": row.AgentID,
		"resource_id": row.ResourceID, "kind": row.Kind, "source": row.Source,
		"severity": row.Severity, "value": row.Value, "threshold": row.Threshold,
		"state": row.State, "diagnosis_task_id": row.DiagnosisTaskID,
		"target_label": row.TargetLabel, "target_value": row.TargetValue,
		"diagnosis_status": row.DiagnosisStatus, "evaluation_status": row.EvaluationStatus, "last_sample_unix": row.LastSampleUnix,
		"resolution_reason": row.ResolutionReason, "closed_at": row.ClosedAt, "closed_by_name": row.ClosedByName, "closed_by_id": row.ClosedByID, "close_reason": row.CloseReason,
		"suppressed_reason": row.SuppressedReason, "fired_at": row.FiredAt,
		"resolved_at": row.ResolvedAt, "summary": row.Summary, "fingerprint": row.Fingerprint,
	})
}

func (s *Service) sendCustom(ctx context.Context, row *model.AlertInstance, payload []byte) {
	// 异步模式：入队即返回（结果由 worker 写回 notified_at / notify_error）。
	if s.notifyAsync && s.queue != nil {
		s.enqueueNotify([]uint64{row.ID}, payload)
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

// firstEvaluationDelay continues the previous leader's cadence. An overdue
// receipt requests a single scan of the current data, never a synthetic
// replay of healthy votes for periods when no evaluator was running.
func (s *Service) firstEvaluationDelay(ctx context.Context, period time.Duration) (time.Duration, error) {
	last, found, err := s.rules.FirstEvaluation(ctx)
	if err != nil {
		return 0, err
	}
	if !found {
		return period, nil
	}
	if last.IsZero() {
		return 0, nil
	}
	return min(period, max(time.Duration(0), last.Add(period).Sub(s.now()))), nil
}

// RunEvaluator 周期评估循环（bootstrap 拉起，随 ctx 退出）：评估 +
// 每小时一次的终态告警保留期清理。
func (s *Service) RunEvaluator(ctx context.Context, logger Logger) {
	ctx, cancel := context.WithCancel(ctx)
	wait := s.StartNotificationWorkers(ctx)
	dutyDone := s.startDutyWorker(ctx, logger)
	defer func() {
		cancel()
		wait()
		<-dutyDone
	}()
	period := evalInterval(s.cfg())
	first, err := s.firstEvaluationDelay(ctx, period)
	if err != nil {
		logger.Warn("alert evaluation resume failed, scanning now", "error", err.Error())
	}
	timer := time.NewTimer(first)
	defer timer.Stop()
	lastRetention := s.now()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
			if ctx.Err() != nil {
				return
			}
			timer.Reset(period)
			fired, err := s.evaluateOnce(ctx, logger)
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
			if removed, err := s.rules.DeleteInstancesBefore(ctx, cutoff); err != nil {
				logger.Warn("alert retention cleanup interrupted", "committed_instances", removed, "error", err.Error())
			} else if removed > 0 {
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

// envBool 宽松布尔环境变量（1/true/yes/on，大小写不敏感）；未设置 = false。
func envBool(name string) bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(name))) {
	case "1", "true", "yes", "on":
		return true
	}
	return false
}

// alertSwitch 读告警行为开关，取值次序与 conf.Load 一致：env 显式设置
// 优先（测试与现场排障直接改 env 即生效），否则回落配置面（本地 YAML
// alert.* 缺省底，manage-service#149）。
func alertSwitch(envKey string, pick func(conf.AlertConfig) bool) bool {
	if _, set := os.LookupEnv(envKey); set {
		return envBool(envKey)
	}
	return pick(currentAlertConfig())
}

// alertSwitchInt 同 alertSwitch（正整数）。env 设置但非法时回落 def，与
// 此前「仅 env」的行为一致；配置面的值同样须为正数才生效。
func alertSwitchInt(envKey string, def int, pick func(conf.AlertConfig) int) int {
	if raw := strings.TrimSpace(os.Getenv(envKey)); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 {
			return n
		}
		return def
	}
	if v := pick(currentAlertConfig()); v > 0 {
		return v
	}
	return def
}

// currentAlertConfig 当前生效的告警配置（未装配时为零值，测试安全）。
func currentAlertConfig() conf.AlertConfig {
	if conf.GlobalConfig == nil {
		return conf.AlertConfig{}
	}
	return conf.GlobalConfig.Alert
}

// dataMissingSuffix 摘要末尾的「数据缺失」标记（固定文案，按后缀识别与摘除）。
const dataMissingSuffix = "；数据缺失：评估窗口内无该指标样本，不计为恢复"

func stripDataMissing(summary string) string {
	return strings.TrimSuffix(strings.TrimSpace(summary), dataMissingSuffix)
}

// withDataMissing 给摘要打上「数据缺失」标记；已带则不重复。基文过长时先截
// 基文，保证标记完整落在列宽内（截断标记会让后缀识别失效）。
func withDataMissing(summary string) string {
	base := stripDataMissing(summary)
	if room := maxSummaryBytes - len(dataMissingSuffix); len(base) > room {
		base, _ = stringx.TruncBytes(base, room)
	}
	return base + dataMissingSuffix
}
