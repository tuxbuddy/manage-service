package verify

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

func TestLegacySignedEvidenceMarkedAcrossHandoffWithoutRewriting(t *testing.T) {
	s, admin, node, clock := newVerifyEnv(t, nil)
	ctx := context.Background()
	const gauge = "container_budget_margin"
	alert := &model.AlertInstance{RuleID: 1, ProjectID: node.ProjectID, AgentID: node.ID, ResourceID: node.AgentUUID,
		Kind: gauge, Source: "metric", TargetLabel: "container_id", TargetValue: "A", State: "firing", FiredAt: clock.Now()}
	if err := dao.NewAlertRepository().CreateInstance(ctx, alert); err != nil {
		t.Fatal(err)
	}
	input := containerInput(node.ID, "A")
	input.CaseRef = fmt.Sprintf("alert:%d", alert.ID)
	input.Selectors[0].Name = gauge
	key := input.Selectors[0].Key()
	input.Thresholds = []Threshold{{Selector: key, Direction: "increase", MinPct: 20}}
	v, err := s.Create(ctx, admin, node.ProjectID, input)
	if err != nil {
		t.Fatal(err)
	}
	// Before the upgrade -10 -> -17 was called a 70% improvement.
	legacy := Evidence{EvidenceID: "old", GeneratedAt: clock.Now(), Verdict: "succeeded", Metrics: []MetricEvidence{
		{Selector: key, TargetLabel: "container_id", TargetValue: "A", Before: Summary{Count: 7, Avg: -10}, After: Summary{Count: 7, Avg: -17},
			Direction: "increase", Threshold: 20, DeltaPct: 70, Verdict: "pass"},
	}}
	v.Status, v.EvidenceID, v.Evidence = "succeeded", legacy.EvidenceID, &legacy
	snap := model.VerificationAttempt{TaskID: v.ID, AttemptID: 1, SnapshotJSON: marshalJSON(v), StartedAt: clock.Now()}
	if err = db.GetDB().Create(&snap).Error; err != nil {
		t.Fatal(err)
	}
	legacy.EvidenceID = "newer"
	raw := marshalJSON(legacy)
	if err = db.GetDB().Model(&model.VerificationTask{}).Where("id = ?", v.ID).Updates(map[string]any{
		"attempt_id": 2, "status": "succeeded", "evidence_id": legacy.EvidenceID, "evidence_json": raw,
	}).Error; err != nil {
		t.Fatal(err)
	}
	current, err := s.Get(ctx, admin, v.ID)
	if err != nil || current.ReviewReason != "legacy_signed_baseline" {
		t.Fatalf("current %+v, %v", current, err)
	}
	reader := &model.User{ID: 38, Username: "reader"}
	if err = db.GetDB().Create(&model.ProjectMember{ProjectID: node.ProjectID, UserID: reader.ID, Role: "member"}).Error; err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		rows, total, err := NewService().History(ctx, reader, alert.ID, 1, 10)
		if err != nil || total != 2 || len(rows) != 2 || !rows[1].Archived || rows[0].Archived {
			t.Fatalf("history %+v: %v", rows, err)
		}
		for _, row := range rows {
			if row.Status != "succeeded" || row.ReviewReason != "legacy_signed_baseline" || row.Evidence.Metrics[0].DeltaPct != 70 {
				t.Fatalf("misleading or edited receipt: %+v", row)
			}
		}
	}
	var saved model.VerificationAttempt
	var active model.VerificationTask
	if err = db.GetDB().Where("task_id = ? AND attempt_id=1", v.ID).First(&saved).Error; err != nil || saved.SnapshotJSON != snap.SnapshotJSON {
		t.Fatalf("archived receipt changed: %v", err)
	}
	if err = db.GetDB().First(&active, v.ID).Error; err != nil || active.EvidenceJSON != raw {
		t.Fatalf("current receipt changed: %v", err)
	}
	fixed := Evaluate("fixed", clock.Now(), input.Thresholds, map[string]Summary{key: {Count: 7, Avg: -10}}, map[string]Summary{key: {Count: 7, Avg: -17}})
	current.Status, current.EvidenceID, current.Evidence = fixed.Verdict, fixed.EvidenceID, &fixed
	if fixed.Verdict != "failed" || fixed.Metrics[0].DeltaBasis != "absolute_baseline" || reviewReason(current) != "" {
		t.Fatal("new signed evidence marked as legacy")
	}
	current.Evidence = nil
	if reviewReason(current) != "missing_evidence" {
		t.Fatal("trusted missing evidence")
	}
}

func TestAlertRequiresCompleteCriteria(t *testing.T) {
	s, user, node, clock := newVerifyEnv(t, nil)
	ctx := context.Background()
	a := &model.AlertInstance{RuleID: 1, ProjectID: node.ProjectID, AgentID: node.ID, ResourceID: node.AgentUUID,
		Kind: throttleMetric, Source: "metric", TargetLabel: "container_id", TargetValue: "A", State: "firing", FiredAt: clock.Now()}
	if err := dao.NewAlertRepository().CreateInstance(ctx, a); err != nil {
		t.Fatal(err)
	}
	input := containerInput(node.ID, "A")
	input.CaseRef = fmt.Sprintf("alert:%d", a.ID)
	second := input.Selectors[0]
	second.Agg = "p95"
	input.Selectors = append(input.Selectors, second)
	if _, err := s.Create(ctx, user, node.ProjectID, input); err == nil {
		t.Fatal("missing threshold accepted")
	}
	input.Thresholds = append(input.Thresholds, input.Thresholds[0])
	if _, err := s.Create(ctx, user, node.ProjectID, input); err == nil {
		t.Fatal("two thresholds for one of two metrics accepted")
	}
	input.Thresholds[1].Selector = second.Key()
	if _, err := s.Create(ctx, user, node.ProjectID, input); err != nil {
		t.Fatalf("valid task refused: %v", err)
	}
	input.CaseRef = "case:comparison"
	input.Thresholds = input.Thresholds[:1]
	if _, err := s.Create(ctx, user, node.ProjectID, input); err != nil {
		t.Fatalf("reference measurement rejected for standalone task: %v", err)
	}
}

func TestPartialLegacyAlertCannotSucceedOrRetry(t *testing.T) {
	plane := &planeScript{}
	s, admin, node, clock := newVerifyEnv(t, plane)
	ctx := context.Background()
	alert := &model.AlertInstance{RuleID: 1, ProjectID: node.ProjectID, AgentID: node.ID, ResourceID: node.AgentUUID,
		Kind: throttleMetric, Source: "metric", TargetLabel: "container_id", TargetValue: "A", State: "firing", FiredAt: clock.Now()}
	if err := dao.NewAlertRepository().CreateInstance(ctx, alert); err != nil {
		t.Fatal(err)
	}
	input := containerInput(node.ID, "A")
	input.CaseRef = fmt.Sprintf("alert:%d", alert.ID)
	second := input.Selectors[0]
	second.Agg = "p95"
	input.Selectors = append(input.Selectors, second)
	input.Thresholds = append(input.Thresholds, Threshold{Selector: second.Key(), Direction: "decrease", MinPct: 20})
	first := input.Selectors[0].Key()
	plane.switchAt = clock.Now().Add(time.Second)
	plane.before = map[string]Summary{first: {Count: 6, Avg: 50}, second.Key(): {Count: 6, P95: 100}}
	plane.after = map[string]Summary{first: {Count: 6, Avg: 10}, second.Key(): {Count: 6, P95: 200}}
	v, err := s.Create(ctx, admin, node.ProjectID, input)
	if err != nil {
		t.Fatal(err)
	}
	if err = s.StepOnce(ctx); err != nil {
		t.Fatal(err)
	}
	// Simulate a pre-upgrade task that specified only the easier criterion.
	if err = db.GetDB().Model(&model.VerificationTask{}).Where("id = ?", v.ID).Update("thresholds_json", marshalJSON(input.Thresholds[:1])).Error; err != nil {
		t.Fatal(err)
	}
	clock.Advance(181 * time.Second)
	if err = s.StepOnce(ctx); err != nil {
		t.Fatal(err)
	}
	result, err := s.Get(ctx, admin, v.ID)
	if err != nil || result.Status != "inconclusive" || result.Evidence == nil || result.Evidence.Verdict != "inconclusive" {
		t.Fatalf("partial evidence became a conclusion: %+v, %v", result, err)
	}
	if _, err = s.Retry(ctx, admin, v.ID); err == nil {
		t.Fatal("allowed retry without the required criteria")
	}
	rows, total, err := s.History(ctx, admin, alert.ID, 1, 10)
	if err != nil || total != 1 || rows[0].AttemptID != 1 || rows[0].Archived {
		t.Fatalf("attempt changed %+v, %v", rows, err)
	}
}
