package dao

import (
	"fmt"
	"math"
	"reflect"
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

// TestRollupPurgeScansStepBucketIndex 过期清理按 (step_sec, bucket) 定位。唯一索引的
// 前缀是 agent_id / metric，清理条件用不上——此前每分钟的清理都是全表扫描，且
// DELETE 一进入就持写锁（#157）。
func TestRollupPurgeScansStepBucketIndex(t *testing.T) {
	_, repo := newRollupTestDB(t)
	const start int64 = 1800000000
	seedRollupSamples(t, repo, start)
	if err := repo.StoreRollupRange(t.Context(), start, start+600, 300); err != nil {
		t.Fatalf("store rollup range: %v", err)
	}

	stmt := repo.db.WithContext(t.Context()).Session(&gorm.Session{DryRun: true}).
		Where("step_sec = ? AND bucket < ?", 300, start+300).
		Delete(&model.MetricRollup{}).Statement
	plan := explainPlan(t, repo.db, stmt.SQL.String(), stmt.Vars...)
	if !strings.Contains(plan, "USING INDEX idx_metric_rollup_step_bucket") {
		t.Fatalf("plan %q should locate expired rollups via idx_metric_rollup_step_bucket", plan)
	}
	if strings.Contains(plan, "SCAN metric_rollups") {
		t.Fatalf("plan %q still scans the whole rollup table", plan)
	}
}

// TestRollupPurgeBeforeDeletesOnlyExpiredStep 清理只动指定粒度的过期桶：其它粒度、
// 未过期的桶原样保留；没有过期行时影响 0 行。
func TestRollupPurgeBeforeDeletesOnlyExpiredStep(t *testing.T) {
	gormDB, repo := newRollupTestDB(t)
	const start int64 = 1800000000 // 同时是 300 与 3600 的整数倍
	seedRollupSamples(t, repo, start)
	ctx := t.Context()
	for _, step := range []int{300, 3600} {
		if err := repo.StoreRollupRange(ctx, start, start+3600, step); err != nil {
			t.Fatalf("store rollup range step %d: %v", step, err)
		}
	}
	remaining := func() map[string]int64 {
		var rows []*model.MetricRollup
		if err := gormDB.Order("step_sec, bucket").Find(&rows).Error; err != nil {
			t.Fatalf("load rollups: %v", err)
		}
		out := map[string]int64{}
		for _, row := range rows {
			out[fmt.Sprintf("%d/%d", row.StepSec, row.Bucket)]++
		}
		return out
	}
	k := func(step int, bucket int64) string { return fmt.Sprintf("%d/%d", step, bucket) }
	all := map[string]int64{k(300, start): 3, k(300, start+300): 1, k(300, start+600): 1, k(3600, start): 3}
	if got := remaining(); !reflect.DeepEqual(got, all) {
		t.Fatalf("seeded rollups = %v, want %v", got, all)
	}

	steps := []struct {
		step   int
		cutoff int64
		want   int64 // 预期删除行数
		left   map[string]int64
	}{
		{300, start, 0, all}, // 恰在桶起点上的不算过期
		{300, start + 300, 3, map[string]int64{k(300, start+300): 1, k(300, start+600): 1, k(3600, start): 3}},
		{3600, start + 3600, 3, map[string]int64{k(300, start+300): 1, k(300, start+600): 1}},
		{300, start + 600, 1, map[string]int64{k(300, start+600): 1}},
		{300, start + 7200, 1, map[string]int64{}},
		{300, start + 7200, 0, map[string]int64{}},
	}
	for i, s := range steps {
		n, err := repo.RollupPurgeBefore(ctx, s.step, time.Unix(s.cutoff, 0))
		if err != nil {
			t.Fatalf("purge #%d: %v", i, err)
		}
		if n != s.want {
			t.Fatalf("purge #%d (step %d, cutoff %d) deleted %d rows, want %d", i, s.step, s.cutoff, n, s.want)
		}
		if got := remaining(); !reflect.DeepEqual(got, s.left) {
			t.Fatalf("after purge #%d: left %v, want %v", i, got, s.left)
		}
	}
}

// A second worker can arrive after partial cleanup. Its cursor and rollup
// must not undo a newer pass. The same exercise also runs on MySQL.
func checkRollupRepair(t *testing.T, repo *MetricRepository) {
	t.Helper()
	ctx := t.Context()
	const hour int64 = 1800086400
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	insert := func(value int) {
		stamp := time.Unix(hour+int64(value), 0).UTC()
		must(repo.db.Exec("INSERT INTO metric_samples(agent_id, metric, value, ts, ts_unix) VALUES (?, ?, ?, ?, ?)", 9, "late_count", value, stamp, stamp.Unix()).Error)
	}
	insert(3)
	through, err := repo.LastSampleID(ctx)
	must(err)
	must(repo.RepairRollupHour(ctx, hour, 3600))
	insert(7)
	must(repo.RepairRollupHour(ctx, hour, 3600))
	check := func() {
		var row model.MetricRollup
		must(repo.db.Where("agent_id=? AND metric=? AND step_sec=? AND bucket=?", 9, "late_count", 3600, hour).First(&row).Error)
		if row.Cnt != 2 || row.Sum != 10 || row.Min != 3 || row.Max != 7 || row.Avg != 5 {
			t.Fatalf("partial or duplicated rollup: %+v", row)
		}
	}
	check()
	must(repo.StoreRollupRange(ctx, hour+3600, hour+7200, 3600))
	if _, err := repo.DeleteSamplesThrough(ctx, time.Unix(hour+3600, 0).UTC(), 5000, through); err != nil {
		t.Fatal(err)
	}
	var left int64
	must(repo.db.Model(&model.MetricSample{}).Where("metric = ?", "late_count").Count(&left).Error)
	if left != 1 {
		t.Fatalf("new arrival was included in old deletion set: %d", left)
	}
	must(repo.RepairRollupHour(ctx, hour, 3600))
	must(repo.StoreRollupRange(ctx, hour, hour+3600, 3600))
	check()
	pos, err := repo.RollupStateGet(ctx, 3600)
	if err != nil || pos == nil || pos.LastBucket != hour+3600 {
		t.Fatalf("stale worker moved cursor: %+v err=%v", pos, err)
	}
}

func TestRollupRepairNeverShrinksHistoricalBuckets(t *testing.T) {
	_, repo := newRollupTestDB(t)
	checkRollupRepair(t, repo)
}
