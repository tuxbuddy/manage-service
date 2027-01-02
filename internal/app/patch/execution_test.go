package patch

import (
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tuxbuddy/manage-service/internal/conf"
	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

func createBatch(t *testing.T, s *Service, u *model.User, p uint64, n, batch int) *PlanView {
	t.Helper()
	ctx := t.Context()
	now := time.Now().UTC()
	var ids []uint64
	for i := range n {
		name := fmt.Sprintf("wave-%d", i)
		a := model.Agent{ProjectID: p, AgentUUID: name, Hostname: name, WorkflowCapabilitiesJSON: `{"patch.assess":true,"patch.apply":true,"reboot":true,"file.distribute":true}`, AgentInstalled: true, OSFamily: "ubuntu", Arch: "amd64", RegisteredAt: now, LastSeenAt: now, Status: model.AgentStatusAllowed}
		if err := db.GetDB().Create(&a).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.GetDB().Create(&model.InstancePackage{AgentID: a.ID, Name: "curl", Version: "8.0.1", Arch: a.Arch, Source: "deb", CollectedAt: now}).Error; err != nil {
			t.Fatal(err)
		}
		ids = append(ids, a.ID)
	}
	if _, err := s.CreateCatalogEntry(ctx, u, p, CatalogInput{PackageName: "curl", Severity: "HIGH", Distro: "ubuntu", FixedVersion: "8.0.2-1.oc9"}); err != nil {
		t.Fatal(err)
	}
	baseline, err := s.CreateBaseline(ctx, u, p, BaselineInput{Name: "fleet", Selector: TargetSelector{AgentIDs: ids}})
	if err != nil {
		t.Fatal(err)
	}
	plan, err := s.CreatePlan(ctx, u, p, PlanInput{Name: "rollout", BaselineID: baseline.ID, Selector: TargetSelector{All: true}, Policy: PlanPolicy{BatchSize: batch}})
	if err != nil {
		t.Fatal(err)
	}
	cred, err := s.GrantApproval(ctx, u, p, plan.ID)
	if err != nil {
		t.Fatal(err)
	}
	view, err := s.ExecutePlan(ctx, u, p, plan.ID, cred.Token)
	if err != nil {
		t.Fatal(err)
	}
	if len(view.Targets) != n {
		t.Fatalf("expected %d targets, got %d", n, len(view.Targets))
	}
	return view
}
func reportBatch(t *testing.T, s *Service, row *model.PatchPlanTarget, success bool) {
	t.Helper()
	task := claimPatch(t, s.ops, row.AgentID)
	if task.TaskID != row.OpsTaskID || task.Action != "patch_apply" {
		t.Fatal("wrong lease", task)
	}
	status := "success"
	if !success {
		status = "denied"
	}
	if err := s.ops.Report(t.Context(), row.AgentID, task.TargetID, status, "", json.RawMessage(goodReceipt)); err != nil {
		t.Fatal(err)
	}
	if success {
		freshInventory(t, row.AgentID, "1.oc9", "")
	}
}
func TestTenTargetsBatchAndPostAssessment(t *testing.T) {
	s, u, p, _ := newPatchTestEnv(t)
	v := createBatch(t, s, u, p, 10, 3)
	for offset := 0; offset < 10; offset += 3 {
		end := min(offset+3, 10)
		for i, r := range v.Targets {
			if (i < end) != (r.OpsTaskID != 0) {
				t.Fatalf("unexpected dispatch %d in wave %d: %+v", i, offset, r)
			}
			if i >= offset && i < end {
				reportBatch(t, s, r, true)
			}
		}
		old, err := s.GetPlan(t.Context(), u, p, v.ID)
		if err != nil || old.Targets[offset].Stage != model.PatchStageInstalling {
			t.Fatal("GET advanced workflow", err)
		}
		if err := s.AdvanceActive(t.Context()); err != nil {
			t.Fatal(err)
		}
		v, err = s.GetPlan(t.Context(), u, p, v.ID)
		if err != nil {
			t.Fatal(err)
		}
	}
	if v.Status != model.PatchPlanSucceeded || !v.VerifyPending {
		t.Fatalf("bad final state: %+v", v.PatchPlan)
	}
	for i := range 2 {
		if n, err := s.RunDueAssessments(t.Context(), time.Now()); err != nil || n != 1-i {
			t.Fatalf("post-apply once: %d %v", n, err)
		}
	}
	runs, err := s.ListAssessmentRuns(t.Context(), u, p, v.BaselineID, 5)
	if err != nil || len(runs) != 1 || runs[0].AgentsScanned != 10 || runs[0].AgentsNonCompliant != 0 || runs[0].PlanID != v.ID {
		t.Fatal("assessment mismatch", runs, err)
	}
	detail, err := s.GetAssessmentDetail(t.Context(), u, p, runs[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range detail.Assessments {
		items, err := s.ListAssessmentItems(t.Context(), u, p, runs[0].ID, a.ID)
		if err != nil || len(items) != 1 || !items[0].Satisfied || items[0].Status != model.PatchItemSatisfied {
			t.Fatal("expected satisfied item", items, err)
		}
	}
}
func TestPatchFailureThresholdAndEvidence(t *testing.T) {
	s, u, p, _ := newPatchTestEnv(t)
	v := createBatch(t, s, u, p, 10, 2)
	reportBatch(t, s, v.Targets[0], false)
	task := claimPatch(t, s.ops, v.Targets[1].AgentID)
	if err := s.ops.Report(t.Context(), v.Targets[1].AgentID, task.TargetID, "success", "", json.RawMessage(`{"exit_code":0}`)); err != nil {
		t.Fatal(err)
	}
	next, err := s.ReconcilePlan(t.Context(), u, p, v.ID)
	if err != nil || next.Status != model.PatchPlanFailed {
		t.Fatal("should fail", next, err)
	}
	for i, r := range next.Targets {
		if i < 2 && r.Stage != model.PatchStageFailed || i >= 2 && (r.OpsTaskID != 0 || r.Stage != model.PatchStageCanceled) {
			t.Fatal("unsafe progression", i, r)
		}
	}
	if !strings.Contains(next.Targets[0].Message, "DENIED_BY_LOCAL_POLICY") {
		t.Fatal("lost policy denial")
	}
	if _, err := s.ops.Retry(t.Context(), u, task.TaskID); err == nil {
		t.Fatal("workflow replay through generic retry")
	}
}
func TestPatchSnapshotAndScope(t *testing.T) {
	s, u, p, ids := newPatchTestEnv(t)
	ctx := t.Context()
	b, err := s.CreateBaseline(ctx, u, p, BaselineInput{Name: "scoped", Selector: TargetSelector{AgentIDs: ids[:1]}})
	if err != nil {
		t.Fatal(err)
	}
	for _, sel := range []TargetSelector{{}, {AgentIDs: ids}, {AgentIDs: []uint64{123456}}} {
		if _, err := s.CreatePlan(ctx, u, p, PlanInput{Name: "bad", BaselineID: b.ID, Selector: sel}); err == nil {
			t.Fatal("unsafe selection", sel)
		}
	}
	for _, policy := range []PlanPolicy{{WindowStart: "05:00", WindowEnd: "05:00"}, {AutoReboot: true}, {WindowStart: "5:00", WindowEnd: "06:00"}, {BatchSize: -1}} {
		if _, err := normalizePolicy(policy); err == nil {
			t.Fatal("invalid policy", policy)
		}
	}
	plan, err := s.CreatePlan(ctx, u, p, PlanInput{Name: "freeze", BaselineID: b.ID, Selector: TargetSelector{All: true}})
	if err != nil {
		t.Fatal(err)
	}
	cred, err := s.GrantApproval(ctx, u, p, plan.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.GetDB().Model(&model.PatchPlanTarget{}).Where("plan_id=?", plan.ID).Update("packages_json", "[]").Error; err != nil {
		t.Fatal(err)
	}
	if _, err := s.ExecutePlan(ctx, u, p, plan.ID, cred.Token); err == nil || !strings.Contains(err.Error(), "params_mismatch") {
		t.Fatal("snapshot changed", err)
	}
	if err := db.GetDB().Model(&model.InstancePackage{}).Where("agent_id=?", ids[0]).Update("collected_at", time.Now().Add(-48*time.Hour)).Error; err != nil {
		t.Fatal(err)
	}
	run, err := s.Assess(ctx, u, p, b.ID, "manual")
	if err != nil || run.AgentsFailed != 1 || run.AgentsScanned != 0 {
		t.Fatal("stale inventory counted", run, err)
	}
}
func TestPatchMySQLConcurrentAdvancement(t *testing.T) {
	host, database := os.Getenv("MYSQL_TEST_HOST"), os.Getenv("MYSQL_TEST_DATABASE")
	if host == "" || !strings.HasPrefix(database, "ops_test") {
		t.Skip("requires disposable ops_test* schema")
	}
	port, _ := strconv.Atoi(os.Getenv("MYSQL_TEST_PORT"))
	s, u, p, _ := newPatchDB(t, &conf.DatabaseConfig{Driver: "mysql", Host: host, Port: port, User: os.Getenv("MYSQL_TEST_USER"), Password: os.Getenv("MYSQL_TEST_PASSWORD"), DBName: database, MaxOpenConns: 10})
	checkManualPrecedence(t, s, u, p)
	v := createBatch(t, s, u, p, 10, 2)
	for _, r := range v.Targets[:2] {
		reportBatch(t, s, r, true)
	}
	var wg sync.WaitGroup
	errs := make(chan error, 5)
	for range 5 {
		wg.Add(1)
		go func() { defer wg.Done(); errs <- s.advance(t.Context(), v.ID) }()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	var count int64
	if err := db.GetDB().Model(&model.OpsTask{}).Where("workflow=? AND workflow_id=?", "patch", v.ID).Count(&count).Error; err != nil || count != 4 {
		t.Fatal("unexpected task count", count, err)
	}
}

func TestPlanRequiresInventoryAndLiveCapabilities(t *testing.T) {
	s, u, p, ids := newPatchTestEnv(t)
	ctx := t.Context()
	b, err := s.CreateBaseline(ctx, u, p, BaselineInput{Name: "capabilities", Rules: BaselineRules{MinSeverity: "HIGH"}})
	if err != nil {
		t.Fatal(err)
	}
	plan, err := s.CreatePlan(ctx, u, p, PlanInput{BaselineID: b.ID, Name: "opt-ins", Selector: TargetSelector{AgentIDs: ids[:1]}})
	if err != nil {
		t.Fatal(err)
	}
	set := func(caps string) {
		t.Helper()
		if err := db.GetDB().Model(&model.Agent{}).Where("id=?", ids[0]).Update("workflow_capabilities_json", caps).Error; err != nil {
			t.Fatal(err)
		}
	}
	set("")
	if _, err := s.GrantApproval(ctx, u, p, plan.ID); err == nil {
		t.Fatal("approved an old agent")
	}
	set(`{"patch.apply":true}`)
	c, err := s.GrantApproval(ctx, u, p, plan.ID)
	if err != nil {
		t.Fatal(err)
	}
	set(`{"patch.apply":false}`)
	if _, err := s.ExecutePlan(ctx, u, p, plan.ID, c.Token); err == nil {
		t.Fatal("changed manifest accepted")
	}
	set(`{"patch.apply":true}`)
	if _, err := s.ExecutePlan(ctx, u, p, plan.ID, c.Token); err != nil {
		t.Fatal(err)
	}
	if got, err := s.ops.PullWithManifest(ctx, ids[0], 1, "reboot,patch.apply.extra"); err != nil || len(got) != 0 {
		t.Fatalf("a revoked action was delivered: %v %v", got, err)
	}
	view, err := s.ReconcilePlan(ctx, u, p, plan.ID)
	if err != nil || view.Targets[0].Stage != model.PatchStageFailed || !strings.Contains(view.Targets[0].Message, "capability disabled") {
		t.Fatalf("missing reason %+v %v", view, err)
	}
}

func TestRetryOnlyFailedInstallWithFreshInventory(t *testing.T) {
	s, u, p, _ := newPatchTestEnv(t)
	ctx := t.Context()
	v := createBatch(t, s, u, p, 3, 3)
	if _, err := s.RetryPlan(ctx, u, p, v.ID); err == nil {
		t.Fatal("active plan retried")
	}
	reportBatch(t, s, v.Targets[0], true)
	reportBatch(t, s, v.Targets[1], false)
	id := v.Targets[2].AgentID
	task := claimPatch(t, s.ops, id)
	if err := s.ops.Report(ctx, id, task.TargetID, "failed", "install error", json.RawMessage(`{"exit_code":1}`)); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ReconcilePlan(ctx, u, p, v.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.RunDueAssessments(ctx, time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := s.RetryPlan(ctx, u, p, v.ID); err == nil || !strings.Contains(err.Error(), "清单") {
		t.Fatalf("stale inventory %v", err)
	}
	now := time.Now().UTC()
	if err := db.GetDB().Model(&model.InstancePackage{}).Where("agent_id=?", id).Update("collected_at", now).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.GetDB().Create(&model.InstancePackage{AgentID: id, Name: "extra", Version: "1", Arch: "amd64", Source: "deb", CollectedAt: now}).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateCatalogEntry(ctx, u, p, CatalogInput{PackageName: "extra", FixedVersion: "3", Distro: "ubuntu", Severity: "HIGH"}); err != nil {
		t.Fatal(err)
	}
	draft, err := s.RetryPlan(ctx, u, p, v.ID)
	if err != nil {
		t.Fatal(err)
	}
	next, err := s.GetPlan(ctx, u, p, draft.ID)
	if err != nil || next.RetryOf != v.ID || draft.ID == v.ID || next.Status != model.PatchPlanDraft || next.ApprovalID != 0 || len(next.Targets) != 1 || next.Targets[0].AgentID != id || next.Targets[0].OpsTaskID != 0 || strings.Contains(next.Targets[0].PackagesJSON, "extra") {
		t.Fatalf("invalid retry %+v %v", next, err)
	}
	if _, err := s.ExecutePlan(ctx, u, p, draft.ID, ""); err == nil {
		t.Fatal("retry bypassed approval")
	}
	freshInventory(t, id, "1.oc9", "")
	if _, err := s.RetryPlan(ctx, u, p, v.ID); err == nil {
		t.Fatal("already compliant software was added to retry")
	}
}
