// service_test.go 规则 CRUD 与告警人工处置（ack/resolve）的服务层测试。
package alert

import (
	"context"
	"testing"
	"time"

	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// TestCreateRuleValidation 创建校验：合法规则、缺省回填、非法字段与
// 「自动联动 + 高危模板」在创建期即拒绝（安全边界）。
func TestCreateRuleValidation(t *testing.T) {
	svc, _, _, admin, project, _, _ := setup(t)
	ctx := context.Background()

	// 直方图规则：缺省回填 duration / diagnosis_duration。
	rule, err := svc.CreateRule(ctx, admin, project.ID, RuleInput{
		Name: "runqlat-p99", Source: "histogram", Kind: "sched.runqlat",
		Threshold: 50000, Quantile: "p99",
	})
	if err != nil {
		t.Fatalf("create histogram rule: %v", err)
	}
	if rule.DurationSec != defaultDurationSec || rule.DiagnosisDurationSec != defaultAutoDiagSec {
		t.Fatalf("defaults not applied: %+v", rule)
	}
	if rule.Enabled != true {
		t.Fatalf("enabled default = %v", rule.Enabled)
	}

	// 事件规则 + 自动联动（medium 模板）：合法。
	autoRule, err := svc.CreateRule(ctx, admin, project.ID, RuleInput{
		Name: "oom-auto", Source: "event", Kind: "memory.oom",
		AutoDiagnose: true, Template: model.DiagnosisTemplateSchedOffCPU,
	})
	if err != nil {
		t.Fatalf("create event rule: %v", err)
	}
	if autoRule.Threshold != 1 {
		t.Fatalf("event threshold default = %v", autoRule.Threshold)
	}

	rejects := []struct {
		name string
		in   RuleInput
	}{
		{"缺名称", RuleInput{Source: "event", Kind: "memory.oom"}},
		{"非法触发源", RuleInput{Name: "x", Source: "webhook", Kind: "memory.oom"}},
		{"缺 kind", RuleInput{Name: "x", Source: "event"}},
		{"非法分位数", RuleInput{Name: "x", Source: "histogram", Kind: "k",
			Threshold: 1, Quantile: "p90"}},
		{"事件规则带分位数", RuleInput{Name: "x", Source: "event", Kind: "k", Quantile: "p99"}},
		{"直方图规则缺阈值", RuleInput{Name: "x", Source: "histogram", Kind: "k"}},
		{"非白名单模板", RuleInput{Name: "x", Source: "event", Kind: "memory.oom",
			Template: "run_bpf_bytes"}},
		{"自动联动+高危模板", RuleInput{Name: "x", Source: "event", Kind: "net.skb_drop",
			AutoDiagnose: true, Template: model.DiagnosisTemplateNetPath}},
		{"事件规则带非法严重级", RuleInput{Name: "x", Source: "event", Kind: "k",
			Severity: "fatal"}},
	}
	for _, tc := range rejects {
		if _, err := svc.CreateRule(ctx, admin, project.ID, tc.in); err == nil {
			t.Fatalf("%s: expected rejection", tc.name)
		}
	}
	if got := auditCount(t, ctx, "alert_rule"); got < 2 {
		t.Fatalf("rule audit entries = %d, want >= 2", got)
	}
}

// TestUpdateAndDeleteRule 更新与删除（全量字段语义 + 审计）。
func TestUpdateAndDeleteRule(t *testing.T) {
	svc, _, _, admin, project, _, _ := setup(t)
	ctx := context.Background()
	rule, err := svc.CreateRule(ctx, admin, project.ID, RuleInput{
		Name: "oom", Source: "event", Kind: "memory.oom",
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	updated, err := svc.UpdateRule(ctx, admin, rule.ID, RuleInput{
		Name: "oom-v2", Source: "event", Kind: "memory.oom",
		Threshold: 3, CooldownSec: 60, Enabled: boolPtr(false),
	})
	if err != nil {
		t.Fatalf("update: %v", err)
	}
	if updated.Name != "oom-v2" || updated.Threshold != 3 ||
		updated.CooldownSec != 60 || updated.Enabled {
		t.Fatalf("update not applied: %+v", updated)
	}
	if err := svc.DeleteRule(ctx, admin, rule.ID); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if _, err := svc.loadRule(ctx, rule.ID); err == nil {
		t.Fatal("rule still exists after delete")
	}
}

// TestAckAndResolve 确认与人工关闭：幂等、可见性、联动任务取消。
func TestAckAndResolve(t *testing.T) {
	svc, link, _, admin, project, agent, _ := setup(t)
	ctx := context.Background()
	rule, err := svc.CreateRule(ctx, admin, project.ID, RuleInput{
		Name: "oom", Source: "event", Kind: "memory.oom",
	})
	if err != nil {
		t.Fatalf("create rule: %v", err)
	}
	row := &model.AlertInstance{
		RuleID: rule.ID, RuleName: rule.Name, ProjectID: project.ID, AgentID: agent.ID,
		ResourceID: agent.AgentUUID, Kind: rule.Kind, Source: rule.Source,
		State: model.AlertStateFiring, FiredAt: time.Now().UTC(),
		CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC(),
	}
	if err := dao.NewAlertRepository().CreateInstance(ctx, row); err != nil {
		t.Fatalf("seed alert: %v", err)
	}

	// 项目成员可见并可确认。
	acked, err := svc.AckAlert(ctx, admin, row.ID)
	if err != nil {
		t.Fatalf("ack: %v", err)
	}
	if acked.AckedByName != "root" || acked.AckedAt == nil {
		t.Fatalf("ack fields = %+v", acked)
	}
	// 幂等。
	if _, err := svc.AckAlert(ctx, admin, row.ID); err != nil {
		t.Fatalf("ack idempotent: %v", err)
	}

	// diagnosing 状态下人工关闭 → 联动任务被取消（卸载闭环在诊断域）。
	if err := dao.NewAlertRepository().UpdateInstance(ctx, row.ID, map[string]any{
		"state": model.AlertStateDiagnosing, "diagnosis_task_id": uint64(55),
	}); err != nil {
		t.Fatalf("set diagnosing: %v", err)
	}
	resolved, err := svc.ResolveAlert(ctx, admin, row.ID)
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if resolved.State != model.AlertStateClosed || resolved.DiagnosisStatus != "canceled" || resolved.ResolvedAt != nil || resolved.ClosedAt == nil || resolved.ClosedByName != "root" || resolved.ResolutionReason != "manual" {
		t.Fatalf("resolve state = %+v", resolved)
	}
	if create, cancel := link.calls(); create != 0 || cancel != 1 {
		t.Fatalf("link calls = create %d cancel %d, want 0/1", create, cancel)
	}
	// 终态 resolve 幂等。
	if _, err := svc.ResolveAlert(ctx, admin, row.ID); err != nil {
		t.Fatalf("resolve idempotent: %v", err)
	}
	if got := auditCount(t, ctx, "alert_instance"); got < 2 {
		t.Fatalf("alert audit entries = %d", got)
	}
}

// TestListAlertsFilterState 列表按状态过滤与项目可见性。
func TestListAlertsFilterState(t *testing.T) {
	svc, _, _, admin, project, agent, _ := setup(t)
	ctx := context.Background()
	rule, _ := svc.CreateRule(ctx, admin, project.ID, RuleInput{
		Name: "oom", Source: "event", Kind: "memory.oom"})
	repo := dao.NewAlertRepository()
	for i, state := range []string{model.AlertStateFiring, model.AlertStateResolved} {
		row := &model.AlertInstance{
			RuleID: rule.ID, ProjectID: project.ID, AgentID: agent.ID,
			ResourceID: agent.AgentUUID, Kind: rule.Kind, Source: rule.Source,
			State: state, FiredAt: time.Now().UTC(),
			CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC(),
		}
		if err := repo.CreateInstance(ctx, row); err != nil {
			t.Fatalf("seed alert %d: %v", i, err)
		}
	}
	firing, total, _, _, err := svc.ListAlerts(ctx, admin, project.ID, 1, 20,
		model.AlertStateFiring, 0)
	if err != nil {
		t.Fatalf("list alerts: %v", err)
	}
	if total != 1 || len(firing) != 1 || firing[0].State != model.AlertStateFiring {
		t.Fatalf("state filter result = %d/%d", len(firing), total)
	}
	// 其他项目用户不可见（按不存在处理）。
	other := &model.User{Username: "outsider", PasswordHash: "x",
		Status: model.UserStatusActive}
	if err := dao.NewUserRepository().Create(ctx, other); err != nil {
		t.Fatal(err)
	}
	if _, _, _, _, err := svc.ListAlerts(ctx, other, project.ID, 1, 20, "", 0); err == nil {
		t.Fatal("outsider can list alerts")
	}
	if _, _, _, _, err := svc.ListAlerts(ctx, admin, 424242, 1, 20, "", 0); err == nil {
		t.Fatal("list alerts for missing project should fail")
	}
}
