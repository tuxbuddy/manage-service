package verify

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

func TestHistorySurvivesRetryRefreshAndHandoff(t *testing.T) {
	s, admin, node, clock := newVerifyEnv(t, nil)
	s.plane = NewDefaultPlane()
	ctx := context.Background()
	a := &model.AlertInstance{RuleID: 1, ProjectID: node.ProjectID, AgentID: node.ID, ResourceID: node.AgentUUID, Kind: throttleMetric, Source: "metric", TargetLabel: "container_id", TargetValue: "A", State: "firing", FiredAt: clock.Now()}
	if err := dao.NewAlertRepository().CreateInstance(ctx, a); err != nil {
		t.Fatal(err)
	}
	input := containerInput(node.ID, "A")
	input.CaseRef = fmt.Sprintf("alert:%d", a.ID)
	input.Action = "扩容后复测"
	orig, err := s.Create(ctx, admin, node.ProjectID, input)
	if err != nil {
		t.Fatal(err)
	}
	user := &model.User{ID: 15, Username: "team"}
	if _, _, err = s.History(ctx, user, a.ID, 1, 20); err == nil {
		t.Fatal("allowed nonmember")
	}
	if err = db.GetDB().Create(&model.ProjectMember{ProjectID: node.ProjectID, UserID: user.ID, Role: "member"}).Error; err != nil {
		t.Fatal(err)
	}
	clock.Advance(121 * time.Second)
	if err = s.StepOnce(ctx); err != nil {
		t.Fatal(err)
	}
	prior, err := s.Get(ctx, admin, orig.ID)
	if err != nil || prior.EvidenceID == "" || prior.Status != "inconclusive" {
		t.Fatalf("prior=%+v err=%v", prior, err)
	}
	clock.Advance(time.Second)
	if _, err = s.Retry(ctx, user, orig.ID); err != nil {
		t.Fatal(err)
	}
	if _, err = s.Cancel(ctx, admin, orig.ID, "核对容器"); err != nil {
		t.Fatal(err)
	}
	clock.Advance(time.Second)
	if _, err = s.RetryAttempt(ctx, admin, orig.ID, 1, "stale"); err == nil {
		t.Fatal("retried a stale attempt")
	}
	current, err := s.RetryAttempt(ctx, admin, orig.ID, 2, "更正配额")
	if err != nil || current.AttemptID != 3 || current.Action != "更正配额" || current.EvidenceID != "" || current.CanceledByID != 0 {
		t.Fatalf("current=%+v err=%v", current, err)
	}
	clock.Advance(time.Second)
	if _, err = s.CancelAttempt(ctx, admin, orig.ID, 2, "old"); err == nil {
		t.Fatal("stale cancel succeeded")
	}
	second, err := s.Create(ctx, user, node.ProjectID, input)
	if err != nil {
		t.Fatal(err)
	}
	forged := []model.VerificationTask{
		{ProjectID: node.ProjectID + 1, AgentID: node.ID, ResourceID: node.AgentUUID, CaseRef: input.CaseRef},
		{ProjectID: node.ProjectID, AgentID: node.ID + 1, ResourceID: node.AgentUUID, CaseRef: input.CaseRef},
		{ProjectID: node.ProjectID, AgentID: node.ID, ResourceID: "foreign", CaseRef: input.CaseRef},
		{ProjectID: node.ProjectID, AgentID: node.ID, ResourceID: node.AgentUUID, CaseRef: input.CaseRef + "1"},
	}
	if err = db.GetDB().Create(&forged).Error; err != nil {
		t.Fatal(err)
	}
	fresh := NewService()
	page, total, err := fresh.History(ctx, user, a.ID, 1, 2)
	if err != nil || total != 4 || len(page) != 2 || page[0].ID != second.ID || page[1].AttemptID != 3 {
		t.Fatalf("page1=%+v total=%d err=%v", page, total, err)
	}
	page, total, err = fresh.History(ctx, user, a.ID, 2, 2)
	if err != nil || total != 4 || len(page) != 2 {
		t.Fatalf("page2=%+v total=%d err=%v", page, total, err)
	}
	if page[0].OperatorID != user.ID || page[0].CanceledByID != admin.ID || page[0].Message != "核对容器" || page[0].Status != "canceled" {
		t.Fatalf("cancel=%+v", page[0])
	}
	v := page[1]
	if !v.Archived || v.Evidence == nil || v.EvidenceID != prior.EvidenceID || v.OperatorID != admin.ID || v.Action != input.Action || v.Selectors[0].TargetValue != "A" {
		t.Fatalf("lost old evidence: %+v", v)
	}
	var audit []model.AuditLog
	if err = db.GetDB().Where("module_id = ? AND resource_id = ?", "verify", fmt.Sprint(orig.ID)).Order("id ASC").Find(&audit).Error; err != nil {
		t.Fatal(err)
	}
	want := []struct {
		semantic string
		actor    uint64
		attempt  int
	}{
		{model.SemanticVerificationCreate, admin.ID, 1},
		{model.SemanticVerificationRetry, user.ID, 2},
		{model.SemanticVerificationCancel, admin.ID, 2},
		{model.SemanticVerificationRetry, admin.ID, 3},
	}
	if len(audit) != len(want) {
		t.Fatalf("mutation audit = %+v", audit)
	}
	for i, entry := range audit {
		var d map[string]any
		w := want[i]
		if json.Unmarshal([]byte(entry.Detail), &d) != nil || d["attempt_id"] != float64(w.attempt) || entry.UserID != w.actor || entry.ActorID != fmt.Sprint(w.actor) || entry.SemanticAction != w.semantic {
			t.Fatalf("wrong actor/attempt for %+v: %+v", w, entry)
		}
	}
	if err = db.GetDB().Where("user_id = ?", user.ID).Delete(&model.ProjectMember{}).Error; err != nil {
		t.Fatal(err)
	}
	if _, _, err = fresh.History(ctx, user, a.ID, 1, 20); err == nil {
		t.Fatal("removed member still has access")
	}
}

func TestRetryArchiveFailureRollsBackAndFencesStaleCancellation(t *testing.T) {
	s, u, node, clock := newVerifyEnv(t, nil)
	s.plane = NewDefaultPlane()
	ctx := context.Background()
	v, err := s.Create(ctx, u, node.ProjectID, containerInput(node.ID, "A"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.Cancel(ctx, u, v.ID, "stop"); err != nil {
		t.Fatal(err)
	}
	if err = db.GetDB().Create(&model.VerificationAttempt{TaskID: v.ID, AttemptID: 1, SnapshotJSON: "{} ", StartedAt: clock.Now()}).Error; err != nil {
		t.Fatal(err)
	}
	if _, err = s.Retry(ctx, u, v.ID); err == nil {
		t.Fatal("retry advanced despite duplicate snapshot")
	}
	prior, err := s.Get(ctx, u, v.ID)
	if err != nil || prior.Status != "canceled" || prior.Message != "stop" || prior.AttemptID != 1 {
		t.Fatalf("rollback failed %+v %v", prior, err)
	}
	if err = db.GetDB().Where("task_id = ?", v.ID).Delete(&model.VerificationAttempt{}).Error; err != nil {
		t.Fatal(err)
	}
	if _, err = s.Retry(ctx, u, v.ID); err != nil {
		t.Fatal(err)
	}
	if ok, err := s.tasks.Cancel(ctx, v.ID, 1, u.ID, "admin", "stale", clock.Now()); err != nil || ok {
		t.Fatalf("stale cancellation won %t %v", ok, err)
	}
}
