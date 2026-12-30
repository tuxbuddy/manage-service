package bpftelemetry

import (
	"time"

	plugindata "github.com/tuxbuddy/manage-service/internal/app/plugindata"
	"github.com/tuxbuddy/manage-service/internal/conf"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// rollup.go 存储层降采样（issue #44）。
//
// 目的：原始直方图行按 le 维度全量留存会随时间线性膨胀（1000 节点规模下
// 每天上亿行）。rollup 层把多个批次的直方图按时间桶合并成更粗的行，
// 长窗口查询走 rollup 层，按每批次的桶频次合并。近期查询走原始层。

// 分层：
//   - 1m：1 分钟桶，承载中短期窗口；
//   - 5m：5 分钟桶，承载月级窗口；
//   - 1h：1 小时桶，承载季度级窗口。
//
// 保留期分层（各层独立 TTL）：rollup 1m/5m/1h 各自可配，原始层保留期
// 单独可配——**容量收益的前提是原始层缩短**（rollup 叠加在原始层之上
// 反而会增加总行数，见 docs/TELEMETRY_STORAGE.md §4）。

// Granularity 粒度标识。
const (
	// GranularityRaw 表示走原始层（不 rollup）。
	GranularityRaw = "raw"
	// Granularity1m 1 分钟粒度。
	Granularity1m = "1m"
	// Granularity5m 5 分钟粒度。
	Granularity5m = "5m"
	// Granularity1h 1 小时粒度。
	Granularity1h = "1h"
)

// rollupGranularities 按粒度从细到粗排列（写入与清理都按此顺序）。
var rollupGranularities = []string{Granularity1m, Granularity5m, Granularity1h}

// rollupDurations 各粒度对应的时间桶长度。
var rollupDurations = map[string]time.Duration{
	Granularity1m: time.Minute,
	Granularity5m: 5 * time.Minute,
	Granularity1h: time.Hour,
}

// selectRollupGranularity 按查询窗口选择 rollup 层；返回空串表示走原始层。
//
// 选层依据：
//  1. 窗口落在原始层保留期内 → 走原始层（粒度最细、含 summary 统计）；
//  2. 否则选「保留期能覆盖整个窗口」的最细层（1m → 5m → 1h 依次判断）；
//  3. 没有任何一层的保留期覆盖窗口 → 取保留期最长的层，此时结果只覆盖
//     该层保留期内的数据（仍优于回落到保留期更短的原始层）。
//
// retentionOf 返回某粒度层的保留小时数（<= 0 表示该层不自动清理）。
//
// 缺省保留期下的实际映射（原始层 720h、1m 720h、5m 2160h、1h 4320h）：
// 24h 内走原始层；30 天内走 1m 层；90 天内走 5m 层；180 天内走 1h 层；
// 超出 180 天的窗口走 1h 层但只覆盖最近 180 天。
func selectRollupGranularity(window time.Duration, rawRetentionHours int,
	retentionOf func(string) int) string {
	if window <= 0 {
		return ""
	}
	// 原始层不自动清理（保留期 0）⇒ 视为覆盖任意窗口，长窗口也走原始层。
	if rawRetentionHours <= 0 {
		return ""
	}
	if window <= time.Duration(rawRetentionHours)*time.Hour {
		return ""
	}
	for _, g := range rollupGranularities {
		hours := retentionOf(g)
		if hours > 0 && window <= time.Duration(hours)*time.Hour {
			return g
		}
	}
	best, bestHours := "", 0
	for _, g := range rollupGranularities {
		if hours := retentionOf(g); hours > bestHours {
			best, bestHours = g, hours
		}
	}
	return best
}

// rollupBucketStart 把观测时间向下取整到该粒度的时间桶起点（UTC）。
func rollupBucketStart(observed time.Time, granularity string) time.Time {
	d, ok := rollupDurations[granularity]
	if !ok {
		return observed.UTC()
	}
	t := observed.UTC()
	return t.Truncate(d)
}

// buildRollupRows 构造一个批次的 rollup 行（各粒度各一组）。
//
// 分布行：每个 le 一行，count 取批次自身的累计值（跨批次同 le 由 DAO 累加）。
// 总量行：LE = model.RollupTotalLE，count = 批次的总样本数（分位分母）。
func buildRollupRows(agentID uint64, resourceID, kind string, item plugindata.TypedItem,
	observed, now time.Time,
) []*model.BPFHistogramRollup {
	rows := make([]*model.BPFHistogramRollup, 0, (len(item.Buckets)+1)*len(rollupGranularities))
	// 批次在它发出的最大 le 处「终止」：更大 le 上的累计计数等于该批次总量
	//（节点侧只发非空桶，见 merge.go）。把这个总量记在终止 le 上，合并时
	// 才能把高位缺失的贡献补回来（#46）。
	maxLE := float64(0)
	for _, bucket := range item.Buckets {
		if bucket.LE > maxLE {
			maxLE = bucket.LE
		}
	}
	for _, granularity := range rollupGranularities {
		bucketStart := rollupBucketStart(observed, granularity)
		var previous uint64
		for _, bucket := range item.Buckets {
			// HistogramBucketsOf guarantees ordered, non-decreasing cumulative counts.
			delta := bucket.Count - previous
			previous = bucket.Count
			var terminated uint64
			if bucket.LE == maxLE {
				terminated = item.Summaries.Count
			}
			rows = append(rows, &model.BPFHistogramRollup{
				Granularity: granularity, BucketStart: bucketStart,
				AgentID: agentID, ResourceID: resourceID, Kind: kind,
				LE: bucket.LE, Count: bucket.Count, TerminatedTotal: terminated, BucketDelta: delta,
				ObservedAt: bucketStart, IngestedAt: now,
			})
		}
		rows = append(rows, &model.BPFHistogramRollup{
			Granularity: granularity, BucketStart: bucketStart,
			AgentID: agentID, ResourceID: resourceID, Kind: kind,
			LE: model.RollupTotalLE, Count: item.Summaries.Count, BucketDelta: item.Summaries.Count,
			ObservedAt: bucketStart, IngestedAt: now,
		})
	}
	return rows
}

// rollupRowLimit rollup 层单次查询的行数上限（与原始层桶行上限同量级）。
const rollupRowLimit = 20000

// rollupEnabled 读 rollup 开关（缺省开启）。
func rollupEnabled() bool {
	if conf.GlobalConfig == nil {
		return true
	}
	return conf.GlobalConfig.BPFTelemetry.RollupEnabled
}

// rawRetentionHours 读原始层保留期（小时）。用于选层：窗口在原始层保留期内
// 时用原始数据（粒度最细）。缺省 720（与关系库 RunRetention 同值）；
// 0 = 不自动清理（与 RunRetention 同语义）⇒ 视为无限保留。
func rawRetentionHours() int {
	if conf.GlobalConfig == nil {
		return 720
	}
	hours := conf.GlobalConfig.BPFTelemetry.RetentionHours
	if hours < 0 {
		return 0
	}
	return hours
}

// rollupRetentionHours 读某粒度层的保留期（小时）；<= 0 表示该层不自动清理。
func rollupRetentionHours(granularity string) int {
	if conf.GlobalConfig == nil {
		return 0
	}
	switch granularity {
	case Granularity1m:
		return conf.GlobalConfig.BPFTelemetry.Rollup1mRetentionHours
	case Granularity5m:
		return conf.GlobalConfig.BPFTelemetry.Rollup5mRetentionHours
	case Granularity1h:
		return conf.GlobalConfig.BPFTelemetry.Rollup1hRetentionHours
	}
	return 0
}
