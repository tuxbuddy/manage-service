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
	taskpkg "github.com/tuxbuddy/manage-service/internal/app/task"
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

// metricQuerier 指标序列查询薄封装（issue #37）：metric 规则走 metric 服务的
// AgentSeries 内部面（与控制台查询同存储：ClickHouse 或关系库）。
// repo 供 #94 的聚合下推判定直连关系库（ClickHouse 部署下规则评估仍走
// svc.AgentSeries 的 CH 路径）。
type metricQuerier struct {
	svc  *metricsvc.Service
	repo *dao.MetricRepository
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

// EvaluateOnce 全量评估一轮：先回写已完成联动任务的告警状态，再逐规则
// 评估。返回本轮新建的告警数（供日志与测试断言）。
func (s *Service) EvaluateOnce(ctx context.Context) (int, error) {
	s.syncDiagnosingAlerts(ctx)
	rules, err := s.rules.ListEnabledRules(ctx, 500)
	if err != nil {
		return 0, fmt.Errorf("list alert rules: %w", err)
	}
	fired := 0
	// 项目去重 → 窄字段节点整轮单次装载（#94：R 条规则共享一次查询）。
	projectIDs := make([]uint64, 0, 4)
	seenProject := make(map[uint64]bool, len(rules))
	for _, rule := range rules {
		if !seenProject[rule.ProjectID] {
			seenProject[rule.ProjectID] = true
			projectIDs = append(projectIDs, rule.ProjectID)
		}
	}
	agentsByProject := make(map[uint64][]*model.Agent, len(projectIDs))
	if len(projectIDs) > 0 {
		agents, err := s.agents.ListBriefByProjects(ctx, projectIDs)
		if err != nil {
			return 0, fmt.Errorf("list project agents: %w", err)
		}
		for _, agent := range agents {
			agentsByProject[agent.ProjectID] = append(agentsByProject[agent.ProjectID], agent)
		}
	}
	// 命中集合（规则+节点）：自动恢复据此判定「本轮是否仍命中」（#97）。
	breached := make(map[alertKey]bool)
	// 风暴聚合（#92）：聚合模式下本轮 fire 的单条通知延迟到轮末合并发送。
	var firedAlerts []*model.AlertInstance
	if s.notifyAsync && s.notifyAggregate {
		s.aggregateRound = true
		defer func() { s.aggregateRound = false }()
	}
	for _, rule := range rules {
		agents := agentsByProject[rule.ProjectID]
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
		case model.AlertSourceMetric:
			breaches = s.evalMetricRule(ctx, rule, byID, now)
		}
		for _, b := range breaches {
			breached[alertKey{ruleID: rule.ID, agentID: b.agentID}] = true
			if created, ok := s.fire(ctx, rule, byID[b.agentID], b); ok {
				fired++
				firedAlerts = append(firedAlerts, created)
			}
		}
	}
	if s.notifyAsync && s.notifyAggregate {
		s.flushAggregatedAlerts(ctx, firedAlerts)
	}
	s.runAutoResolve(ctx, breached)
	return fired, nil
}

// alertKey 命中去重键（规则 + 节点）：自动恢复据此判定某开口告警「本轮
// 是否仍命中」。
type alertKey struct {
	ruleID  uint64
	agentID uint64
}

// breach 一次命中判定结果。
type breach struct {
	agentID uint64
	value   float64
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
			detail: truncateDetail(detail), severity: topSeverity[agentID],
			evidence: truncateDetail(eventEvidence(samples[agentID]))})
	}
	return out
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

// maxMetricEvidenceAgents 单条规则单轮最多回查命中证据的节点数（#94：证据
// 只对命中节点回查且总量有界；全机群命中风暴时不放大为一千次点查）。
const maxMetricEvidenceAgents = 20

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
	agentByID map[uint64]*model.Agent, now time.Time,
) []breach {
	window := time.Duration(rule.DurationSec) * time.Second
	if window <= 0 {
		window = time.Duration(defaultDurationSec) * time.Second
	}
	from := now.Add(-window)
	agentIDs := make([]uint64, 0, len(agentByID))
	for id := range agentByID {
		agentIDs = append(agentIDs, id)
	}
	// 判定下推：一次 GROUP BY 得到全节点 max/min/count（与采样密度无关）。
	aggs, err := s.metrics.repo.AggregateByAgentsMetric(ctx, agentIDs, rule.Kind, from, now)
	if err != nil {
		return nil // 查询失败按「本轮无证据」处理，下轮重试
	}
	comparator := rule.Comparator
	if comparator == "" {
		comparator = model.AlertComparatorAbove
	}
	// growth 需要首/末样本值：一次 JOIN 取回全部节点的边界值（每节点 ≤2 行）。
	var boundaries map[uint64][2]float64
	if comparator == model.AlertComparatorGrowth {
		if boundaries, err = s.metrics.repo.MetricBoundaryValues(ctx, agentIDs, rule.Kind, from, now); err != nil {
			return nil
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
		if _, ok := agentByID[agg.AgentID]; !ok || agg.Count == 0 {
			continue
		}
		var value float64
		var hit bool
		switch comparator {
		case model.AlertComparatorBelow:
			value = agg.MinValue
			// 持续成立（#97 同族语义）：全部样本低于阈值 ⇔ max < 阈值。
			if s.metricSustained {
				hit = agg.MaxValue < rule.Threshold
			} else {
				hit = agg.MinValue < rule.Threshold
			}
		case model.AlertComparatorGrowth:
			boundary, ok := boundaries[agg.AgentID]
			if !ok || agg.Count < 2 {
				continue // 增长量至少需要两个样本
			}
			value = boundary[1] - boundary[0]
			hit = value > rule.Threshold
		default: // above
			value = agg.MaxValue
			// 持续成立：全部样本超阈 ⇔ min > 阈值。
			if s.metricSustained {
				hit = agg.MinValue > rule.Threshold
			} else {
				hit = agg.MaxValue > rule.Threshold
			}
		}
		if !hit {
			continue
		}
		detail, _ := json.Marshal(map[string]any{
			"metric": rule.Kind, "comparator": comparator, "threshold": rule.Threshold,
			"window_sec": int(window.Seconds()), "samples": agg.Count,
			"max": agg.MaxValue, "min": agg.MinValue,
			"evaluation": "pushdown",
		})
		b := breach{agentID: agg.AgentID, value: value, detail: truncateDetail(detail),
			severity: ruleSeverity(rule)}
		// 证据回查：只对命中节点、总量有界（不含 growth 的边界样本已在
		// boundary 中，明细同源）。
		if len(evidenceAgentsSeen) < maxMetricEvidenceAgents {
			evidenceAgentsSeen[agg.AgentID] = true
			if series, err := s.metrics.repo.QueryByAgents(ctx, []uint64{agg.AgentID},
				rule.Kind, from, now, 5); err == nil {
				b.evidence = truncateDetail(metricEvidence(rule, series, evidenceByAgent[agg.AgentID]))
			}
		}
		out = append(out, b)
	}
	return out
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
		samples = append(samples, map[string]any{
			"metric": sample.Metric, "value": sample.Value, "ts": sample.TS,
		})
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
// 返回新建的告警行（nil = 去重/冷却未新建）与是否新建。
func (s *Service) fire(ctx context.Context, rule *model.AlertRule, agent *model.Agent,
	b breach,
) (*model.AlertInstance, bool) {
	now := s.now()
	// 去重：同一规则 + 节点已有开口告警 → 只刷新观测值，不建新行、
	// 不重复联动、不重复通知。
	if open, err := s.rules.LatestOpenInstance(ctx, rule.ID, agent.ID); err == nil && open != nil {
		fields := map[string]any{"updated_at": now}
		// 观测值没变化就不写（#94：避免每个评估周期对每条开口告警刷一次写）；
		// 命中即清零自动恢复的未命中轮次计数（#97）。
		if open.Value != b.value {
			fields["value"] = b.value
		}
		if open.MissRounds != 0 {
			fields["miss_rounds"] = 0
		}
		if len(fields) > 1 {
			_ = s.rules.UpdateInstance(ctx, open.ID, fields)
		}
		return nil, false
	}
	// 冷却：终态告警关闭后的窗口内不重复建告警（静默吸收，避免每次评估
	// 周期刷审计）。
	if last, err := s.rules.LatestInstance(ctx, rule.ID, agent.ID); err == nil && last != nil &&
		now.Sub(last.FiredAt) < s.cooldownFor(rule) {
		return nil, false
	}
	row := &model.AlertInstance{
		RuleID: rule.ID, RuleName: rule.Name,
		ProjectID: rule.ProjectID, AgentID: agent.ID,
		ResourceID: agent.AgentUUID, Kind: rule.Kind, Source: rule.Source,
		Severity: b.severity, Value: b.value, Threshold: rule.Threshold,
		State: model.AlertStateFiring, DetailJSON: b.detail,
		EvidenceJSON: b.evidence,
		FiredAt:      now, CreatedAt: now, UpdatedAt: now,
	}
	row.Summary = truncateSummary(fmt.Sprintf("%s（%s）在节点 %s 命中：观测值 %.4g，阈值 %.4g",
		rule.Name, rule.Kind, agentHostname(agent), b.value, rule.Threshold))
	if err := s.rules.CreateInstance(ctx, row); err != nil {
		return nil, false
	}
	if rule.AutoDiagnose {
		s.linkDiagnosis(ctx, rule, agent, row)
	} else {
		// 显式记录「规则未允许自动联动」的原因，控制台可见。
		s.setSuppressed(ctx, row, "rule_requires_manual_diagnosis")
	}
	s.notifyAlert(ctx, row)
	s.auditAlert(ctx, nil, "fire", row, 200)
	return row, true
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
	row.ResolvedAt = &now
	if summary != "" {
		row.Summary = summary
	}
	s.notifyAlert(ctx, row)
}

// notifyAlert Webhook 通知（可配置；失败不吞告警，错误留痕）。
func (s *Service) notifyAlert(ctx context.Context, row *model.AlertInstance) {
	if s.notify == nil {
		return
	}
	// 聚合轮内的单条通知由轮末 flushAggregatedAlerts 合并发送（#92）。
	if s.notifyAggregate && s.notifyAsync && s.aggregateRound {
		return
	}
	payload, err := json.Marshal(map[string]any{
		"alert_id": row.ID, "rule_id": row.RuleID, "rule_name": row.RuleName,
		"project_id": row.ProjectID, "agent_id": row.AgentID,
		"resource_id": row.ResourceID, "kind": row.Kind, "source": row.Source,
		"severity": row.Severity, "value": row.Value, "threshold": row.Threshold,
		"state": row.State, "diagnosis_task_id": row.DiagnosisTaskID,
		"suppressed_reason": row.SuppressedReason, "fired_at": row.FiredAt,
		"resolved_at": row.ResolvedAt, "summary": row.Summary,
	})
	if err != nil {
		return
	}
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

// autoResolve 规则型告警自动恢复（#97，ALERT_AUTO_RESOLVE 缺省关）：开口
// （firing）的规则型告警连续 autoResolveMissRounds 轮评估未再命中 → 自动
// resolved 并发恢复通知；本轮仍命中的（含 fire 刷新路径）不累计。规则被
// 停用/删除后其存量开口告警同样按未命中收敛。
const autoResolveMissRounds = 2

func (s *Service) runAutoResolve(ctx context.Context, breached map[alertKey]bool) {
	if !s.autoResolve {
		return
	}
	rows, err := s.rules.ListInstancesByState(ctx, model.AlertStateFiring, 500)
	if err != nil {
		return
	}
	for _, row := range rows {
		if row.Source == model.AlertSourceExternal {
			continue // 外部入站告警的生命周期由入站面对账，不参与自动恢复
		}
		if breached[alertKey{ruleID: row.RuleID, agentID: row.AgentID}] {
			continue // 本轮仍命中：miss_rounds 已在 fire 刷新路径清零
		}
		miss := row.MissRounds + 1
		now := s.now()
		if miss < autoResolveMissRounds {
			_ = s.rules.UpdateInstance(ctx, row.ID, map[string]any{
				"miss_rounds": miss, "updated_at": now,
			})
			continue
		}
		summary := truncateSummary(row.Summary +
			"；连续 " + strconv.Itoa(autoResolveMissRounds) + " 轮评估未再命中，自动恢复")
		if err := s.rules.UpdateInstance(ctx, row.ID, map[string]any{
			"state": model.AlertStateResolved, "resolved_at": now,
			"summary": summary, "miss_rounds": 0, "updated_at": now,
		}); err != nil {
			continue
		}
		row.State = model.AlertStateResolved
		row.ResolvedAt = &now
		row.Summary = summary
		s.notifyAlert(ctx, row)
		s.auditAlert(ctx, nil, "resolve", row, 200)
	}
}
