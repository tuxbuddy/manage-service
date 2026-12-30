package alert

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	metricsvc "github.com/tuxbuddy/manage-service/internal/app/metric"
	apperrors "github.com/tuxbuddy/manage-service/internal/pkg/errors"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

const plotMinutes = 30

// Gaps are represented by nulls. A bucket's peak always retains its original
// timestamp. The series never cross a target or fall back to a sibling.
type PlotPoint struct {
	Unix  int64   `json:"unix"`
	Value float64 `json:"value"`
	Count int     `json:"count"`
}
type Plot struct {
	Metric string                  `json:"metric"`
	Name   string                  `json:"name"`
	Unit   string                  `json:"unit"`
	Label  string                  `json:"label"`
	Target string                  `json:"target"`
	Status string                  `json:"status"`
	Points [plotMinutes]*PlotPoint `json:"points"`
}
type Investigation struct {
	Judgment        string              `json:"judgment"`
	Impact          string              `json:"impact"`
	NextStep        string              `json:"next_step"`
	From            int64               `json:"from"`
	To              int64               `json:"to"`
	Fired           int64               `json:"fired"`
	Window          string              `json:"window"`
	Series          []Plot              `json:"series"`
	Comparisons     []Plot              `json:"comparisons,omitempty"`
	EdgePlans       []model.EdgePlanRun `json:"edge_plans,omitempty"`
	EdgeUnavailable bool                `json:"edge_unavailable,omitempty"`
}

// These optional measurements come from workload instrumentation. Native
// OS metrics never stand in for request latency, a local kill or a commit.
func investigationComparisons(a *model.AlertInstance) []Plot {
	if a.Source != model.AlertSourceMetric || a.TargetValue == "" {
		return nil
	}
	plot := func(key, name, unit string) Plot {
		return Plot{Metric: key, Name: name, Unit: unit, Label: a.TargetLabel, Target: a.TargetValue}
	}
	switch a.TargetLabel {
	case "container_id":
		switch a.Kind {
		case "container_cpu_throttled", "container_cpu_usage":
			return []Plot{plot("container_checkout_p95_ms", "请求延迟 P95", "ms"), plot("container_checkout_rps", "请求量", "次/秒")}
		case "container_checkout_p95_ms":
			return []Plot{plot("container_checkout_rps", "请求量", "次/秒")}
		case "container_mem_used", "container_mem_limit":
			return []Plot{plot("container_mem_oom_kill_total", "本容器 OOM 终止累计", "次")}
		}
	case "name":
		switch a.Kind {
		case "db_write_p99_ms", "db_lock_wait_p99_ms", "db_remote_ack_p99_ms":
			return []Plot{plot("db_write_per_sec", "写入量", "笔/秒")}
		}
	}
	return nil
}

func needsSpecificTarget(p *Plot) bool {
	if (p.Label == "") != (p.Target == "") || metricsvc.DefaultLabel(p.Metric) != "" && p.Label == "" {
		return true
	}
	switch p.Metric {
	case "await_time", "disk_util", "write_completed":
		return p.Label != "device"
	case "db_write_p99_ms", "db_lock_wait_p99_ms", "db_remote_ack_p99_ms", "db_write_per_sec":
		return p.Label != "name"
	case "container_checkout_p95_ms", "container_checkout_rps", "container_mem_oom_kill_total":
		return p.Label != "container_id"
	}
	return false
}

func investigationPlots(a *model.AlertInstance) []Plot {
	target := func(metric, display, unit string) Plot {
		return Plot{Metric: metric, Name: display, Unit: unit, Label: a.TargetLabel, Target: a.TargetValue}
	}
	host := func(metric, display string) Plot {
		return Plot{Metric: metric, Name: display, Unit: "%", Label: "cpu_id", Target: "all"}
	}
	cpu := host("cpu_usage", "主机 CPU")
	wait := host("iowait_usage", "主机 I/O 等待")
	memory := Plot{Metric: "mem_used_app", Name: "主机应用内存", Unit: "KiB"}
	if a.Source == model.AlertSourceMetric {
		switch a.Kind {
		case "cpu.cgroup_throttled_ratio":
			return []Plot{target(a.Kind, "回放节流比例", "%"), {Metric: "cpu.host_usage_percent", Name: "回放主机 CPU", Unit: "%"}, {Metric: "sched.runqlat_p99_ms", Name: "回放运行队列 P99", Unit: "ms"}}
		case "container_cpu_throttled", "container_cpu_usage":
			return []Plot{target("container_cpu_throttled", "CPU 节流比例", "%"), target("container_cpu_usage", "容器 CPU 使用率", "%"), cpu}
		case "container_checkout_p95_ms":
			return []Plot{target(a.Kind, "请求延迟 P95", "ms"), target("container_cpu_throttled", "CPU 节流比例", "%"), cpu}
		case "db_write_p99_ms", "db_lock_wait_p99_ms", "db_remote_ack_p99_ms":
			plots := []Plot{target("db_write_p99_ms", "写入 P99", "ms"), target("db_lock_wait_p99_ms", "写锁等待 P99", "ms"), target("db_remote_ack_p99_ms", "副本确认 P99", "ms")}
			for j := range plots {
				if plots[j].Metric == a.Kind {
					plots[0], plots[j] = plots[j], plots[0]
					break
				}
			}
			return plots
		case "container_mem_used", "container_mem_limit":
			return []Plot{target("container_mem_used", "容器内存用量", "B"), target("container_mem_limit", "容器内存上限", "B"), memory}
		case "disk_util", "await_time", "write_completed":
			return []Plot{target("await_time", "设备等待", "ms"), target("disk_util", "设备繁忙度", "%"), target("write_completed", "完成写入", "")}
		case "cpu_usage", "iowait_usage", "mem_used_app":
			return []Plot{cpu, wait, memory}
		default:
			return []Plot{target(a.Kind, "触发指标", ""), cpu, wait}
		}
	}
	return []Plot{cpu, wait, memory}
}

func describeInvestigation(a *model.AlertInstance) *Investigation {
	scope := fmt.Sprintf("节点 #%d", a.AgentID)
	if a.AgentID == 0 {
		scope = "外部告警，未绑定节点"
	}
	if a.TargetLabel != "" {
		scope += " · " + a.TargetLabel + "=" + a.TargetValue
	}
	v := &Investigation{Judgment: "告警尚未恢复，业务影响待核对。", Impact: scope + "。未推断其他对象或业务影响。", NextStep: "核对同一对象的指标、近期变更和请求量，记录处置动作后复测。", Fired: a.FiredAt.Unix(), Series: investigationPlots(a)}
	switch {
	case a.State == model.AlertStateClosed:
		v.Judgment = "告警已人工关闭，信号恢复仍需证据。"
	case a.State == model.AlertStateResolved:
		v.Judgment = "告警信号已恢复，业务恢复仍需独立验证。"
	case a.EvaluationStatus == evalHealthy:
		v.Judgment = "本次信号正常，尚未确认持续恢复。"
	case a.EvaluationStatus == evalError || a.EvaluationStatus == evalMissing || a.EvaluationStatus == evalStale || a.EvaluationStatus == evalSkipped || a.EvaluationStatus == evalInsufficient:
		v.Judgment = "当前缺少有效评估，无法判断恢复。"
		v.NextStep = "核对采集时间、插件状态和原目标身份，恢复采集后再复测。"
	case a.Source == model.AlertSourceExternal:
		v.Judgment = "上游告警尚未恢复，请核对原始事件。"
	case a.EvaluationStatus == evalBreached:
		v.Judgment = "最近评估仍命中“" + a.RuleName + "”，业务影响待核对。"
		switch a.Kind {
		case "container_cpu_throttled":
			v.Judgment = fmt.Sprintf("容器 CPU 节流比例为 %.4g%%，命中 %.4g%% 的告警阈值，业务影响待核对。", a.Value, a.Threshold)
			v.NextStep = "核对该容器的 CPU 配额、主机负载、请求量和延迟，调整后复测同一容器。"
		case "cpu.cgroup_throttled_ratio":
			v.Judgment = fmt.Sprintf("回放节点 CPU 节流比例为 %.4g%%，命中 %.4g%% 的演示阈值。", a.Value, a.Threshold)
			v.NextStep = "对齐回放节点的节流比例、主机 CPU 与运行队列延迟，再对同一节点复测。"
		case "container_checkout_p95_ms":
			v.NextStep = "对齐同一容器的请求量、延迟与节流。节流降低后请求仍慢时，继续核对应用等待。"
		case "db_write_p99_ms", "db_lock_wait_p99_ms", "db_remote_ack_p99_ms":
			v.NextStep = "核对同一写入端的吞吐、写锁等待和副本确认。对齐设备队列、同步耗时及错误，流量不足时暂缓判断。"
		case "container_mem_used", "container_mem_limit":
			v.NextStep = "对照旧容器内存上限、局部 OOM 计数变化、内核日志和主机压力。新实例的余量和重启情况单独核对。"
		case "disk_util", "await_time", "write_completed":
			v.NextStep = "核对同一设备的等待时间、繁忙度和写入变化，排查同期备份或批量任务。"
		}
	}
	if a.Source == model.AlertSourceMetric {
		if q := metricsvc.ReportedQuantile(a.Kind); q != "" {
			v.NextStep += fmt.Sprintf("每个上报点已是分段 %[1]s。要确认整个窗口的 %[1]s，请核对同一对象的原始观测或可合并的直方图。", strings.ToUpper(q))
		}
	}
	return v
}

func (s *Service) Investigate(ctx context.Context, u *model.User, id uint64, window string) (*Investigation, error) {
	a, err := s.loadAlert(ctx, id)
	if err != nil {
		return nil, err
	}
	if _, err = s.dutyAccess(ctx, u, a.ProjectID); err != nil {
		return nil, err
	}
	v := describeInvestigation(a)
	now := s.now().UTC()
	if window == "" {
		window = "recent"
		if a.State == model.AlertStateClosed || a.State == model.AlertStateResolved {
			window = "trigger"
		}
	}
	end := now
	switch window {
	case "trigger":
		if !a.FiredAt.IsZero() && a.FiredAt.Add(10*time.Minute).Before(end) {
			end = a.FiredAt.Add(10 * time.Minute)
		}
	case "recent":
	default:
		return nil, apperrors.BadRequest("无效时间窗口")
	}
	v.Window = window
	start := end.Truncate(time.Minute).Add(-(plotMinutes - 1) * time.Minute)
	v.From, v.To = start.Unix(), end.Unix()
	if a.IncidentID != 0 {
		i, e := s.rules.Incident(ctx, a.ProjectID, a.IncidentID)
		if e != nil {
			return nil, dutyError(e)
		}
		if i.Impact != "" {
			v.Impact = i.Impact
		}
		if i.NextStep != "" {
			v.NextStep = i.NextStep
		}
	}
	valid := false
	if a.AgentID != 0 && a.ResourceID != "" {
		agent, e := s.agents.GetByID(ctx, a.AgentID)
		valid = e == nil && agent.ProjectID == a.ProjectID && agent.AgentUUID == a.ResourceID
	}
	readCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	primary := len(v.Series)
	series := append(v.Series, investigationComparisons(a)...)
	for j := range series {
		p := &series[j]
		if !valid {
			p.Status = "unbound"
			continue
		}
		// Do not combine different devices or containers into a single
		// target curve when a legacy rule has no reliable object selector.
		if needsSpecificTarget(p) {
			p.Status = "ambiguous"
			continue
		}
		p.Status = "no_data"
		seen := 0
		q := metricsvc.Query{ProjectID: a.ProjectID, AgentID: a.AgentID, Metric: p.Metric, From: start, To: end}
		err = s.metrics.svc.WalkAuthorizedSeries(readCtx, u, q, func(m *model.MetricSample) error {
			seen++
			if seen > 100000 {
				return errPlotLimit
			}
			if m.AgentID != a.AgentID || m.TS.Before(start) || m.TS.After(end) || math.IsNaN(m.Value) || math.IsInf(m.Value, 0) {
				return nil
			}
			if p.Label != "" && metricsvc.TargetValue(m.Tags, p.Label) != p.Target {
				// Legacy agents can report exactly one unlabelled host series.
				if p.Label != "cpu_id" || p.Target != "all" || strings.TrimSpace(m.Tags) != "" {
					return nil
				}
			}
			slot := int(m.TS.Sub(start) / time.Minute)
			if slot < 0 || slot >= len(p.Points) {
				return nil
			}
			pt := p.Points[slot]
			if pt == nil {
				pt = &PlotPoint{}
				p.Points[slot] = pt
			}
			if pt.Count == 0 || pt.Value < m.Value {
				pt.Unix = m.TS.Unix()
				pt.Value = m.Value
			}
			pt.Count++
			p.Status = "ok"
			return nil
		})
		if err != nil {
			p.Points = [plotMinutes]*PlotPoint{}
			p.Status = "error"
			if errors.Is(err, errPlotLimit) {
				p.Status = "limit"
			}
		}
	}
	v.Series = series[:primary:primary]
	// Keep null buckets for observed companions, but do not imply that a
	// plugin is configured when the entire window lacks that measurement.
	for _, p := range series[primary:] {
		if p.Status == "ok" {
			v.Comparisons = append(v.Comparisons, p)
		}
	}
	if valid && s.pluginData != nil {
		plans, e := s.pluginData.EdgePlans(readCtx, a.ProjectID, a.AgentID, a.ResourceID, start, end)
		if e != nil {
			v.EdgeUnavailable = true
		} else {
			v.EdgePlans = plans
		}
	}
	return v, nil
}

var errPlotLimit = errors.New("investigation series limit reached")
