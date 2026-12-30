// Package verify 实现修复效果验证任务（issue #31，闭环第 8 阶段「验证」）：
// 绑定「验证窗口 + 对比指标集」，修复完成后自动复采对比，产出结构化
// Evidence（前后指标摘要 + 逐指标 delta 判定），回填诊断链供 AI 效果确认
// （与 TuxBuddy#16「修复后复采指标验证」闭环一致）。
//
// 窗口与耗时（issue #117 定案）：
//   - 基线窗 [baseline_at-window, baseline_at)（半开），任务创建后首轮 worker
//     立即采样；基线窗完全无样本时保持 pending 等节点上报。
//   - verify_at = baseline_at + verify_after，是「验证窗起点锚」；验证窗 =
//     [verify_at, verify_at+window)（半开）。判定发生在窗口完整走完之后，
//     默认参数下任务总耗时 ≈ verify_after(300s) + verify_window(600s) =
//     15 分钟；worker 迟到/重启/重试不改变采样范围（锚定完整后窗）。
//   - 后窗不复用基线样本、边界点只归属一个窗口（底层查询闭区间 + 秒粒度
//     样本，查询终点减 1s 落实半开）；到期后窗内无样本判 inconclusive
//     （与「采样期未满」「查询失败」区分，后者分别等待下一窗/下一轮）。
//   - 存量在途任务兼容：verify_at 存值口径未变，旧行由 worker 按「起点锚 +
//     窗长」解释，自动等待锚定后窗走完，无需数据迁移。
//
// 与 incident case（ai-service）的关联仅存 case_ref 字符串（跨仓不建外键）。
package verify

import (
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"

	metricsvc "github.com/tuxbuddy/manage-service/internal/app/metric"
)

// Selector 对比指标选择器：从 metric / bpf 查询面取一个聚合值。
type Selector struct {
	// Source 查询面："metric"（节点指标）| "bpf"（eBPF 直方图分位数）。
	Source string `json:"source"`
	// Name 指标名（metric）或直方图 kind（bpf）。
	Name string `json:"name"`
	// Agg 聚合方式：avg/max/min/p50/p95/p99。
	// bpf 面只提供分位数（p50/p95/p99），avg/max/min 仅 metric 面可用。
	Agg         string `json:"agg"`
	TargetLabel string `json:"target_label,omitempty"`
	TargetValue string `json:"target_value,omitempty"`
}

// Key 选择器唯一键（阈值按此引用）：source:name[:target_label=target_value]:agg。
func (s Selector) Key() string {
	key := s.Source + ":" + s.Name
	if s.TargetLabel != "" {
		key += ":" + s.TargetLabel + "=" + s.TargetValue
	}
	return key + ":" + s.Agg
}

// bpfAggs bpf 查询面可用的聚合（只有分位数口径）。
var bpfAggs = map[string]bool{"p50": true, "p95": true, "p99": true}

var validAggs = map[string]bool{
	"avg": true, "max": true, "min": true, "p50": true, "p95": true, "p99": true,
}

// Validate 校验选择器形态（创建时 fail-fast，避免跑到窗口才发现配置错）。
func (s Selector) Validate() error {
	switch s.Source {
	case "metric", "bpf":
	default:
		return fmt.Errorf("selector source must be metric or bpf, got %q", s.Source)
	}
	if s.Name == "" || strings.TrimSpace(s.Name) != s.Name || strings.Contains(s.Name, "=") {
		return fmt.Errorf("selector name is required")
	}
	if s.TargetLabel != "" || s.TargetValue != "" {
		if s.Source != "metric" || !metricsvc.SupportedLabel(s.TargetLabel) || !metricsvc.ValidTarget(s.TargetValue) {
			return fmt.Errorf("metric selector requires a supported target_label and an exact target_value")
		}
	}
	if required := metricsvc.DefaultLabel(s.Name); s.Source == "metric" && required != "" && s.TargetLabel != required {
		return fmt.Errorf("%s requires an exact %s", s.Name, required)
	}
	if !validAggs[s.Agg] {
		return fmt.Errorf("selector agg must be avg/max/min/p50/p95/p99, got %q", s.Agg)
	}
	if s.Source == "bpf" && !bpfAggs[s.Agg] {
		return fmt.Errorf("bpf selector only supports p50/p95/p99, got %q", s.Agg)
	}
	return nil
}

// Threshold 单指标阈值：修复后相对修复前的改善要求。
type Threshold struct {
	// Selector 引用 Selector.Key()。
	Selector string `json:"selector"`
	// Direction "decrease"（指标应下降，如延迟）| "increase"（指标应上升，如吞吐）。
	Direction string `json:"direction"`
	// MinPct 最小改善百分比（如 20 = 变化 ≥20% 才算达标）。
	MinPct float64 `json:"min_pct"`
}

// Validate 校验阈值形态。
func (t Threshold) Validate() error {
	if t.Selector == "" {
		return fmt.Errorf("threshold selector is required")
	}
	switch t.Direction {
	case "decrease", "increase":
	default:
		return fmt.Errorf("threshold direction must be decrease or increase, got %q", t.Direction)
	}
	if math.IsNaN(t.MinPct) || t.MinPct <= 0 || t.MinPct > 100 {
		return fmt.Errorf("threshold min_pct must be in (0, 100], got %v", t.MinPct)
	}
	return nil
}

// Summary 单指标单窗口的聚合摘要（证据的最小单元）。
type Summary struct {
	Incomplete bool    `json:"incomplete,omitempty"`
	FirstUnix  int64   `json:"first_unix,omitempty"`
	LastUnix   int64   `json:"last_unix,omitempty"`
	Count      int     `json:"count"`
	Avg        float64 `json:"avg"`
	Min        float64 `json:"min"`
	Max        float64 `json:"max"`
	P50        float64 `json:"p50"`
	P95        float64 `json:"p95"`
	P99        float64 `json:"p99"`
}

// Value 按聚合名取值；不支持的聚合返回 ok=false。
func (s Summary) Value(agg string) (float64, bool) {
	switch agg {
	case "avg":
		return s.Avg, true
	case "max":
		return s.Max, true
	case "min":
		return s.Min, true
	case "p50":
		return s.P50, true
	case "p95":
		return s.P95, true
	case "p99":
		return s.P99, true
	default:
		return 0, false
	}
}

// summarize 计算样本序列的聚合摘要（分位数用最近秩法，与查询面口径一致）。
func summarize(values []float64) Summary {
	if len(values) == 0 {
		return Summary{}
	}
	sorted := append([]float64(nil), values...)
	sort.Float64s(sorted)
	sum := 0.0
	for _, v := range sorted {
		sum += v
	}
	mean := sum / float64(len(sorted))
	// 只有有限样本累加溢出时才缩放。普通窗口保持以往的计算精度。
	if math.IsInf(sum, 0) {
		scale := math.Max(math.Abs(sorted[0]), math.Abs(sorted[len(sorted)-1]))
		sum = 0
		for _, v := range sorted {
			sum += v / scale
		}
		mean = sum / float64(len(sorted)) * scale
	}
	return Summary{
		Count: len(sorted),
		Avg:   mean,
		Min:   sorted[0],
		Max:   sorted[len(sorted)-1],
		P50:   percentile(sorted, 0.50),
		P95:   percentile(sorted, 0.95),
		P99:   percentile(sorted, 0.99),
	}
}

// percentile 最近秩分位数（q ∈ [0,1]）。
func percentile(sorted []float64, q float64) float64 {
	if len(sorted) == 0 {
		return 0
	}
	idx := int(math.Ceil(q*float64(len(sorted)))) - 1
	if idx < 0 {
		idx = 0
	}
	if idx >= len(sorted) {
		idx = len(sorted) - 1
	}
	return sorted[idx]
}

// 单指标判定结果（Evidence.Metrics 元素）。
const (
	VerdictPass         = "pass"
	VerdictFail         = "fail"
	VerdictInconclusive = "inconclusive"
)

// MetricEvidence 单指标的前后对比与判定。
type MetricEvidence struct {
	TargetLabel string  `json:"target_label,omitempty"`
	TargetValue string  `json:"target_value,omitempty"`
	Selector    string  `json:"selector"`
	Before      Summary `json:"before"`
	After       Summary `json:"after"`
	// DeltaBasis 标记按绝对值归一化的负基线。旧证据缺少此标记，不能静默重判。
	DeltaBasis string `json:"delta_basis,omitempty"`
	// DeltaPct 按期望方向计算改善幅度，分母为 |before|。正数表示向目标靠近。
	// 证据不足时为 0，调用方须先检查 verdict。
	DeltaPct  float64 `json:"delta_pct"`
	Threshold float64 `json:"threshold"`
	Direction string  `json:"direction"`
	// Verdict pass / fail / inconclusive（数据缺失或 before=0 无法算百分比）。
	Verdict string `json:"verdict"`
	Reason  string `json:"reason,omitempty"`
}

// Window 实际采样窗口（issue #117 验收：证据记录实际采样范围）。
// 语义为半开区间 [From, To)——To 时刻的样本不属于本窗口。
type Window struct {
	From time.Time `json:"from"`
	To   time.Time `json:"to"`
}

// Evidence 结构化验证证据（判据 2：验证结论 100% 引用 evidence_id）。
type Evidence struct {
	EvidenceID  string    `json:"evidence_id"`
	GeneratedAt time.Time `json:"generated_at"`
	// Verdict 总判定：succeeded / failed / inconclusive。
	Verdict string `json:"verdict"`
	// BaselineWindow / VerifyWindow 实际采样范围（半开 [From, To)）：
	// 后窗不复用基线样本、边界点只归属一个窗口（issue #117）。样本量在
	// 各 Summary.Count。
	BaselineWindow Window           `json:"baseline_window"`
	VerifyWindow   Window           `json:"verify_window"`
	Metrics        []MetricEvidence `json:"metrics"`
}

// 总判定值（与 model.VerifyStatus* 同名）。
const (
	VerdictSucceeded     = "succeeded"
	VerdictFailed        = "failed"
	VerdictInconclusive2 = "inconclusive" //nolint:revive // 与 VerdictInconclusive 区分：总判定 vs 单指标
)

const absoluteBaseline = "absolute_baseline"

func improvement(before, after float64, direction string) (float64, bool) {
	// 负基线不能直接作分母，否则恶化会变成正改善。极端异号值可能
	// 在相减时上溢，即使归一化后的改善幅度仍完全可表示。
	scale := math.Abs(before)
	change := after - before
	if math.IsInf(change, 0) {
		change = after/scale - before/scale
	} else {
		change /= scale
	}
	pct := change * 100
	if direction == "decrease" {
		pct = -pct
	}
	if math.IsNaN(pct) || math.IsInf(pct, 0) {
		return 0, false
	}
	if pct == 0 {
		return 0, true
	}
	return pct, true
}

// Evaluate 逐阈值判定并汇总总判定。
//
// 汇总规则（判定优先级）：
//  1. 任一指标明确 fail ⇒ failed（确定性失败压过数据缺失）；
//  2. 否则任一指标 inconclusive ⇒ inconclusive（数据缺失无法下结论）；
//  3. 否则全部 pass ⇒ succeeded。
//
// 空判据、无效判据、任一窗口覆盖不足、基线为零或幅度超出数值范围时不能判定达标。
func Evaluate(evidenceID string, generatedAt time.Time,
	thresholds []Threshold, before, after map[string]Summary,
) Evidence {
	ev := Evidence{
		EvidenceID:  evidenceID,
		GeneratedAt: generatedAt,
		Metrics:     make([]MetricEvidence, 0, len(thresholds)),
	}
	anyFail, anyInconclusive := false, len(thresholds) == 0
	for _, t := range thresholds {
		me := MetricEvidence{
			Selector: t.Selector, Threshold: t.MinPct, Direction: t.Direction,
		}
		b, okB := before[t.Selector]
		a, okA := after[t.Selector]
		me.Before, me.After = b, a
		switch {
		case t.Validate() != nil:
			me.Verdict = VerdictInconclusive
			me.Reason = "invalid threshold"
			if math.IsNaN(me.Threshold) || math.IsInf(me.Threshold, 0) {
				me.Threshold = 0
			}
			anyInconclusive = true
		case !okB || b.Count <= 0:
			me.Verdict = VerdictInconclusive
			// 分侧原因（issue #117：到期缺数据要能区分缺在哪一侧）。
			me.Reason = "no samples in baseline window"
			anyInconclusive = true
		case !okA || a.Count <= 0:
			me.Verdict = VerdictInconclusive
			me.Reason = "no samples in verify window"
			anyInconclusive = true
		case b.Incomplete || a.Incomplete:
			me.Verdict = VerdictInconclusive
			me.Reason = "target samples do not cover both halves of the baseline window"
			if !b.Incomplete {
				me.Reason = "target samples do not cover both halves of the verify window"
			}
			anyInconclusive = true
		default:
			bv, ok1 := b.Value(aggOf(t.Selector))
			av, ok2 := a.Value(aggOf(t.Selector))
			if !ok1 || !ok2 || bv == 0 {
				me.Verdict = VerdictInconclusive
				me.Reason = "baseline value is zero or agg unsupported"
				anyInconclusive = true
				break
			}
			if bv < 0 {
				me.DeltaBasis = absoluteBaseline
			}
			delta, valid := improvement(bv, av, t.Direction)
			if !valid {
				me.Verdict = VerdictInconclusive
				me.Reason = "relative improvement out of range"
				anyInconclusive = true
				break
			}
			me.DeltaPct = delta
			if me.DeltaPct >= t.MinPct {
				me.Verdict = VerdictPass
			} else {
				me.Verdict = VerdictFail
				me.Reason = fmt.Sprintf("improvement %.2f%% < required %.2f%%",
					me.DeltaPct, t.MinPct)
				anyFail = true
			}
		}
		ev.Metrics = append(ev.Metrics, me)
	}
	switch {
	case anyFail:
		ev.Verdict = VerdictFailed
	case anyInconclusive:
		ev.Verdict = VerdictInconclusive
	default:
		ev.Verdict = VerdictSucceeded
	}
	return ev
}

// aggOf 从 selector key（source:name:agg）解析聚合名：取最后一段，
// 兼容 name 含 ":" 的历史键（agg 恒为末段）。
func aggOf(key string) string {
	idx := strings.LastIndex(key, ":")
	if idx < 0 || idx == len(key)-1 {
		return ""
	}
	return key[idx+1:]
}

// NewEvidenceID 生成证据引用 id（判据 2：结论可回溯到唯一证据）。
func NewEvidenceID(taskID uint64, now time.Time) string {
	return fmt.Sprintf("ev-%d-%d", taskID, now.UnixNano())
}

// marshalJSON / 解析辅助（列存 text，视图层解析）。
func marshalJSON(v any) string {
	raw, err := json.Marshal(v)
	if err != nil {
		return ""
	}
	return string(raw)
}
