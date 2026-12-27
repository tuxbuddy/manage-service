package dao

import (
	"fmt"
	"math"
	"strings"
	"testing"
	"time"

	"gorm.io/gorm"

	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// newRollupTestDB 打开独立内存 sqlite 并建齐 rollup 涉及的表（采样 + 汇总 + 游标）。
func newRollupTestDB(t *testing.T) (*gorm.DB, *MetricRepository) {
	t.Helper()
	gormDB, err := openTestSQLite(t, "file:"+t.Name()+"?mode=memory&cache=shared")
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	if err := gormDB.AutoMigrate(&model.MetricSample{}, &model.MetricRollup{}, &model.MetricRollupState{}); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	return gormDB, &MetricRepository{db: gormDB}
}

// seedRollupSamples 写入跨两个 5m 桶的样本：段外首尾各一行、桶边界上各一行，
// 外加一行亚秒时间的样本（SQLite 的 ts 是 TEXT，范围比较靠字典序）。
// ts_unix 由 BeforeCreate 按 ts 派生，与生产写入路径一致。
func seedRollupSamples(t *testing.T, repo *MetricRepository, start int64) {
	t.Helper()
	for _, s := range []struct {
		agent  uint64
		metric string
		sec    int64
		nsec   int64
		value  float64
	}{
		{1, "cpu", -1, 0, 100},        // 段外：start-1
		{1, "cpu", 0, 0, 10},          // 桶 1 下边界
		{1, "cpu", 61, 500000000, 20}, // 桶 1，亚秒
		{1, "cpu", 299, 0, 30},        // 桶 1 上边界内侧
		{2, "cpu", 299, 0, 50},        // 另一节点
		{2, "mem", 100, 0, 70},        // 另一指标
		{1, "cpu", 300, 0, 40},        // 桶 2 下边界
		{1, "cpu", 599, 0, 60},        // 桶 2 上边界内侧
		{1, "cpu", 600, 0, 90},        // 段外：end
	} {
		row := &model.MetricSample{AgentID: s.agent, Metric: s.metric, Value: s.value,
			TS: time.Unix(start+s.sec, s.nsec).UTC()}
		if err := repo.db.Create(row).Error; err != nil {
			t.Fatalf("insert sample %+v: %v", s, err)
		}
	}
}

// TestRollupRawBucketsRangeScansTsIndex rawBuckets 是全主机汇总，带不上覆盖索引的
// agent_id / metric 前缀，只按 ts_unix 过滤就是整个覆盖索引扫描（#156：1480 万行的
// 库每 5 分钟扫 16–17s）。ts 范围条件必须让计划先走独立 ts 索引。
func TestRollupRawBucketsRangeScansTsIndex(t *testing.T) {
	_, repo := newRollupTestDB(t)
	const start int64 = 1800000000
	seedRollupSamples(t, repo, start)

	var rows []*model.MetricRollup
	stmt := repo.rawBuckets(t.Context(), start, start+600, 300).
		Session(&gorm.Session{DryRun: true}).Find(&rows).Statement
	plan := explainPlan(t, repo.db, stmt.SQL.String(), stmt.Vars...)
	if !strings.Contains(plan, "SEARCH m USING INDEX idx_metric_samples_ts") {
		t.Fatalf("plan %q should range-search metric_samples via idx_metric_samples_ts", plan)
	}
	if strings.Contains(plan, "SCAN m") {
		t.Fatalf("plan %q still scans the whole table/covering index", plan)
	}
}

// TestRollupSQLiteBucketRangeResults ts 范围只是 ts_unix 过滤的超集：结果与只按
// ts_unix 过滤时一致——段外首尾不计，桶边界与亚秒样本不漏。
func TestRollupSQLiteBucketRangeResults(t *testing.T) {
	gormDB, repo := newRollupTestDB(t)
	const start int64 = 1800000000
	seedRollupSamples(t, repo, start)
	ctx := t.Context()

	rows, err := repo.AggregateRawBucketRange(ctx, start, start+600, 300)
	if err != nil {
		t.Fatalf("aggregate: %v", err)
	}
	want := map[string]struct {
		cnt int64
		avg float64
	}{
		fmt.Sprintf("1/cpu/%d", start):     {3, 20}, // 10 20 30
		fmt.Sprintf("1/cpu/%d", start+300): {2, 50}, // 40 60
		fmt.Sprintf("2/cpu/%d", start):     {1, 50},
		fmt.Sprintf("2/mem/%d", start):     {1, 70},
	}
	if len(rows) != len(want) {
		t.Fatalf("got %d groups, want %d: %+v", len(rows), len(want), rows)
	}
	for _, row := range rows {
		key := fmt.Sprintf("%d/%s/%d", row.AgentID, row.Metric, row.Bucket)
		w, ok := want[key]
		if !ok {
			t.Fatalf("unexpected group %s: %+v", key, row)
		}
		if row.Cnt != w.cnt || math.Abs(row.Avg-w.avg) > 1e-9 {
			t.Fatalf("group %s = cnt %d avg %v, want cnt %d avg %v", key, row.Cnt, row.Avg, w.cnt, w.avg)
		}
	}

	// 落库路径同样只含段内样本，重复提交不累加。
	for range 2 {
		if err := repo.StoreRollupRange(ctx, start, start+600, 300); err != nil {
			t.Fatalf("store rollup range: %v", err)
		}
	}
	var stored int64
	if err := gormDB.Model(&model.MetricRollup{}).Count(&stored).Error; err != nil {
		t.Fatalf("count rollups: %v", err)
	}
	if stored != int64(len(want)) {
		t.Fatalf("stored rollups = %d, want %d", stored, len(want))
	}
	state, err := repo.RollupStateGet(ctx, 300)
	if err != nil || state == nil || state.LastBucket != start+300 {
		t.Fatalf("rollup state = %+v, %v; want last_bucket %d", state, err, start+300)
	}
}
