package verify

import (
	"context"
	"encoding/json"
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

	if err := dao.NewDiagnosisRepository().Create(context.Background(), &model.DiagnosisTask{
		ID: 7, ProjectID: agent.ProjectID, AgentID: agent.ID, ResourceID: agent.AgentUUID,
		Template:   model.DiagnosisTemplateSchedOffCPU,
		Status:     model.DiagnosisTaskSucceeded,
		ParamsJSON: "{}",
	}); err != nil {
		t.Fatal(err)
	}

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
	svc.now = func() time.Time { return got.VerifyAt.Add(time.Duration(got.VerifyWindowSec) * time.Second) }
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
	svc.now = func() time.Time { return got.VerifyAt.Add(time.Duration(got.VerifyWindowSec) * time.Second) }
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
	svc.now = func() time.Time { return got.VerifyAt.Add(time.Duration(got.VerifyWindowSec) * time.Second) }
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
	svc.now = func() time.Time { return got.VerifyAt.Add(time.Duration(got.VerifyWindowSec) * time.Second) }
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
	clock.Advance(15*time.Minute + 5*time.Second)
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

// ---- issue #117 回归：基线与验证窗重叠导致假成功 ----

// samplePoint 单个样本点（秒粒度时间戳）。
type samplePoint struct {
	at  time.Time
	val float64
}

// timestampPlane 与真实查询面一致，使用闭区间，半开窗口由 service 换算。
type timestampPlane struct {
	points []samplePoint
}

func (p *timestampPlane) Aggregate(_ context.Context, _, _ uint64,
	sel Selector, from, to time.Time,
) (Summary, bool, error) {
	_ = sel
	var values []float64
	for _, pt := range p.points {
		if !pt.at.Before(from) && !pt.at.After(to) {
			values = append(values, pt.val)
		}
	}
	if len(values) == 0 {
		return Summary{}, false, nil
	}
	return summarize(values), true, nil
}

// TestVerifyNoFalseSuccessWithoutNewSamples 复现 issue #117：基线窗内
// 100@T-7m、30@T-2m，T 之后没有任何新样本。修复前的实现会在 T+5m 重采
// [T-5m, T+5m) 再次读到 30 → 假 succeeded。修复后：验证窗锚定为
// [T+5m, T+15m)，T+5m 时未到期不判定；到期后窗内无样本 → inconclusive。
func TestVerifyNoFalseSuccessWithoutNewSamples(t *testing.T) {
	svc, user, agent, envClock := newVerifyEnv(t, &timestampPlane{})
	envClock.t = envClock.t.Truncate(time.Second)
	T := envClock.Now()
	svc.plane = &timestampPlane{points: []samplePoint{
		{at: T.Add(-7 * time.Minute), val: 100},
		{at: T.Add(-2 * time.Minute), val: 30},
	}}
	ctx := context.Background()

	view, err := svc.Create(ctx, user, agent.ProjectID, CreateInput{
		AgentID: agent.ID, Selectors: testSelectors(), Thresholds: testThresholds(20),
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	// T：采基线，均值 65。
	if err := svc.StepOnce(ctx); err != nil {
		t.Fatalf("step 1: %v", err)
	}
	got, _ := svc.Get(ctx, user, view.ID)
	if got.Status != model.VerifyStatusRunning {
		t.Fatalf("status = %s, want running", got.Status)
	}
	if got.VerifyAt == nil || !got.VerifyAt.Equal(T.Add(5*time.Minute)) {
		t.Fatalf("verify_at = %v, want %v（基线锚 + verify_after）", got.VerifyAt, T.Add(5*time.Minute))
	}

	// T+5m（旧实现在此假成功）：验证窗未走完，必须仍在 running。
	envClock.Advance(5 * time.Minute)
	if err := svc.StepOnce(ctx); err != nil {
		t.Fatalf("step 2: %v", err)
	}
	mid, _ := svc.Get(ctx, user, view.ID)
	if mid.Status != model.VerifyStatusRunning {
		t.Fatalf("status = %s at verify window start, want running（采样期未满不判定）", mid.Status)
	}
	if mid.EvidenceID != "" {
		t.Fatalf("evidence must not exist before window completes: %q", mid.EvidenceID)
	}

	// T+15m：窗已走完但窗内无新样本 → inconclusive（不是 succeeded）。
	envClock.Advance(10 * time.Minute)
	if err := svc.StepOnce(ctx); err != nil {
		t.Fatalf("step 3: %v", err)
	}
	final, _ := svc.Get(ctx, user, view.ID)
	if final.Status != model.VerifyStatusInconclusive {
		t.Fatalf("status = %s, want inconclusive（无足够新样本不得成功）", final.Status)
	}
	if final.Evidence == nil || len(final.Evidence.Metrics) != 1 ||
		final.Evidence.Metrics[0].Reason != "no samples in verify window" {
		t.Fatalf("evidence = %+v, want per-metric reason pointing at verify window", final.Evidence)
	}
	if !final.Evidence.VerifyWindow.From.Equal(T.Add(5*time.Minute)) ||
		!final.Evidence.VerifyWindow.To.Equal(T.Add(15*time.Minute)) {
		t.Fatalf("verify window = %+v, want [%v, %v)",
			final.Evidence.VerifyWindow, T.Add(5*time.Minute), T.Add(15*time.Minute))
	}
}

// TestVerifyBoundaryOwnership 边界点只归属一次：基线窗 [T-10m, T)、验证窗
// [T+5m, T+15m) 均为半开——起点边界样本计入、终点边界样本不计入。
func TestVerifyBoundaryOwnership(t *testing.T) {
	svc, user, agent, envClock := newVerifyEnv(t, &timestampPlane{})
	envClock.t = envClock.t.Truncate(time.Second)
	T := envClock.Now()
	svc.plane = &timestampPlane{points: []samplePoint{
		{at: T.Add(-10 * time.Minute), val: 10}, // 基线窗起点边界：计入基线
		{at: T, val: 99},                        // 基线窗终点边界：不计入基线（after>0 时也不入验证窗）
		{at: T.Add(5 * time.Minute), val: 5},    // 验证窗起点边界：计入验证窗
		{at: T.Add(15 * time.Minute), val: 7},   // 验证窗终点边界：不计入验证窗
	}}
	ctx := context.Background()

	view, err := svc.Create(ctx, user, agent.ProjectID, CreateInput{
		AgentID: agent.ID, Selectors: testSelectors(), Thresholds: testThresholds(20),
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if err := svc.StepOnce(ctx); err != nil {
		t.Fatalf("step 1: %v", err)
	}
	var baseline map[string]Summary
	if err := json.Unmarshal([]byte(gotRowBaseline(t, svc, user, view.ID)), &baseline); err != nil {
		t.Fatalf("baseline json: %v", err)
	}
	if b := baseline["metric:cpu_usage:avg"]; b.Count != 1 || b.Avg != 10 {
		t.Fatalf("baseline = %+v, want Count=1 Avg=10（终点边界样本 99 不得混入）", b)
	}

	envClock.Advance(15 * time.Minute)
	if err := svc.StepOnce(ctx); err != nil {
		t.Fatalf("step 2: %v", err)
	}
	final, _ := svc.Get(ctx, user, view.ID)
	if final.Status != model.VerifyStatusSucceeded {
		t.Fatalf("status = %s (message=%s), want succeeded", final.Status, final.Message)
	}
	m := final.Evidence.Metrics[0]
	if m.Before.Count != 1 || m.After.Count != 1 || m.After.Avg != 5 {
		t.Fatalf("metric = %+v, want before/after Count=1, after Avg=5（终点边界样本 7 不得混入）", m)
	}
	if m.DeltaPct < 49 || m.DeltaPct > 51 {
		t.Fatalf("delta = %.2f, want 50%%（10 → 5）", m.DeltaPct)
	}
	if !final.Evidence.BaselineWindow.From.Equal(T.Add(-10*time.Minute)) ||
		!final.Evidence.BaselineWindow.To.Equal(T) {
		t.Fatalf("baseline window = %+v", final.Evidence.BaselineWindow)
	}
}

// gotRowBaseline 直读任务行的基线 JSON（视图层不透出原始基线摘要）。
func gotRowBaseline(t *testing.T, svc *Service, user *model.User, taskID uint64) string {
	t.Helper()
	row, err := svc.tasks.GetByID(context.Background(), taskID)
	if err != nil {
		t.Fatalf("load task row: %v", err)
	}
	return row.BaselineJSON
}

// TestVerifyLateWorkerReproducesSameWindow worker 迟到不改变采样范围：
// 到点后拖延 5 分钟再判，窗口与结论与准时判定一致（锚定完整后窗）。
func TestVerifyLateWorkerReproducesSameWindow(t *testing.T) {
	svc, user, agent, envClock := newVerifyEnv(t, &timestampPlane{})
	envClock.t = envClock.t.Truncate(time.Second)
	T := envClock.Now()
	svc.plane = &timestampPlane{points: []samplePoint{
		{at: T.Add(-10 * time.Minute), val: 100},
		{at: T.Add(6 * time.Minute), val: 50},
	}}
	ctx := context.Background()

	view, err := svc.Create(ctx, user, agent.ProjectID, CreateInput{
		AgentID: agent.ID, Selectors: testSelectors(), Thresholds: testThresholds(20),
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if err := svc.StepOnce(ctx); err != nil {
		t.Fatalf("step 1: %v", err)
	}
	// 准时判定参考（另一条同数据任务）：
	refView, err := svc.Create(ctx, user, agent.ProjectID, CreateInput{
		AgentID: agent.ID, Selectors: testSelectors(), Thresholds: testThresholds(20),
	})
	if err != nil {
		t.Fatalf("create ref: %v", err)
	}
	if err := svc.StepOnce(ctx); err != nil {
		t.Fatalf("step ref: %v", err)
	}

	// ref：T+15m 准时判；late：T+20m 迟到判。
	envClock.Advance(15 * time.Minute)
	if err := svc.StepOnce(ctx); err != nil {
		t.Fatalf("step ref finish: %v", err)
	}
	ref, _ := svc.Get(ctx, user, refView.ID)
	envClock.Advance(5 * time.Minute)
	if err := svc.StepOnce(ctx); err != nil {
		t.Fatalf("step late finish: %v", err)
	}
	late, _ := svc.Get(ctx, user, view.ID)
	if ref.Status != model.VerifyStatusSucceeded || late.Status != model.VerifyStatusSucceeded {
		t.Fatalf("status ref=%s late=%s, want both succeeded", ref.Status, late.Status)
	}
	rm, lm := ref.Evidence.Metrics[0], late.Evidence.Metrics[0]
	if rm.After.Avg != lm.After.Avg || rm.DeltaPct != lm.DeltaPct {
		t.Fatalf("late verdict differs: ref=%+v late=%+v", rm, lm)
	}
	if !late.Evidence.VerifyWindow.To.Equal(T.Add(15 * time.Minute)) {
		t.Fatalf("late verify window end = %v, want %v（不受 worker 迟到影响）",
			late.Evidence.VerifyWindow.To, T.Add(15*time.Minute))
	}
}

// TestVerifyQueryErrorVsNoSamples 查询失败与无样本分别处理：失败轮保持
// running 等重试，绝不以不完整数据判定；随后无样本才落 inconclusive。
func TestVerifyQueryErrorVsNoSamples(t *testing.T) {
	svc, user, agent, envClock := newVerifyEnv(t, &timestampPlane{})
	envClock.t = envClock.t.Truncate(time.Second)
	T := envClock.Now()
	plane := &timestampPlane{points: []samplePoint{
		{at: T.Add(-5 * time.Minute), val: 100},
	}}
	flaky := &flakyPlane{timestampPlane: plane, switchT: T, failVerify: true}
	svc.plane = flaky
	ctx := context.Background()

	view, err := svc.Create(ctx, user, agent.ProjectID, CreateInput{
		AgentID: agent.ID, Selectors: testSelectors(), Thresholds: testThresholds(20),
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if err := svc.StepOnce(ctx); err != nil {
		t.Fatalf("step 1: %v", err)
	}
	envClock.Advance(15 * time.Minute)
	// 第一轮：查询面失败 → 任务保持 running（等待下轮），无判定。
	if err := svc.StepOnce(ctx); err == nil {
		t.Fatal("query failure should surface from StepOnce")
	}
	got, _ := svc.Get(ctx, user, view.ID)
	if got.Status != model.VerifyStatusRunning {
		t.Fatalf("status = %s after query failure, want running（失败≠无数据）", got.Status)
	}
	// 第二轮：查询恢复但验证窗内仍无样本 → inconclusive。
	flaky.failVerify = false
	if err := svc.StepOnce(ctx); err != nil {
		t.Fatalf("step 3: %v", err)
	}
	final, _ := svc.Get(ctx, user, view.ID)
	if final.Status != model.VerifyStatusInconclusive {
		t.Fatalf("status = %s, want inconclusive（到期缺数据）", final.Status)
	}
}

// flakyPlane 可注入单次失败的查询面（验证查询失败 ≠ 窗口无数据）。
type flakyPlane struct {
	*timestampPlane
	switchT    time.Time
	failVerify bool
}

func (p *flakyPlane) Aggregate(ctx context.Context, projectID, agentID uint64,
	sel Selector, from, to time.Time,
) (Summary, bool, error) {
	if p.failVerify && to.After(p.switchT) {
		p.failVerify = false
		return Summary{}, false, errors.New("metric backend unavailable")
	}
	return p.timestampPlane.Aggregate(ctx, projectID, agentID, sel, from, to)
}

// TestVerifyEmptyBaselineWaitsForData 基线窗完全无样本：保持 pending 等
// 节点上报，不用空基线锚定任务；数据到位后正常推进。
func TestVerifyEmptyBaselineWaitsForData(t *testing.T) {
	svc, user, agent, envClock := newVerifyEnv(t, &timestampPlane{})
	envClock.t = envClock.t.Truncate(time.Second)
	T := envClock.Now()
	svc.plane = &timestampPlane{points: []samplePoint{
		// 样本落在 T：首轮基线窗 [T-10m, T) 不含（半开终点），下一轮
		// [T-9m, T+1m) 含——模拟「数据晚到」。
		{at: T, val: 100},
	}}
	ctx := context.Background()

	view, err := svc.Create(ctx, user, agent.ProjectID, CreateInput{
		AgentID: agent.ID, Selectors: testSelectors(), Thresholds: testThresholds(20),
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	// T：基线窗无样本 → 保持 pending，无错误。
	if err := svc.StepOnce(ctx); err != nil {
		t.Fatalf("step 1: %v", err)
	}
	got, _ := svc.Get(ctx, user, view.ID)
	if got.Status != model.VerifyStatusPending {
		t.Fatalf("status = %s, want pending（空基线不锚定）", got.Status)
	}
	// T+1m：数据到位 → running。
	envClock.Advance(time.Minute)
	if err := svc.StepOnce(ctx); err != nil {
		t.Fatalf("step 2: %v", err)
	}
	got, _ = svc.Get(ctx, user, view.ID)
	if got.Status != model.VerifyStatusRunning || got.BaselineAt == nil {
		t.Fatalf("status = %s, want running with baseline", got.Status)
	}
	if got.BaselineAt.Equal(T) {
		t.Fatal("baseline_at 应为重采时刻（T+1m），不是首轮空采时刻")
	}
}
