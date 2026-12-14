package integration

import (
	"context"
	"testing"
	"time"

	metricsvc "github.com/tuxbuddy/manage-service/internal/app/metric"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// TestMetricAggregateCoversFullWindowWithoutRowLimit 验证宽时间窗口下采样点
// 数量超过旧查询上限（10000 条）时，聚合仍覆盖完整窗口（issue #69）。
//
// 旧行为：取 ORDER BY ts DESC LIMIT 10000 条原始样本进 Go 内存分桶——
// 首桶只到 ~2.8 小时前（1 万条/每秒 1 点），窗口更早的数据被静默丢弃。
// 新行为：分桶下推 SQL（GROUP BY），窗口内 12000 条样本全部参与聚合，
// 首桶落在最早采样点附近、各桶 count 之和 == 插入行数、coverage 无截断。
func TestMetricAggregateCoversFullWindowWithoutRowLimit(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	const total = 12000
	rows := make([]*model.MetricSample, 0, total)
	for i := 0; i < total; i++ {
		rows = append(rows, &model.MetricSample{
			AgentID: e.agent.ID,
			Metric:  "probe_counter",
			Value:   float64(i * 1024),
			TS:      now.Add(-time.Duration(total-i) * time.Second),
		})
	}
	if err := dao.NewMetricRepository().Insert(ctx, rows); err != nil {
		t.Fatalf("insert samples: %v", err)
	}
	points, coverage, err := metricsvc.NewService().Aggregate(ctx, e.admin, metricsvc.Query{
		ProjectID: e.project.ID, AgentID: e.agent.ID, Metric: "probe_counter",
		From: now.Add(-24 * time.Hour), To: now.Add(time.Minute),
	}, 60, "avg")
	if err != nil {
		t.Fatalf("aggregate: %v", err)
	}
	if len(points) == 0 {
		t.Fatal("aggregate returned no points")
	}
	first := points[0]
	last := points[len(points)-1]
	// 全窗口覆盖：首桶落在最早采样点（now-12000s）的 60s 桶内，不再被
	// 1 万行上限截掉最旧的 2000 条（旧行为首桶只到 ~2.8 小时前）。
	oldest := now.Add(-total * time.Second).Unix()
	if first.Bucket > oldest || first.Bucket < oldest-60 {
		t.Fatalf("first bucket = %d, want in [%d, %d] (full window, no row cap)",
			first.Bucket, oldest-60, oldest)
	}
	if last.Bucket < now.Add(-5*time.Minute).Unix() {
		t.Fatalf("aggregate lost the newest samples: last bucket = %d, want >= %d",
			last.Bucket, now.Add(-5*time.Minute).Unix())
	}
	// 无静默截断：窗口内全部 12000 条样本参与聚合（各桶 count 之和）。
	var sampled int64
	for _, point := range points {
		sampled += int64(point.Count)
	}
	if sampled != total || coverage.SampledRows != total {
		t.Fatalf("sampled = %d (coverage %d), want %d — rows silently dropped",
			sampled, coverage.SampledRows, total)
	}
	if coverage.Truncated {
		t.Fatalf("coverage = %+v, want truncated=false for 200 buckets", coverage)
	}
	// 桶行数有界：SQL 下推后返回的是桶不是样本（12000 样本 / 60s ≈ 200 桶）。
	if len(points) > total/60+2 {
		t.Fatalf("returned %d points, want <= %d (bucket rows, not raw samples)",
			len(points), total/60+2)
	}
}
