// rollup.go 轻量分层（简易监控去 ClickHouse）：后台 worker 与选层判定。
//
//   - 关系库路径下，把原始样本按 5m（300s）/ 1h（3600s）两个粒度增量汇总进
//     metric_rollups（按完整桶覆盖，见 dao.StoreRollupRange）；
//   - 原始样本按 METRIC_RAW_RETENTION_HOURS（缺省 48h）短保留，更早的数据只留
//     汇总行；长窗口查询/聚合由 Aggregate 按窗口自动选层；
//   - 同时清理过期 rollup（5m 缺省保留 7 天；1h 跟随 METRIC_RETENTION_HOURS）。
//
// 不做跨层拼接：窗口超过原始保留窗口时整段走 rollup 层，rollup 封口滞后
// （巡检周期 + 宽限）由 Aggregate 的 coverage 语义如实呈现。
package metric

import (
	"context"
	"fmt"
	"sort"
	"time"

	"github.com/tuxbuddy/manage-service/internal/conf"
	"github.com/tuxbuddy/manage-service/internal/pkg/coord"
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

type rollupLogger interface {
	Info(msg string, keysAndValues ...interface{})
	Warn(msg string, keysAndValues ...interface{})
}

const rollupLeaseBeat = 10 * time.Second

// RunRollup runs one range worker per lease. A simultaneous repair or
// an older replica may still write overlapping rows, so ordered upserts
// and monotonic cursors are also required at the storage boundary.
func (s *Service) RunRollup(ctx context.Context, logger rollupLogger) {
	if s.ch != nil {
		rollupStats.setMode("clickhouse")
		logger.Info("metric rollup worker skipped: clickhouse enabled (wide windows handled by clickhouse)")
		return
	}
	period := rollupInterval(conf.GlobalConfig.Metric)
	if conf.GlobalConfig.Coordination.Enabled {
		rollupStats.setMode("lease")
	} else {
		rollupStats.setMode("per_replica")
	}
	defer rollupStats.setMode("stopped")
	gate := coord.New("metric-rollup", coord.LeaderTTL(rollupLeaseBeat))
	// Preserve the initial startup delay. A standby that has already
	// waited a full interval can check immediately on takeover.
	next := time.Now().Add(period)
	coord.Supervise(ctx, gate, rollupLeaseBeat, func(segment context.Context) {
		runRollupSegment(segment, &rollupStats, &next, period, func() []string {
			return s.checkRollup(segment, logger)
		})
	})
}

func runRollupSegment(ctx context.Context, monitor *rollupMonitor, next *time.Time, period time.Duration, run func() []string) {
	monitor.active(true)
	defer monitor.active(false)
	timer := time.NewTimer(time.Until(*next))
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
			if ctx.Err() != nil {
				return
			}
			*next = time.Now().Add(period)
			monitor.observe(ctx, run)
			timer.Reset(time.Until(*next))
		}
	}
}

func (s *Service) checkRollup(ctx context.Context, logger rollupLogger) []string {
	var failed []string
	for _, step := range rollupStepsArr {
		if ctx.Err() != nil {
			return failed
		}
		if err := s.rollupOnce(ctx, step); err != nil {
			failed = append(failed, fmt.Sprintf("aggregate_%d", step))
			logger.Warn("metric rollup failed", "step", step, "error", err.Error())
		}
	}
	now := time.Now().UTC()
	for _, step := range rollupStepsArr {
		if ctx.Err() != nil {
			return failed
		}
		cutoff := now.Add(-time.Duration(rollupWindow(step)) * time.Second)
		if _, err := s.metrics.RollupPurgeBefore(ctx, step, cutoff); err != nil {
			failed = append(failed, fmt.Sprintf("purge_%d", step))
			logger.Warn("metric rollup purge failed", "step", step, "error", err.Error())
		}
	}
	return failed
}

// rollupWindow is the lifetime of the output layer, not the raw sample TTL.
// An upgraded database may already contain weeks of still usable raw history.
func rollupWindow(step int) int64 {
	hours := 720
	if conf.GlobalConfig != nil && conf.GlobalConfig.Metric.RetentionHours > 0 {
		hours = conf.GlobalConfig.Metric.RetentionHours
	}
	if step == 300 {
		hours = rollup5mRetentionHours
	}
	return int64(hours) * 3600
}

// rollupOnce 把游标推进到最近一个已完整封口的桶（单轮最多回放 max 桶数）。
func (s *Service) rollupOnce(ctx context.Context, step int) error {
	return s.rollupAt(ctx, step, time.Now().UTC().Unix())
}

func (s *Service) rollupAt(ctx context.Context, step int, now int64) error {
	if step <= 0 {
		return fmt.Errorf("metric rollup: step must be > 0")
	}
	state, err := s.metrics.RollupStateGet(ctx, step)
	if err != nil {
		return err
	}
	last := int64(0)
	if state != nil && state.LastBucket > 0 {
		last = state.LastBucket
	} else {
		// A first pass must also see older raw rows already present on upgrade.
		// Skip empty leading hours but retain the normal initial lookback.
		horizon := rollupWindow(step)
		earliest, err := s.metrics.FirstSampleSince(ctx, time.Unix(now-horizon, 0).UTC())
		if err != nil {
			return err
		}
		lookback := rawRetentionSeconds()
		if lookback == 0 {
			lookback = 48 * 3600
		}
		first := now - min(lookback, horizon)
		if !earliest.IsZero() {
			first = min(first, earliest.Unix())
		}
		last = first/int64(step)*int64(step) - int64(step)
	}
	// seal 是右开边界。当前尚未结束或处于宽限期的桶留到下轮，避免提前推进游标。
	width := int64(step)
	seal := (now - int64(rollupLateGraceSec)) / width * width
	start := last + width
	end := min(seal, start+int64(rollupMaxBucketsPerCycle)*width)
	if start >= end {
		return nil
	}
	return s.metrics.StoreRollupRange(ctx, start, end, step)
}

// purgeBatchSize 原始样本清理的起始批量，随后按单批耗时在
// [purgeBatchMin, purgeBatchMax] 间自适应（测试可注入小值验证分批循环）。
// 从下限起步、快则翻倍：慢盘上头一批就是 5000 行的话单批持锁可达 4 秒，
// 逼近 busy_timeout（20 环境实测），起步批量不该先于实测去赌这块盘的速度。
var purgeBatchSize = purgeBatchMin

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
