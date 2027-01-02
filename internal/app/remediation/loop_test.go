package remediation

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	opssvc "github.com/tuxbuddy/manage-service/internal/app/ops"
	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

func TestAlertToCase(t *testing.T) {
	s, u, p, ids := newRemediationTestEnv(t)
	ctx := t.Context()
	now := time.Now().UTC()
	diag := &model.DiagnosisTask{ProjectID: p, AgentID: ids[0], ResourceID: "rem-agent-a", Template: "sched_offcpu", Status: model.DiagnosisTaskSucceeded, CreatedAt: now, UpdatedAt: now}
	if err := db.GetDB().Create(diag).Error; err != nil {
		t.Fatal(err)
	}
	alert := &model.AlertInstance{ProjectID: p, AgentID: ids[0], DiagnosisTaskID: diag.ID, ResourceID: diag.ResourceID, RuleName: "cpu", State: "firing", RuleID: 1, Source: "event"}
	if err := db.GetDB().Create(alert).Error; err != nil {
		t.Fatal(err)
	}
	sug, err := s.SuggestFromAlert(ctx, u, p, alert.ID)
	if err != nil || sug.SuggestedPlan.AlertID != alert.ID || len(sug.SuggestedPlan.FindingIDs) != 2 {
		t.Fatal("suggestion", sug, err)
	}
	var planCount int64
	if err := db.GetDB().Model(&model.PatchPlan{}).Count(&planCount).Error; err != nil || planCount != 0 {
		t.Fatal("suggestion must be read only")
	}
	in := sug.SuggestedPlan
	in.FindingIDs = in.FindingIDs[:1]
	for _, bad := range []CreatePlanInput{
		{Name: "empty"}, {Name: "outside", AgentIDs: ids[1:], DiagnosisTaskID: diag.ID},
		{Name: "outside", AgentIDs: ids[1:], AlertID: alert.ID},
		{Name: "expanded", AgentIDs: ids, DiagnosisTaskID: diag.ID},
		{Name: "stale", AgentIDs: ids[:1], EvidenceRefs: []string{"fake"}},
		{Name: "forged", AgentIDs: ids[:1], FindingIDs: []uint64{99999}},
	} {
		if _, err := s.CreatePlan(ctx, u, p, bad); err == nil {
			t.Fatal("accepted unrelated scope", bad)
		}
	}
	v, err := s.CreatePlan(ctx, u, p, in)
	if err != nil || len(v.Targets) != 1 || !strings.Contains(v.Targets[0].PackagesJSON, "openssl") || strings.Contains(v.Targets[0].PackagesJSON, "curl") {
		t.Fatal("pin scope", v, err)
	}
	cred, err := s.patch.GrantApproval(ctx, u, p, v.ID)
	if err != nil {
		t.Fatal(err)
	}
	v, err = s.patch.ExecutePlan(ctx, u, p, v.ID, cred.Token)
	if err != nil {
		t.Fatal(err)
	}
	ops := opssvc.NewService()
	tasks, err := ops.PullWithManifest(ctx, ids[0], 1, "patch.apply")
	if err != nil || len(tasks) != 1 {
		t.Fatal("task", err)
	}
	if err := ops.Report(ctx, ids[0], tasks[0].TargetID, "success", "ok", json.RawMessage(`{"exit_code":0,"before":{"openssl":"3.0.1"},"after":{"openssl":"3.0.2-1.oc9"}}`)); err != nil {
		t.Fatal(err)
	}
	if err := s.patch.AdvanceActive(ctx); err != nil {
		t.Fatal(err)
	}
	waiting, err := s.patch.GetPlan(ctx, u, p, v.ID)
	if err != nil || waiting.Targets[0].Stage != model.PatchStageVerifying {
		t.Fatal("accepted stale inventory", err)
	}
	if err := db.GetDB().Model(&model.InstancePackage{}).Where("agent_id=? AND name=?", ids[0], "openssl").Updates(map[string]any{"version": "3.0.2", "release": "1.oc9", "collected_at": time.Now().UTC()}).Error; err != nil {
		t.Fatal(err)
	}
	if err := s.patch.AdvanceActive(ctx); err != nil {
		t.Fatal(err)
	}
	token := strings.Repeat("T", 40)
	var calls atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if r.Method != "POST" || r.URL.Path != "/api/v1/incident-cases/remediation" || r.Header.Get("Authorization") != "Bearer "+token || !strings.Contains(string(body), "patch-verify-") || !strings.Contains(string(body), "patch-assess-") || !strings.Contains(string(body), fmt.Sprintf("diag-%d", diag.ID)) || strings.Contains(string(body), diag.ResourceID) || strings.Contains(string(body), "openssl") {
			t.Error("unexpected case record", string(body))
		}
		if calls.Add(1) == 1 {
			w.WriteHeader(503)
			return
		}
		_, _ = w.Write([]byte(`{"code":0,"data":{"case_id":"case_42"}}`))
	}))
	defer srv.Close()
	t.Setenv("REMEDIATION_CASE_BASE_URL", srv.URL)
	t.Setenv("REMEDIATION_CASE_TOKEN", token)
	now = time.Now().UTC()
	if _, err = s.patch.RunDueAssessments(ctx, now); err == nil {
		t.Fatal("expected transient archive failure")
	}
	for _, delay := range []time.Duration{time.Second, time.Minute, 2 * time.Hour} {
		if n, err := s.patch.RunDueAssessments(ctx, now.Add(delay)); n != 0 || err != nil {
			t.Fatal("duplicated assessment", n, err)
		}
	}
	final, err := s.patch.GetPlan(ctx, u, p, v.ID)
	if err != nil || calls.Load() != 2 || final.CaseID != "case_42" || final.VerificationRunID == 0 || final.Status != model.PatchPlanSucceeded {
		t.Fatal("case", final, err, calls.Load())
	}
	backlog, err := s.Backlog(ctx, u, p)
	if err != nil || backlog.Total != 2 || backlog.Items[0].Package != "curl" {
		t.Fatal("wrong remaining findings", backlog, err)
	}
}
