package verify

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/tuxbuddy/manage-service/internal/app/approval"
	"github.com/tuxbuddy/manage-service/internal/app/audit"
	"github.com/tuxbuddy/manage-service/internal/app/diagnosis"
	"github.com/tuxbuddy/manage-service/internal/app/ops"
	"github.com/tuxbuddy/manage-service/internal/conf"
	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// The sandbox uses the real repositories and the metric reader, but never
// starts an agent, opens a terminal, runs a command, or attaches a probe.
func TestB06ApprovalToVerification(t *testing.T) {
	svc, grantor, node, clock := newVerifyEnv(t, nil)
	svc.plane = NewDefaultPlane()
	clock.t = clock.Now().Truncate(time.Second)
	conf.GlobalConfig.Diagnosis = conf.DiagnosisConfig{DefaultDurationSec: 60, MaxDurationSec: 600,
		MaxEvidenceBytes: 4096, ResultTTLHours: 72, LeaseGraceSec: 1, PendingTTLMinutes: 1}
	ctx := context.Background()
	req := func(id string) context.Context { return audit.WithRequestID(ctx, "b06-"+id) }
	conn := db.GetDB()
	if err := conn.Model(node).Update("agent_installed", true).Error; err != nil {
		t.Fatal(err)
	}
	other := &model.Agent{AgentUUID: "uuid-verify-2", ProjectID: node.ProjectID, Hostname: "node-2",
		MAC: "02:00:00:00:00:02", IP: "192.0.2.2", AgentInstalled: true, Status: model.AgentStatusAllowed}
	if err := dao.NewAgentRepository().Create(ctx, other); err != nil {
		t.Fatal(err)
	}
	exec := &model.User{ID: 2, Username: "operator", IsSuperAdmin: true, Status: model.UserStatusActive}
	outsider := &model.User{ID: 3, Username: "outside", Status: model.UserStatusActive}
	grantor.Status = model.UserStatusActive
	for _, u := range []*model.User{grantor, exec, outsider} {
		if err := dao.NewUserRepository().Create(ctx, u); err != nil {
			t.Fatal(err)
		}
	}
	project := node.ProjectID
	service := diagnosis.NewService()
	g := diagnosis.GrantInput{AgentID: node.ID, Template: model.DiagnosisTemplateNetPath, DurationSec: 20,
		Params: json.RawMessage(`{"fixture":"alpha"}`)}
	in := diagnosis.CreateInput{AgentID: g.AgentID, Template: g.Template, DurationSec: g.DurationSec, Params: g.Params}
	if _, err := service.GrantApproval(req("unprivileged"), outsider, project, g); err == nil {
		t.Fatal("unexpected approval")
	}
	token, err := service.GrantApproval(req("expired-grant"), grantor, project, g)
	if err != nil {
		t.Fatal(err)
	}
	change := conn.Model(&model.ApprovalCredential{}).Where("agent_id = ?", node.ID).Update("expires_at", time.Now().UTC().Add(-time.Minute))
	if change.Error != nil || change.RowsAffected != 1 {
		t.Fatal("failed to age fixture credential")
	}
	in.ApprovalToken = token.Token
	refuse := func(label, reason string, who *model.User, body diagnosis.CreateInput) {
		t.Helper()
		if v, err := service.Create(req(label), who, project, body); err == nil || v != nil || !strings.Contains(err.Error(), reason) {
			t.Fatalf("%s: expected rejection (%s)", label, reason)
		}
	}
	refuse("expired", approval.ReasonExpired, exec, in)
	active, err := service.GrantApproval(req("grant"), grantor, project, g)
	if err != nil {
		t.Fatal(err)
	}
	in.ApprovalToken = active.Token
	refuse("no-access", "", outsider, in)
	changed := in
	changed.Params = json.RawMessage(`{"fixture":"beta"}`)
	refuse("parameters", approval.ReasonParamsMismatch, exec, changed)
	changed = in
	changed.DurationSec++
	refuse("duration", approval.ReasonParamsMismatch, exec, changed)
	changed = in
	changed.AgentID = other.ID
	refuse("target", approval.ReasonTargetMismatch, exec, changed)
	changed = in
	changed.Approved = true
	changed.ApprovalToken = ""
	refuse("confirmation-only", "approval credential", exec, changed)
	var n int64
	if err := conn.Model(&model.DiagnosisTask{}).Count(&n).Error; err != nil || n != 0 {
		t.Fatalf("unexpected diagnosis count %d", n)
	}
	d, err := service.Create(req("create"), exec, project, in)
	if err != nil {
		t.Fatal(err)
	}
	if d.AttemptID != 1 || d.AgentID != node.ID || d.ResourceID != node.AgentUUID || d.ID == 0 ||
		d.RiskLevel != model.DiagnosisRiskHigh || d.OperatorName != exec.Username || d.ApprovedByName != grantor.Username {
		t.Fatal("diagnosis binding did not match the two actors and target")
	}
	refuse("replay", approval.ReasonConsumed, exec, in)
	var cred model.ApprovalCredential
	if err := conn.Where("consumed_by_task_id = ?", d.ID).First(&cred).Error; err != nil {
		t.Fatal(err)
	}
	if cred.Action != approval.ActionDiagnosisCreate || cred.GrantedByID != grantor.ID || cred.ConsumedAt == nil ||
		cred.ProjectID != project || cred.AgentID != node.ID || cred.Template != d.Template || cred.ParamsHash != active.ParamsHash {
		t.Fatal("approval, task and params differ")
	}
	if err := conn.Model(&model.DiagnosisTask{}).Count(&n).Error; err != nil || n != 1 {
		t.Fatalf("created %d diagnoses", n)
	}
	batch, err := service.Pull(ctx, node.ID, 5)
	if err != nil || len(batch.List) != 1 || batch.List[0].TaskID != d.ID || batch.List[0].AttemptID != d.AttemptID {
		t.Fatalf("unexpected lease: %v", err)
	}
	// Advance only this temporary row. No sleeps or clock changes on the host.
	if err := conn.Model(&model.DiagnosisTask{}).Where("id = ?", d.ID).Update("leased_at", time.Now().UTC().Add(-time.Hour)).Error; err != nil {
		t.Fatal(err)
	}
	service.ReapNow(ctx)
	stale, err := service.Get(ctx, exec, d.ID)
	if err != nil || stale.Status != model.DiagnosisTaskUnknown {
		t.Fatalf("expired lease: %v", err)
	}
	late := diagnosis.ReportInput{Status: model.DiagnosisReportSucceeded, Message: "fixture",
		ActualRuntimeMs: 250, Evidence: json.RawMessage(`{"summary":"synthetic"}`), UnloadConfirmed: true}
	if err := service.Report(req("wrong-node"), other.ID, d.ID, late); err == nil {
		t.Fatal("accepted wrong node")
	}
	if err := service.Report(req("late"), node.ID, d.ID, late); err != nil {
		t.Fatal(err)
	}
	if err := service.Report(req("duplicate"), node.ID, d.ID, diagnosis.ReportInput{Status: model.DiagnosisReportFailed}); err != nil {
		t.Fatal(err)
	}
	final, err := service.Get(ctx, exec, d.ID)
	if err != nil || final.Status != model.DiagnosisTaskSucceeded || !final.UnloadConfirmed || final.AttemptID != 1 || final.Message != "fixture" {
		t.Fatalf("terminal state changed: %v", err)
	}

	// Collect fresh samples of the same object via the A07 path. A successful
	// diagnosis receipt must never be turned into a successful verification.
	input := containerInput(node.ID, "A")
	input.DiagnosisTaskID = d.ID
	input.CaseRef = "b06-create"
	v, err := svc.Create(req("verify"), exec, project, input)
	if err != nil {
		t.Fatal(err)
	}
	add := func(sec int, value float64) {
		t.Helper()
		sample := &model.MetricSample{AgentID: node.ID, Metric: throttleMetric, Tags: "container_id=A", Value: value, TS: clock.Now().Add(time.Duration(sec) * time.Second)}
		if err := dao.NewMetricRepository().Insert(ctx, []*model.MetricSample{sample}); err != nil {
			t.Fatal(err)
		}
	}
	add(-110, 60)
	add(-30, 60)
	if err := svc.StepOnce(ctx); err != nil {
		t.Fatal(err)
	}
	add(65, 60)
	add(150, 60)
	clock.Advance(195 * time.Second)
	if err := svc.StepOnce(ctx); err != nil {
		t.Fatal(err)
	}
	verdict, err := svc.Get(ctx, exec, v.ID)
	if err != nil || verdict.CaseRef != input.CaseRef || verdict.DiagnosisTaskID != d.ID || verdict.Status != model.VerifyStatusFailed ||
		verdict.AttemptID != 1 || verdict.AgentID != node.ID || verdict.Evidence == nil || len(verdict.Evidence.Metrics) != 1 {
		t.Fatalf("verification evidence missing or incorrect: %v", err)
	}
	m := verdict.Evidence.Metrics[0]
	if m.Before.Count != 2 || m.After.Count != 2 || m.Before.Avg != 60 || m.After.Avg != 60 {
		t.Fatal("wrong comparison population")
	}

	auditRow := func(id, action string, status int, actor, resource uint64) model.AuditLog {
		t.Helper()
		var entries []model.AuditLog
		if err := conn.Where("request_id = ?", "b06-"+id).Find(&entries).Error; err != nil || len(entries) != 1 {
			t.Fatalf("%s: expected one audit, got %d", id, len(entries))
		}
		row := entries[0]
		if row.SemanticAction != action || row.Status != status || row.ActorType != model.ActorTypeUser || row.ActorID != fmt.Sprint(actor) ||
			(resource != 0 && row.ResourceID != fmt.Sprint(resource)) {
			t.Fatalf("%s: unexpected audit action=%s status=%d actor=%s resource=%s", id, row.SemanticAction, row.Status, row.ActorID, row.ResourceID)
		}
		return row
	}
	auditRow("unprivileged", model.SemanticDiagnosisApprove, 403, outsider.ID, 0)
	auditRow("no-access", model.SemanticDiagnosisCreate, 403, outsider.ID, 0)
	for _, id := range []string{"expired", "parameters", "duration", "target", "confirmation-only", "replay"} {
		auditRow(id, model.SemanticDiagnosisCreate, 403, exec.ID, 0)
	}
	a := auditRow("grant", model.SemanticDiagnosisApprove, 200, grantor.ID, 0)
	if !strings.Contains(a.Detail, active.ParamsHash) {
		t.Fatal("params reference missing in grant audit")
	}
	b := auditRow("create", model.SemanticDiagnosisCreate, 200, exec.ID, d.ID)
	c := auditRow("verify", model.SemanticVerificationCreate, 200, exec.ID, v.ID)
	var all []model.AuditLog
	if err := conn.Find(&all).Error; err != nil {
		t.Fatal(err)
	}
	for _, row := range all {
		if strings.Contains(row.Detail, active.Token) || strings.Contains(row.Detail, token.Token) {
			t.Fatal("approval token in audit")
		}
	}
	t.Logf("b06-grant audit=%d actor=%d -> b06-create audit=%d actor=%d diagnosis=%d/%d unknown -> %s -> b06-verify audit=%d verification=%d/%d before=60 after=60 verdict=%s",
		a.ID, grantor.ID, b.ID, exec.ID, d.ID, d.AttemptID, final.Status, c.ID, v.ID, verdict.AttemptID, verdict.Status)
}

// This simulates the receipt only. #127 exercises the real local policy on a
// separate isolated agent. Controls remain disabled, including kernel probes.
func TestB06LocalPolicyReceipt(t *testing.T) {
	_, admin, node, _ := newVerifyEnv(t, nil)
	if err := db.GetDB().Model(node).Update("agent_installed", true).Error; err != nil {
		t.Fatal(err)
	}
	svc := ops.NewService()
	for _, act := range []string{"enable", "stop"} {
		ctx := audit.WithRequestID(context.Background(), "b06-"+act)
		payload, err := json.Marshal(map[string]string{"plugin": "security-sensor", "action": act})
		if err != nil {
			t.Fatal(err)
		}
		agents := []uint64{node.ID}
		if _, err := svc.Create(ctx, &model.User{ID: 99, Username: "outside"}, node.ProjectID, model.OpsActionPlugin, agents, payload); err == nil {
			t.Fatal("non-member could create an operation")
		}
		task, err := svc.Create(ctx, admin, node.ProjectID, model.OpsActionPlugin, agents, payload)
		if err != nil {
			t.Fatal(err)
		}
		items, err := svc.Pull(ctx, node.ID, 5)
		if err != nil || len(items) != 1 || items[0].TaskID != task.ID || items[0].AttemptID != 1 || items[0].TargetID == 0 {
			t.Fatalf("local policy fixture lease: %v", err)
		}
		const reason = "DENIED_BY_LOCAL_POLICY: fixture"
		if err := svc.Report(ctx, node.ID, items[0].TargetID, model.OpsTargetDenied, reason, nil); err != nil {
			t.Fatal(err)
		}
		saved, err := svc.Get(ctx, admin, task.ID)
		if err != nil || saved.Status != model.OpsTaskFailed || len(saved.Targets) != 1 ||
			saved.Targets[0].Status != model.OpsTargetFailed || saved.Targets[0].Message != reason || saved.Targets[0].ID != items[0].TargetID {
			t.Fatalf("local denial was lost: %v", err)
		}
		t.Logf("plugin %s task=%d/%d target=%d -> %s (local policy)", act, saved.ID, saved.AttemptID, items[0].TargetID, saved.Status)
	}
}

// TestB06RetryIdentity keeps the source and retry distinct. Nothing leaves the
// SQLite sandbox. Both attempts answer a synthetic, read-only request.
func TestB06RetryIdentity(t *testing.T) {
	_, admin, node, _ := newVerifyEnv(t, nil)
	if err := db.GetDB().Model(node).Update("agent_installed", true).Error; err != nil {
		t.Fatal(err)
	}
	service := ops.NewService()
	ctx := context.Background()
	first, err := service.Create(audit.WithRequestID(ctx, "b06-read"), admin, node.ProjectID, model.OpsActionConfigFetch, []uint64{node.ID}, json.RawMessage(`{"fixture":true}`))
	if err != nil {
		t.Fatal(err)
	}
	take := func(task, attempt uint64) uint64 {
		t.Helper()
		batch, err := service.Pull(ctx, node.ID, 1)
		if err != nil || len(batch) != 1 || batch[0].TaskID != task || batch[0].AttemptID != int(attempt) || batch[0].TargetID == 0 {
			t.Fatalf("unexpected lease for %d/%d: %v", task, attempt, err)
		}
		return batch[0].TargetID
	}
	original := take(first.ID, 1)
	if _, err := service.Retry(ctx, admin, first.ID); err == nil {
		t.Fatal("re-dispatched a leased target")
	}
	if err := service.Report(ctx, node.ID, original, model.OpsTargetFailed, "fixture unavailable", nil); err != nil {
		t.Fatal(err)
	}
	next, err := service.Retry(audit.WithRequestID(ctx, "b06-retry"), admin, first.ID)
	if err != nil || next.ID == first.ID || next.AttemptID != first.AttemptID+1 {
		t.Fatalf("retry identity: %v", err)
	}
	replacement := take(next.ID, 2)
	if replacement == original {
		t.Fatal("reused original target")
	}
	if err := service.Report(ctx, node.ID, replacement, model.OpsTargetSuccess, "fixture available", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := service.Retry(ctx, admin, next.ID); err == nil {
		t.Fatal("re-dispatched a successful target")
	}
	a, err := service.Get(ctx, admin, first.ID)
	if err != nil || a.Status != model.OpsTaskFailed || a.AttemptID != 1 {
		t.Fatalf("source changed: %v", err)
	}
	b, err := service.Get(ctx, admin, next.ID)
	if err != nil || b.Status != model.OpsTaskSuccess || b.AttemptID != 2 {
		t.Fatalf("retry lost: %v", err)
	}
	t.Logf("isolated read %d/%d target=%d %s -> %d/%d target=%d %s", a.ID, a.AttemptID, original, a.Status, b.ID, b.AttemptID, replacement, b.Status)
}
