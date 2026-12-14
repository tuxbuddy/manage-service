package dao

import (
	"context"
	"testing"
	"time"

	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// TestAggregatePushesBucketingToSQL 聚合下推的行为证明（issue #69）：
// 输入 N 行样本，SQL GROUP BY 只返回「桶」行（N/step 量级）且各桶 count
// 之和 == N——旧行为把 10000 行原始样本搬回 Go，超出部分静默丢弃。
func TestAggregatePushesBucketingToSQL(t *testing.T) {
	gormDB, repo := newMetricTestDB(t)
	ctx := context.Background()
	if err := gormDB.Create(&model.Agent{AgentUUID: "uuid-agg", ProjectID: 7,
		Hostname: "agg-node", Status: model.AgentStatusAllowed,
		AgentInstalled: true}).Error; err != nil {
		t.Fatalf("create agent: %v", err)
	}
	now := time.Now().UTC().Truncate(time.Second)
	const total = 5000 // 远超旧上限的一半，验证无 10000 行截断
	samples := make([]*model.MetricSample, 0, total)
	for i := 0; i < total; i++ {
		samples = append(samples, &model.MetricSample{
			AgentID: 1, Metric: "cpu_usage", Value: float64(i % 100),
			TS: now.Add(-time.Duration(total-i) * time.Second),
		})
	}
	if err := repo.Insert(ctx, samples); err != nil {
		t.Fatalf("insert: %v", err)
	}
	step := 60
	// limit = 桶上限+1，与 service 层传参一致。窗口覆盖全部样本（5000s > 1h）。
	rows, err := repo.Aggregate(ctx, 7, 0, "cpu_usage",
		now.Add(-2*time.Hour), now.Add(time.Minute), step, MaxAggregateBuckets+1)
	if err != nil {
		t.Fatalf("aggregate: %v", err)
	}
	var sampled int64
	for _, row := range rows {
		sampled += row.Cnt
		if row.Bucket%int64(step) != 0 {
			t.Fatalf("bucket %d not aligned to step %d", row.Bucket, step)
		}
	}
	if sampled != total {
		t.Fatalf("sampled = %d, want %d — SQL aggregation dropped rows", sampled, total)
	}
	// 返回行数 = 桶数（≈total/step），不是样本行数。
	if want := total/step + 2; len(rows) > want {
		t.Fatalf("returned %d rows, want <= %d (bucket rows, not raw samples)", len(rows), want)
	}
	// 时间升序契约。
	for i := 1; i < len(rows); i++ {
		if rows[i].Bucket < rows[i-1].Bucket {
			t.Fatalf("rows not ascending at %d: %d < %d", i, rows[i].Bucket, rows[i-1].Bucket)
		}
	}
	// limit 截断保留最新桶（DESC LIMIT + 反转），供 service 打截断标志。
	limited, err := repo.Aggregate(ctx, 7, 0, "cpu_usage",
		now.Add(-2*time.Hour), now.Add(time.Minute), step, 10)
	if err != nil {
		t.Fatalf("aggregate limited: %v", err)
	}
	if len(limited) != 10 {
		t.Fatalf("limited rows = %d, want 10", len(limited))
	}
	if limited[len(limited)-1].Bucket != rows[len(rows)-1].Bucket {
		t.Fatalf("limited tail bucket = %d, want newest %d",
			limited[len(limited)-1].Bucket, rows[len(rows)-1].Bucket)
	}
}
