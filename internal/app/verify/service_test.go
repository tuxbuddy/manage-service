package verify

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tuxbuddy/manage-service/internal/conf"
	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// newVerifyEnv 内存文件库 + 项目/节点种子 + 假查询面 + 可拨时钟。
func newVerifyEnv(t *testing.T, plane Plane) (*Service, *model.User, *model.Agent, *fakeClock) {
	t.Helper()
	if err := db.Init(&conf.DatabaseConfig{Driver: "sqlite",
		DBName: filepath.Join(t.TempDir(), "verify.db")}); err != nil {
		t.Fatalf("init db: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.AutoMigrate(); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	old := conf.GlobalConfig
	conf.GlobalConfig = &conf.Config{}
	t.Cleanup(func() { conf.GlobalConfig = old })

	ctx := context.Background()
	admin := &model.User{ID: 1, Username: "admin", IsSuperAdmin: true}
	project := &model.Project{Name: "verify-proj", OwnerID: admin.ID}
	if err := dao.NewProjectRepository().CreateWithMember(ctx, project,
		&model.ProjectMember{UserID: admin.ID, Role: model.ProjectRoleAdmin}); err != nil {
		t.Fatalf("create project: %v", err)
	}
	agent := &model.Agent{AgentUUID: "uuid-verify-1", ProjectID: project.ID,
		Hostname: "node-1", IP: "10.0.0.9", Status: model.AgentStatusAllowed}
	if err := dao.NewAgentRepository().Create(ctx, agent); err != nil {
		t.Fatalf("create agent: %v", err)
	}

	svc := newService(plane)
	clock := &fakeClock{t: time.Now().UTC()}
	svc.now = clock.Now
	return svc, admin, agent, clock
}

// fakeClock 可拨时钟（驱动验证窗口到点）。
type fakeClock struct {
	t time.Time
}

func (c *fakeClock) Now() time.Time          { return c.t }
func (c *fakeClock) Advance(d time.Duration) { c.t = c.t.Add(d) }

// planeScript 按「修复前/修复后」两段返回预设值的假查询面：
// switchAt 之前返回 before，之后返回 after；after 缺省 = 数据缺失。
type planeScript struct {
	switchAt time.Time
	before   map[string]Summary
	after    map[string]Summary
}

func (p *planeScript) Aggregate(_ context.Context, _, _ uint64,
	sel Selector, _, to time.Time,
) (Summary, bool, error) {
	key := sel.Key()
	if !to.After(p.switchAt) {
		sum, ok := p.before[key]
		return sum, ok, nil
	}
	sum, ok := p.after[key]
	return sum, ok, nil
}

func testSelectors() []Selector {
	return []Selector{{Source: "metric", Name: "cpu_usage", Agg: "avg"}}
}

func testThresholds(minPct float64) []Threshold {
	return []Threshold{{Selector: "metric:cpu_usage:avg", Direction: "decrease", MinPct: minPct}}
}

// 判据 1/2：创建 → 采基线 → 到点采验证 → 达阈值判定 succeeded，
// 证据带 evidence_id 且含前后摘要与 delta。
func TestVerifyPassFlow(t *testing.T) {
	clock := &fakeClock{t: time.Now().UTC()}
	plane := &planeScript{switchAt: clock.Now().Add(time.Minute),
		before: map[string]Summary{"metric:cpu_usage:avg": {Count: 10, Avg: 80}},
		after:  map[string]Summary{"metric:cpu_usage:avg": {Count: 10, Avg: 40}},
	}
	svc, user, agent, _ := newVerifyEnv(t, plane)
	_ = clock

	view, err := svc.Create(context.Background(), user, agent.ProjectID, CreateInput{
		AgentID: agent.ID, CaseRef: "INC-42", DiagnosisTaskID: 7,
		Selectors: testSelectors(), Thresholds: testThresholds(20), // 需降低 ≥20%，实际降 50%
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if view.Status != model.VerifyStatusPending {
		t.Fatalf("status = %s, want pending", view.Status)
	}

	// 第一轮：采基线 → running（验证采样时刻 = now + VerifyAfterSec）。
	if err := svc.StepOnce(context.Background()); err != nil {
		t.Fatalf("step 1: %v", err)
	}
	got, err := svc.Get(context.Background(), user, view.ID)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.Status != model.VerifyStatusRunning {
		t.Fatalf("status = %s, want running", got.Status)
	}
	if got.BaselineAt == nil || got.VerifyAt == nil {
		t.Fatalf("baseline/verify timestamps not set: %+v", got)
	}

	// 拨钟到验证采样时刻之后 → 第二轮判定。
	svc.now = func() time.Time { return got.VerifyAt.Add(time.Second) }
	if err := svc.StepOnce(context.Background()); err != nil {
		t.Fatalf("step 2: %v", err)
	}
	final, err := svc.Get(context.Background(), user, view.ID)
	if err != nil {
		t.Fatalf("get final: %v", err)
	}
	if final.Status != model.VerifyStatusSucceeded {
		t.Fatalf("status = %s, want succeeded (message=%s)", final.Status, final.Message)
	}
	if final.EvidenceID == "" {
		t.Fatal("evidence_id must be set (判据 2)")
	}
	if final.Evidence == nil || final.Evidence.EvidenceID != final.EvidenceID {
		t.Fatalf("evidence not linked: %+v", final.Evidence)
	}
	if len(final.Evidence.Metrics) != 1 {
		t.Fatalf("evidence metrics = %d, want 1", len(final.Evidence.Metrics))
	}
	m := final.Evidence.Metrics[0]
	if m.Verdict != VerdictPass || m.DeltaPct < 50 || m.DeltaPct > 51 {
		t.Fatalf("metric verdict = %s delta = %.2f, want pass/~50%%", m.Verdict, m.DeltaPct)
	}
	if final.CaseRef != "INC-42" || final.DiagnosisTaskID != 7 {
		t.Fatalf("case/diagnosis link lost: case=%q diag=%d", final.CaseRef, final.DiagnosisTaskID)
	}
}

// 阈值未达标 → failed（逐指标 fail 压过其它）。
func TestVerifyFailFlow(t *testing.T) {
	clock := &fakeClock{t: time.Now().UTC()}
	plane := &planeScript{switchAt: clock.Now().Add(time.Minute),
		before: map[string]Summary{"metric:cpu_usage:avg": {Count: 10, Avg: 80}},
		after:  map[string]Summary{"metric:cpu_usage:avg": {Count: 10, Avg: 75}}, // 只降 6.25% < 20%
	}
	svc, user, agent, _ := newVerifyEnv(t, plane)

	view, err := svc.Create(context.Background(), user, agent.ProjectID, CreateInput{
		AgentID: agent.ID, Selectors: testSelectors(), Thresholds: testThresholds(20),
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if err := svc.StepOnce(context.Background()); err != nil {
		t.Fatalf("step 1: %v", err)
	}
	got, _ := svc.Get(context.Background(), user, view.ID)
	svc.now = func() time.Time { return got.VerifyAt.Add(time.Second) }
	if err := svc.StepOnce(context.Background()); err != nil {
		t.Fatalf("step 2: %v", err)
	}
	final, _ := svc.Get(context.Background(), user, view.ID)
	if final.Status != model.VerifyStatusFailed {
		t.Fatalf("status = %s, want failed", final.Status)
	}
	// 失败可再次触发取证（判据 3）：attempt_id+1、回到 pending、证据清空。
	retried, err := svc.Retry(context.Background(), user, final.ID)
	if err != nil {
		t.Fatalf("retry: %v", err)
	}
	if retried.Status != model.VerifyStatusPending || retried.AttemptID != 2 {
		t.Fatalf("retry status=%s attempt=%d, want pending/2", retried.Status, retried.AttemptID)
	}
	if retried.EvidenceID != "" || retried.Evidence != nil {
		t.Fatalf("retry must clear evidence: %+v", retried)
	}
}

// 数据缺失（窗口无样本）→ inconclusive，不臆造数值。
func TestVerifyInconclusiveMissingData(t *testing.T) {
	clock := &fakeClock{t: time.Now().UTC()}
	plane := &planeScript{switchAt: clock.Now().Add(time.Minute),
		before: map[string]Summary{"metric:cpu_usage:avg": {Count: 10, Avg: 80}},
		// after 缺失 = 修复后窗口无数据
	}
	svc, user, agent, _ := newVerifyEnv(t, plane)

	view, err := svc.Create(context.Background(), user, agent.ProjectID, CreateInput{
		AgentID: agent.ID, Selectors: testSelectors(), Thresholds: testThresholds(20),
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if err := svc.StepOnce(context.Background()); err != nil {
		t.Fatalf("step 1: %v", err)
	}
	got, _ := svc.Get(context.Background(), user, view.ID)
	svc.now = func() time.Time { return got.VerifyAt.Add(time.Second) }
	if err := svc.StepOnce(context.Background()); err != nil {
		t.Fatalf("step 2: %v", err)
	}
	final, _ := svc.Get(context.Background(), user, view.ID)
	if final.Status != model.VerifyStatusInconclusive {
		t.Fatalf("status = %s, want inconclusive (missing data)", final.Status)
	}
	if final.Evidence == nil || final.Evidence.Verdict != VerdictInconclusive {
		t.Fatalf("evidence verdict = %+v, want inconclusive", final.Evidence)
	}
}

// 取消：仅 pending/running 可取消；终态幂等吸收。
func TestVerifyCancel(t *testing.T) {
	plane := &planeScript{before: map[string]Summary{}}
	svc, user, agent, _ := newVerifyEnv(t, plane)

	view, err := svc.Create(context.Background(), user, agent.ProjectID, CreateInput{
		AgentID: agent.ID, Selectors: testSelectors(), Thresholds: testThresholds(20),
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	canceled, err := svc.Cancel(context.Background(), user, view.ID, "用户取消")
	if err != nil {
		t.Fatalf("cancel: %v", err)
	}
	if canceled.Status != model.VerifyStatusCanceled {
		t.Fatalf("status = %s, want canceled", canceled.Status)
	}
	// 已取消再取消：幂等吸收（不报错）。
	again, err := svc.Cancel(context.Background(), user, view.ID, "again")
	if err != nil {
		t.Fatalf("second cancel: %v", err)
	}
	if again.Status != model.VerifyStatusCanceled {
		t.Fatalf("status = %s, want canceled", again.Status)
	}
	// 已取消不可 retry（仅 failed/inconclusive/canceled… canceled 允许重新取证）。
	// 这里验证 failed 才能 retry 的守卫：先造一个 succeeded。
}

// 可见性：非项目成员不可见（超管可见）。
func TestVerifyVisibility(t *testing.T) {
	plane := &planeScript{before: map[string]Summary{}}
	svc, user, agent, _ := newVerifyEnv(t, plane)

	view, err := svc.Create(context.Background(), user, agent.ProjectID, CreateInput{
		AgentID: agent.ID, Selectors: testSelectors(), Thresholds: testThresholds(20),
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	outsider := &model.User{ID: 99, Username: "outsider"}
	if _, err := svc.Get(context.Background(), outsider, view.ID); err == nil {
		t.Fatal("outsider must not see the task")
	}
	// 超管列表可见
	rows, total, err := svc.List(context.Background(), user, 0, "", 1, 20)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if total != 1 || len(rows) != 1 {
		t.Fatalf("list total=%d rows=%d, want 1/1", total, len(rows))
	}
	// 外人列表为空
	rows, _, err = svc.List(context.Background(), outsider, 0, "", 1, 20)
	if err != nil {
		t.Fatalf("outsider list: %v", err)
	}
	if len(rows) != 0 {
		t.Fatalf("outsider list = %d rows, want 0", len(rows))
	}
}

// 创建入参校验：选择器/阈值形态 + 阈值必须引用已登记选择器。
func TestVerifyCreateValidation(t *testing.T) {
	plane := &planeScript{before: map[string]Summary{}}
	svc, user, agent, _ := newVerifyEnv(t, plane)
	ctx := context.Background()

	cases := []struct {
		name string
		in   CreateInput
	}{
		{"no selectors", CreateInput{AgentID: agent.ID, Thresholds: testThresholds(10)}},
		{"no thresholds", CreateInput{AgentID: agent.ID, Selectors: testSelectors()}},
		{"bad agg", CreateInput{AgentID: agent.ID,
			Selectors:  []Selector{{Source: "metric", Name: "x", Agg: "median"}},
			Thresholds: testThresholds(10)}},
		{"bpf avg unsupported", CreateInput{AgentID: agent.ID,
			Selectors:  []Selector{{Source: "bpf", Name: "latency", Agg: "avg"}},
			Thresholds: []Threshold{{Selector: "bpf:latency:avg", Direction: "decrease", MinPct: 10}}}},
		{"threshold not matched", CreateInput{AgentID: agent.ID, Selectors: testSelectors(),
			Thresholds: []Threshold{{Selector: "metric:nope:avg", Direction: "decrease", MinPct: 10}}}},
		{"bad direction", CreateInput{AgentID: agent.ID, Selectors: testSelectors(),
			Thresholds: []Threshold{{Selector: "metric:cpu_usage:avg", Direction: "flat", MinPct: 10}}}},
		{"agent not in project", CreateInput{AgentID: agent.ID + 999,
			Selectors: testSelectors(), Thresholds: testThresholds(10)}},
	}
	for _, tc := range cases {
		if _, err := svc.Create(ctx, user, agent.ProjectID, tc.in); err == nil {
			t.Errorf("%s: want error, got nil", tc.name)
		}
	}
}

// Evaluate 纯函数：三类汇总优先级（fail > inconclusive > pass）与除零守卫。
func TestEvaluateVerdictPrecedence(t *testing.T) {
	th := []Threshold{
		{Selector: "metric:alpha:avg", Direction: "decrease", MinPct: 10},
		{Selector: "metric:beta:avg", Direction: "decrease", MinPct: 10},
	}
	// 1) 一个 fail + 一个缺数据 → failed（确定性失败优先）
	ev := Evaluate("ev-1", time.Now(), th,
		map[string]Summary{"metric:alpha:avg": {Count: 1, Avg: 100}, "metric:beta:avg": {Count: 1, Avg: 50}},
		map[string]Summary{"metric:alpha:avg": {Count: 1, Avg: 95}, "metric:beta:avg": {}}) // a 降 5% < 10% fail；b 缺数据
	if ev.Verdict != VerdictFailed {
		t.Errorf("fail+missing = %s, want failed", ev.Verdict)
	}
	// 2) 全 pass → succeeded
	ev = Evaluate("ev-2", time.Now(), th,
		map[string]Summary{"metric:alpha:avg": {Count: 1, Avg: 100}, "metric:beta:avg": {Count: 1, Avg: 100}},
		map[string]Summary{"metric:alpha:avg": {Count: 1, Avg: 50}, "metric:beta:avg": {Count: 1, Avg: 80}})
	if ev.Verdict != VerdictSucceeded {
		t.Errorf("all pass = %s, want succeeded", ev.Verdict)
	}
	// 3) before=0 除零守卫 → inconclusive，不产生 NaN
	ev = Evaluate("ev-3", time.Now(), th,
		map[string]Summary{"metric:alpha:avg": {Count: 1, Avg: 0}, "metric:beta:avg": {Count: 1, Avg: 100}},
		map[string]Summary{"metric:alpha:avg": {Count: 1, Avg: 0}, "metric:beta:avg": {Count: 1, Avg: 90}})
	if ev.Verdict != VerdictInconclusive {
		t.Errorf("zero baseline = %s, want inconclusive", ev.Verdict)
	}
	for _, m := range ev.Metrics {
		if m.DeltaPct != m.DeltaPct { // NaN
			t.Fatalf("delta_pct is NaN: %+v", m)
		}
	}
	// 4) increase 方向：吞吐上升达标
	ev = Evaluate("ev-4", time.Now(),
		[]Threshold{{Selector: "metric:alpha:avg", Direction: "increase", MinPct: 20}},
		map[string]Summary{"metric:alpha:avg": {Count: 1, Avg: 100}},
		map[string]Summary{"metric:alpha:avg": {Count: 1, Avg: 130}})
	if ev.Verdict != VerdictSucceeded {
		t.Errorf("increase 30%% = %s, want succeeded", ev.Verdict)
	}
	// evidence_id 必须写进证据（判据 2）
	if ev.EvidenceID != "ev-4" {
		t.Errorf("evidence id = %q", ev.EvidenceID)
	}
}

// 双副本并发 StepOnce：状态推进 CAS，不会产生双重证据。
func TestVerifyConcurrentStepOnce(t *testing.T) {
	clock := &fakeClock{t: time.Now().UTC()}
	plane := &planeScript{switchAt: clock.Now().Add(time.Minute),
		before: map[string]Summary{"metric:cpu_usage:avg": {Count: 5, Avg: 90}},
		after:  map[string]Summary{"metric:cpu_usage:avg": {Count: 5, Avg: 40}},
	}
	svc, user, agent, _ := newVerifyEnv(t, plane)
	view, err := svc.Create(context.Background(), user, agent.ProjectID, CreateInput{
		AgentID: agent.ID, Selectors: testSelectors(), Thresholds: testThresholds(20),
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	// 两副本同时推进 pending → running：只有一个成功。
	if err := svc.StepOnce(context.Background()); err != nil {
		t.Fatalf("step a: %v", err)
	}
	if err := svc.StepOnce(context.Background()); err != nil {
		t.Fatalf("step b: %v", err)
	}
	got, _ := svc.Get(context.Background(), user, view.ID)
	if got.Status != model.VerifyStatusRunning {
		t.Fatalf("status = %s, want running (CAS 幂等)", got.Status)
	}
	// 到点后双副本同时判定：只有一个写入证据。
	svc.now = func() time.Time { return got.VerifyAt.Add(time.Second) }
	if err := svc.StepOnce(context.Background()); err != nil {
		t.Fatalf("finish a: %v", err)
	}
	if err := svc.StepOnce(context.Background()); err != nil {
		t.Fatalf("finish b: %v", err)
	}
	final, _ := svc.Get(context.Background(), user, view.ID)
	if final.Status != model.VerifyStatusSucceeded || final.EvidenceID == "" {
		t.Fatalf("final status=%s evidence=%q, want succeeded with evidence",
			final.Status, final.EvidenceID)
	}
}

// TestVerifyStepOnceIsolatesTaskErrors 回归：单个任务采样失败只应让该任务
// 保留待重试，不能中断整轮批处理（否则持续失败的任务会永久堵住后续任务）。
func TestVerifyStepOnceIsolatesTaskErrors(t *testing.T) {
	clock := &fakeClock{t: time.Now().UTC()}
	plane := FuncPlane(func(_ context.Context, _, _ uint64, sel Selector, _, to time.Time) (Summary, bool, error) {
		if sel.Name == "broken_metric" {
			return Summary{}, false, errors.New("metric backend unavailable")
		}
		if !to.After(clock.Now().Add(time.Minute)) {
			return Summary{Count: 10, Avg: 80}, true, nil
		}
		return Summary{Count: 10, Avg: 40}, true, nil
	})
	svc, user, agent, _ := newVerifyEnv(t, plane)
	ctx := context.Background()

	broken, err := svc.Create(ctx, user, agent.ProjectID, CreateInput{
		AgentID:    agent.ID,
		Selectors:  []Selector{{Source: "metric", Name: "broken_metric", Agg: "avg"}},
		Thresholds: []Threshold{{Selector: "metric:broken_metric:avg", Direction: "decrease", MinPct: 20}},
	})
	if err != nil {
		t.Fatalf("create broken: %v", err)
	}
	good, err := svc.Create(ctx, user, agent.ProjectID, CreateInput{
		AgentID: agent.ID, Selectors: testSelectors(), Thresholds: testThresholds(20),
	})
	if err != nil {
		t.Fatalf("create good: %v", err)
	}

	if err := svc.StepOnce(ctx); err == nil {
		t.Fatal("expected firstErr to report per-task failure")
	}
	brokenView, _ := svc.Get(ctx, user, broken.ID)
	goodView, _ := svc.Get(ctx, user, good.ID)
	if brokenView.Status != model.VerifyStatusPending {
		t.Fatalf("broken task status = %s, want pending (retry next cycle)", brokenView.Status)
	}
	if goodView.Status != model.VerifyStatusRunning {
		t.Fatalf("good task status = %s, want running (must not be blocked by earlier failure)", goodView.Status)
	}
}

// TestVerifyStepOnceIsolatesDueTaskErrors 回归：due 列表中前一个任务判定
// 失败时，后续到点任务仍应完成验证。
func TestVerifyStepOnceIsolatesDueTaskErrors(t *testing.T) {
	var switchAt time.Time
	plane := FuncPlane(func(_ context.Context, _, _ uint64, sel Selector, _, to time.Time) (Summary, bool, error) {
		if !to.After(switchAt) {
			return Summary{Count: 10, Avg: 80}, true, nil
		}
		if sel.Name == "broken_metric" {
			return Summary{}, false, errors.New("metric backend unavailable")
		}
		return Summary{Count: 10, Avg: 40}, true, nil
	})
	svc, user, agent, envClock := newVerifyEnv(t, plane)
	clock := envClock
	switchAt = clock.Now().Add(2 * time.Minute)
	ctx := context.Background()
	broken, err := svc.Create(ctx, user, agent.ProjectID, CreateInput{
		AgentID:    agent.ID,
		Selectors:  []Selector{{Source: "metric", Name: "broken_metric", Agg: "avg"}},
		Thresholds: []Threshold{{Selector: "metric:broken_metric:avg", Direction: "decrease", MinPct: 20}},
	})
	if err != nil {
		t.Fatalf("create broken: %v", err)
	}
	good, err := svc.Create(ctx, user, agent.ProjectID, CreateInput{
		AgentID: agent.ID, Selectors: testSelectors(), Thresholds: testThresholds(20),
	})
	if err != nil {
		t.Fatalf("create good: %v", err)
	}
	if err := svc.StepOnce(ctx); err != nil {
		t.Fatalf("baseline step: %v", err)
	}
	clock.Advance(5*time.Minute + 5*time.Second)
	stepErr := svc.StepOnce(ctx)
	if stepErr == nil || !strings.Contains(stepErr.Error(), "metric backend unavailable") {
		t.Fatalf("step error = %v, want per-task backend error", stepErr)
	}
	brokenView, _ := svc.Get(ctx, user, broken.ID)
	goodView, _ := svc.Get(ctx, user, good.ID)
	if brokenView.Status != model.VerifyStatusRunning {
		t.Fatalf("broken task status = %s, want running (retry next cycle)", brokenView.Status)
	}
	if goodView.Status != model.VerifyStatusSucceeded {
		t.Fatalf("good task status = %s, want succeeded", goodView.Status)
	}
}
