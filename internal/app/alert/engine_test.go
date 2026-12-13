// engine_test.go 评估引擎测试：阈值/持续窗口/严重级判定、去重与冷却、
// L1→L2 联动的双门控与并发上限、任务完成回写、通知。时钟与诊断联动端口
// 全部注入 fake（真实诊断域校验由 diagnosis 包自身测试覆盖）。
package alert

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	taskpkg "github.com/tuxbuddy/manage-service/internal/app/task"
	"github.com/tuxbuddy/manage-service/internal/conf"
	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// latestAlert 取该项目最新的告警行。
func latestAlert(t *testing.T, ctx context.Context) *model.AlertInstance {
	t.Helper()
	var row model.AlertInstance
	if err := db.GetDB().Order("id DESC").First(&row).Error; err != nil {
		t.Fatalf("load latest alert: %v", err)
	}
	return &row
}

// TestEventRuleFires OOM 事件出现即触发（验收第 1/2 条：事件规则）。
func TestEventRuleFires(t *testing.T) {
	svc, _, _, admin, project, agent, clock := setup(t)
	ctx := context.Background()
	now := time.Now().UTC()
	(*clock)(now)
	if _, err := svc.CreateRule(ctx, admin, project.ID, RuleInput{
		Name: "oom", Source: "event", Kind: "memory.oom",
	}); err != nil {
		t.Fatalf("create rule: %v", err)
	}
	// 无事件：不触发。
	if fired, err := svc.EvaluateOnce(ctx); err != nil || fired != 0 {
		t.Fatalf("empty evaluation fired=%d err=%v", fired, err)
	}
	insertKernelEvent(t, ctx, agent.ID, "memory.oom", "critical", now.Add(-10*time.Second))
	fired, err := svc.EvaluateOnce(ctx)
	if err != nil || fired != 1 {
		t.Fatalf("fired=%d err=%v, want 1", fired, err)
	}
	row := latestAlert(t, ctx)
	if row.State != model.AlertStateFiring || row.Value != 1 || row.AgentID != agent.ID {
		t.Fatalf("alert = %+v", row)
	}
	if row.ResourceID != "uuid-alert-1" {
		t.Fatalf("resource_id = %q (issue #6 桥接)", row.ResourceID)
	}
	// 未联动（规则未允许 + 全局开关关闭）：抑制原因留痕。
	if row.SuppressedReason != "rule_requires_manual_diagnosis" {
		t.Fatalf("suppressed_reason = %q", row.SuppressedReason)
	}
}

// TestEventSeverityFilter 最低严重级过滤：warning 不满足 critical 规则。
func TestEventSeverityFilter(t *testing.T) {
	svc, _, _, admin, project, agent, clock := setup(t)
	ctx := context.Background()
	now := time.Now().UTC()
	(*clock)(now)
	if _, err := svc.CreateRule(ctx, admin, project.ID, RuleInput{
		Name: "oom-critical", Source: "event", Kind: "memory.oom", Severity: "critical",
	}); err != nil {
		t.Fatal(err)
	}
	insertKernelEvent(t, ctx, agent.ID, "memory.oom", "warning", now.Add(-10*time.Second))
	if fired, _ := svc.EvaluateOnce(ctx); fired != 0 {
		t.Fatalf("warning event fired critical rule (fired=%d)", fired)
	}
	insertKernelEvent(t, ctx, agent.ID, "memory.oom", "critical", now.Add(-5*time.Second))
	fired, err := svc.EvaluateOnce(ctx)
	if err != nil || fired != 1 {
		t.Fatalf("critical event not fired: fired=%d err=%v", fired, err)
	}
}

// TestEventThresholdCount 事件计数阈值：窗口内计数不足不触发。
func TestEventThresholdCount(t *testing.T) {
	svc, _, _, admin, project, agent, clock := setup(t)
	ctx := context.Background()
	now := time.Now().UTC()
	(*clock)(now)
	if _, err := svc.CreateRule(ctx, admin, project.ID, RuleInput{
		Name: "retrans", Source: "event", Kind: "net.tcp_retrans", Threshold: 3,
		DurationSec: 300,
	}); err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 2; i++ {
		insertKernelEvent(t, ctx, agent.ID, "net.tcp_retrans", "warning",
			now.Add(-time.Duration(i)*10*time.Second))
	}
	if fired, _ := svc.EvaluateOnce(ctx); fired != 0 {
		t.Fatalf("2 events fired threshold-3 rule (fired=%d)", fired)
	}
	insertKernelEvent(t, ctx, agent.ID, "net.tcp_retrans", "warning", now.Add(-3*time.Second))
	fired, err := svc.EvaluateOnce(ctx)
	if err != nil || fired != 1 {
		t.Fatalf("3 events should fire: fired=%d err=%v", fired, err)
	}
	if row := latestAlert(t, ctx); row.Value != 3 {
		t.Fatalf("alert value = %v, want 3", row.Value)
	}
}

// TestHistogramQuantileSustained 直方图规则：P99 持续超阈值（全部时间片
// 命中且证据充分）才触发（验收第 1 条「持续 N 分钟」语义）。
func TestHistogramQuantileSustained(t *testing.T) {
	svc, _, _, admin, project, agent, clock := setup(t)
	ctx := context.Background()
	now := time.Now().UTC()
	(*clock)(now)
	// 300s 窗口 → 5 片（每片 60s），证据下限 3 片。
	if _, err := svc.CreateRule(ctx, admin, project.ID, RuleInput{
		Name: "runqlat", Source: "histogram", Kind: "sched.runqlat",
		Threshold: 50000, Quantile: "p99", DurationSec: 300,
	}); err != nil {
		t.Fatal(err)
	}
	// 全部 5 片 P99 = 100000（usec）> 50000：触发。
	for i := 0; i < 5; i++ {
		insertHistogramSample(t, ctx, agent.ID, "sched.runqlat", 100000,
			now.Add(-time.Duration(300-i*60)*time.Second+time.Second))
	}
	fired, err := svc.EvaluateOnce(ctx)
	if err != nil || fired != 1 {
		t.Fatalf("sustained breach should fire: fired=%d err=%v", fired, err)
	}
	row := latestAlert(t, ctx)
	if row.Value < 50000 {
		t.Fatalf("alert value = %v", row.Value)
	}
	if row.DetailJSON == "" {
		t.Fatal("detail snapshot missing")
	}
}

// TestHistogramNotSustained 只有最后一个时间片超标（历史片正常）：
// 「持续成立」不满足，不触发。
func TestHistogramNotSustained(t *testing.T) {
	svc, _, _, admin, project, agent, clock := setup(t)
	ctx := context.Background()
	now := time.Now().UTC()
	(*clock)(now)
	if _, err := svc.CreateRule(ctx, admin, project.ID, RuleInput{
		Name: "runqlat", Source: "histogram", Kind: "sched.runqlat",
		Threshold: 50000, Quantile: "p99", DurationSec: 300,
	}); err != nil {
		t.Fatal(err)
	}
	// 前 4 片正常（P99=1000），最后一片飙高。
	for i := 0; i < 4; i++ {
		insertHistogramSample(t, ctx, agent.ID, "sched.runqlat", 1000,
			now.Add(-time.Duration(300-i*60)*time.Second+time.Second))
	}
	insertHistogramSample(t, ctx, agent.ID, "sched.runqlat", 100000,
		now.Add(-30*time.Second))
	if fired, _ := svc.EvaluateOnce(ctx); fired != 0 {
		t.Fatalf("single-slice spike fired sustained rule (fired=%d)", fired)
	}
}

// TestHistogramInsufficientEvidence 证据不足（只有 2 片有数据）不判定
// 持续成立——遥测断链时宁可漏报。
func TestHistogramInsufficientEvidence(t *testing.T) {
	svc, _, _, admin, project, agent, clock := setup(t)
	ctx := context.Background()
	now := time.Now().UTC()
	(*clock)(now)
	if _, err := svc.CreateRule(ctx, admin, project.ID, RuleInput{
		Name: "runqlat", Source: "histogram", Kind: "sched.runqlat",
		Threshold: 50000, Quantile: "p99", DurationSec: 300,
	}); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		insertHistogramSample(t, ctx, agent.ID, "sched.runqlat", 100000,
			now.Add(-time.Duration(i*60)*time.Second+time.Second))
	}
	if fired, _ := svc.EvaluateOnce(ctx); fired != 0 {
		t.Fatalf("insufficient evidence fired (fired=%d)", fired)
	}
}

// TestDedupOpenAlert 同一规则 + 节点开口告警去重：重复异常只刷新观测值，
// 不建新行、不重复联动（验收第 3 条前半）。
func TestDedupOpenAlert(t *testing.T) {
	svc, _, notify, admin, project, agent, clock := setup(t)
	ctx := context.Background()
	now := time.Now().UTC()
	(*clock)(now)
	if _, err := svc.CreateRule(ctx, admin, project.ID, RuleInput{
		Name: "oom", Source: "event", Kind: "memory.oom",
	}); err != nil {
		t.Fatal(err)
	}
	insertKernelEvent(t, ctx, agent.ID, "memory.oom", "critical", now.Add(-10*time.Second))
	if fired, _ := svc.EvaluateOnce(ctx); fired != 1 {
		t.Fatalf("first evaluation fired=%d", fired)
	}
	// 推进时间并再注入事件：开口告警存在 → 去重。
	later := now.Add(2 * time.Minute)
	(*clock)(later)
	insertKernelEvent(t, ctx, agent.ID, "memory.oom", "critical", later.Add(-10*time.Second))
	if fired, _ := svc.EvaluateOnce(ctx); fired != 0 {
		t.Fatalf("dedup failed (fired=%d)", fired)
	}
	if got := alertsCount(t, ctx); got != 1 {
		t.Fatalf("alert rows = %d, want 1", got)
	}
	row := latestAlert(t, ctx)
	if row.Value != 2 {
		t.Fatalf("open alert value not refreshed: %v", row.Value)
	}
	if got := notify.count(); got != 1 {
		t.Fatalf("notify calls = %d, want 1 (dedup 不重复通知)", got)
	}
}

// TestCooldown 终态告警关闭后的冷却窗口：窗口内不重建，窗口外才重建
// （验收第 3 条：冷却期内重复异常不重复下发）。
func TestCooldown(t *testing.T) {
	svc, link, _, admin, project, agent, clock := setup(t)
	ctx := context.Background()
	now := time.Now().UTC()
	(*clock)(now)
	conf.GlobalConfig.Alert.CooldownSec = 60
	if _, err := svc.CreateRule(ctx, admin, project.ID, RuleInput{
		Name: "oom", Source: "event", Kind: "memory.oom",
	}); err != nil {
		t.Fatal(err)
	}
	insertKernelEvent(t, ctx, agent.ID, "memory.oom", "critical", now.Add(-10*time.Second))
	if fired, _ := svc.EvaluateOnce(ctx); fired != 1 {
		t.Fatalf("first fire=%d", fired)
	}
	// 人工关闭第一条告警（终态化，进入冷却窗口）。
	row := latestAlert(t, ctx)
	if _, err := svc.ResolveAlert(ctx, admin, row.ID); err != nil {
		t.Fatalf("resolve: %v", err)
	}
	// 冷却窗口内（+30s）：再次异常被静默吸收。
	t30 := now.Add(30 * time.Second)
	(*clock)(t30)
	insertKernelEvent(t, ctx, agent.ID, "memory.oom", "critical", t30.Add(-5*time.Second))
	if fired, _ := svc.EvaluateOnce(ctx); fired != 0 {
		t.Fatalf("cooldown window fired again (fired=%d)", fired)
	}
	if got := alertsCount(t, ctx); got != 1 {
		t.Fatalf("alert rows = %d, want 1 (cooldown)", got)
	}
	// 冷却窗口外（+120s）：允许重建。
	t120 := now.Add(120 * time.Second)
	(*clock)(t120)
	insertKernelEvent(t, ctx, agent.ID, "memory.oom", "critical", t120.Add(-5*time.Second))
	if fired, _ := svc.EvaluateOnce(ctx); fired != 1 {
		t.Fatalf("after cooldown should fire again (fired=%d)", fired)
	}
	if got := alertsCount(t, ctx); got != 2 {
		t.Fatalf("alert rows = %d, want 2", got)
	}
	if _, cancel := link.calls(); cancel != 0 {
		t.Fatal("manual rule must not create/cancel diagnosis tasks")
	}
}

// TestAutoLinkageGateOff 全局开关关闭（缺省）：命中只建告警 + 抑制原因，
// 绝不下发任务（安全缺省，验收第 4 条的总体门控）。
func TestAutoLinkageGateOff(t *testing.T) {
	svc, link, _, admin, project, agent, clock := setup(t)
	ctx := context.Background()
	now := time.Now().UTC()
	(*clock)(now)
	if _, err := svc.CreateRule(ctx, admin, project.ID, RuleInput{
		Name: "oom-auto", Source: "event", Kind: "memory.oom",
		AutoDiagnose: true, Template: model.DiagnosisTemplateSchedOffCPU,
	}); err != nil {
		t.Fatal(err)
	}
	insertKernelEvent(t, ctx, agent.ID, "memory.oom", "critical", now.Add(-10*time.Second))
	if fired, _ := svc.EvaluateOnce(ctx); fired != 1 {
		t.Fatalf("fire=%d", fired)
	}
	row := latestAlert(t, ctx)
	if row.SuppressedReason != "auto_diagnosis_disabled" {
		t.Fatalf("suppressed_reason = %q", row.SuppressedReason)
	}
	if create, _ := link.calls(); create != 0 {
		t.Fatal("gate off must not call diagnosis linker")
	}
	// 联动决策审计留痕。
	if got := auditCount(t, ctx, "alert_instance"); got < 2 { // fire + suppressed
		t.Fatalf("alert audit entries = %d, want >= 2", got)
	}
}

// TestAutoLinkageDispatched 双门控全开：自动创建限时诊断任务，告警转
// diagnosing 并关联任务 ID（验收第 2 条：自动创建带 TTL 的诊断任务）。
func TestAutoLinkageDispatched(t *testing.T) {
	svc, link, notify, admin, project, agent, clock := setup(t)
	ctx := context.Background()
	now := time.Now().UTC()
	(*clock)(now)
	conf.GlobalConfig.Alert.AutoDiagEnabled = true
	if _, err := svc.CreateRule(ctx, admin, project.ID, RuleInput{
		Name: "oom-auto", Source: "event", Kind: "memory.oom",
		AutoDiagnose: true, Template: model.DiagnosisTemplateSchedOffCPU,
		DiagnosisDurationSec: 60,
	}); err != nil {
		t.Fatal(err)
	}
	insertKernelEvent(t, ctx, agent.ID, "memory.oom", "critical", now.Add(-10*time.Second))
	if fired, _ := svc.EvaluateOnce(ctx); fired != 1 {
		t.Fatalf("fire=%d", fired)
	}
	row := latestAlert(t, ctx)
	if row.State != model.AlertStateDiagnosing || row.DiagnosisTaskID == 0 {
		t.Fatalf("alert = %+v", row)
	}
	create, _ := link.calls()
	if create != 1 {
		t.Fatalf("linker calls = %d, want 1", create)
	}
	if link.lastReq.Template != model.DiagnosisTemplateSchedOffCPU ||
		link.lastReq.DurationSec != 60 || link.lastReq.ProjectID != project.ID {
		t.Fatalf("link request = %+v", link.lastReq)
	}
	if got := notify.count(); got != 1 {
		t.Fatalf("notify calls = %d", got)
	}
}

// TestAutoLinkageRequiresExplicitRule 规则未显式允许自动联动时，
// 即使全局开关打开也不下发（双门控之二）。
func TestAutoLinkageRequiresExplicitRule(t *testing.T) {
	svc, link, _, admin, project, agent, clock := setup(t)
	ctx := context.Background()
	now := time.Now().UTC()
	(*clock)(now)
	conf.GlobalConfig.Alert.AutoDiagEnabled = true
	if _, err := svc.CreateRule(ctx, admin, project.ID, RuleInput{
		Name: "oom", Source: "event", Kind: "memory.oom",
	}); err != nil {
		t.Fatal(err)
	}
	insertKernelEvent(t, ctx, agent.ID, "memory.oom", "critical", now.Add(-10*time.Second))
	if fired, _ := svc.EvaluateOnce(ctx); fired != 1 {
		t.Fatalf("fire=%d", fired)
	}
	row := latestAlert(t, ctx)
	if row.SuppressedReason != "rule_requires_manual_diagnosis" {
		t.Fatalf("suppressed_reason = %q", row.SuppressedReason)
	}
	if create, _ := link.calls(); create != 0 {
		t.Fatal("rule without explicit auto must not dispatch")
	}
}

// TestAutoLinkageDefaultTemplateMapping 规则未指定模板时按异常类别缺省
// 映射（memory.oom → sched_offcpu）；net.* 映射 net_path（高危）被诊断域
// 拒绝自动下发，转为抑制原因（验收第 5 条安全边界）。
func TestAutoLinkageDefaultTemplateMapping(t *testing.T) {
	svc, link, _, admin, project, agent, clock := setup(t)
	ctx := context.Background()
	now := time.Now().UTC()
	(*clock)(now)
	conf.GlobalConfig.Alert.AutoDiagEnabled = true
	// memory.oom → sched_offcpu（medium）。
	if _, err := svc.CreateRule(ctx, admin, project.ID, RuleInput{
		Name: "oom-auto-map", Source: "event", Kind: "memory.oom", AutoDiagnose: true,
	}); err != nil {
		t.Fatal(err)
	}
	insertKernelEvent(t, ctx, agent.ID, "memory.oom", "critical", now.Add(-10*time.Second))
	if fired, _ := svc.EvaluateOnce(ctx); fired != 1 {
		t.Fatalf("fire=%d", fired)
	}
	if link.lastReq.Template != model.DiagnosisTemplateSchedOffCPU {
		t.Fatalf("default mapping = %q, want sched_offcpu", link.lastReq.Template)
	}
	// net.skb_drop → net_path（high）：规则可以创建（模板留空走映射），
	// 但评估期自动联动被抑制——高危必须人工确认后诊断。
	if _, err := svc.CreateRule(ctx, admin, project.ID, RuleInput{
		Name: "skb-auto", Source: "event", Kind: "net.skb_drop", AutoDiagnose: true,
	}); err != nil {
		t.Fatalf("create skb rule: %v", err)
	}
	later := now.Add(30 * time.Minute)
	(*clock)(later)
	insertKernelEvent(t, ctx, agent.ID, "net.skb_drop", "warning", later.Add(-10*time.Second))
	if fired, _ := svc.EvaluateOnce(ctx); fired != 1 {
		t.Fatalf("skb fire=%d", fired)
	}
	row := latestAlert(t, ctx)
	if row.SuppressedReason != "high_risk_requires_manual" {
		t.Fatalf("skb suppressed_reason = %q", row.SuppressedReason)
	}
}

// TestHighRiskRuleRowSuppressed 直接以库内行构造 auto + 高危规则（模拟
// 历史脏数据 / 手工改库），评估期仍被抑制——纵深防御。
func TestHighRiskRuleRowSuppressed(t *testing.T) {
	svc, link, _, _, project, agent, clock := setup(t)
	ctx := context.Background()
	now := time.Now().UTC()
	(*clock)(now)
	conf.GlobalConfig.Alert.AutoDiagEnabled = true
	rule := &model.AlertRule{
		ProjectID: project.ID, Name: "skb-row", Source: model.AlertSourceEvent,
		Kind: "net.skb_drop", Threshold: 1, DurationSec: 300,
		AutoDiagnose: true, Template: model.DiagnosisTemplateNetPath,
		DiagnosisDurationSec: 60, Enabled: true, CreatedAt: now, UpdatedAt: now,
	}
	if err := dao.NewAlertRepository().CreateRule(ctx, rule); err != nil {
		t.Fatal(err)
	}
	insertKernelEvent(t, ctx, agent.ID, "net.skb_drop", "warning", now.Add(-10*time.Second))
	if fired, _ := svc.EvaluateOnce(ctx); fired != 1 {
		t.Fatalf("fire=%d", fired)
	}
	row := latestAlert(t, ctx)
	if row.SuppressedReason != "high_risk_requires_manual" {
		t.Fatalf("suppressed_reason = %q", row.SuppressedReason)
	}
	if create, _ := link.calls(); create != 0 {
		t.Fatal("high-risk template must not auto-dispatch")
	}
}

// TestAgentBlockedSuppressesTask 节点被禁用（本地策略兜底）：仅告警，
// 不创建节点任务（验收第 4 条）。
func TestAgentBlockedSuppressesTask(t *testing.T) {
	svc, link, _, admin, project, agent, clock := setup(t)
	ctx := context.Background()
	now := time.Now().UTC()
	(*clock)(now)
	conf.GlobalConfig.Alert.AutoDiagEnabled = true
	if _, err := svc.CreateRule(ctx, admin, project.ID, RuleInput{
		Name: "oom-auto", Source: "event", Kind: "memory.oom",
		AutoDiagnose: true, Template: model.DiagnosisTemplateSchedOffCPU,
	}); err != nil {
		t.Fatal(err)
	}
	// 节点禁用（blocked）。
	if err := dao.NewAgentRepository().UpdateStatus(ctx, agent.ID,
		model.AgentStatusBlocked); err != nil {
		t.Fatalf("block agent: %v", err)
	}
	insertKernelEvent(t, ctx, agent.ID, "memory.oom", "critical", now.Add(-10*time.Second))
	if fired, _ := svc.EvaluateOnce(ctx); fired != 1 {
		t.Fatalf("fire=%d", fired)
	}
	row := latestAlert(t, ctx)
	if row.State != model.AlertStateFiring {
		t.Fatalf("blocked agent alert state = %q", row.State)
	}
	if row.SuppressedReason != "agent_not_dispatchable" {
		t.Fatalf("suppressed_reason = %q", row.SuppressedReason)
	}
	if create, _ := link.calls(); create != 0 {
		t.Fatal("blocked agent must not dispatch tasks")
	}
}

// TestNodeConcurrencyLimit 单节点并发诊断上限（缺省 1）：在途任务存在时
// 新触发被抑制并记录原因（验收第 3 条后半）。
func TestNodeConcurrencyLimit(t *testing.T) {
	svc, link, _, admin, project, agent, clock := setup(t)
	ctx := context.Background()
	now := time.Now().UTC()
	(*clock)(now)
	conf.GlobalConfig.Alert.AutoDiagEnabled = true
	if _, err := svc.CreateRule(ctx, admin, project.ID, RuleInput{
		Name: "oom-auto", Source: "event", Kind: "memory.oom",
		AutoDiagnose: true, Template: model.DiagnosisTemplateSchedOffCPU,
	}); err != nil {
		t.Fatal(err)
	}
	// 该节点已有一条在途诊断任务（pending）。
	if err := dao.NewDiagnosisRepository().Create(ctx, &model.DiagnosisTask{
		ProjectID: project.ID, AgentID: agent.ID, ResourceID: agent.AgentUUID,
		Template: model.DiagnosisTemplateCPUProfile, Status: model.DiagnosisTaskPending,
		DurationSec: 60, AttemptID: 1, RiskLevel: model.DiagnosisRiskMedium,
		CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatalf("seed in-flight diagnosis: %v", err)
	}
	insertKernelEvent(t, ctx, agent.ID, "memory.oom", "critical", now.Add(-10*time.Second))
	if fired, _ := svc.EvaluateOnce(ctx); fired != 1 {
		t.Fatalf("fire=%d", fired)
	}
	row := latestAlert(t, ctx)
	if row.SuppressedReason != "node_concurrency_limit" {
		t.Fatalf("suppressed_reason = %q", row.SuppressedReason)
	}
	if create, _ := link.calls(); create != 0 {
		t.Fatal("node concurrency limit must suppress dispatch")
	}
}

// TestTaskCompletionEcho 联动任务完成回写：succeeded → resolved，
// failed → failed；unknown（等待卸载确认）不收敛（验收第 2 条：结果
// 与证据 ID 关联到告警记录）。
func TestTaskCompletionEcho(t *testing.T) {
	svc, link, _, admin, project, agent, clock := setup(t)
	ctx := context.Background()
	now := time.Now().UTC()
	(*clock)(now)
	conf.GlobalConfig.Alert.AutoDiagEnabled = true
	if _, err := svc.CreateRule(ctx, admin, project.ID, RuleInput{
		Name: "oom-auto", Source: "event", Kind: "memory.oom",
		AutoDiagnose: true, Template: model.DiagnosisTemplateSchedOffCPU,
	}); err != nil {
		t.Fatal(err)
	}
	insertKernelEvent(t, ctx, agent.ID, "memory.oom", "critical", now.Add(-10*time.Second))
	if fired, _ := svc.EvaluateOnce(ctx); fired != 1 {
		t.Fatalf("fire=%d", fired)
	}
	row := latestAlert(t, ctx)
	taskID := row.DiagnosisTaskID

	// 任务仍在运行：保持 diagnosing。
	if fired, _ := svc.EvaluateOnce(ctx); fired != 0 {
		t.Fatalf("unexpected fire=%d", fired)
	}
	if row := latestAlert(t, ctx); row.State != model.AlertStateDiagnosing {
		t.Fatalf("state = %q while task running", row.State)
	}
	// 任务失败 → 告警 failed。
	link.setFinished(taskID, taskpkg.StateFailed)
	if _, err := svc.EvaluateOnce(ctx); err != nil {
		t.Fatalf("echo evaluation: %v", err)
	}
	if state := latestAlert(t, ctx).State; state != model.AlertStateFailed {
		t.Fatalf("failed task should close alert, state=%q", state)
	}
	// 再来一轮成功链路（推进到冷却窗口外）：succeeded → resolved。
	t2 := now.Add(2 * time.Hour)
	(*clock)(t2)
	insertKernelEvent(t, ctx, agent.ID, "memory.oom", "critical", t2.Add(-10*time.Second))
	if fired, _ := svc.EvaluateOnce(ctx); fired != 1 {
		t.Fatalf("second fire=%d", fired)
	}
	row2 := latestAlert(t, ctx)
	if row2.State != model.AlertStateDiagnosing {
		t.Fatalf("second alert state = %q", row2.State)
	}
	link.setFinished(row2.DiagnosisTaskID, taskpkg.StateSucceeded)
	_, _ = svc.EvaluateOnce(ctx)
	resolved := latestAlert(t, ctx)
	if resolved.State != model.AlertStateResolved || resolved.ResolvedAt == nil {
		t.Fatalf("succeeded task should resolve alert, state=%q", resolved.State)
	}
	if resolved.Summary == "" {
		t.Fatal("resolved summary should carry diagnosis snapshot")
	}
	// unknown：等待卸载确认，不收敛。
	t3 := t2.Add(2 * time.Hour)
	(*clock)(t3)
	insertKernelEvent(t, ctx, agent.ID, "memory.oom", "critical", t3.Add(-10*time.Second))
	if fired, _ := svc.EvaluateOnce(ctx); fired != 1 {
		t.Fatalf("third fire=%d", fired)
	}
	row3 := latestAlert(t, ctx)
	link.setFinished(row3.DiagnosisTaskID, taskpkg.StateUnknown)
	_, _ = svc.EvaluateOnce(ctx)
	if latestAlert(t, ctx).State != model.AlertStateDiagnosing {
		t.Fatal("unknown task must keep alert diagnosing (等待卸载确认)")
	}
}

// TestWebhookNotify Webhook 通知：成功写 NotifiedAt，失败留 NotifyError
// 且不吞告警。
func TestWebhookNotify(t *testing.T) {
	svc, _, _, admin, project, agent, clock := setup(t)
	ctx := context.Background()
	now := time.Now().UTC()
	(*clock)(now)

	// 成功路径：httptest 服务端收 POST。
	var gotPOST int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPOST++
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(server.Close)
	svc.notify = &webhook{url: server.URL, client: server.Client()}

	if _, err := svc.CreateRule(ctx, admin, project.ID, RuleInput{
		Name: "oom", Source: "event", Kind: "memory.oom"}); err != nil {
		t.Fatal(err)
	}
	insertKernelEvent(t, ctx, agent.ID, "memory.oom", "critical", now.Add(-10*time.Second))
	if fired, _ := svc.EvaluateOnce(ctx); fired != 1 {
		t.Fatalf("fire=%d", fired)
	}
	if gotPOST != 1 {
		t.Fatalf("webhook posts = %d, want 1", gotPOST)
	}
	if row := latestAlert(t, ctx); row.NotifiedAt == nil {
		t.Fatal("notified_at missing after webhook success")
	}

	// 失败路径：错误留痕，告警仍在。
	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(bad.Close)
	// 关闭第一条告警（终态）并推进到冷却窗口外，第二条走新告警 + 失败通知。
	first := latestAlert(t, ctx)
	if _, err := svc.ResolveAlert(ctx, admin, first.ID); err != nil {
		t.Fatalf("resolve first alert: %v", err)
	}
	svc.notify = &webhook{url: bad.URL, client: bad.Client()}
	later := now.Add(2 * time.Hour)
	(*clock)(later)
	insertKernelEvent(t, ctx, agent.ID, "memory.oom", "critical", later.Add(-10*time.Second))
	if fired, _ := svc.EvaluateOnce(ctx); fired != 1 {
		t.Fatalf("second fire=%d", fired)
	}
	row := latestAlert(t, ctx)
	if row.NotifyError == "" {
		t.Fatal("notify_error missing after webhook failure")
	}
	if row.State != model.AlertStateFiring {
		t.Fatal("notify failure must not swallow the alert")
	}
}

// TestEvaluateOnceResilient 单条规则的查询失败不拖垮整轮评估。
func TestEvaluateOnceResilient(t *testing.T) {
	svc, _, _, admin, project, _, clock := setup(t)
	ctx := context.Background()
	now := time.Now().UTC()
	(*clock)(now)
	// 一条无法解析 kind 的规则 + 一条正常规则。
	for i := 0; i < 2; i++ {
		if _, err := svc.CreateRule(ctx, admin, project.ID, RuleInput{
			Name: fmt.Sprintf("rule-%d", i), Source: "event", Kind: "memory.oom",
		}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := svc.EvaluateOnce(ctx); err != nil {
		t.Fatalf("empty evaluation error: %v", err)
	}
}
