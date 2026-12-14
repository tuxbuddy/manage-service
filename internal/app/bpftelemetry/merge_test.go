package bpftelemetry

import (
	"context"
	"encoding/json"
	"math"
	"sort"
	"testing"
	"time"

	plugindata "github.com/tuxbuddy/manage-service/internal/app/plugindata"
	"github.com/tuxbuddy/manage-service/internal/conf"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// histogramItemWithBuckets 构造指定桶集合的直方图条目（buckets 为 le→累计计数，
// 累计值不回退；节点侧只发累计计数 > 0 的桶）。
func histogramItemWithBuckets(t *testing.T, observedAt string, labels map[string]any,
	buckets map[float64]uint64,
) plugindata.TypedItem {
	t.Helper()
	les := make([]float64, 0, len(buckets))
	for le := range buckets {
		les = append(les, le)
	}
	sort.Float64s(les)
	rawBuckets := make([]any, 0, len(les))
	for _, le := range les {
		rawBuckets = append(rawBuckets, map[string]any{"le": le, "count": buckets[le]})
	}
	obj := map[string]any{
		"schema": "bpf-event/v1", "kind": "blockio.latency", "observed_at": observedAt,
		"unit": "microseconds", "buckets": rawBuckets, "resource_id": "res-node-1",
	}
	if labels != nil {
		obj["labels"] = labels
	}
	raw, err := json.Marshal(obj)
	if err != nil {
		t.Fatalf("marshal histogram: %v", err)
	}
	items := typedItemsOf(t, plugindata.DataTypeBPFHistogram, raw)
	if len(items) != 1 || !items[0].IsHistogram {
		t.Fatalf("histogram item = %+v", items)
	}
	return items[0]
}

// secondAgent 在同一项目下再建一个节点（跨节点合并用例）。
func secondAgent(t *testing.T, projectID uint64) uint64 {
	t.Helper()
	now := time.Now().UTC()
	agent := &model.Agent{AgentUUID: "uuid-bpf-2", ProjectID: projectID, Hostname: "node-bpf-2",
		IP: "10.0.0.10", Status: model.AgentStatusAllowed, AgentInstalled: true,
		RegisteredAt: now, LastSeenAt: now}
	if err := dao.NewAgentRepository().Create(context.Background(), agent); err != nil {
		t.Fatalf("create second agent: %v", err)
	}
	return agent.ID
}

// TestMergedQuantileNotAverageOfNodeQuantiles 判别性用例（issue #45 判据 1）：
// 构造两个节点的分位分布，使「合并后 P99」与「各节点 P99 的平均」显著不同；
// 实现若退化为对节点 P99 求平均，本用例必须失败。
func TestMergedQuantileNotAverageOfNodeQuantiles(t *testing.T) {
	agentA, admin := newBPFTestEnv(t)
	projectID := projectIDOf(t, agentA)
	agentB := secondAgent(t, projectID)
	svc := NewService()
	ctx := context.Background()
	now := time.Now().UTC()

	// 节点 A：全部 100 个样本落在 le=10 ⇒ P99_A = 10。
	// 节点 B：1 个样本 ≤10、99 个 ≤100 ⇒ P99_B = 100。
	// 合并分布：le=10 → 101、le=100 → 200（总量 200）⇒ P99_merged = 100。
	// 若退化为节点 P99 平均：(10 + 100) / 2 = 55 ≠ 100。
	payloadA := &plugindata.TypedPayload{
		Plugin: "ebpf_sensor", DataType: plugindata.DataTypeBPFHistogram,
		Items: []plugindata.TypedItem{
			histogramItemWithBuckets(t, rfc3339(now.Add(-2*time.Minute)),
				map[string]any{"pid": 1}, map[float64]uint64{10: 100}),
		},
	}
	payloadB := &plugindata.TypedPayload{
		Plugin: "ebpf_sensor", DataType: plugindata.DataTypeBPFHistogram,
		Items: []plugindata.TypedItem{
			histogramItemWithBuckets(t, rfc3339(now.Add(-time.Minute)),
				map[string]any{"pid": 2}, map[float64]uint64{10: 1, 100: 100}),
		},
	}
	if inserted, err := svc.IngestTyped(ctx, agentA, payloadA); err != nil || inserted != 1 {
		t.Fatalf("ingest A = %d err=%v", inserted, err)
	}
	if inserted, err := svc.IngestTyped(ctx, agentB, payloadB); err != nil || inserted != 1 {
		t.Fatalf("ingest B = %d err=%v", inserted, err)
	}

	dist, err := svc.QueryHistograms(ctx, admin, HistogramQuery{
		ProjectID: projectID, Kind: "blockio.latency",
		From: now.Add(-time.Hour), To: now.Add(time.Minute),
	})
	if err != nil || len(dist) != 1 {
		t.Fatalf("dist = %d err=%v", len(dist), err)
	}
	d := dist[0]
	if d.TotalCount != 200 {
		t.Fatalf("total = %d, want 200", d.TotalCount)
	}
	// 合并桶：le=10 → 101、le=100 → 200（先合桶再算分位）。
	if len(d.Buckets) != 2 || d.Buckets[0].LE != 10 || d.Buckets[0].Count != 101 ||
		d.Buckets[1].LE != 100 || d.Buckets[1].Count != 200 {
		t.Fatalf("merged buckets = %+v, want [{10 101} {100 200}]", d.Buckets)
	}
	// 判别：合并 P99 = 100，必须显著不同于「节点 P99 的平均」= 55。
	naiveAverage := (10.0 + 100.0) / 2
	if d.P99 == naiveAverage {
		t.Fatalf("P99 = %v equals naive node-P99 average —— 实现退化为对节点 P99 求平均",
			d.P99)
	}
	if d.P99 != 100 {
		t.Fatalf("P99 = %v, want 100（合并口径）", d.P99)
	}
	if d.P50 != 10 {
		t.Fatalf("P50 = %v, want 10", d.P50)
	}
}

// TestHistogramDenominatorMatchesIncludedSamples 截断口径一致性（issue #45
// 判据 2）：分母与分布必须来自同一批样本——窗口内样本多于上限时，分母等于
// **被纳入**样本的总量之和，且分布不含被丢弃样本的桶。
func TestHistogramDenominatorMatchesIncludedSamples(t *testing.T) {
	agentID, admin := newBPFTestEnv(t)
	old := histogramSampleCap
	histogramSampleCap = 2
	t.Cleanup(func() { histogramSampleCap = old })

	svc := NewService()
	ctx := context.Background()
	now := time.Now().UTC()
	base := now.Truncate(time.Minute).Add(-10 * time.Minute)
	// 三个批次（时间递增 ⇒ 摘要取「最新」两个）：
	//   老：le=10 计数 1（总量 1）
	//   中：le=10 计数 2、le=100 计数 5（总量 5）
	//   新：le=10 计数 3、le=100 计数 9（总量 9）
	payload := &plugindata.TypedPayload{
		Plugin: "ebpf_sensor", DataType: plugindata.DataTypeBPFHistogram,
		Items: []plugindata.TypedItem{
			histogramItemWithBuckets(t, rfc3339(base),
				map[string]any{"pid": 1}, map[float64]uint64{10: 1}),
			histogramItemWithBuckets(t, rfc3339(base.Add(2*time.Minute)),
				map[string]any{"pid": 2}, map[float64]uint64{10: 2, 100: 5}),
			histogramItemWithBuckets(t, rfc3339(base.Add(4*time.Minute)),
				map[string]any{"pid": 3}, map[float64]uint64{10: 3, 100: 9}),
		},
	}
	if inserted, err := svc.IngestTyped(ctx, agentID, payload); err != nil || inserted != 3 {
		t.Fatalf("ingest = %d err=%v", inserted, err)
	}
	dist, err := svc.QueryHistograms(ctx, admin, HistogramQuery{
		ProjectID: projectIDOf(t, agentID), Kind: "blockio.latency",
		From: now.Add(-time.Hour), To: now.Add(time.Minute),
	})
	if err != nil || len(dist) != 1 {
		t.Fatalf("dist = %d err=%v", len(dist), err)
	}
	d := dist[0]
	// 只纳入最新两个批次：分母 = 5 + 9 = 14（不是三个批次的 15）。
	if d.SampleCount != 2 {
		t.Fatalf("sample count = %d, want 2（上限截断）", d.SampleCount)
	}
	if d.TotalCount != 14 {
		t.Fatalf("total = %d, want 14（分母只含被纳入样本）", d.TotalCount)
	}
	// 分布只含被纳入的两个批次：le=10 → 2+3 = 5、le=100 → 5+9 = 14。
	if len(d.Buckets) != 2 || d.Buckets[0].Count != 5 || d.Buckets[1].Count != 14 {
		t.Fatalf("merged buckets = %+v, want [{10 5} {100 14}]", d.Buckets)
	}
	// 截断必须被标注出来（消费方据此判断覆盖度）。
	if !d.Truncated {
		t.Fatal("truncated = false, want true（窗口样本数 > 纳入上限）")
	}
}

// TestMergeCarriesForwardSparseTail 稀疏尾桶结转（issue #46）：节点侧只发
// 非空桶，不同批次的 le 集合天然不同；按精确 le 求和会丢掉「提前终止」批次
// 在更大 le 上的贡献，合并曲线非单调、分母对不上。
func TestMergeCarriesForwardSparseTail(t *testing.T) {
	agentID, admin := newBPFTestEnv(t)
	svc := NewService()
	ctx := context.Background()
	now := time.Now().UTC()
	base := now.Truncate(time.Minute).Add(-10 * time.Minute)
	// 批次 1：最大样本只到 le=10（总量 5）⇒ 不发 le=100。
	// 批次 2：le=100（总量 10）。
	payload := &plugindata.TypedPayload{
		Plugin: "ebpf_sensor", DataType: plugindata.DataTypeBPFHistogram,
		Items: []plugindata.TypedItem{
			histogramItemWithBuckets(t, rfc3339(base),
				map[string]any{"pid": 1}, map[float64]uint64{10: 5}),
			histogramItemWithBuckets(t, rfc3339(base.Add(time.Minute)),
				map[string]any{"pid": 2}, map[float64]uint64{100: 10}),
		},
	}
	if inserted, err := svc.IngestTyped(ctx, agentID, payload); err != nil || inserted != 2 {
		t.Fatalf("ingest = %d err=%v", inserted, err)
	}
	dist, err := svc.QueryHistograms(ctx, admin, HistogramQuery{
		ProjectID: projectIDOf(t, agentID), Kind: "blockio.latency",
		From: now.Add(-time.Hour), To: now.Add(time.Minute),
	})
	if err != nil || len(dist) != 1 {
		t.Fatalf("dist = %d err=%v", len(dist), err)
	}
	d := dist[0]
	if d.TotalCount != 15 {
		t.Fatalf("total = %d, want 15", d.TotalCount)
	}
	// 结转后：le=10 → 5、le=100 → 5（批次 1 结转）+ 10 = 15。
	if len(d.Buckets) != 2 || d.Buckets[0].LE != 10 || d.Buckets[0].Count != 5 ||
		d.Buckets[1].LE != 100 || d.Buckets[1].Count != 15 {
		t.Fatalf("merged buckets = %+v, want [{10 5} {100 15}]（高位缺失的贡献必须结转回来）",
			d.Buckets)
	}
	// 累计曲线必须单调（累计直方图的硬约束）。
	for i := 1; i < len(d.Buckets); i++ {
		if d.Buckets[i].Count < d.Buckets[i-1].Count {
			t.Fatalf("合并累计曲线非单调：%+v", d.Buckets)
		}
	}
	// 最高桶的计数必须等于分母。
	if last := d.Buckets[len(d.Buckets)-1].Count; last != d.TotalCount {
		t.Fatalf("最高桶计数 = %d, want = 分母 %d", last, d.TotalCount)
	}
}

// TestMergeRejectsInconsistentBucketBoundaries 桶边界不一致显式拒绝（issue #46
// 判据 1）：上报的总量与桶集合不自洽时，不得静默产出分位。
func TestMergeRejectsInconsistentBucketBoundaries(t *testing.T) {
	agentID, admin := newBPFTestEnv(t)
	svc := NewService()
	ctx := context.Background()
	now := time.Now().UTC()
	// 桶只有 le=10 计数 10，但显式上报 count=99 ⇒ 桶集合没覆盖声明的样本数。
	item := histogramItemWithBuckets(t, rfc3339(now.Add(-time.Minute)),
		map[string]any{"pid": 1}, map[float64]uint64{10: 10})
	item.Summaries.Count = 99
	payload := &plugindata.TypedPayload{
		Plugin: "ebpf_sensor", DataType: plugindata.DataTypeBPFHistogram,
		Items: []plugindata.TypedItem{item},
	}
	if inserted, err := svc.IngestTyped(ctx, agentID, payload); err != nil || inserted != 1 {
		t.Fatalf("ingest = %d err=%v", inserted, err)
	}
	_, err := svc.QueryHistograms(ctx, admin, HistogramQuery{
		ProjectID: projectIDOf(t, agentID), Kind: "blockio.latency",
		From: now.Add(-time.Hour), To: now.Add(time.Minute),
	})
	if err == nil {
		t.Fatal("桶边界与总量不一致时必须报错，不得静默产出分位")
	}
}

// TestMergeSampleCDFsCarryForward 纯函数口径：结转、单调性、与总量的一致性。
func TestMergeSampleCDFsCarryForward(t *testing.T) {
	samples := []*sampleCDF{
		newSampleCDF(1, 7, "blockio.latency", 5, map[float64]uint64{10: 5}),
		newSampleCDF(2, 8, "blockio.latency", 10, map[float64]uint64{100: 10}),
	}
	merged, union, err := mergeSampleCDFs(samples)
	if err != nil {
		t.Fatalf("merge: %v", err)
	}
	if len(union) != 2 || union[0] != 10 || union[1] != 100 {
		t.Fatalf("union = %v, want [10 100]", union)
	}
	if merged[10] != 5 || merged[100] != 15 {
		t.Fatalf("merged = %v, want {10:5 100:15}", merged)
	}
	// 桶边界与总量不自洽 ⇒ 显式拒绝。
	bad := []*sampleCDF{newSampleCDF(3, 9, "blockio.latency", 99, map[float64]uint64{10: 10})}
	if _, _, err := mergeSampleCDFs(bad); err == nil {
		t.Fatal("总量与桶集合不一致时必须报错")
	}
}

// TestCapSamplesToBucketRows 桶行上限收缩摘要集时保留最新的批次。
func TestCapSamplesToBucketRows(t *testing.T) {
	samples := []*model.BPFHistogramSample{
		{ID: 1, ObservedAt: time.Now().UTC(), BucketCount: 10},
		{ID: 2, ObservedAt: time.Now().UTC().Add(-time.Minute), BucketCount: 10},
		{ID: 3, ObservedAt: time.Now().UTC().Add(-2 * time.Minute), BucketCount: 10},
	}
	got := capSamplesToBucketRows(samples, 20)
	if len(got) != 2 || got[0].ID != 1 || got[1].ID != 2 {
		t.Fatalf("capped = %+v, want 前两个（最新）", got)
	}
	if len(capSamplesToBucketRows(samples, 1000)) != 3 {
		t.Fatal("桶行上限充足时不应收缩")
	}
}

// TestQuantilesMonotonicInput 分位计算要求输入为单调累计分布。
func TestQuantilesMonotonicInput(t *testing.T) {
	buckets := []BucketPoint{{LE: 10, Count: 5}, {LE: 100, Count: 15}}
	p50, p95, p99 := quantiles(buckets, 15)
	if p50 != 100 || p95 != 100 || p99 != 100 {
		t.Fatalf("quantiles = %v/%v/%v, want 100/100/100", p50, p95, p99)
	}
	if math.Abs(p50-100) > 1e-9 {
		t.Fatalf("p50 = %v", p50)
	}
	_ = conf.GlobalConfig
}

// TestMergeSkipsSampleWithoutBuckets 无桶样本不进入分母也不进入分布：摄取时
// 摘要与桶是两次写入，中途失败会留下「有总量、无桶」的摘要——若把它的总量算进
// 分母却不进分布，分母就会高于分布实际覆盖的样本数，分位随之失真。
func TestMergeSkipsSampleWithoutBuckets(t *testing.T) {
	agentID, admin := newBPFTestEnv(t)
	svc := NewService()
	ctx := context.Background()
	now := time.Now().UTC()
	payload := &plugindata.TypedPayload{
		Plugin: "ebpf_sensor", DataType: plugindata.DataTypeBPFHistogram,
		Items: []plugindata.TypedItem{
			histogramItemWithBuckets(t, rfc3339(now.Add(-2*time.Minute)),
				map[string]any{"pid": 1}, map[float64]uint64{10: 5}),
		},
	}
	if inserted, err := svc.IngestTyped(ctx, agentID, payload); err != nil || inserted != 1 {
		t.Fatalf("ingest = %d err=%v", inserted, err)
	}
	// 直接插一行有总量、无桶的摘要（模拟摄取中途失败）。
	repo := dao.NewBPFTelemetryRepository()
	row := &model.BPFHistogramSample{
		EventID: "evt-no-buckets", AgentID: agentID, ResourceID: "res-node-1",
		Kind: "blockio.latency", Unit: "microseconds",
		TotalCount: 100, ObservedAt: now.Add(-time.Minute), IngestedAt: now,
	}
	if _, err := repo.InsertHistogramSample(ctx, row); err != nil {
		t.Fatalf("insert bucketless sample: %v", err)
	}
	dist, err := svc.QueryHistograms(ctx, admin, HistogramQuery{
		ProjectID: projectIDOf(t, agentID), Kind: "blockio.latency",
		From: now.Add(-time.Hour), To: now.Add(time.Minute),
	})
	if err != nil || len(dist) != 1 {
		t.Fatalf("dist = %d err=%v", len(dist), err)
	}
	d := dist[0]
	if d.TotalCount != 5 {
		t.Fatalf("total = %d, want 5（无桶样本不得计入分母）", d.TotalCount)
	}
	if len(d.Buckets) != 1 || d.Buckets[0].LE != 10 || d.Buckets[0].Count != 5 {
		t.Fatalf("buckets = %+v, want [{10 5}]", d.Buckets)
	}
}
