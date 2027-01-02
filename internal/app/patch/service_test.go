package patch

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/tuxbuddy/manage-service/internal/app/auth"
	opssvc "github.com/tuxbuddy/manage-service/internal/app/ops"
	"github.com/tuxbuddy/manage-service/internal/app/project"
	"github.com/tuxbuddy/manage-service/internal/conf"
	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

func newPatchTestEnv(t *testing.T) (*Service, *model.User, uint64, []uint64) {
	t.Helper()
	return newPatchDB(t, &conf.DatabaseConfig{Driver: "sqlite", DBName: ":memory:"})
}
func newPatchDB(t *testing.T, cfg *conf.DatabaseConfig) (*Service, *model.User, uint64, []uint64) {
	t.Helper()
	if err := db.Init(cfg); err != nil {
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
	proj, err := project.NewService().Create(ctx, admin, "补丁测试项目", "patch-test", "")
	if err != nil {
		t.Fatalf("create project: %v", err)
	}
	now := time.Now().UTC()
	ids := make([]uint64, 0, 2)
	for i := 0; i < 2; i++ {
		a := &model.Agent{AgentUUID: "patch-agent-" + string(rune('a'+i)), ProjectID: proj.ID,
			Hostname: "phost-" + string(rune('a'+i)), OSFamily: "opencloudos", Arch: "x86_64",
			WorkflowCapabilitiesJSON: `{"patch.assess":true,"patch.apply":true,"reboot":true,"file.distribute":true}`, AgentInstalled: true, Status: model.AgentStatusAllowed, LastSeenAt: now, RegisteredAt: now}
		if err := dao.NewAgentRepository().Create(ctx, a); err != nil {
			t.Fatalf("create agent: %v", err)
		}
		ids = append(ids, a.ID)
	}
	// agent 0 有漏洞发现（noncompliant），agent 1 有包清单但无发现（compliant）。
	findings := []*model.VulnerabilityFinding{
		{ProjectID: proj.ID, AgentID: ids[0], VulnerabilityID: "OSV-1", CVEID: "CVE-2026-0001", Summary: "openssl crit",
			Severity: "CRITICAL", PackageName: "openssl", InstalledVersion: "3.0.1", FixedVersion: "3.0.2-1.oc9", Arch: "x86_64",
			Ecosystem: "OpenCloudOS:9", Source: "osv", Status: model.VulnStatusOpen, FirstSeenAt: now, LastSeenAt: now},
		{ProjectID: proj.ID, AgentID: ids[0], VulnerabilityID: "OSV-2", CVEID: "CVE-2026-0002", Summary: "curl high",
			Severity: "HIGH", PackageName: "curl", InstalledVersion: "8.0.1", FixedVersion: "8.0.2-1.oc9", Arch: "x86_64",
			Ecosystem: "OpenCloudOS:9", Source: "osv", Status: model.VulnStatusOpen, FirstSeenAt: now, LastSeenAt: now},
		{ProjectID: proj.ID, AgentID: ids[0], VulnerabilityID: "OSV-3", CVEID: "CVE-2026-0003", Summary: "low sev",
			Severity: "LOW", PackageName: "bash", InstalledVersion: "5.1", FixedVersion: "5.2", Arch: "x86_64",
			Ecosystem: "OpenCloudOS:9", Source: "osv", Status: model.VulnStatusOpen, FirstSeenAt: now, LastSeenAt: now},
	}
	for _, f := range findings {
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
	return NewService(opssvc.NewService()), admin, proj.ID, ids
}

func checkManualPrecedence(t *testing.T, svc *Service, admin *model.User, projectID uint64) {
	t.Helper()
	ctx := context.Background()
	manual := CatalogInput{AdvisoryID: "OSV-1", Title: "reviewed", PackageName: "openssl", FixedVersion: "3.0.2-1.oc9", Arch: "x86_64", Distro: "OpenCloudOS:9", Kind: "security", Severity: "CRITICAL", RebootRequired: true}
	if _, err := svc.CreateCatalogEntry(ctx, admin, projectID, manual); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.SyncCatalog(ctx, admin, projectID); err != nil {
		t.Fatal(err)
	}
	rows, total, err := svc.ListCatalog(ctx, admin, projectID, "", "openssl", 1, 10)
	if err != nil || total != 1 || !rows[0].RebootRequired || rows[0].Title != "reviewed" || rows[0].Source != model.PatchSourceManual {
		t.Fatalf("manual override lost: %v %v %d", err, rows, total)
	}
}

func TestCatalogAcrossPagesKeepsOverrides(t *testing.T) {
	svc, u, p, agents := newPatchTestEnv(t)
	ctx := context.Background()
	rows := make([]*model.VulnerabilityFinding, 4001)
	for i := range rows {
		rows[i] = &model.VulnerabilityFinding{ProjectID: p, AgentID: agents[0], VulnerabilityID: fmt.Sprintf("ADV-%05d", i), Severity: "LOW", PackageName: fmt.Sprintf("zzpkg-%05d", i), InstalledVersion: "1-1", FixedVersion: "1-2", Arch: "x86_64", Ecosystem: "OpenCloudOS:9", Status: model.VulnStatusOpen, Source: "osv", FirstSeenAt: time.Now(), LastSeenAt: time.Now()}
	}
	if err := dao.NewVulnRepository().CreateFindings(ctx, rows); err != nil {
		t.Fatal(err)
	}
	checkManualPrecedence(t, svc, u, p)
	result, total, err := svc.ListCatalog(ctx, u, p, "", "zzpkg-04000", 1, 10)
	if err != nil || total != 1 || result[0].AdvisoryID != "ADV-04000" {
		t.Fatalf("late finding lost: %d %v", total, err)
	}
}

func TestPatchCatalogSyncAndManualEntry(t *testing.T) {
	svc, admin, projectID, _ := newPatchTestEnv(t)
	ctx := context.Background()
	n, err := svc.SyncCatalog(ctx, admin, projectID)
	if err != nil {
		t.Fatalf("sync catalog: %v", err)
	}
	if n != 3 {
		t.Fatalf("expected 3 catalog entries, got %d", n)
	}
	rows, total, err := svc.ListCatalog(ctx, admin, projectID, "CRITICAL", "", 1, 50)
	if err != nil || total != 1 || rows[0].PackageName != "openssl" {
		t.Fatalf("unexpected catalog query: total=%d err=%v rows=%+v", total, err, rows)
	}
	row, err := svc.CreateCatalogEntry(ctx, admin, projectID, CatalogInput{
		Title: "kernel bugfix", Kind: "bugfix", Severity: "MEDIUM", PackageName: "kernel", FixedVersion: "5.10.9", RebootRequired: true,
	})
	if err != nil {
		t.Fatalf("manual entry: %v", err)
	}
	if row.AdvisoryID == "" || row.Source != model.PatchSourceManual {
		t.Fatalf("bad manual entry: %+v", row)
	}
}

func TestPatchBaselineAssessment(t *testing.T) {
	svc, admin, projectID, agentIDs := newPatchTestEnv(t)
	ctx := context.Background()
	baseline, err := svc.CreateBaseline(ctx, admin, projectID, BaselineInput{
		Name: "高危基线", Rules: BaselineRules{MinSeverity: "HIGH"},
	})
	if err != nil {
		t.Fatalf("create baseline: %v", err)
	}
	run, err := svc.Assess(ctx, admin, projectID, baseline.ID, "manual")
	if err != nil {
		t.Fatalf("assess: %v", err)
	}
	if run.Status != model.PatchRunSucceeded || run.AgentsTotal != 2 || run.AgentsScanned != 2 || run.AgentsNonCompliant != 1 {
		t.Fatalf("unexpected run: %+v", run)
	}
	detail, err := svc.GetAssessmentDetail(ctx, admin, projectID, run.ID)
	if err != nil {
		t.Fatalf("detail: %v", err)
	}
	if len(detail.Assessments) != 2 {
		t.Fatalf("expected 2 assessments, got %d", len(detail.Assessments))
	}
	var nonCompliant, compliant *model.PatchAssessment
	for _, a := range detail.Assessments {
		if a.AgentID == agentIDs[0] {
			nonCompliant = a
		} else {
			compliant = a
		}
	}
	// min_severity=HIGH：只应缺 openssl(CRITICAL) 与 curl(HIGH)，bash(LOW) 不计。
	if nonCompliant == nil || nonCompliant.ComplianceStatus != model.PatchAssessmentNonCompliant ||
		nonCompliant.MissingCount != 2 || nonCompliant.CriticalCount != 1 {
		t.Fatalf("unexpected noncompliant: %+v", nonCompliant)
	}
	if compliant == nil || compliant.ComplianceStatus != model.PatchAssessmentCompliant || compliant.MissingCount != 0 {
		t.Fatalf("unexpected compliant: %+v", compliant)
	}
	// Evidence Contract 对齐：kind / quality / reason / JSON。
	if nonCompliant.EvidenceKind != "patch.compliance" || nonCompliant.EvidenceQuality != "valid" || nonCompliant.EvidenceReason != "" {
		t.Fatalf("unexpected noncompliant evidence: kind=%s quality=%s reason=%s", nonCompliant.EvidenceKind, nonCompliant.EvidenceQuality, nonCompliant.EvidenceReason)
	}
	if !strings.Contains(nonCompliant.EvidenceJSON, "\"kind\":\"patch.compliance\"") || !strings.Contains(nonCompliant.EvidenceJSON, "\"quality\":\"valid\"") {
		t.Fatalf("unexpected evidence json: %s", nonCompliant.EvidenceJSON)
	}
	if compliant.EvidenceKind != "patch.compliance" || compliant.EvidenceQuality != "valid" {
		t.Fatalf("unexpected compliant evidence: %+v", compliant)
	}
	items, err := svc.ListAssessmentItems(ctx, admin, projectID, run.ID, nonCompliant.ID)
	if err != nil || len(items) != 2 {
		t.Fatalf("unexpected items: len=%d err=%v", len(items), err)
	}
}

func TestPatchPlanApprovalAndExecution(t *testing.T) {
	svc, admin, projectID, _ := newPatchTestEnv(t)
	ctx := context.Background()
	baseline, err := svc.CreateBaseline(ctx, admin, projectID, BaselineInput{Name: "高危基线", Rules: BaselineRules{MinSeverity: "HIGH"}})
	if err != nil {
		t.Fatalf("create baseline: %v", err)
	}
	plan, err := svc.CreatePlan(ctx, admin, projectID, PlanInput{Selector: TargetSelector{All: true}, Name: "加固计划", BaselineID: baseline.ID})
	if err != nil {
		t.Fatalf("create plan: %v", err)
	}
	if plan.Status != model.PatchPlanDraft || plan.PatchesHash == "" || plan.TargetHash == "" {
		t.Fatalf("bad plan: %+v", plan)
	}
	_, err = svc.ExecutePlan(ctx, admin, projectID, plan.ID, "")
	if err == nil || !strings.Contains(err.Error(), "approval") {
		t.Fatalf("expected approval required, got %v", err)
	}
	cred, err := svc.GrantApproval(ctx, admin, projectID, plan.ID)
	if err != nil {
		t.Fatalf("grant approval: %v", err)
	}
	if cred.Action != "patch.apply" {
		t.Fatalf("bad credential action: %+v", cred)
	}
	// 另一份同内容计划不能用这份凭证（plan_id 绑定在 hash 中）。
	plan2, err := svc.CreatePlan(ctx, admin, projectID, PlanInput{Selector: TargetSelector{All: true}, Name: "加固计划2", BaselineID: baseline.ID})
	if err != nil {
		t.Fatalf("create plan2: %v", err)
	}
	if _, err := svc.ExecutePlan(ctx, admin, projectID, plan2.ID, cred.Token); err == nil ||
		!strings.Contains(err.Error(), "params_mismatch") {
		t.Fatalf("expected params mismatch for other plan, got %v", err)
	}
	// 原计划凭证未被上面的拒绝烧掉（参数不符不消费）。
	view, err := svc.ExecutePlan(ctx, admin, projectID, plan.ID, cred.Token)
	if err != nil {
		t.Fatalf("execute plan: %v", err)
	}
	if view.Status != model.PatchPlanRunning || len(view.Targets) != 1 || view.Targets[0].OpsTaskID == 0 {
		t.Fatalf("unexpected executed plan: %+v", view)
	}
	// 模拟节点回执成功。
	opsSvc := opssvc.NewService()
	claimPatch(t, opsSvc, view.Targets[0].AgentID)
	ots, _ := dao.NewOpsTaskRepository().ListTargets(ctx, view.Targets[0].OpsTaskID)
	if len(ots) != 1 {
		t.Fatalf("expected 1 ops target, got %d", len(ots))
	}
	if err := opsSvc.Report(ctx, ots[0].AgentID, ots[0].ID, "success", "installed", json.RawMessage(goodReceipt)); err != nil {
		t.Fatalf("report success: %v", err)
	}
	freshInventory(t, view.Targets[0].AgentID, "1.oc9", "")
	final, err := svc.ReconcilePlan(ctx, admin, projectID, plan.ID)
	if err != nil {
		t.Fatalf("get plan: %v", err)
	}
	if final.Status != model.PatchPlanSucceeded || final.Targets[0].Stage != model.PatchStageDone {
		t.Fatalf("expected succeeded plan: %+v target=%+v", final, final.Targets[0])
	}
	// 再次执行：计划已非 draft。
	if _, err := svc.ExecutePlan(ctx, admin, projectID, plan.ID, cred.Token); err == nil {
		t.Fatal("expected second execute to fail")
	}
}

func TestPolicyWindow(t *testing.T) {
	p := PlanPolicy{WindowStart: "02:00", WindowEnd: "05:00"}
	if !policyWithinWindow(p, time.Date(2026, 12, 27, 3, 0, 0, 0, time.UTC)) {
		t.Fatal("03:00 should be inside window")
	}
	if policyWithinWindow(p, time.Date(2026, 12, 27, 6, 0, 0, 0, time.UTC)) {
		t.Fatal("06:00 should be outside window")
	}
	overnight := PlanPolicy{WindowStart: "23:00", WindowEnd: "02:00"}
	if !policyWithinWindow(overnight, time.Date(2026, 12, 27, 0, 30, 0, 0, time.UTC)) {
		t.Fatal("00:30 should be inside overnight window")
	}
}

func TestPatchSchedulerFiresAssessment(t *testing.T) {
	svc, admin, projectID, _ := newPatchTestEnv(t)
	ctx := context.Background()
	baseline, err := svc.CreateBaseline(ctx, admin, projectID, BaselineInput{Name: "定时基线", Rules: BaselineRules{MinSeverity: "HIGH"}})
	if err != nil {
		t.Fatalf("create baseline: %v", err)
	}
	svc.nowFn = func() time.Time { return time.Date(2026, 12, 27, 1, 0, 0, 0, time.UTC) }
	if _, err := svc.CreateSchedule(ctx, admin, projectID, baseline.ID, "0 2 * * *", "UTC"); err != nil {
		t.Fatalf("create schedule: %v", err)
	}
	t0 := time.Date(2026, 12, 27, 1, 0, 0, 0, time.UTC)
	if n, err := svc.RunDueAssessments(ctx, t0); err != nil || n != 0 {
		t.Fatalf("first tick: n=%d err=%v", n, err)
	}
	if n, err := svc.RunDueAssessments(ctx, time.Date(2026, 12, 27, 2, 0, 0, 0, time.UTC)); err != nil || n != 1 {
		t.Fatalf("due tick: n=%d err=%v", n, err)
	}
	runs, err := svc.ListAssessmentRuns(ctx, admin, projectID, baseline.ID, 10)
	if err != nil || len(runs) != 1 || runs[0].Trigger != "schedule" {
		t.Fatalf("unexpected scheduled runs: len=%d err=%v runs=%+v", len(runs), err, runs)
	}
}

func TestPatchPlanRebootFlow(t *testing.T) {
	svc, admin, projectID, _ := newPatchTestEnv(t)
	ctx := context.Background()
	baseline, err := svc.CreateBaseline(ctx, admin, projectID, BaselineInput{Name: "高危基线", Rules: BaselineRules{MinSeverity: "HIGH"}})
	if err != nil {
		t.Fatalf("create baseline: %v", err)
	}
	plan, err := svc.CreatePlan(ctx, admin, projectID, PlanInput{Selector: TargetSelector{All: true}, Name: "重启计划", BaselineID: baseline.ID})
	if err != nil {
		t.Fatalf("create plan: %v", err)
	}
	cred, err := svc.GrantApproval(ctx, admin, projectID, plan.ID)
	if err != nil {
		t.Fatalf("grant apply approval: %v", err)
	}
	view, err := svc.ExecutePlan(ctx, admin, projectID, plan.ID, cred.Token)
	if err != nil {
		t.Fatalf("execute plan: %v", err)
	}
	opsSvc := opssvc.NewService()
	claimPatch(t, opsSvc, view.Targets[0].AgentID)
	ots, _ := dao.NewOpsTaskRepository().ListTargets(ctx, view.Targets[0].OpsTaskID)
	if err := opsSvc.Report(ctx, ots[0].AgentID, ots[0].ID, "success", "installed", json.RawMessage(strings.Replace(goodReceipt, "{", `{"reboot_required":true,`, 1))); err != nil {
		t.Fatalf("report install success: %v", err)
	}
	freshInventory(t, view.Targets[0].AgentID, "1.oc9", "")
	planView, err := svc.ReconcilePlan(ctx, admin, projectID, plan.ID)
	if err != nil || planView.Status != model.PatchPlanRebootPending {
		t.Fatalf("expected succeeded plan: %+v err=%v", planView, err)
	}
	// 缺少重启凭证必须拒绝。
	if _, err := svc.RequestReboot(ctx, admin, projectID, plan.ID, ""); err == nil {
		t.Fatal("expected reboot approval required")
	}
	rebootCred, err := svc.GrantRebootApproval(ctx, admin, projectID, plan.ID)
	if err != nil {
		t.Fatalf("grant reboot approval: %v", err)
	}
	if rebootCred.Action != "patch.reboot" {
		t.Fatalf("bad reboot credential: %+v", rebootCred)
	}
	planView, err = svc.RequestReboot(ctx, admin, projectID, plan.ID, rebootCred.Token)
	if err != nil {
		t.Fatalf("request reboot: %v", err)
	}
	if planView.Targets[0].RebootStatus != "requested" || planView.Targets[0].RebootOpsTaskID == 0 {
		t.Fatalf("expected reboot requested: %+v", planView.Targets[0])
	}
	// 模拟节点回执重启已计划。
	rots, _ := dao.NewOpsTaskRepository().ListTargets(ctx, planView.Targets[0].RebootOpsTaskID)
	if len(rots) != 1 {
		t.Fatalf("expected 1 reboot ops target, got %d", len(rots))
	}
	claimPatch(t, opsSvc, rots[0].AgentID)
	if err := opsSvc.Report(ctx, rots[0].AgentID, rots[0].ID, "success", "reboot scheduled", json.RawMessage(`{"exit_code":0,"boot_id":"11111111-1111-1111-1111-111111111111"}`)); err != nil {
		t.Fatalf("report reboot: %v", err)
	}
	freshInventory(t, view.Targets[0].AgentID, "1.oc9", "11111111-1111-1111-1111-111111111111")
	still, err := svc.ReconcilePlan(ctx, admin, projectID, plan.ID)
	if err != nil || still.Targets[0].RebootStatus == "done" {
		t.Fatalf("scheduled reboot mistaken for actual reboot: %v %v", still, err)
	}
	freshInventory(t, view.Targets[0].AgentID, "1.oc9", "22222222-2222-2222-2222-222222222222")
	final, err := svc.ReconcilePlan(ctx, admin, projectID, plan.ID)
	if err != nil {
		t.Fatalf("get plan: %v", err)
	}
	if final.Targets[0].RebootStatus != "done" || final.Targets[0].RebootedAt == nil {
		t.Fatalf("expected reboot done: %+v", final.Targets[0])
	}
	// 重启完成后应标记 verify_pending，调度器下一 tick 自动复评基线。
	if !final.VerifyPending {
		t.Fatal("expected verify_pending after reboot done")
	}
	n, err := svc.RunDueAssessments(ctx, time.Now().UTC().Add(time.Minute))
	if err != nil || n < 1 {
		t.Fatalf("expected auto verify assessment, n=%d err=%v", n, err)
	}
	runs, err := svc.ListAssessmentRuns(ctx, admin, projectID, baseline.ID, 10)
	if err != nil {
		t.Fatalf("list assessment runs: %v", err)
	}
	foundPostReboot := false
	for _, r := range runs {
		if r.Trigger == "post_reboot" {
			foundPostReboot = true
		}
	}
	if !foundPostReboot {
		t.Fatalf("expected post_reboot assessment run, got %+v", runs)
	}
	after, err := svc.GetPlan(ctx, admin, projectID, plan.ID)
	if err != nil {
		t.Fatalf("get plan after verify: %v", err)
	}
	if after.VerifyPending {
		t.Fatal("expected verify_pending cleared after auto verify")
	}
}

func TestPatchPlanVerification(t *testing.T) {
	svc, admin, projectID, _ := newPatchTestEnv(t)
	ctx := context.Background()
	baseline, err := svc.CreateBaseline(ctx, admin, projectID, BaselineInput{Name: "高危基线", Rules: BaselineRules{MinSeverity: "HIGH"}})
	if err != nil {
		t.Fatalf("create baseline: %v", err)
	}
	plan, err := svc.CreatePlan(ctx, admin, projectID, PlanInput{Selector: TargetSelector{All: true}, Name: "校验计划", BaselineID: baseline.ID})
	if err != nil {
		t.Fatalf("create plan: %v", err)
	}
	cred, err := svc.GrantApproval(ctx, admin, projectID, plan.ID)
	if err != nil {
		t.Fatalf("grant approval: %v", err)
	}
	view, err := svc.ExecutePlan(ctx, admin, projectID, plan.ID, cred.Token)
	if err != nil {
		t.Fatalf("execute plan: %v", err)
	}
	opsSvc := opssvc.NewService()
	claimPatch(t, opsSvc, view.Targets[0].AgentID)
	ots, _ := dao.NewOpsTaskRepository().ListTargets(ctx, view.Targets[0].OpsTaskID)
	// 安装后版本达到 fixed_version（固定版本 3.0.2 / 8.0.2）→ 校验通过。
	result := `{"exit_code":0,"before":{"openssl":"3.0.1","curl":"8.0.1"},"after":{"openssl":"3.0.2-1.oc9","curl":"8.0.2-1.oc9"}}`
	if err := opsSvc.Report(ctx, ots[0].AgentID, ots[0].ID, "success", "installed", json.RawMessage(result)); err != nil {
		t.Fatalf("report success: %v", err)
	}
	freshInventory(t, view.Targets[0].AgentID, "1.oc9", "")
	final, err := svc.ReconcilePlan(ctx, admin, projectID, plan.ID)
	if err != nil {
		t.Fatalf("get plan: %v", err)
	}
	if final.Status != model.PatchPlanSucceeded || final.Targets[0].Stage != model.PatchStageDone {
		t.Fatalf("expected verified success: %+v target=%+v", final, final.Targets[0])
	}
}

func TestPatchPlanVerificationFailsWhenVersionStillBelowFixed(t *testing.T) {
	svc, admin, projectID, _ := newPatchTestEnv(t)
	ctx := context.Background()
	baseline, _ := svc.CreateBaseline(ctx, admin, projectID, BaselineInput{Name: "高危基线", Rules: BaselineRules{MinSeverity: "HIGH"}})
	plan, err := svc.CreatePlan(ctx, admin, projectID, PlanInput{Selector: TargetSelector{All: true}, Name: "校验失败计划", BaselineID: baseline.ID})
	if err != nil {
		t.Fatalf("create plan: %v", err)
	}
	cred, err := svc.GrantApproval(ctx, admin, projectID, plan.ID)
	if err != nil {
		t.Fatalf("grant approval: %v", err)
	}
	view, err := svc.ExecutePlan(ctx, admin, projectID, plan.ID, cred.Token)
	if err != nil {
		t.Fatalf("execute plan: %v", err)
	}
	opsSvc := opssvc.NewService()
	claimPatch(t, opsSvc, view.Targets[0].AgentID)
	ots, _ := dao.NewOpsTaskRepository().ListTargets(ctx, view.Targets[0].OpsTaskID)
	// openssl 仍在 3.0.1（低于 fixed 3.0.2）→ 判定失败。
	result := `{"exit_code":0,"before":{"openssl":"3.0.1","curl":"8.0.1"},"after":{"openssl":"3.0.1-1.oc9","curl":"8.0.2-1.oc9"}}`
	if err := opsSvc.Report(ctx, ots[0].AgentID, ots[0].ID, "success", "installed", json.RawMessage(result)); err != nil {
		t.Fatalf("report success: %v", err)
	}
	final, err := svc.ReconcilePlan(ctx, admin, projectID, plan.ID)
	if err != nil {
		t.Fatalf("get plan: %v", err)
	}
	if final.Targets[0].Stage != model.PatchStageFailed || !strings.Contains(final.Targets[0].Message, "below required") {
		t.Fatalf("expected verification failure, got %+v", final.Targets[0])
	}
}

func TestCatalogRepoLinkage(t *testing.T) {
	svc, admin, projectID, _ := newPatchTestEnv(t)
	ctx := context.Background()
	repo := &model.Repository{ProjectID: projectID, Name: "baseos", PackageFormat: "rpm", Arch: "x86_64",
		MirrorPath: "baseos", Status: "enabled"}
	if err := db.GetDB().Create(repo).Error; err != nil {
		t.Fatalf("create repo: %v", err)
	}
	pkg := &model.RepositoryPackage{RepositoryID: repo.ID, Name: "openssl", Version: "3.0.2", Release: "1.oc9",
		Arch: "x86_64", Size: 1}
	if err := db.GetDB().Create(pkg).Error; err != nil {
		t.Fatalf("create package: %v", err)
	}
	rev := &model.RepositoryRevision{RepositoryID: repo.ID, RevisionKey: "r1", PackageFormat: "rpm",
		PackageCount: 1, Status: "published"}
	if err := db.GetDB().Create(rev).Error; err != nil {
		t.Fatalf("create revision: %v", err)
	}
	n, err := svc.SyncCatalog(ctx, admin, projectID)
	if err != nil || n != 3 {
		t.Fatalf("sync catalog: n=%d err=%v", n, err)
	}
	var openssl, curl model.PatchCatalog
	if err := db.GetDB().Where("project_id = ? AND package_name = ? AND fixed_version = ?", projectID, "openssl", "3.0.2-1.oc9").First(&openssl).Error; err != nil {
		t.Fatalf("load openssl catalog: %v", err)
	}
	if openssl.RepoID != repo.ID || openssl.RepoRevisionID != rev.ID {
		t.Fatalf("expected repo linkage, got repo=%d rev=%d", openssl.RepoID, openssl.RepoRevisionID)
	}
	if err := db.GetDB().Where("project_id = ? AND package_name = ?", projectID, "curl").First(&curl).Error; err != nil {
		t.Fatalf("load curl catalog: %v", err)
	}
	if curl.RepoID != 0 {
		t.Fatalf("curl should not be linked to repo, got repo=%d", curl.RepoID)
	}
}

func TestPatchPlanVerificationDebFamily(t *testing.T) {
	svc, admin, projectID, agentIDs := newPatchTestEnv(t)
	ctx := context.Background()
	for name, ver := range map[string]string{"openssl": "3.0.2-0ubuntu1", "curl": "8.0.2-0ubuntu1"} {
		if err := db.GetDB().Model(&model.VulnerabilityFinding{}).Where("agent_id=? AND package_name=?", agentIDs[0], name).Update("fixed_version", ver).Error; err != nil {
			t.Fatal(err)
		}
	}
	// 把目标节点标记为 debian 系（dpkg 版本比较口径）。
	if err := db.GetDB().Model(&model.Agent{}).Where("id = ?", agentIDs[0]).Update("os_family", "ubuntu").Error; err != nil {
		t.Fatalf("update agent os_family: %v", err)
	}
	baseline, err := svc.CreateBaseline(ctx, admin, projectID, BaselineInput{Name: "deb 基线", Rules: BaselineRules{MinSeverity: "HIGH"}})
	if err != nil {
		t.Fatalf("create baseline: %v", err)
	}
	plan, err := svc.CreatePlan(ctx, admin, projectID, PlanInput{Selector: TargetSelector{All: true}, Name: "deb 计划", BaselineID: baseline.ID})
	if err != nil {
		t.Fatalf("create plan: %v", err)
	}
	cred, err := svc.GrantApproval(ctx, admin, projectID, plan.ID)
	if err != nil {
		t.Fatalf("grant approval: %v", err)
	}
	view, err := svc.ExecutePlan(ctx, admin, projectID, plan.ID, cred.Token)
	if err != nil {
		t.Fatalf("execute plan: %v", err)
	}
	opsSvc := opssvc.NewService()
	claimPatch(t, opsSvc, view.Targets[0].AgentID)
	ots, _ := dao.NewOpsTaskRepository().ListTargets(ctx, view.Targets[0].OpsTaskID)
	result := `{"exit_code":0,"before":{"openssl":"3.0.1","curl":"8.0.1"},"after":{"openssl":"3.0.2-0ubuntu1","curl":"8.0.2-0ubuntu1"}}`
	if err := opsSvc.Report(ctx, ots[0].AgentID, ots[0].ID, "success", "installed", json.RawMessage(result)); err != nil {
		t.Fatalf("report success: %v", err)
	}
	freshInventory(t, view.Targets[0].AgentID, "0ubuntu1", "")
	final, err := svc.ReconcilePlan(ctx, admin, projectID, plan.ID)
	if err != nil {
		t.Fatalf("get plan: %v", err)
	}
	if final.Status != model.PatchPlanSucceeded || final.Targets[0].Stage != model.PatchStageDone {
		t.Fatalf("expected deb verification success: %+v target=%+v", final, final.Targets[0])
	}
}

const goodReceipt = `{"exit_code":0,"before":{"openssl":"3.0.1","curl":"8.0.1"},"after":{"openssl":"3.0.2-1.oc9","curl":"8.0.2-1.oc9"}}`

func claimPatch(t *testing.T, svc *opssvc.Service, agent uint64) *opssvc.AgentTask {
	t.Helper()
	tasks, err := svc.PullWithManifest(context.Background(), agent, 10, "patch.apply,reboot")
	if err != nil || len(tasks) != 1 {
		t.Fatalf("claim %d: %d %v", agent, len(tasks), err)
	}
	return tasks[0]
}
func freshInventory(t *testing.T, agent uint64, release, boot string) {
	t.Helper()
	now := time.Now().UTC()
	for name, v := range map[string]string{"openssl": "3.0.2", "curl": "8.0.2"} {
		if err := db.GetDB().Model(&model.InstancePackage{}).Where("agent_id=? AND name=?", agent, name).Updates(map[string]any{"version": v, "release": release, "collected_at": now}).Error; err != nil {
			t.Fatal(err)
		}
	}
	if boot != "" {
		if err := db.GetDB().Create(&model.InstanceSystemArg{AgentID: agent, Name: "kernel.random.boot_id", Value: boot, CollectedAt: now}).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.GetDB().Model(&model.Agent{}).Where("id=?", agent).Update("last_seen_at", now).Error; err != nil {
			t.Fatal(err)
		}
	}
}
