package integration

import (
	"context"
	"testing"
	"time"

	metricsvc "github.com/tuxbuddy/manage-service/internal/app/metric"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// TestMetricAggregateKeepsNewestSamplesBeyondLimit 验证宽时间窗口下采样点数量超过
// 查询上限（10000 条）时，聚合结果仍然覆盖最近时段。
//
// 修复前指标查询按时间升序截断，宽窗口只会取到最旧的一段采样点，
// 监控页 3d/7d 图表右侧（最近时段）整段缺失。
func TestMetricAggregateKeepsNewestSamplesBeyondLimit(t *testing.T) {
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
	points, err := metricsvc.NewService().Aggregate(ctx, e.admin, metricsvc.Query{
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
	// 上限 10000 条 / 每秒 1 个采样点 → 保留最新的 10000 条，覆盖约 2.8 小时。
	if last.Bucket < now.Add(-5*time.Minute).Unix() {
		t.Fatalf("aggregate lost the newest samples: last bucket = %d, want >= %d",
			last.Bucket, now.Add(-5*time.Minute).Unix())
	}
	if first.Bucket < now.Add(-3*time.Hour).Unix() {
		t.Fatalf("aggregate still returns the oldest samples: first bucket = %d, want >= %d",
			first.Bucket, now.Add(-3*time.Hour).Unix())
	}
}
