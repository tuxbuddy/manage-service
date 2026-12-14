package bpftelemetry

import (
	"fmt"
	"sort"
)

// merge.go 直方图跨节点合并口径（issue #45 / #46）。
//
// 背景（#46 的根因）：节点侧只发「累计计数 > 0」的桶
// （manage-agent plugins/ebpf-sensor/internal/histolog/histolog.go 的
// HistogramMap：slot 自身计数为 0 就跳过），因此**不同批次的 le 集合天然
// 不同**——一个批次若最大样本只到 le=4，它就不会发 le=8/16/…。
//
// 按精确 le 求和（merged[le] += count）会把「提前终止」的批次在更大 le 上的
// 贡献丢掉，合并出的累计曲线**非单调**（le=4 计数 14 > le=8 计数 6），
// 分位（取累计达标的第一个桶上界）随之失真——这正是「看起来合并成功、实则
// 错并且不报错」的场景。
//
// 累计直方图的语义是 count(le) = ≤ le 的样本数，所以某个批次在它未发出的更大
// le 上，累计计数等于它的**总量**（全部样本都 ≤ 它的最大 le）。据此做「向前
// 结转」（carry-forward）后再相加，合并结果既单调，又与分母（Σ Total）严格
// 一致——与节点侧 HistogramSummaryOf 的口径同源。

// sampleCDF 是一个批次（样本）的累计直方图。
type sampleCDF struct {
	SampleID uint64
	AgentID  uint64
	Kind     string
	Total    uint64
	les      []float64 // 已发桶上界（升序）
	counts   []uint64  // 与 les 对应的累计计数
}

// newSampleCDF 由样本的桶行与总量构造累计分布。
func newSampleCDF(sampleID, agentID uint64, kind string, total uint64,
	buckets map[float64]uint64,
) *sampleCDF {
	les := make([]float64, 0, len(buckets))
	for le := range buckets {
		les = append(les, le)
	}
	sort.Float64s(les)
	counts := make([]uint64, 0, len(les))
	for _, le := range les {
		counts = append(counts, buckets[le])
	}
	return &sampleCDF{
		SampleID: sampleID, AgentID: agentID, Kind: kind, Total: total,
		les: les, counts: counts,
	}
}

// countAt 返回该样本在 le 处的累计计数（≤ le 的样本数）：
//   - le 命中已发桶 → 取该桶计数；
//   - le 落在两个已发桶之间 → 取前一个桶的计数（结转）；
//   - le 小于最小已发桶 → 0（该样本没有 ≤ le 的样本）。
func (s *sampleCDF) countAt(le float64) uint64 {
	idx := sort.SearchFloat64s(s.les, le)
	if idx < len(s.les) && s.les[idx] == le {
		return s.counts[idx]
	}
	if idx == 0 {
		return 0
	}
	return s.counts[idx-1]
}

// maxLE 返回样本发出的最大桶上界；无桶时返回 0。
func (s *sampleCDF) maxLE() float64 {
	if len(s.les) == 0 {
		return 0
	}
	return s.les[len(s.les)-1]
}

// mergeSampleCDFs 把若干批次的累计直方图合并到共同的 le 集合上（精确口径）。
//
// 返回：合并后的累计分布、合并使用的 le 集合（升序）、以及不一致时的错误。
// 校验：样本在自身最大 le 处的累计计数必须等于它的总量——不等说明该样本的
// 桶集合没覆盖它声明的样本数（桶边界与上报不一致），此时**显式拒绝合并**
// 而不是静默产出错误分位（#46 判据 1）。
func mergeSampleCDFs(samples []*sampleCDF) (map[float64]uint64, []float64, error) {
	unionSet := map[float64]bool{}
	for _, s := range samples {
		if len(s.les) == 0 {
			continue
		}
		if got := s.countAt(s.maxLE()); got != s.Total {
			return nil, nil, fmt.Errorf(
				"直方图桶边界与上报总量不一致：agent=%d kind=%s sample=%d 最大桶 le=%g 计数=%d，总量=%d（缺 le=%g 的桶）",
				s.AgentID, s.Kind, s.SampleID, s.maxLE(), got, s.Total, s.maxLE())
		}
		for _, le := range s.les {
			unionSet[le] = true
		}
	}
	union := make([]float64, 0, len(unionSet))
	for le := range unionSet {
		union = append(union, le)
	}
	sort.Float64s(union)
	merged := make(map[float64]uint64, len(union))
	for _, le := range union {
		var sum uint64
		for _, s := range samples {
			sum += s.countAt(le)
		}
		merged[le] = sum
	}
	return merged, union, nil
}

// rollupCDF 是一个节点在一个 kind 上的 rollup 累计分布（跨时间桶聚合后）。
type rollupCDF struct {
	AgentID uint64
	Kind    string
	les     []float64
	counts  []uint64 // 与 les 对应：该 le 上的聚合计数
	ended   []uint64 // 与 les 对应：在该 le 处终止的批次总量之和
	total   uint64   // 总量行（LE = RollupTotalLE）之和
}

// newRollupCDF 由 rollup 行构造节点级累计分布。
func newRollupCDF(agentID uint64, kind string) *rollupCDF {
	return &rollupCDF{AgentID: agentID, Kind: kind}
}

// add 累加一行 rollup（le 升序维护）。
func (r *rollupCDF) add(le float64, count, terminated uint64) {
	idx := sort.SearchFloat64s(r.les, le)
	if idx < len(r.les) && r.les[idx] == le {
		r.counts[idx] += count
		r.ended[idx] += terminated
		return
	}
	r.les = append(r.les, 0)
	r.counts = append(r.counts, 0)
	r.ended = append(r.ended, 0)
	copy(r.les[idx+1:], r.les[idx:])
	copy(r.counts[idx+1:], r.counts[idx:])
	copy(r.ended[idx+1:], r.ended[idx:])
	r.les[idx] = le
	r.counts[idx] = count
	r.ended[idx] = terminated
}

// mergeRollupCDFs 把各节点的 rollup 累计分布合并到共同的 le 集合上。
//
// 口径（节点级结转 + 终止总量修正）：
//
//		merged(L) = count(L) + Σ_{M < L} terminated(M)
//
//	  - count(L)：在 le=L 处发过桶的批次的累计计数之和；
//	  - terminated(M)：在 le=M 处终止（最大桶为 M）的批次的总量之和——这些批次
//	    在更大 le 上的累计计数等于其总量，必须补回来，否则合并曲线在高位缺失；
//	  - 取逐 le 的「running max」保证合并曲线单调（累计直方图必须单调）。
//
// 与原始层的逐样本结转相比，rollup 层是**节点级**近似：当同一节点的不同批次
// 存在「空洞」（跳过的槽位）时，中间 le 的取值是保守下界。空洞批次在节点侧
// 属少见形态（slot 自身计数为 0 才会出现），且 rollup 层只服务长窗口趋势面。
func mergeRollupCDFs(groups []*rollupCDF) (map[float64]uint64, []float64) {
	unionSet := map[float64]bool{}
	for _, g := range groups {
		for _, le := range g.les {
			unionSet[le] = true
		}
	}
	union := make([]float64, 0, len(unionSet))
	for le := range unionSet {
		union = append(union, le)
	}
	sort.Float64s(union)
	merged := make(map[float64]uint64, len(union))
	var running uint64
	for _, le := range union {
		var sum uint64
		for _, g := range groups {
			sum += g.mergedAt(le)
		}
		if sum < running {
			sum = running
		}
		running = sum
		merged[le] = sum
	}
	return merged, union
}

// mergedAt 返回该节点在 le 处的累计计数（节点级结转 + 终止总量修正）。
func (r *rollupCDF) mergedAt(le float64) uint64 {
	idx := sort.SearchFloat64s(r.les, le)
	if idx >= len(r.les) {
		idx = len(r.les) - 1
	}
	var sum uint64
	for i := 0; i < idx; i++ {
		sum += r.ended[i]
	}
	sum += r.counts[idx]
	return sum
}
