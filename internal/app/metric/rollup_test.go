package metric

import (
	"context"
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
		ts := time.Unix(b0+int64(i)*60, 0)
		row := &model.MetricSample{AgentID: agent.ID, Metric: "cpu_usage",
			Value: float64(10 + i), TS: ts, TSUnix: ts.Unix()}
		if err := svc.metrics.Insert(ctx, []*model.MetricSample{row}); err != nil {
			t.Fatalf("insert sample: %v", err)
		}
	}

	// 首轮回放从 48h 前开始、单轮上限 240 桶：循环调用直到追平 b0。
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
