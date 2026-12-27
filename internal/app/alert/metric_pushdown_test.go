// metric_pushdown_test.go 指标规则聚合下推的回归（manage-service#94/#97）：
//   - 判定不再受「1 万原始行」上限——窗口被静默缩短、超限节点漏评的场景
//     必须按窗口语义全量命中；
//   - ALERT_METRIC_RULE_SUSTAINED「持续成立」语义（缺省关 = 任一样本命中）；
//   - 开口告警观测值不变时不再每轮刷写；
//   - ALERT_AUTO_RESOLVE 自动恢复（连续 2 轮有新正常样本 → resolved + 恢复通知）。
package alert

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/tuxbuddy/manage-service/internal/conf"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// pushdownAddAgents 批量建节点（同项目），返回创建顺序的 agent 列表。
func pushdownAddAgents(t *testing.T, ctx context.Context, projectID uint64, count int) []*model.Agent {
	t.Helper()
	repo := dao.NewAgentRepository()
	now := time.Now().UTC()
	agents := make([]*model.Agent, 0, count)
	for i := 0; i < count; i++ {
		agents = append(agents, &model.Agent{
			AgentUUID: fmt.Sprintf("uuid-pushdown-%d", i), ProjectID: projectID,
			Hostname: fmt.Sprintf("node-%d", i), IP: fmt.Sprintf("10.31.%d.%d", (i/256)%256, i%256),
			MAC:    fmt.Sprintf("02:31:%02x:%02x:%02x:%02x", byte(i>>24), byte(i>>16), byte(i>>8), byte(i)),
			Status: model.AgentStatusAllowed, AgentInstalled: true, RegisteredAt: now, LastSeenAt: now,
		})
	}
	for _, a := range agents {
		if err := repo.Create(ctx, a); err != nil {
			t.Fatalf("create agent: %v", err)
		}
	}
	return agents
}

// pushdownAddSamples 每节点写 samples 个采样点，spacing 控制采样间隔。
func pushdownAddSamples(t *testing.T, ctx context.Context, agents []*model.Agent,
	metric string, samples int, spacing time.Duration, value func(i int) float64, base time.Time,
) {
	t.Helper()
	repo := dao.NewMetricRepository()
	batch := make([]*model.MetricSample, 0, 500)
	for i, a := range agents {
		v := value(i)
		for s := 0; s < samples; s++ {
			ts := base.Add(-time.Duration(i) * time.Microsecond).Add(-time.Duration(s) * spacing)
			batch = append(batch, &model.MetricSample{AgentID: a.ID, Metric: metric, Value: v, TS: ts})
			if len(batch) == 500 {
				if err := repo.Insert(ctx, batch); err != nil {
					t.Fatalf("insert samples: %v", err)
				}
				batch = batch[:0]
			}
		}
	}
	if len(batch) > 0 {
		if err := repo.Insert(ctx, batch); err != nil {
			t.Fatalf("insert samples: %v", err)
		}
	}
}

// TestMetricRuleWindowShrinkFixed 旧行为复现场景（修复前 fired=0）：1000 节点
// × 10s 采样 × 300s 窗口共 31000 行——超过旧 1 万行上限后有效窗口被静默缩到
// ~100s，120s 前全员超阈一个都判不到；下推后按窗口语义应命中全部 1000。
func TestMetricRuleWindowShrinkFixed(t *testing.T) {
	svc, _, _, admin, project, _, clock := setup(t)
	ctx := context.Background()
	base := time.Now().UTC()
	(*clock)(base)
	if _, err := svc.CreateRule(ctx, admin, project.ID, RuleInput{
		Name: "cpu", Source: "metric", Kind: "cpu_usage", Threshold: 90, DurationSec: 300,
	}); err != nil {
		t.Fatal(err)
	}
	agents := pushdownAddAgents(t, ctx, project.ID, 1000)
	const perAgent = 30 // 10s 间隔铺满 300s 窗口
	pushdownAddSamples(t, ctx, agents, "cpu_usage", perAgent, 10*time.Second,
		func(int) float64 { return 10 }, base)
	// 每个节点在 -120s 处一次超阈尖峰。
	batch := make([]*model.MetricSample, 0, 1000)
	for _, a := range agents {
		batch = append(batch, &model.MetricSample{AgentID: a.ID, Metric: "cpu_usage",
			Value: 99, TS: base.Add(-120 * time.Second)})
	}
	if err := dao.NewMetricRepository().Insert(ctx, batch); err != nil {
		t.Fatal(err)
	}
	fired, err := svc.EvaluateOnce(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if fired != 1000 {
		t.Fatalf("fired = %d, want 1000 (window must not shrink with row volume)", fired)
	}
}

// TestMetricRuleAllAgentsEvaluatedBeyondRawCap 旧行为复现场景（修复前只评估
// 最新 1 万行、2000 节点被静默跳过）：2500 节点 × 5 样本 = 12500 行全员超阈，
// 必须全部命中。
func TestMetricRuleAllAgentsEvaluatedBeyondRawCap(t *testing.T) {
	svc, _, _, admin, project, _, clock := setup(t)
	ctx := context.Background()
	base := time.Now().UTC()
	(*clock)(base)
	if _, err := svc.CreateRule(ctx, admin, project.ID, RuleInput{
		Name: "cpu", Source: "metric", Kind: "cpu_usage", Threshold: 90, DurationSec: 300,
	}); err != nil {
		t.Fatal(err)
	}
	agents := pushdownAddAgents(t, ctx, project.ID, 2500)
	pushdownAddSamples(t, ctx, agents, "cpu_usage", 5, time.Minute,
		func(int) float64 { return 99 }, base)
	fired, err := svc.EvaluateOnce(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if fired != 2500 {
		t.Fatalf("fired = %d, want 2500 (no node may be silently skipped)", fired)
	}
}

// TestMetricRuleSustainedSemantics 「持续成立」语义（#94）：缺省关 = 单样本
// 尖峰即触发（旧行为）；开启后窗口内全部样本超阈才触发。
func TestMetricRuleSustainedSemantics(t *testing.T) {
	svc, _, _, admin, project, agent, clock := setup(t)
	ctx := context.Background()
	now := time.Now().UTC()
	(*clock)(now)
	if _, err := svc.CreateRule(ctx, admin, project.ID, RuleInput{
		Name: "cpu", Source: "metric", Kind: "cpu_usage", Threshold: 90, DurationSec: 300,
	}); err != nil {
		t.Fatal(err)
	}
	// 5 个样本里只有 1 个 = 91，其余 = 3。
	for s := 5; s >= 1; s-- {
		v := 3.0
		if s == 3 {
			v = 91.0
		}
		insertMetricSample(t, ctx, agent.ID, "cpu_usage", v, now.Add(-time.Duration(s)*time.Minute))
	}

	// 缺省（关）：单样本尖峰即触发（旧行为）。
	if fired, _ := svc.EvaluateOnce(ctx); fired != 1 {
		t.Fatalf("default semantics: fired = %d, want 1 (any sample)", fired)
	}

	// 开启持续语义：同样本序列不再命中；全部样本超阈才命中。
	if _, err := svc.CreateRule(ctx, admin, project.ID, RuleInput{
		Name: "cpu-sustained", Source: "metric", Kind: "load1", Threshold: 90, DurationSec: 300,
	}); err != nil {
		t.Fatal(err)
	}
	for s := 5; s >= 1; s-- {
		insertMetricSample(t, ctx, agent.ID, "load1", 91, now.Add(-time.Duration(s)*time.Minute))
	}
	svc.metricSustained = true
	if fired, _ := svc.EvaluateOnce(ctx); fired != 1 {
		t.Fatalf("sustained all-breach: fired = %d, want 1", fired)
	}
	insertMetricSample(t, ctx, agent.ID, "cpu_usage", 3, now.Add(-10*time.Second))
	if fired, _ := svc.EvaluateOnce(ctx); fired != 0 {
		t.Fatalf("sustained single spike: fired = %d, want 0 (cpu_usage open alert refreshed only)", fired)
	}
}

// TestOpenAlertRefreshSkipsUnchangedValue 开口告警观测值不变时不写库（#94：
// 此前每个评估周期对每条开口告警各刷一次 UPDATE）。
func TestOpenAlertRefreshSkipsUnchangedValue(t *testing.T) {
	svc, _, _, admin, project, agent, clock := setup(t)
	ctx := context.Background()
	now := time.Now().UTC()
	(*clock)(now)
	if _, err := svc.CreateRule(ctx, admin, project.ID, RuleInput{
		Name: "cpu", Source: "metric", Kind: "cpu_usage", Threshold: 90, DurationSec: 300,
	}); err != nil {
		t.Fatal(err)
	}
	insertMetricSample(t, ctx, agent.ID, "cpu_usage", 99, now.Add(-30*time.Second))
	if fired, _ := svc.EvaluateOnce(ctx); fired != 1 {
		t.Fatalf("fired = %d, want 1", fired)
	}
	row := latestAlert(t, ctx)
	firstUpdate := row.UpdatedAt

	// 同一观测值的重复命中：updated_at 不应被刷新。
	(*clock)(now.Add(5 * time.Minute)) // 出冷却窗口不影响（开口去重优先）
	insertMetricSample(t, ctx, agent.ID, "cpu_usage", 99, now.Add(+4*time.Minute+50*time.Second))
	if fired, _ := svc.EvaluateOnce(ctx); fired != 0 {
		t.Fatalf("dedup fired = %d, want 0", fired)
	}
	after := latestAlert(t, ctx)
	if !after.UpdatedAt.Equal(firstUpdate) {
		t.Fatalf("unchanged value must not touch the row: %s -> %s", firstUpdate, after.UpdatedAt)
	}

	// 观测值变化（新的窗口最大值）：刷新 value。
	insertMetricSample(t, ctx, agent.ID, "cpu_usage", 101, now.Add(+4*time.Minute+55*time.Second))
	_, _ = svc.EvaluateOnce(ctx)
	after = latestAlert(t, ctx)
	if after.Value != 101 {
		t.Fatalf("value = %v, want refreshed 101", after.Value)
	}
}

// TestAlertAutoResolve 自动恢复（#97）：连续 2 轮有新正常样本 → resolved + 恢复
// 通知；命中刷新清零计数；开关关闭时保持 firing（旧行为）。
func TestAlertAutoResolve(t *testing.T) {
	svc, _, notify, admin, project, agent, clock := setup(t)
	ctx := context.Background()
	now := time.Now().UTC()
	(*clock)(now)
	if _, err := svc.CreateRule(ctx, admin, project.ID, RuleInput{
		Name: "cpu", Source: "metric", Kind: "cpu_usage", Threshold: 90, DurationSec: 300,
	}); err != nil {
		t.Fatal(err)
	}
	insertMetricSample(t, ctx, agent.ID, "cpu_usage", 99, now.Add(-30*time.Second))
	if fired, _ := svc.EvaluateOnce(ctx); fired != 1 {
		t.Fatalf("fired = %d, want 1", fired)
	}
	svc.autoResolve = true

	// 连续缺测即使节点保持心跳也不得恢复。
	for _, d := range []time.Duration{5 * time.Minute, 5*time.Minute + 30*time.Second} {
		(*clock)(now.Add(d))
		if _, err := svc.EvaluateOnce(ctx); err != nil {
			t.Fatal(err)
		}
		r := latestAlert(t, ctx)
		if r.State != model.AlertStateFiring || r.EvaluationStatus != evalMissing || r.MissRounds != 0 || r.ResolvedAt != nil || notify.count() != 1 || r.LastSampleUnix != now.Add(-30*time.Second).Unix() {
			t.Fatalf("false recovery on gap: %+v", r)
		}
	}
	insertMetricSample(t, ctx, agent.ID, "cpu_usage", 60, now.Add(6*time.Minute-time.Second))
	(*clock)(now.Add(6 * time.Minute))
	if fired, _ := svc.EvaluateOnce(ctx); fired != 0 {
		t.Fatalf("clean round fired = %d, want 0", fired)
	}
	row := latestAlert(t, ctx)
	if row.State != model.AlertStateFiring || row.MissRounds != 1 {
		t.Fatalf("after 1st clean round: state=%s miss=%d, want firing/1", row.State, row.MissRounds)
	}

	// 命中刷新：miss 清零。
	insertMetricSample(t, ctx, agent.ID, "cpu_usage", 95, now.Add(6*time.Minute))
	_, _ = svc.EvaluateOnce(ctx)
	row = latestAlert(t, ctx)
	if row.MissRounds != 0 {
		t.Fatalf("breach must reset miss_rounds, got %d", row.MissRounds)
	}

	// 连续 2 轮有新正常样本：resolved + 恢复通知。
	insertMetricSample(t, ctx, agent.ID, "cpu_usage", 20, now.Add(12*time.Minute))
	(*clock)(now.Add(12 * time.Minute))
	_, _ = svc.EvaluateOnce(ctx)
	insertMetricSample(t, ctx, agent.ID, "cpu_usage", 30, now.Add(13*time.Minute))
	(*clock)(now.Add(13 * time.Minute))
	_, _ = svc.EvaluateOnce(ctx)
	row = latestAlert(t, ctx)
	if row.State != model.AlertStateResolved {
		t.Fatalf("state = %s, want resolved after 2 clean rounds", row.State)
	}
	if row.ResolvedAt == nil {
		t.Fatal("resolved_at missing")
	}
	if notify.count() != 2 || row.ResolutionReason != "observed" { // fire 通知 + 恢复通知
		t.Fatalf("notify calls = %d, want >= 2 (fire + resolved)", notify.count())
	}

	// 开关关闭：开口告警保持 firing（旧行为）。
	svc2, _, _, admin2, project2, agent2, clock2 := setup(t)
	ctx2 := context.Background()
	now2 := time.Now().UTC()
	(*clock2)(now2)
	if _, err := svc2.CreateRule(ctx2, admin2, project2.ID, RuleInput{
		Name: "cpu", Source: "metric", Kind: "cpu_usage", Threshold: 90, DurationSec: 300,
	}); err != nil {
		t.Fatal(err)
	}
	insertMetricSample(t, ctx2, agent2.ID, "cpu_usage", 99, now2.Add(-30*time.Second))
	_, _ = svc2.EvaluateOnce(ctx2)
	svc2.autoResolve = false
	insertMetricSample(t, ctx2, agent2.ID, "cpu_usage", 20, now2.Add(6*time.Minute))
	insertMetricSample(t, ctx2, agent2.ID, "cpu_usage", 30, now2.Add(12*time.Minute))
	(*clock2)(now2.Add(6 * time.Minute))
	_, _ = svc2.EvaluateOnce(ctx2)
	(*clock2)(now2.Add(12 * time.Minute))
	_, _ = svc2.EvaluateOnce(ctx2)
	row2 := latestAlert(t, ctx2)
	if row2.State != model.AlertStateFiring {
		t.Fatalf("autoResolve off: state = %s, want firing (legacy)", row2.State)
	}
}

// TestAlertAutoResolveMissingDataIsNotRecovery 数据缺失不是恢复（#150）：节点停报后
// 指标规则在窗口内取不到样本，自动恢复不得把它当作「未命中」收敛——告警保持
// firing、未命中计数清零、摘要带「数据缺失」标记，不发恢复通知；数据回来后
// 要么继续命中（摘掉标记），要么从头数未命中。
func TestAlertAutoResolveMissingDataIsNotRecovery(t *testing.T) {
	svc, _, notify, admin, project, agent, clock := setup(t)
	// This fixture deliberately advances the evaluation clock by six minutes per round.
	conf.GlobalConfig.Alert.EvalIntervalSec = 360
	ctx := context.Background()
	now := time.Now().UTC()
	(*clock)(now)
	if _, err := svc.CreateRule(ctx, admin, project.ID, RuleInput{
		Name: "cpu", Source: "metric", Kind: "cpu_usage", Threshold: 90, DurationSec: 300,
	}); err != nil {
		t.Fatal(err)
	}
	insertMetricSample(t, ctx, agent.ID, "cpu_usage", 99, now.Add(-30*time.Second))
	if fired, _ := svc.EvaluateOnce(ctx); fired != 1 {
		t.Fatalf("fired = %d, want 1", fired)
	}
	svc.autoResolve = true
	notified := notify.count()

	// 先攒一轮真实未命中，再停报：缺失轮次把「连续未命中」打断。
	(*clock)(now.Add(6 * time.Minute))
	insertMetricSample(t, ctx, agent.ID, "cpu_usage", 10, now.Add(5*time.Minute))
	_, _ = svc.EvaluateOnce(ctx)
	if row := latestAlert(t, ctx); row.MissRounds != 1 {
		t.Fatalf("miss = %d, want 1 after a clean round with data", row.MissRounds)
	}
	(*clock)(now.Add(12 * time.Minute))
	_, _ = svc.EvaluateOnce(ctx)
	row := latestAlert(t, ctx)
	if row.State != model.AlertStateFiring || row.MissRounds != 0 {
		t.Fatalf("no-data round: state=%s miss=%d, want firing/0", row.State, row.MissRounds)
	}
	if !strings.HasSuffix(row.Summary, dataMissingSuffix) {
		t.Fatalf("summary should carry the data-missing marker: %q", row.Summary)
	}

	// 持续停报：无论多少轮都不收敛，也不重复通知。
	for k := 18; k <= 60; k += 6 {
		(*clock)(now.Add(time.Duration(k) * time.Minute))
		_, _ = svc.EvaluateOnce(ctx)
	}
	row = latestAlert(t, ctx)
	if row.State != model.AlertStateFiring || row.MissRounds != 0 || !strings.HasSuffix(row.Summary, dataMissingSuffix) {
		t.Fatalf("still firing expected: state=%s miss=%d summary=%q", row.State, row.MissRounds, row.Summary)
	}
	if notify.count() != notified {
		t.Fatalf("notify calls = %d, want %d (no recovery notice without data)", notify.count(), notified)
	}

	// 数据回来且仍命中：标记摘掉，继续 firing。
	(*clock)(now.Add(66 * time.Minute))
	insertMetricSample(t, ctx, agent.ID, "cpu_usage", 95, now.Add(65*time.Minute))
	_, _ = svc.EvaluateOnce(ctx)
	row = latestAlert(t, ctx)
	if row.State != model.AlertStateFiring || strings.Contains(row.Summary, "数据缺失") {
		t.Fatalf("breach with data again: state=%s summary=%q", row.State, row.Summary)
	}

	// 再次停报：重新打标记；随后数据回来且低于阈值 → 标记摘掉、miss 从头数。
	(*clock)(now.Add(72 * time.Minute))
	_, _ = svc.EvaluateOnce(ctx)
	if row = latestAlert(t, ctx); !strings.HasSuffix(row.Summary, dataMissingSuffix) {
		t.Fatalf("marker should be re-applied: %q", row.Summary)
	}
	(*clock)(now.Add(78 * time.Minute))
	insertMetricSample(t, ctx, agent.ID, "cpu_usage", 10, now.Add(77*time.Minute))
	_, _ = svc.EvaluateOnce(ctx)
	row = latestAlert(t, ctx)
	if row.MissRounds != 1 || strings.Contains(row.Summary, "数据缺失") {
		t.Fatalf("clean round after data returns: miss=%d summary=%q", row.MissRounds, row.Summary)
	}
	(*clock)(now.Add(84 * time.Minute))
	insertMetricSample(t, ctx, agent.ID, "cpu_usage", 10, now.Add(83*time.Minute))
	_, _ = svc.EvaluateOnce(ctx)
	row = latestAlert(t, ctx)
	if row.State != model.AlertStateResolved || strings.Contains(row.Summary, "数据缺失") {
		t.Fatalf("resolved after 2 clean rounds with data: state=%s summary=%q", row.State, row.Summary)
	}
	if notify.count() <= notified {
		t.Fatalf("notify calls = %d, want > %d (recovery notice once data proves it)", notify.count(), notified)
	}
}

// TestMetricRuleGrowthBoundary growth 比较符在聚合下推后的首末边界值语义。
func TestMetricRuleGrowthBoundary(t *testing.T) {
	svc, _, _, admin, project, agent, clock := setup(t)
	ctx := context.Background()
	now := time.Now().UTC()
	(*clock)(now)
	if _, err := svc.CreateRule(ctx, admin, project.ID, RuleInput{
		Name: "pending-growth", Source: "metric", Kind: "disk.smart.current_pending_sector",
		Threshold: 3, Comparator: "growth", DurationSec: 300,
	}); err != nil {
		t.Fatal(err)
	}
	insertMetricSample(t, ctx, agent.ID, "disk.smart.current_pending_sector", 1, now.Add(-4*time.Minute))
	insertMetricSample(t, ctx, agent.ID, "disk.smart.current_pending_sector", 5, now.Add(-1*time.Minute))
	fired, err := svc.EvaluateOnce(ctx)
	if err != nil || fired != 1 {
		t.Fatalf("growth fired = %d err = %v, want 1 (delta 5-1=4 > 3)", fired, err)
	}
	row := latestAlert(t, ctx)
	if row.Value != 4 {
		t.Fatalf("growth value = %v, want 4", row.Value)
	}
}
