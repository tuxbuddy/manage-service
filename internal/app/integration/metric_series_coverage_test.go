package integration

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	metricsvc "github.com/tuxbuddy/manage-service/internal/app/metric"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// TestMetricSeriesTruncationIsExplicit 桶数超上限时截断必须显式暴露
// （issue #69：禁止静默截断）：保留最新桶、truncated=true、coverage.from
// 指向实际返回的最早桶——前端据此可画出「数据不完整」区间。
func TestMetricSeriesTruncationIsExplicit(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	const step = 60
	// 每桶 1 行 → 行数 = 桶数，20001 行触发 20000 桶上限。
	const total = dao.MaxAggregateBuckets + 1
	rows := make([]*model.MetricSample, 0, total)
	for i := 0; i < total; i++ {
		rows = append(rows, &model.MetricSample{
			AgentID: e.agent.ID, Metric: "wide_metric", Value: float64(i),
			TS: now.Add(-time.Duration(total-i) * step * time.Second),
		})
	}
	if err := dao.NewMetricRepository().Insert(ctx, rows); err != nil {
		t.Fatalf("insert samples: %v", err)
	}
	from := now.Add(-time.Duration(total) * step * time.Second)
	points, coverage, err := metricsvc.NewService().Aggregate(ctx, e.admin, metricsvc.Query{
		ProjectID: e.project.ID, AgentID: e.agent.ID, Metric: "wide_metric",
		From: from, To: now.Add(time.Minute),
	}, step, "avg")
	if err != nil {
		t.Fatalf("aggregate: %v", err)
	}
	if len(points) != dao.MaxAggregateBuckets {
		t.Fatalf("points = %d, want %d (cap)", len(points), dao.MaxAggregateBuckets)
	}
	if !coverage.Truncated {
		t.Fatalf("coverage = %+v, want truncated=true beyond bucket cap", coverage)
	}
	// 截断保留最新桶：最早返回桶晚于请求窗口起点，缺口显式可见。
	if points[0].Bucket <= from.Unix() {
		t.Fatalf("first bucket = %d, want > requested from %d when truncated",
			points[0].Bucket, from.Unix())
	}
	if coverage.From != points[0].Bucket || coverage.To != points[len(points)-1].Bucket {
		t.Fatalf("coverage = %+v does not match returned points [%d..%d]",
			coverage, points[0].Bucket, points[len(points)-1].Bucket)
	}
	// sampled_rows 只统计返回桶覆盖的行（被截掉的最旧桶不计）。
	if coverage.SampledRows != dao.MaxAggregateBuckets {
		t.Fatalf("sampled_rows = %d, want %d", coverage.SampledRows, dao.MaxAggregateBuckets)
	}
	// 时间升序契约保持。
	for i := 1; i < len(points); i++ {
		if points[i].Bucket <= points[i-1].Bucket {
			t.Fatalf("points not strictly ascending at %d", i)
		}
	}
}

// TestMetricSeriesSevenDayFirstBucketNearFrom 宽窗口正确性回归（issue #69
// 期望 5）：7 天窗口的首个 bucket 必须落在 from 附近——旧实现 1 万行截断
// 让「7 天」图只画了最近 4.7 小时。
func TestMetricSeriesSevenDayFirstBucketNearFrom(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	from := now.Add(-7 * 24 * time.Hour)
	// 窗口两端各埋一个样本（稀疏），验证两端都被聚合到。
	repo := dao.NewMetricRepository()
	if err := repo.Insert(ctx, []*model.MetricSample{
		{AgentID: e.agent.ID, Metric: "cpu_usage", Value: 1, TS: from.Add(2 * time.Minute)},
		{AgentID: e.agent.ID, Metric: "cpu_usage", Value: 2, TS: now.Add(-time.Minute)},
	}); err != nil {
		t.Fatalf("insert samples: %v", err)
	}
	points, coverage, err := metricsvc.NewService().Aggregate(ctx, e.admin, metricsvc.Query{
		ProjectID: e.project.ID, Metric: "cpu_usage",
		From: from, To: now.Add(time.Minute),
	}, 3600, "avg")
	if err != nil {
		t.Fatalf("aggregate: %v", err)
	}
	if len(points) != 2 {
		t.Fatalf("points = %+v, want 2 buckets", points)
	}
	// 首桶 = floor((from+2m)/3600)*3600 ∈ [from-3600+1, from+120]。
	if points[0].Bucket > from.Unix()+120 || points[0].Bucket < from.Unix()-3600 {
		t.Fatalf("first bucket = %d, want within an hour of from %d (7d not truncated)",
			points[0].Bucket, from.Unix())
	}
	if coverage.Truncated || coverage.SampledRows != 2 {
		t.Fatalf("coverage = %+v, want full coverage of 2 rows", coverage)
	}
	if coverage.From != points[0].Bucket || coverage.To != points[1].Bucket {
		t.Fatalf("coverage = %+v does not match points", coverage)
	}
}

// TestMetricSeriesConcurrentReadsBounded 并发安全（issue #69：并发把进程
// 打满）：指标读并发闸下多协程同时聚合互不干扰、全部成功（-race 下跑）。
func TestMetricSeriesConcurrentReadsBounded(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	repo := dao.NewMetricRepository()
	const total = 3000
	rows := make([]*model.MetricSample, 0, total)
	for i := 0; i < total; i++ {
		rows = append(rows, &model.MetricSample{
			AgentID: e.agent.ID, Metric: "cpu_usage", Value: float64(i % 50),
			TS: now.Add(-time.Duration(total-i) * time.Second),
		})
	}
	if err := repo.Insert(ctx, rows); err != nil {
		t.Fatalf("insert samples: %v", err)
	}
	svc := metricsvc.NewService()
	const workers = 24 // > maxConcurrentMetricReads(8)，强制排队路径
	errs := make(chan error, workers)
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			points, coverage, err := svc.Aggregate(ctx, e.admin, metricsvc.Query{
				ProjectID: e.project.ID, AgentID: e.agent.ID, Metric: "cpu_usage",
				From: now.Add(-time.Hour), To: now.Add(time.Minute),
			}, 60, "avg")
			if err != nil {
				errs <- err
				return
			}
			if len(points) == 0 || coverage.SampledRows != total {
				errs <- &concErr{points: len(points), sampled: coverage.SampledRows}
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent aggregate failed: %v", err)
	}
}

// concErr 汇总并发聚合的结果偏差（避免在 goroutine 里直接 t.Fatalf）。
type concErr struct {
	points  int
	sampled int64
}

func (e *concErr) Error() string {
	return fmt.Sprintf("unexpected result: points=%d sampled=%d", e.points, e.sampled)
}
