package metric

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/tuxbuddy/manage-service/internal/conf"
	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// setup 每用例独立内存库 + 超管/项目/在线节点 + 分层配置（默认 48h 原始窗口）。
func setup(t *testing.T) (*Service, *model.User, *model.Project, *model.Agent) {
	t.Helper()
	if err := db.Init(&conf.DatabaseConfig{Driver: "sqlite", DBName: ":memory:"}); err != nil {
		t.Fatalf("db init: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.AutoMigrate(); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	old := conf.GlobalConfig
	conf.GlobalConfig = &conf.Config{
		Metric: conf.MetricConfig{
			RetentionHours:    720,
			RawRetentionHours: 48,
			RollupIntervalSec: 60,
		},
	}
	t.Cleanup(func() { conf.GlobalConfig = old })

	ctx := context.Background()
	admin := &model.User{Username: "root", PasswordHash: "x", DisplayName: "root",
		IsSuperAdmin: true, Status: model.UserStatusActive}
	if err := dao.NewUserRepository().Create(ctx, admin); err != nil {
		t.Fatalf("create admin: %v", err)
	}
	project := &model.Project{Name: "demo", OwnerID: admin.ID}
	if err := db.GetDB().WithContext(ctx).Create(project).Error; err != nil {
		t.Fatalf("create project: %v", err)
	}
	agent := &model.Agent{AgentUUID: "m-1", Hostname: "node-m", IP: "10.0.0.9",
		ProjectID: project.ID, Status: model.AgentStatusAllowed, AgentInstalled: true}
	if err := dao.NewAgentRepository().Create(ctx, agent); err != nil {
		t.Fatalf("create agent: %v", err)
	}
	return NewService(), admin, project, agent
}

// alignBucket 返回 step 对齐的历史桶起始（保证已完整封口：end ≤ now-grace）。
func alignBucket(step int, minutesAgo int) int64 {
	now := time.Now().UTC().Unix()
	b := now / int64(step) * int64(step)
	return b - int64(minutesAgo)*60
}

func TestRollupWorkerGeneratesAndSeals(t *testing.T) {
	svc, _, _, agent := setup(t)
	ctx := context.Background()

	b0 := alignBucket(300, 80) // 80 分钟前的 5m 桶（确保所在 1h 桶已封口，避免跨小时边界抖动）
	for i := 0; i < 5; i++ {
		// 与写入路径一致用 UTC：SQLite 的 ts 是 TEXT，rollup 按 ts 范围过滤靠字典序。
		ts := time.Unix(b0+int64(i)*60, 0).UTC()
		row := &model.MetricSample{AgentID: agent.ID, Metric: "cpu_usage",
			Value: float64(10 + i), TS: ts, TSUnix: ts.Unix()}
		if err := svc.metrics.Insert(ctx, []*model.MetricSample{row}); err != nil {
			t.Fatalf("insert sample: %v", err)
		}
	}

	// 此库没有早于 48h 的样本，单轮上限 240 桶。循环调用直到追平 b0。
	state, _ := svc.metrics.RollupStateGet(ctx, 300)
	for i := 0; i < 10 && (state == nil || state.LastBucket < b0); i++ {
		if err := svc.rollupOnce(ctx, 300); err != nil {
			t.Fatalf("rollup 300: %v", err)
		}
		var err error
		state, err = svc.metrics.RollupStateGet(ctx, 300)
		if err != nil {
			t.Fatalf("rollup state: %v", err)
		}
	}
	if state == nil || state.LastBucket < b0 {
		t.Fatalf("state cursor never reached b0: %+v", state)
	}
	var rows []*model.MetricRollup
	if err := db.GetDB().WithContext(ctx).
		Where("agent_id = ? AND metric = ? AND step_sec = 300", agent.ID, "cpu_usage").
		Find(&rows).Error; err != nil {
		t.Fatalf("load rollups: %v", err)
	}
	if len(rows) != 1 || rows[0].Cnt != 5 || rows[0].Avg != 12 {
		t.Fatalf("rollup row wrong: %+v", rows)
	}

	// 幂等：游标已推进，重跑不重复计数。
	if err := svc.rollupOnce(ctx, 300); err != nil {
		t.Fatalf("rollup 300 rerun: %v", err)
	}
	var cnt int64
	_ = db.GetDB().WithContext(ctx).Model(&model.MetricRollup{}).
		Where("agent_id = ? AND step_sec = 300", agent.ID).Count(&cnt).Error
	if cnt != 1 {
		t.Fatalf("rerun should not duplicate rollups, got %d rows", cnt)
	}

	// 1h 粒度同样封口成功（同窗口样本归入其 1h 桶）。
	if err := svc.rollupOnce(ctx, 3600); err != nil {
		t.Fatalf("rollup 3600: %v", err)
	}
	var h1 []*model.MetricRollup
	if err := db.GetDB().WithContext(ctx).
		Where("agent_id = ? AND step_sec = 3600", agent.ID).Find(&h1).Error; err != nil {
		t.Fatalf("load 1h rollups: %v", err)
	}
	if len(h1) != 1 || h1[0].Cnt != 5 {
		t.Fatalf("1h rollup wrong: %+v", h1)
	}
}

func TestAggregateLayerSelection(t *testing.T) {
	svc, admin, project, agent := setup(t)
	ctx := context.Background()
	// 原始窗口压到 1 小时：3h 查询窗口必须落到 rollup 层。
	conf.GlobalConfig.Metric.RawRetentionHours = 1

	now := time.Now().UTC()
	b0 := alignBucket(300, 100) // 100 分钟前的 5m 桶（在 1h 原始窗口外）
	r1 := &model.MetricRollup{AgentID: agent.ID, Metric: "cpu_usage", StepSec: 300,
		Bucket: b0, Avg: 50, Min: 40, Max: 60, Sum: 500, Cnt: 10, UpdatedAt: now}
	r2 := &model.MetricRollup{AgentID: agent.ID, Metric: "cpu_usage", StepSec: 300,
		Bucket: b0 + 300, Avg: 70, Min: 60, Max: 80, Sum: 350, Cnt: 5, UpdatedAt: now}
	if err := svc.metrics.UpsertRollups(ctx, []*model.MetricRollup{r1, r2}); err != nil {
		t.Fatalf("seed rollups: %v", err)
	}
	// 原始层留一个新鲜样本（30m 窗口内）。
	fresh := &model.MetricSample{AgentID: agent.ID, Metric: "cpu_usage",
		Value: 42, TS: now.Add(-10 * time.Minute), TSUnix: now.Add(-10 * time.Minute).Unix()}
	if err := svc.metrics.Insert(ctx, []*model.MetricSample{fresh}); err != nil {
		t.Fatalf("insert fresh: %v", err)
	}

	// 长窗口（3h > 1h 原始窗口）→ rollup 层：avg 按样本数加权 = 850/15。
	q := Query{ProjectID: project.ID, AgentID: agent.ID, Metric: "cpu_usage",
		From: now.Add(-3 * time.Hour), To: now}
	points, coverage, err := svc.Aggregate(ctx, admin, q, 300, "avg")
	if err != nil {
		t.Fatalf("aggregate long window: %v", err)
	}
	// 补尾拼接：rollup 两个旧桶 + 原始层尾窗（10 分钟前的新鲜样本）一个桶。
	if len(points) != 3 {
		t.Fatalf("expected 3 points (2 rollup + 1 raw tail), got %+v", points)
	}
	if points[0].Avg != 50 || points[0].Count != 10 || points[1].Avg != 70 || points[1].Count != 5 {
		t.Fatalf("rollup points wrong: %+v", points)
	}
	if points[2].Avg != 42 || points[2].Count != 1 {
		t.Fatalf("raw tail point wrong: %+v", points[2])
	}
	if coverage.To < points[2].Bucket {
		t.Fatalf("coverage should end at raw tail bucket: %+v", coverage)
	}

	// 短窗口（30m ≤ 原始窗口）→ 原始层：新鲜样本可见。
	q2 := Query{ProjectID: project.ID, AgentID: agent.ID, Metric: "cpu_usage",
		From: now.Add(-30 * time.Minute), To: now}
	points2, _, err := svc.Aggregate(ctx, admin, q2, 60, "avg")
	if err != nil {
		t.Fatalf("aggregate short window: %v", err)
	}
	if len(points2) != 1 || points2[0].Avg != 42 || points2[0].Count != 1 {
		t.Fatalf("raw points wrong: %+v", points2)
	}
}

func TestLatestTableRoundTrip(t *testing.T) {
	svc, admin, _, agent := setup(t)
	ctx := context.Background()
	now := time.Now().UTC()

	mk := func(v float64, m int) []*model.MetricSample {
		return []*model.MetricSample{{
			AgentID: agent.ID, Metric: "cpu_usage", Value: v,
			TS: now.Add(-time.Duration(m) * time.Minute), TSUnix: now.Add(-time.Duration(m) * time.Minute).Unix(),
		}}
	}
	if err := svc.InsertSamples(ctx, mk(11, 5)); err != nil {
		t.Fatalf("insert round1: %v", err)
	}
	if err := svc.InsertSamples(ctx, mk(77, 1)); err != nil {
		t.Fatalf("insert round2: %v", err)
	}

	rows, err := svc.metrics.LatestFromTable(ctx, agent.ID)
	if err != nil || len(rows) != 1 || rows[0].Value != 77 {
		t.Fatalf("latest table wrong: %+v err=%v", rows, err)
	}
	view, err := svc.Latest(ctx, admin, agent.ID)
	if err != nil || len(view) != 1 || view[0].Value != 77 {
		t.Fatalf("service latest wrong: %+v err=%v", view, err)
	}
}

func TestPurgeBatches(t *testing.T) {
	svc, _, _, agent := setup(t)
	ctx := context.Background()
	now := time.Now().UTC()

	old := purgeBatchSize
	purgeBatchSize = 2
	t.Cleanup(func() { purgeBatchSize = old })

	for i := 0; i < 5; i++ {
		ts := now.Add(-72 * time.Hour)
		row := &model.MetricSample{AgentID: agent.ID, Metric: "cpu_usage",
			Value: float64(i), TS: ts, TSUnix: ts.Unix()}
		if err := svc.metrics.Insert(ctx, []*model.MetricSample{row}); err != nil {
			t.Fatalf("insert old: %v", err)
		}
	}
	freshTS := now.Add(-time.Minute)
	fresh := &model.MetricSample{AgentID: agent.ID, Metric: "cpu_usage",
		Value: 1, TS: freshTS, TSUnix: freshTS.Unix()}
	if err := svc.metrics.Insert(ctx, []*model.MetricSample{fresh}); err != nil {
		t.Fatalf("insert fresh: %v", err)
	}

	removed, err := svc.PurgeBefore(ctx, now.Add(-48*time.Hour))
	if err != nil {
		t.Fatalf("purge: %v", err)
	}
	if removed != 5 {
		t.Fatalf("expected 5 purged, got %d", removed)
	}
	var remain int64
	_ = db.GetDB().WithContext(ctx).Model(&model.MetricSample{}).Count(&remain).Error
	if remain != 1 {
		t.Fatalf("fresh sample should survive, got %d rows", remain)
	}
}

// TestNextPurgeBatchSize 批量随单批耗时自适应：慢则减半到下限，快则加倍到上限，居中不变。
func TestNextPurgeBatchSize(t *testing.T) {
	cases := []struct {
		prev    int
		elapsed time.Duration
		want    int
	}{
		{5000, time.Second, 2500},
		{2500, 900 * time.Millisecond, 1250},
		{300, 5 * time.Second, 250},
		{250, 10 * time.Second, 250}, // 已在下限：不再减
		{250, 10 * time.Millisecond, 500},
		{2500, 20 * time.Millisecond, 5000},
		{5000, time.Millisecond, 5000},       // 已在上限：不再增
		{1000, 200 * time.Millisecond, 1000}, // 舒适区：不变
	}
	for _, c := range cases {
		if got := nextPurgeBatchSize(c.prev, c.elapsed); got != c.want {
			t.Fatalf("nextPurgeBatchSize(%d, %v) = %d, want %d", c.prev, c.elapsed, got, c.want)
		}
	}
}

// TestPurgeThrottledStillRemovesAll 自适应批量 + 批间让出不会漏删：行数多于起始批量时
// 仍逐批删净，且只删过期行。
func TestPurgeThrottledStillRemovesAll(t *testing.T) {
	svc, _, _, agent := setup(t)
	ctx := context.Background()
	now := time.Now().UTC()

	old := purgeBatchSize
	purgeBatchSize = purgeBatchMin
	t.Cleanup(func() { purgeBatchSize = old })

	for i := 0; i < 2*purgeBatchMin+37; i++ {
		age := 72 * time.Hour
		if i%3 == 0 {
			age = 100 * time.Hour
		}
		insertAgedSample(t, svc, agent, age)
	}
	insertAgedSample(t, svc, agent, time.Hour)
	insertAgedSample(t, svc, agent, 47*time.Hour)

	removed, err := svc.PurgeBefore(ctx, now.Add(-48*time.Hour))
	if err != nil {
		t.Fatalf("purge: %v", err)
	}
	if want := int64(2*purgeBatchMin + 37); removed != want {
		t.Fatalf("expected %d purged, got %d", want, removed)
	}
	var remain int64
	_ = db.GetDB().WithContext(ctx).Model(&model.MetricSample{}).Count(&remain).Error
	if remain != 2 {
		t.Fatalf("1h/47h samples should survive, got %d rows", remain)
	}
}

// TestRollupWaitsForGraceAndReplays 重放完整桶时按原始数据覆盖，不能累加旧结果。
func TestRollupWaitsForGraceAndReplays(t *testing.T) {
	svc, _, _, agent := setup(t)
	ctx := t.Context()
	const start int64 = 1800000000
	if err := svc.metrics.RollupStateSet(ctx, 300, start-300); err != nil {
		t.Fatal(err)
	}
	insert := func(ts int64, val float64) {
		t.Helper()
		if err := svc.metrics.Insert(ctx, []*model.MetricSample{{
			AgentID: agent.ID, Metric: "test.replay", TS: time.Unix(ts, 0).UTC(), Value: val,
		}}); err != nil {
			t.Fatal(err)
		}
	}
	insert(start+10, 2)
	sealAt := start + 300 + int64(rollupLateGraceSec)
	if err := svc.rollupAt(ctx, 300, sealAt-1); err != nil {
		t.Fatal(err)
	}
	state, err := svc.metrics.RollupStateGet(ctx, 300)
	if err != nil || state == nil || state.LastBucket != start-300 {
		t.Fatalf("cursor advanced before the grace period ended: %+v, %v", state, err)
	}
	insert(start+299, 6)
	insert(start+300, 100)
	if err := svc.rollupAt(ctx, 300, sealAt); err != nil {
		t.Fatal(err)
	}
	for pass := range 2 {
		if pass == 1 {
			if err := svc.metrics.StoreRollupRange(ctx, start, start+300, 300); err != nil {
				t.Fatal(err)
			}
		}
		var rows []model.MetricRollup
		if err := db.GetDB().Find(&rows).Error; err != nil {
			t.Fatal(err)
		}
		if len(rows) != 1 || rows[0].Bucket != start || rows[0].Cnt != 2 ||
			rows[0].Sum != 8 || rows[0].Avg != 4 || rows[0].Min != 2 || rows[0].Max != 6 {
			t.Fatalf("incorrect snapshot on pass %d: %+v", pass+1, rows)
		}
	}
}

// ---- 原始样本保留窗口：分层开启时按 raw_retention_hours 清理，且不超过 rollup 游标 ----

// insertAgedSample 按相对 now 的年龄写入一条样本。
func insertAgedSample(t *testing.T, svc *Service, agent *model.Agent, age time.Duration) {
	t.Helper()
	ts := time.Now().UTC().Add(-age)
	if err := svc.metrics.Insert(context.Background(), []*model.MetricSample{{
		AgentID: agent.ID, Metric: "cpu_usage", Value: 1, TS: ts, TSUnix: ts.Unix()}}); err != nil {
		t.Fatalf("insert sample: %v", err)
	}
}

// samplesOlderThan 返回早于 cutoff 的残留样本数。
func samplesOlderThan(t *testing.T, ctx context.Context, cutoff time.Time) int64 {
	t.Helper()
	var n int64
	if err := db.GetDB().WithContext(ctx).Model(&model.MetricSample{}).
		Where("ts < ?", cutoff).Count(&n).Error; err != nil {
		t.Fatalf("count: %v", err)
	}
	return n
}

// Use the planner's clock for both tiers. A later wall clock could place a
// supposedly sealed bucket ahead of a replay or an hour-aligned upgrade.
func setRollupCursor(t *testing.T, svc *Service, ctx context.Context, now time.Time, age time.Duration) time.Time {
	t.Helper()
	if err := svc.metrics.RollupStateSet(ctx, 3600, now.UTC().Truncate(time.Hour).Add(-time.Hour).Unix()); err != nil {
		t.Fatal(err)
	}
	bucket := now.UTC().Add(-age).Truncate(5 * time.Minute).Unix()
	if err := svc.metrics.RollupStateSet(ctx, 300, bucket); err != nil {
		t.Fatalf("set cursor: %v", err)
	}
	return time.Unix(bucket, 0).UTC()
}

// A cursor names the start of a bucket. At the last instant of an open
// bucket it cannot justify shrinking the window, even if the other tier is ready.
func TestRetentionOnlyAfterBucketCloses(t *testing.T) {
	svc, _, _, _ := setup(t)
	ctx := t.Context()
	start := time.Date(2025, 3, 1, 0, 0, 0, 0, time.UTC)
	for _, step := range []int{300, 3600} {
		span := time.Duration(step) * time.Second
		t.Run(span.String(), func(t *testing.T) {
			setRollupCursor(t, svc, ctx, start, 10*time.Minute)
			if err := svc.metrics.RollupStateSet(ctx, step, start.Unix()); err != nil {
				t.Fatal(err)
			}
			closed := start.Add(span)
			open := closed.Add(-time.Nanosecond)
			plan := svc.retentionPlan(ctx, open, 720)
			if !plan.cutoff.Equal(open.Add(-720*time.Hour)) || !reflect.DeepEqual(plan.waiting, []int{step}) {
				t.Fatalf("open bucket at %s: cutoff=%s waiting=%v", open, plan.cutoff, plan.waiting)
			}
			plan = svc.retentionPlan(ctx, closed, 720)
			if !plan.cutoff.Equal(closed.Add(-48*time.Hour)) || len(plan.waiting) != 0 {
				t.Fatalf("closed bucket at %s: cutoff=%s waiting=%v", closed, plan.cutoff, plan.waiting)
			}
		})
	}
}

// TestRetentionPurgesAtRawWindow 分层开启：原始样本按 raw_retention_hours（48h）清理，
// 而不是按更长的 retention_hours（168h）——README / CHANGELOG 宣称的短保留此前并未生效。
func TestRetentionPurgesAtRawWindow(t *testing.T) {
	svc, _, _, agent := setup(t)
	ctx := context.Background()
	conf.GlobalConfig.Metric.RetentionHours = 168
	conf.GlobalConfig.Metric.RawRetentionHours = 48
	now := time.Now().UTC()
	setRollupCursor(t, svc, ctx, now, 10*time.Minute)
	for _, age := range []time.Duration{72 * time.Hour, 50 * time.Hour, 47 * time.Hour, time.Hour} {
		insertAgedSample(t, svc, agent, age)
	}

	cutoff, heldBack := svc.retentionCutoff(ctx, now, 168)
	if heldBack {
		t.Fatalf("游标在 10 分钟前，不应压后截止点")
	}
	if want := now.Add(-48 * time.Hour); cutoff.Sub(want) != 0 {
		t.Fatalf("cutoff = %v, want %v", cutoff, want)
	}
	removed, err := svc.PurgeBefore(ctx, cutoff)
	if err != nil || removed != 2 {
		t.Fatalf("expected 2 purged (72h/50h), got %d err=%v", removed, err)
	}
	if left := samplesOlderThan(t, ctx, now.Add(-48*time.Hour)); left != 0 {
		t.Fatalf("expired samples remain: %d", left)
	}
	var remain int64
	_ = db.GetDB().WithContext(ctx).Model(&model.MetricSample{}).Count(&remain).Error
	if remain != 2 {
		t.Fatalf("47h/1h samples should survive, got %d rows", remain)
	}
}

// TestRetentionHeldBackByRollupCursor rollup 游标卡住：清理停在游标处，
// 游标与原始窗口之间的样本保留（宁多留，不删未汇总的数据）。
func TestRetentionHeldBackByRollupCursor(t *testing.T) {
	svc, _, _, agent := setup(t)
	ctx := context.Background()
	conf.GlobalConfig.Metric.RetentionHours = 168
	conf.GlobalConfig.Metric.RawRetentionHours = 48
	now := time.Now().UTC()
	cursor := setRollupCursor(t, svc, ctx, now, 60*time.Hour)
	for _, age := range []time.Duration{72 * time.Hour, 55 * time.Hour, 47 * time.Hour} {
		insertAgedSample(t, svc, agent, age)
	}

	cutoff, heldBack := svc.retentionCutoff(ctx, now, 168)
	if !heldBack {
		t.Fatalf("游标落后于原始窗口，应报告压后")
	}
	if !cutoff.Equal(cursor) {
		t.Fatalf("cutoff = %v, want cursor %v", cutoff, cursor)
	}
	removed, err := svc.PurgeBefore(ctx, cutoff)
	if err != nil || removed != 1 {
		t.Fatalf("expected only the 72h sample purged, got %d err=%v", removed, err)
	}
	var remain int64
	_ = db.GetDB().WithContext(ctx).Model(&model.MetricSample{}).Count(&remain).Error
	if remain != 2 {
		t.Fatalf("55h (未汇总) 与 47h 样本应保留，got %d rows", remain)
	}
}

// TestRetentionTieringDisabledKeepsHardWindow raw_retention_hours=0（禁用分层）：
// 原始样本按 retention_hours 全量保留，游标不参与。
func TestRetentionTieringDisabledKeepsHardWindow(t *testing.T) {
	svc, _, _, agent := setup(t)
	ctx := context.Background()
	conf.GlobalConfig.Metric.RetentionHours = 168
	conf.GlobalConfig.Metric.RawRetentionHours = 0
	now := time.Now().UTC()
	setRollupCursor(t, svc, ctx, now, 10*time.Minute)
	insertAgedSample(t, svc, agent, 100*time.Hour)
	insertAgedSample(t, svc, agent, 200*time.Hour)

	cutoff, heldBack := svc.retentionCutoff(ctx, now, 168)
	if heldBack || !cutoff.Equal(now.Add(-168*time.Hour)) {
		t.Fatalf("cutoff = %v heldBack=%v, want 168h 前", cutoff, heldBack)
	}
	removed, err := svc.PurgeBefore(ctx, cutoff)
	if err != nil || removed != 1 {
		t.Fatalf("expected only the 200h sample purged, got %d err=%v", removed, err)
	}
}

// TestRetentionWithoutRollupCursorFallsBackToHardWindow 游标不存在（rollup 从未成功）：
// 不缩短到原始窗口，只按 retention_hours 清理。
func TestRetentionWithoutRollupCursorFallsBackToHardWindow(t *testing.T) {
	svc, _, _, agent := setup(t)
	ctx := context.Background()
	conf.GlobalConfig.Metric.RetentionHours = 168
	conf.GlobalConfig.Metric.RawRetentionHours = 48
	now := time.Now().UTC()
	insertAgedSample(t, svc, agent, 72*time.Hour)
	insertAgedSample(t, svc, agent, 200*time.Hour)

	cutoff, heldBack := svc.retentionCutoff(ctx, now, 168)
	if !heldBack || !cutoff.Equal(now.Add(-168*time.Hour)) {
		t.Fatalf("cutoff = %v heldBack=%v, want 168h 前", cutoff, heldBack)
	}
	removed, err := svc.PurgeBefore(ctx, cutoff)
	if err != nil || removed != 1 {
		t.Fatalf("expected only the 200h sample purged, got %d err=%v", removed, err)
	}
}

// TestRetentionRawWindowLongerThanHardWindow 原始窗口比硬保留窗口长时以硬窗口为准。
func TestRetentionRawWindowLongerThanHardWindow(t *testing.T) {
	svc, _, _, agent := setup(t)
	ctx := context.Background()
	conf.GlobalConfig.Metric.RetentionHours = 48
	conf.GlobalConfig.Metric.RawRetentionHours = 720
	now := time.Now().UTC()
	setRollupCursor(t, svc, ctx, now, 10*time.Minute)
	insertAgedSample(t, svc, agent, 100*time.Hour)
	insertAgedSample(t, svc, agent, 40*time.Hour)

	cutoff, heldBack := svc.retentionCutoff(ctx, now, 48)
	if heldBack || !cutoff.Equal(now.Add(-48*time.Hour)) {
		t.Fatalf("cutoff = %v heldBack=%v, want 48h 前", cutoff, heldBack)
	}
	removed, err := svc.PurgeBefore(ctx, cutoff)
	if err != nil || removed != 1 {
		t.Fatalf("expected the 100h sample purged, got %d err=%v", removed, err)
	}
}

// nopLogger RunRetention 的空日志实现。
type nopLogger struct{}

func (nopLogger) Info(string, ...interface{}) {}
func (nopLogger) Warn(string, ...interface{}) {}

// hookDeleteSamples 注入批量删除的故障钩子，并在测试结束后还原。
func hookDeleteSamples(t *testing.T, fn func(ctx context.Context, s *Service, cutoff time.Time, limit int) (int64, error)) {
	t.Helper()
	oldFn, oldBackoff := deleteSamplesBatch, purgeBusyBackoff
	t.Cleanup(func() { deleteSamplesBatch, purgeBusyBackoff = oldFn, oldBackoff })
	deleteSamplesBatch = fn
	purgeBusyBackoff = time.Millisecond
}

// TestPurgePauseYieldsAtLeastBatchTime 批间让出与上一批耗时等长（占空比不超过一半），
// 快批也不低于最小让出。
func TestPurgePauseYieldsAtLeastBatchTime(t *testing.T) {
	if got := purgePause(3 * time.Millisecond); got != purgeBatchPause {
		t.Fatalf("pause(3ms) = %v, want min %v", got, purgeBatchPause)
	}
	if got := purgePause(700 * time.Millisecond); got != 700*time.Millisecond {
		t.Fatalf("pause(700ms) = %v, want 700ms", got)
	}
}

// TestPurgeRetriesBusyThenResumes 撞锁不放弃本轮：前两次 SQLITE_BUSY 后退避重试，
// 仍删净过期行。
func TestPurgeRetriesBusyThenResumes(t *testing.T) {
	svc, _, _, agent := setup(t)
	ctx := context.Background()
	now := time.Now().UTC()
	for i := 0; i < 3; i++ {
		insertAgedSample(t, svc, agent, 72*time.Hour)
	}
	insertAgedSample(t, svc, agent, time.Hour)

	calls := 0
	hookDeleteSamples(t, func(ctx context.Context, s *Service, cutoff time.Time, limit int) (int64, error) {
		calls++
		if calls <= 2 {
			return 0, errors.New("database is locked (5) (SQLITE_BUSY)")
		}
		return s.metrics.DeleteSamplesBatch(ctx, cutoff, limit)
	})
	removed, err := svc.PurgeBefore(ctx, now.Add(-48*time.Hour))
	if err != nil || removed != 3 {
		t.Fatalf("purge after busy: removed %d err %v, want 3 / nil", removed, err)
	}
	if calls != 3 {
		t.Fatalf("delete calls = %d, want 3 (2 busy + 1 real)", calls)
	}
}

// TestPurgeGivesUpAfterRepeatedBusy 连续撞锁达到上限才放弃本轮，并带回已删行数。
func TestPurgeGivesUpAfterRepeatedBusy(t *testing.T) {
	svc, _, _, _ := setup(t)
	calls := 0
	hookDeleteSamples(t, func(context.Context, *Service, time.Time, int) (int64, error) {
		calls++
		return 0, errors.New("database is locked (5) (SQLITE_BUSY)")
	})
	removed, err := svc.PurgeBefore(context.Background(), time.Now().Add(-time.Hour))
	if err == nil || !isBusyLockErr(err) {
		t.Fatalf("want busy error after giving up, got %v", err)
	}
	if calls != purgeBusyRetries {
		t.Fatalf("delete calls = %d, want %d", calls, purgeBusyRetries)
	}
	if removed != 0 {
		t.Fatalf("removed = %d, want 0", removed)
	}
}

// TestPurgeDoesNotRetryOtherErrors 非撞锁错误立即返回，不重试。
func TestPurgeDoesNotRetryOtherErrors(t *testing.T) {
	svc, _, _, _ := setup(t)
	calls := 0
	hookDeleteSamples(t, func(context.Context, *Service, time.Time, int) (int64, error) {
		calls++
		return 0, errors.New("disk I/O error")
	})
	if _, err := svc.PurgeBefore(context.Background(), time.Now().Add(-time.Hour)); err == nil {
		t.Fatal("want error, got nil")
	}
	if calls != 1 {
		t.Fatalf("delete calls = %d, want 1", calls)
	}
}

// TestRunRetentionStaggersFirstRun 首次清理错开「启动满一小时」的那一刻：其余几套
// 小时级清理都集中在那一秒触发，SQLite 单写者下会互相撞锁。
func TestRunRetentionStaggersFirstRun(t *testing.T) {
	svc, _, _, _ := setup(t)
	firstPurge := make(chan time.Time, 1)
	hookDeleteSamples(t, func(context.Context, *Service, time.Time, int) (int64, error) {
		select {
		case firstPurge <- time.Now():
		default:
		}
		return 0, nil
	})
	oldStagger, oldInterval := retentionStagger, retentionInterval
	t.Cleanup(func() { retentionStagger, retentionInterval = oldStagger, oldInterval })
	retentionStagger, retentionInterval = 60*time.Millisecond, 5*time.Millisecond

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	// 等待后台循环退出，再由 t.Cleanup 恢复测试钩子、配置及数据库。
	defer func() {
		cancel()
		<-done
	}()
	started := time.Now()
	go func() {
		defer close(done)
		svc.RunRetention(ctx, 48, nopLogger{})
	}()

	select {
	case first := <-firstPurge:
		if elapsed := first.Sub(started); elapsed < retentionStagger {
			t.Fatalf("purge ran after %s, before the stagger %s elapsed", elapsed, retentionStagger)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("purge never ran after the stagger elapsed")
	}
}

// TestPurgeBatchDoesNotOscillate 被判定过慢的批量本轮不再长回去：慢盘上 2000 行一批
// 偶尔超过阈值、1000 行又快到翻倍，会在两者之间来回振荡并反复刷 shrunk 告警
// （20 环境一轮清理 46 条）。
func TestPurgeBatchDoesNotOscillate(t *testing.T) {
	svc, _, _, _ := setup(t)
	old := purgeBatchSize
	purgeBatchSize = 250
	t.Cleanup(func() { purgeBatchSize = old })

	var limits []int
	hookDeleteSamples(t, func(ctx context.Context, s *Service, cutoff time.Time, limit int) (int64, error) {
		limits = append(limits, limit)
		switch {
		case len(limits) < 6 && limit >= 500:
			// 这块盘扛不住 500 行一批：每到这里都超过收缩阈值。
			time.Sleep(purgeBatchShrinkOver + 50*time.Millisecond)
			return int64(limit), nil
		case len(limits) < 6:
			return int64(limit), nil
		}
		return 0, nil
	})
	removed, err := svc.PurgeBefore(context.Background(), time.Now().Add(-time.Hour))
	if err != nil {
		t.Fatalf("purge: %v", err)
	}
	// 250（快，翻倍）→ 500（慢，减半并封顶）→ 之后一直是 250，直到没有过期行。
	if want := []int{250, 500, 250, 250, 250, 250}; !reflect.DeepEqual(limits, want) {
		t.Fatalf("batch sequence = %v, want %v", limits, want)
	}
	if removed != 1500 {
		t.Fatalf("removed = %d, want 1500", removed)
	}
}
