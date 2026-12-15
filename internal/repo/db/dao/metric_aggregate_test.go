package dao

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// TestAggregateQueryPlanUsesCoveringIndex 执行计划断言（issue #69 性能回归）：
// 项目级聚合必须走 idx_metric_epoch_cover 覆盖索引
// （agent_id, metric, ts_unix, value），只读索引页、零回表、分桶免 strftime。
// 旧索引缺 value，7d 窗口 27 万行要逐行回表 800MB 表——43 环境实测单请求 3s、
// 6 图并发 25s。
func TestAggregateQueryPlanUsesCoveringIndex(t *testing.T) {
	gormDB, _ := newMetricTestDB(t)
	plan := explainPlan(t, gormDB,
		"SELECT m.ts_unix / 3600 * 3600 AS bucket, AVG(m.value), COUNT(*) "+
			"FROM metric_samples AS m JOIN agents AS a ON a.id = m.agent_id "+
			"WHERE a.project_id = ? AND m.metric = ? AND m.ts_unix >= ? AND m.ts_unix <= ? "+
			"GROUP BY bucket ORDER BY bucket DESC LIMIT 20001",
		1, "cpu_usage", 1796688000, 1797292800)
	if !strings.Contains(plan, "COVERING INDEX idx_metric_epoch_cover") {
		t.Fatalf("plan %q does not use COVERING INDEX idx_metric_epoch_cover", plan)
	}
}

// TestInsertPopulatesTSUnix 写入钩子：采样点落库自动带 ts_unix=epoch(ts)。
func TestInsertPopulatesTSUnix(t *testing.T) {
	gormDB, repo := newMetricTestDB(t)
	ts := time.Unix(1797318957, 0).UTC()
	if err := repo.Insert(context.Background(), []*model.MetricSample{{
		AgentID: 1, Metric: "cpu_usage", Value: 1.5, TS: ts,
	}}); err != nil {
		t.Fatalf("insert: %v", err)
	}
	var got model.MetricSample
	if err := gormDB.First(&got).Error; err != nil {
		t.Fatalf("read back: %v", err)
	}
	if got.TSUnix != 1797318957 {
		t.Fatalf("ts_unix = %d, want 1797318957", got.TSUnix)
	}
}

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
