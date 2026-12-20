// rollup.go 轻量分层（简易监控去 ClickHouse）：后台 worker 与选层判定。
//
//   - 关系库路径下，把原始样本按 5m（300s）/ 1h（3600s）两个粒度增量汇总进
//     metric_rollups（游标推进 + 幂等合并，见 dao.UpsertRollups）；
//   - 原始样本按 METRIC_RAW_RETENTION_HOURS（缺省 48h）短保留，更早的数据只留
//     汇总行；长窗口查询/聚合由 Aggregate 按窗口自动选层；
//   - 同时清理过期 rollup（5m 缺省保留 7 天；1h 跟随 METRIC_RETENTION_HOURS）。
//
// 不做跨层拼接：窗口超过原始保留窗口时整段走 rollup 层，rollup 封口滞后
// （巡检周期 + 宽限）由 Aggregate 的 coverage 语义如实呈现。
package metric

import (
	"context"
	"sort"
	"time"

	"github.com/oekit/logx"

	"github.com/tuxbuddy/manage-service/internal/conf"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
)

var (
	// rollupSteps worker 维护的两个存储粒度（5m / 1h）。
	// （数组无法声明为 const，用 var + 私有性保证不被改动。）
	rollupStepsArr = [2]int{300, 3600}
	// rollup5mRetentionHours 5m 粒度保留小时数；1h 粒度跟随 METRIC_RETENTION_HOURS。
	rollup5mRetentionHours = 168
	// rollupMaxBucketsPerCycle 单轮最多回放的桶数（落后过多时分多轮追赶）。
	rollupMaxBucketsPerCycle = 240
	// rollupLateGraceSec 桶封口宽限：桶结束后再等这么久才汇总，容忍时钟漂移/补发。
	rollupLateGraceSec = 120
)

// rollupInterval 巡检周期（秒），收敛到 [30, 600]。
func rollupInterval(cfg conf.MetricConfig) time.Duration {
	sec := cfg.RollupIntervalSec
	if sec <= 0 {
		sec = 60
	}
	if sec < 30 {
		sec = 30
	}
	if sec > 600 {
		sec = 600
	}
	return time.Duration(sec) * time.Second
}

// rawRetentionSeconds 原始样本保留窗口秒数；0 = 分层禁用（恒走原始层）。
func rawRetentionSeconds() int64 {
	h := 48
	if conf.GlobalConfig != nil && conf.GlobalConfig.Metric.RawRetentionHours >= 0 {
		h = conf.GlobalConfig.Metric.RawRetentionHours
	}
	if h <= 0 {
		return 0
	}
	return int64(h) * 3600
}

// rollupLayerFor 长窗口选层：返回存储粒度（300/3600）；ok=false 表示走原始层。
// 规则：窗口 ≤ 原始保留窗口 → 原始；否则 5m 层，窗口同时超过 5m 保留期（7 天）
// 时落到 1h 层。
func (s *Service) rollupLayerFor(windowSec int64) (int, bool) {
	if s.ch != nil {
		return 0, false
	}
	raw := rawRetentionSeconds()
	if raw <= 0 {
		return 0, false
	}
	if windowSec <= raw {
		return 0, false
	}
	if windowSec > int64(rollup5mRetentionHours)*3600 {
		return 3600, true
	}
	return 300, true
}

// RunRollup rollup 后台巡检（bootstrap 拉起，随 ctx 退出）。
func (s *Service) RunRollup(ctx context.Context, logger interface {
	Info(msg string, keysAndValues ...interface{})
	Warn(msg string, keysAndValues ...interface{})
}) {
	if s.ch != nil {
		logger.Info("metric rollup worker skipped: clickhouse enabled (wide windows handled by clickhouse)")
		return
	}
	ticker := time.NewTicker(rollupInterval(conf.GlobalConfig.Metric))
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			for _, step := range rollupStepsArr {
				if err := s.rollupOnce(ctx, step); err != nil {
					logger.Warn("metric rollup failed", "step", step, "error", err.Error())
				}
			}
			s.rollupPurge()
		}
	}
}

// rollupOnce 把游标推进到最近一个已完整封口的桶（单轮最多回放 max 桶数）。
func (s *Service) rollupOnce(ctx context.Context, step int) error {
	now := time.Now().UTC().Unix()
	state, err := s.metrics.RollupStateGet(ctx, step)
	if err != nil {
		return err
	}
	last := int64(0)
	if state != nil && state.LastBucket > 0 {
		last = state.LastBucket
	} else {
		// 首轮：从原始保留窗口的起点开始回放（历史原始数据在保留期内仍可查，
		// 汇总随后分轮补齐；单轮有桶数上限，不阻塞巡检也不做超长事务）。
		backTo := rawRetentionSeconds()
		if backTo <= 0 {
			backTo = 48 * 3600
		}
		first := now - backTo
		last = first/int64(step)*int64(step) - int64(step)
	}
	// 追赶循环：整段桶（≤ 预算）一条范围聚合 SQL 处理——单桶逐条查询在
	// 首轮回放/大幅落后时一轮最多 240 条查询，这里收敛为 1 条聚合 + 批量
	// upsert（语句数见 dao.UpsertRollups 注释）。
	budget := int64(rollupMaxBucketsPerCycle)
	alignedSeal := (now - int64(rollupLateGraceSec)) / int64(step) * int64(step)
	for last < alignedSeal && budget > 0 {
		start := last + int64(step)
		remaining := alignedSeal/int64(step) - start/int64(step) + 1
		if remaining > budget {
			remaining = budget
		}
		end := start + remaining*int64(step)
		rows, err := s.metrics.AggregateRawBucketRange(ctx, start, end, int64(step))
		if err != nil {
			return err
		}
		for _, row := range rows {
			row.StepSec = step
		}
		if err := s.metrics.UpsertRollups(ctx, rows); err != nil {
			return err
		}
		if err := s.metrics.RollupStateSet(ctx, step, end-int64(step)); err != nil {
			return err
		}
		last = end - int64(step)
		budget -= remaining
	}
	return nil
}

// rollupPurge 清理过期 rollup 行（5m 按固定 7 天；1h 跟随 METRIC_RETENTION_HOURS）。
func (s *Service) rollupPurge() {
	now := time.Now().UTC()
	if _, err := s.metrics.RollupPurgeBefore(context.Background(), 300, now.Add(-time.Duration(rollup5mRetentionHours)*time.Hour)); err != nil {
		logx.Warn("metric rollup 5m purge failed", "error", err.Error())
	}
	hours := 720
	if conf.GlobalConfig != nil && conf.GlobalConfig.Metric.RetentionHours > 0 {
		hours = conf.GlobalConfig.Metric.RetentionHours
	}
	if _, err := s.metrics.RollupPurgeBefore(context.Background(), 3600, now.Add(-time.Duration(hours)*time.Hour)); err != nil {
		logx.Warn("metric rollup 1h purge failed", "error", err.Error())
	}
}

// purgeBatchSize 单批清理的原始样本行数（测试可注入小值验证分批循环）。
var purgeBatchSize = 5000

// mergeRollupWithRawTail 桶级合并：原始层优先（更新鲜、未降精度），
// rollup 只补原始层没有的桶；结果按桶升序。
func mergeRollupWithRawTail(rollup, raw []dao.AggregateRow) []dao.AggregateRow {
	if len(raw) == 0 {
		return rollup
	}
	if len(rollup) == 0 {
		return raw
	}
	rawByBucket := make(map[int64]dao.AggregateRow, len(raw))
	for _, row := range raw {
		rawByBucket[row.Bucket] = row
	}
	merged := make([]dao.AggregateRow, 0, len(rollup)+len(raw))
	merged = append(merged, raw...)
	for _, row := range rollup {
		if _, ok := rawByBucket[row.Bucket]; !ok {
			merged = append(merged, row)
		}
	}
	sort.Slice(merged, func(i, j int) bool { return merged[i].Bucket < merged[j].Bucket })
	return merged
}
