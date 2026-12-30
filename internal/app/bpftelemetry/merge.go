package bpftelemetry

import (
	"errors"
	"fmt"
	"math"
	"sort"

	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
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

// cumulativePoints converts disjoint bin frequencies to one cumulative
// distribution. Each observation must contribute to exactly one bin.
func cumulativePoints(freq map[float64]uint64) []BucketPoint {
	points := make([]BucketPoint, 0, len(freq))
	for le, n := range freq {
		points = append(points, BucketPoint{LE: le, Count: n})
	}
	sort.Slice(points, func(i, j int) bool { return points[i].LE < points[j].LE })
	for i := 1; i < len(points); i++ {
		points[i].Count += points[i-1].Count
	}
	return points
}

// mergeRollupBuckets consumes SQL totals for a single kind, ordered by agent
// and bound. The sentinel's bucket_delta counts only the observations for
// which the writer also stored disjoint bins. A zero default keeps old
// writers and old rows compatible without guessing the missing frequencies.
func mergeRollupBuckets(rows []*model.BPFHistogramRollup) ([]BucketPoint, uint64, bool, error) {
	freq := make(map[float64]uint64)
	var total uint64
	var legacy bool
	for len(rows) > 0 {
		n := 1
		for n < len(rows) && rows[n].AgentID == rows[0].AgentID {
			n++
		}
		group := rows[:n]
		rows = rows[n:]
		head := group[0]
		if head.LE != model.RollupTotalLE || len(group) < 2 || head.BucketDelta > head.Count || math.MaxUint64-total < head.Count {
			return nil, 0, false, errRollupCoverage
		}
		total += head.Count
		estimated := head.BucketDelta != head.Count
		legacy = legacy || estimated
		var ended, prev, covered uint64
		for i, row := range group[1:] {
			if row.LE <= group[i].LE || row.BucketDelta > row.Count || row.TerminatedTotal > row.Count ||
				row.Count > head.Count-ended || row.BucketDelta > head.BucketDelta-covered {
				return nil, 0, false, errRollupCoverage
			}
			covered += row.BucketDelta
			// Older cumulative rows omit internal empty bins. Carry known
			// terminal counts forward and never decrease the CDF. This is
			// a lower bound at intermediate LEs and is labelled as such.
			cumulative := max(prev, ended+row.Count)
			ended += row.TerminatedTotal
			add := row.BucketDelta
			if estimated {
				add = cumulative - prev
			}
			prev = cumulative
			freq[row.LE] += add
		}
		if prev != head.Count || covered != head.BucketDelta {
			return nil, 0, false, errRollupCoverage
		}
	}
	return cumulativePoints(freq), total, legacy, nil
}

var errRollupCoverage = errors.New("直方图汇总分桶与总量不一致，请核对原始记录或缩小时间范围")
