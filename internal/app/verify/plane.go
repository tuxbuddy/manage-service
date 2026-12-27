package verify

import (
	"context"
	"slices"
	"strings"
	"time"

	bpftelemetry "github.com/tuxbuddy/manage-service/internal/app/bpftelemetry"
	metricsvc "github.com/tuxbuddy/manage-service/internal/app/metric"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// Plane 指标查询面（issue #31：复用 bpf/metric 查询面，测试注入假面）。
//
// Aggregate 返回 [from, to] 窗口内选择器的聚合摘要；ok=false 表示窗口内
// 无样本（调用方按「数据缺失 → inconclusive」处理，不臆造数值）。
type Plane interface {
	Aggregate(ctx context.Context, projectID, agentID uint64,
		sel Selector, from, to time.Time) (Summary, bool, error)
}

// DefaultPlane 真实查询面：metric 走指标服务，bpf 走 eBPF 直方图分位数。
type DefaultPlane struct {
	metric *metricsvc.Service
	bpf    *bpftelemetry.Service
}

// NewDefaultPlane 构造真实查询面（进程内复用服务单例形态）。
func NewDefaultPlane() *DefaultPlane {
	return &DefaultPlane{metric: metricsvc.NewService(), bpf: bpftelemetry.NewService()}
}

// Aggregate 实现 Plane。
func (p *DefaultPlane) Aggregate(ctx context.Context, projectID, agentID uint64,
	sel Selector, from, to time.Time,
) (Summary, bool, error) {
	if from.After(to) {
		return Summary{}, false, nil
	}
	switch sel.Source {
	case "metric":
		return p.aggregateMetric(ctx, projectID, agentID, sel, from, to)
	case "bpf":
		return p.aggregateBPF(ctx, agentID, sel, from, to)
	default:
		return Summary{}, false, nil
	}
}

// aggregateMetric 指标面：拉样本后本地聚合（窗口内样本量有限，口径可控）。
func (p *DefaultPlane) aggregateMetric(ctx context.Context, projectID, agentID uint64,
	sel Selector, from, to time.Time,
) (Summary, bool, error) {
	// 系统身份查询：验证 worker 无登录用户，指标面按项目/节点取数不涉权。
	system := &model.User{ID: 0, Username: "verify-worker", IsSuperAdmin: true}
	if sel.Validate() != nil {
		return Summary{}, false, nil
	} // pre-upgrade unscoped container task
	var values []float64
	var first, last time.Time
	// Both readers order one agent's series by timestamp. Limit the dedup
	// index to one timestamp, including across page boundaries. Other tag
	// sets and genuinely different values at the same time remain samples.
	type point struct {
		tags  string
		value float64
	}
	seen := make(map[point]struct{})
	err := p.metric.WalkAuthorizedSeries(ctx, system, metricsvc.Query{
		ProjectID: projectID, AgentID: agentID, Metric: sel.Name, From: from, To: to,
	}, func(row *model.MetricSample) error {
		if sel.TargetLabel != "" && metricsvc.TargetValue(row.Tags, sel.TargetLabel) != sel.TargetValue {
			return nil
		}
		if !row.TS.Equal(last) {
			clear(seen)
		}
		key := point{tags: orderedTags(row.Tags), value: row.Value}
		if _, exists := seen[key]; exists {
			return nil
		}
		seen[key] = struct{}{}
		if len(values) == 0 {
			first = row.TS
		}
		last = row.TS
		values = append(values, row.Value)
		return nil
	})
	if err != nil || len(values) == 0 {
		return Summary{}, false, err
	}
	summary := summarize(values)
	if sel.TargetLabel != "" {
		// A single early reading followed by a disappeared container cannot pass.
		middle := from.Add(to.Add(time.Millisecond).Sub(from) / 2)
		summary.FirstUnix, summary.LastUnix = first.Unix(), last.Unix()
		summary.Incomplete = !first.Before(middle) || last.Before(middle)
	}
	return summary, true, nil
}

// encodeTags serializes a map as comma-separated pairs and escapes commas
// in values. Retries may enumerate the same set in a different order.
func orderedTags(tags string) string {
	if !strings.Contains(tags, ",") {
		return tags
	}
	parts := strings.Split(tags, ",")
	slices.Sort(parts)
	return strings.Join(parts, ",")
}

// aggregateBPF eBPF 面：整窗单片分位数（slices=1），SampleCount=0 视为无数据。
func (p *DefaultPlane) aggregateBPF(ctx context.Context, agentID uint64,
	sel Selector, from, to time.Time,
) (Summary, bool, error) {
	series, err := p.bpf.AgentQuantileSeries(ctx, []uint64{agentID}, sel.Name, from, to, 1)
	if err != nil {
		return Summary{}, false, err
	}
	if len(series) == 0 || len(series[0].Slices) == 0 {
		return Summary{}, false, nil
	}
	slice := series[0].Slices[0]
	if slice.SampleCount == 0 {
		return Summary{}, false, nil
	}
	return Summary{
		Count: int(slice.TotalCount),
		P50:   slice.P50, P95: slice.P95, P99: slice.P99,
		// avg/min/max 不在分位数口径内；bpf 选择器仅允许 p50/p95/p99。
	}, true, nil
}

// FuncPlane 函数适配器：测试注入桩实现（按窗口/选择器返回预设值）。
type FuncPlane func(ctx context.Context, projectID, agentID uint64,
	sel Selector, from, to time.Time) (Summary, bool, error)

// Aggregate 实现 Plane。
func (f FuncPlane) Aggregate(ctx context.Context, projectID, agentID uint64,
	sel Selector, from, to time.Time,
) (Summary, bool, error) {
	return f(ctx, projectID, agentID, sel, from, to)
}
