package remediation

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/tuxbuddy/manage-service/internal/app/auth"
	patchsvc "github.com/tuxbuddy/manage-service/internal/app/patch"
	"github.com/tuxbuddy/manage-service/internal/app/project"
	"github.com/tuxbuddy/manage-service/internal/conf"
	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

func newRemediationTestEnv(t *testing.T) (*Service, *model.User, uint64, []uint64) {
	t.Helper()
	if err := db.Init(&conf.DatabaseConfig{Driver: "sqlite", DBName: ":memory:"}); err != nil {
		t.Fatalf("init db: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.AutoMigrate(); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	old := conf.GlobalConfig
	conf.GlobalConfig = &conf.Config{
		Auth:  conf.AuthConfig{JWTSecret: "test-secret", TokenTTLHours: 1, AdminInitialPassword: "admin-test-pass"},
		Agent: conf.AgentConfig{OfflineThresholdSec: 180},
	}
	t.Cleanup(func() { conf.GlobalConfig = old })
	ctx := context.Background()
	if _, err := auth.NewService().EnsureAdmin(ctx); err != nil {
		t.Fatalf("ensure admin: %v", err)
	}
	admin, err := dao.NewUserRepository().GetByUsername(ctx, "admin")
	if err != nil {
		t.Fatalf("load admin: %v", err)
	}
	proj, err := project.NewService().Create(ctx, admin, "处置测试项目", "remediation-test", "")
	if err != nil {
		t.Fatalf("create project: %v", err)
	}
	now := time.Now().UTC()
	ids := make([]uint64, 0, 2)
	for i := 0; i < 2; i++ {
		a := &model.Agent{AgentUUID: "rem-agent-" + string(rune('a'+i)), ProjectID: proj.ID,
			Hostname: "rhost-" + string(rune('a'+i)), OSFamily: "opencloudos", Arch: "x86_64",
			WorkflowCapabilitiesJSON: `{"patch.assess":true,"patch.apply":true,"reboot":true,"file.distribute":true}`, AgentInstalled: true, Status: model.AgentStatusAllowed, LastSeenAt: now, RegisteredAt: now}
		if err := dao.NewAgentRepository().Create(ctx, a); err != nil {
			t.Fatalf("create agent: %v", err)
		}
		ids = append(ids, a.ID)
	}
	findings := []*model.VulnerabilityFinding{
		{ProjectID: proj.ID, AgentID: ids[0], VulnerabilityID: "OSV-1", CVEID: "CVE-2026-0001", Summary: "openssl crit",
			Severity: "CRITICAL", PackageName: "openssl", InstalledVersion: "3.0.1", FixedVersion: "3.0.2", Arch: "x86_64",
			Ecosystem: "OpenCloudOS:9", Source: "osv", Status: model.VulnStatusOpen, FirstSeenAt: now, LastSeenAt: now},
		{ProjectID: proj.ID, AgentID: ids[0], VulnerabilityID: "OSV-2", CVEID: "CVE-2026-0002", Summary: "curl high",
			Severity: "HIGH", PackageName: "curl", InstalledVersion: "8.0.1", FixedVersion: "8.0.2", Arch: "x86_64",
			Ecosystem: "OpenCloudOS:9", Source: "osv", Status: model.VulnStatusOpen, FirstSeenAt: now, LastSeenAt: now},
		{ProjectID: proj.ID, AgentID: ids[0], VulnerabilityID: "OSV-3", CVEID: "CVE-2026-0003", Summary: "bash low",
			Severity: "LOW", PackageName: "bash", InstalledVersion: "5.1", FixedVersion: "5.2", Arch: "x86_64",
			Ecosystem: "OpenCloudOS:9", Source: "osv", Status: model.VulnStatusOpen, FirstSeenAt: now, LastSeenAt: now},
	}
	for _, f := range findings {
		f.FixedVersion += "-1.oc9"
		if err := db.GetDB().Create(&model.InstancePackage{AgentID: f.AgentID, Name: f.PackageName, Version: f.InstalledVersion, Arch: f.Arch, Source: "rpm", CollectedAt: now}).Error; err != nil {
			t.Fatal(err)
		}
	}
	if err := dao.NewVulnRepository().CreateFindings(ctx, findings); err != nil {
		t.Fatalf("seed findings: %v", err)
	}
	pkg := &model.InstancePackage{AgentID: ids[1], Name: "bash", Version: "5.2", Arch: "x86_64", Source: "rpm", CollectedAt: now}
	if err := db.GetDB().Create(pkg).Error; err != nil {
		t.Fatalf("seed package: %v", err)
	}
	return NewService(patchsvc.NewService(nil)), admin, proj.ID, ids
}

func TestBacklogAndCreatePlan(t *testing.T) {
	svc, admin, projectID, agentIDs := newRemediationTestEnv(t)
	ctx := context.Background()
	now := time.Now().UTC()
	if err := db.GetDB().Create(&model.DiagnosisTask{ID: 42, ProjectID: projectID, AgentID: agentIDs[0], ResourceID: "rem-agent-a",
		Template: "sched_offcpu", Status: "succeeded", CreatedAt: now, UpdatedAt: now}).Error; err != nil {
		t.Fatalf("seed diagnosis task: %v", err)
	}
	if err := db.GetDB().Create(&model.PatchAssessment{ProjectID: projectID, AgentID: agentIDs[0], ResourceID: "rem-agent-a", EvidenceID: "ev_1", EvidenceQuality: "valid", EvidenceKind: "patch.compliance", EvaluatedAt: now}).Error; err != nil {
		t.Fatal(err)
	}
	backlog, err := svc.Backlog(ctx, admin, projectID)
	if err != nil {
		t.Fatalf("backlog: %v", err)
	}
	if backlog.Total != 3 {
		t.Fatalf("expected 3 backlog items, got %d", backlog.Total)
	}
	if backlog.BySeverity["CRITICAL"] != 1 || backlog.BySeverity["HIGH"] != 1 || backlog.BySeverity["LOW"] != 1 {
		t.Fatalf("unexpected by_severity: %+v", backlog.BySeverity)
	}
	if backlog.Items[0].Package != "openssl" || backlog.Items[0].Priority <= backlog.Items[2].Priority {
		t.Fatalf("expected openssl first by priority: %+v", backlog.Items)
	}
	if backlog.Items[0].ResourceID == "" || backlog.Items[0].Hostname == "" {
		t.Fatalf("expected resource binding on backlog item: %+v", backlog.Items[0])
	}
	plan, err := svc.CreatePlan(ctx, admin, projectID, CreatePlanInput{
		Name: "从待修复清单生成", AgentIDs: []uint64{agentIDs[0]}, MinSeverity: "HIGH",
		DiagnosisTaskID: 42, EvidenceRefs: []string{"ev_1"},
	})
	if err != nil {
		t.Fatalf("create plan: %v", err)
	}
	if plan.Origin != "remediation" || plan.Status != model.PatchPlanDraft {
		t.Fatalf("unexpected plan origin/status: %+v", plan)
	}
	if len(plan.EvidenceRefs) != 2 || plan.EvidenceRefs[0] != "ev_1" || plan.EvidenceRefs[1] != "diagnosis:42" {
		t.Fatalf("unexpected evidence refs: %+v", plan.EvidenceRefs)
	}
	if len(plan.Targets) != 1 || plan.Targets[0].AgentID != agentIDs[0] {
		t.Fatalf("unexpected plan targets: %+v", plan.Targets)
	}
	// 再次创建应复用同一默认基线（不重复创建）。
	if _, err := svc.CreatePlan(ctx, admin, projectID, CreatePlanInput{Name: "第二份计划", AgentIDs: []uint64{agentIDs[0]}, MinSeverity: "HIGH"}); err != nil {
		t.Fatalf("second create plan: %v", err)
	}
	baselines, err := svc.patch.ListBaselines(ctx, admin, projectID)
	if err != nil {
		t.Fatalf("list baselines: %v", err)
	}
	if len(baselines) != 1 || baselines[0].Name != "处置默认基线（HIGH）" {
		t.Fatalf("expected single reused default baseline, got %+v", baselines)
	}
}

func TestCreatePlanValidatesEvidenceSources(t *testing.T) {
	svc, admin, projectID, agentIDs := newRemediationTestEnv(t)
	ctx := context.Background()
	now := time.Now().UTC()
	diag := &model.DiagnosisTask{ProjectID: projectID, AgentID: agentIDs[0], ResourceID: "rem-agent-a",
		Template: "sched_offcpu", Status: "succeeded", ArtifactID: 77, CreatedAt: now, UpdatedAt: now}
	if err := db.GetDB().Create(diag).Error; err != nil {
		t.Fatalf("seed diagnosis task: %v", err)
	}
	alertRow := &model.AlertInstance{ProjectID: projectID, AgentID: agentIDs[0], RuleID: 1, RuleName: "oom",
		Kind: "memory.oom", Source: "event", State: "firing"}
	if err := db.GetDB().Create(alertRow).Error; err != nil {
		t.Fatalf("seed alert instance: %v", err)
	}
	plan, err := svc.CreatePlan(ctx, admin, projectID, CreatePlanInput{
		Name: "带诊断证据的处置", AgentIDs: []uint64{agentIDs[0]}, MinSeverity: "HIGH",
		DiagnosisTaskID: diag.ID, AlertID: alertRow.ID,
	})
	if err != nil {
		t.Fatalf("create plan with evidence sources: %v", err)
	}
	joined := ""
	for _, ref := range plan.EvidenceRefs {
		joined += ref + ","
	}
	for _, want := range []string{"diagnosis:", "artifact:77", "alert:"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("expected evidence ref %q in %s", want, joined)
		}
	}
	if _, err := svc.CreatePlan(ctx, admin, projectID, CreatePlanInput{Name: "无效诊断", AgentIDs: []uint64{agentIDs[0]}, DiagnosisTaskID: 999999}); err == nil {
		t.Fatal("expected error for unknown diagnosis task")
	}
	if _, err := svc.CreatePlan(ctx, admin, projectID, CreatePlanInput{Name: "无效告警", AgentIDs: []uint64{agentIDs[0]}, AlertID: 999999}); err == nil {
		t.Fatal("expected error for unknown alert")
	}
}

func TestSuggestFromDiagnosis(t *testing.T) {
	svc, admin, projectID, agentIDs := newRemediationTestEnv(t)
	ctx := context.Background()
	now := time.Now().UTC()
	diag := &model.DiagnosisTask{ProjectID: projectID, AgentID: agentIDs[0], ResourceID: "rem-agent-a",
		Template: "sched_offcpu", Status: model.DiagnosisTaskSucceeded, ArtifactID: 88, CreatedAt: now, UpdatedAt: now}
	if err := db.GetDB().Create(diag).Error; err != nil {
		t.Fatalf("seed diagnosis: %v", err)
	}
	sug, err := svc.SuggestFromDiagnosis(ctx, admin, projectID, diag.ID)
	if err != nil {
		t.Fatalf("suggest: %v", err)
	}
	if sug.AgentID != agentIDs[0] || sug.ResourceID != "rem-agent-a" || len(sug.Items) != 3 {
		t.Fatalf("unexpected suggestion: %+v", sug)
	}
	if sug.SuggestedPlan.DiagnosisTaskID != diag.ID || len(sug.SuggestedPlan.AgentIDs) != 1 || sug.SuggestedPlan.AgentIDs[0] != agentIDs[0] {
		t.Fatalf("unexpected suggested plan: %+v", sug.SuggestedPlan)
	}
	if len(sug.SuggestedPlan.EvidenceRefs) != 1 || sug.SuggestedPlan.EvidenceRefs[0] != "artifact:88" {
		t.Fatalf("unexpected suggested refs: %+v", sug.SuggestedPlan.EvidenceRefs)
	}
	// 提交建议 → origin=remediation，refs 含 diagnosis:<id> 与 artifact:88。
	plan, err := svc.CreatePlan(ctx, admin, projectID, sug.SuggestedPlan)
	if err != nil {
		t.Fatalf("create plan from suggestion: %v", err)
	}
	joined := strings.Join(plan.EvidenceRefs, ",")
	if plan.Origin != "remediation" || !strings.Contains(joined, fmt.Sprintf("diagnosis:%d", diag.ID)) || !strings.Contains(joined, "artifact:88") {
		t.Fatalf("unexpected plan from suggestion: origin=%s refs=%s", plan.Origin, joined)
	}
	if _, err := svc.SuggestFromDiagnosis(ctx, admin, projectID, 999999); err == nil {
		t.Fatal("expected error for unknown diagnosis task")
	}
}
