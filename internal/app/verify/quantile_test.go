package verify

import (
	"context"
	"fmt"
	"maps"
	"strings"
	"testing"

	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

func TestReportedQuantilesKeepNamesTargetsAndSourcesSeparate(t *testing.T) {
	a := Selector{Source: "metric", Name: "container_checkout_p95_ms", Agg: "avg", TargetLabel: "container_id", TargetValue: "a:1"}
	b := a
	b.TargetValue = "b"
	b.Agg = "p99"
	d := Selector{Source: "metric", Name: "db_lock_wait_p99_ms", TargetLabel: "name", TargetValue: "ledger", Agg: "max"}
	v := &View{Selectors: []Selector{a, b, d,
		{Source: "metric", Name: "latency_p99_ms", Agg: "p99"},
		{Source: "metric", Name: "cpu_usage", Agg: "p95"},
		{Source: "bpf", Name: d.Name, Agg: "p99"},
	}}
	annotateView(v)
	if !maps.Equal(v.ReportedQuantiles, map[string]string{a.Key(): "p95", b.Key(): "p95", d.Key(): "p99"}) {
		t.Fatalf("wrong report scopes %#v", v.ReportedQuantiles)
	}
	v.Selectors = v.Selectors[3:]
	annotateView(v)
	if v.ReportedQuantiles != nil || strings.Contains(marshalJSON(v), "reported_quantiles") {
		t.Fatal("stale or guessed quantile metadata")
	}
}

func TestReportedQuantilesSurviveHandoffWithoutChangingEvidence(t *testing.T) {
	s, user, node, clock := newVerifyEnv(t, nil)
	ctx := context.Background()
	sel := Selector{Source: "metric", Name: "db_write_p99_ms", TargetLabel: "name", TargetValue: "ledger", Agg: "avg"}
	alert := &model.AlertInstance{RuleID: 1, ProjectID: node.ProjectID, AgentID: node.ID, ResourceID: node.AgentUUID, Kind: sel.Name, Source: sel.Source,
		TargetLabel: sel.TargetLabel, TargetValue: sel.TargetValue, State: "firing", FiredAt: clock.Now()}
	if err := dao.NewAlertRepository().CreateInstance(ctx, alert); err != nil {
		t.Fatal(err)
	}
	input := containerInput(node.ID, "A")
	input.CaseRef = fmt.Sprintf("alert:%d", alert.ID)
	input.Selectors = []Selector{sel}
	input.Thresholds = []Threshold{{Selector: sel.Key(), Direction: "decrease", MinPct: 20}}
	current, err := s.Create(ctx, user, node.ProjectID, input)
	if err != nil {
		t.Fatal(err)
	}
	assertScope := func(v *View) {
		t.Helper()
		if !maps.Equal(v.ReportedQuantiles, map[string]string{sel.Key(): "p99"}) || v.ReviewReason != "" {
			t.Fatalf("lost scope %+v", v)
		}
	}
	assertScope(current)
	// A lower average of 15 summaries cannot determine the P99 of all writes.
	const before, after = 107.10531333333331, 46.13498
	ev := Evidence{EvidenceID: "first", Verdict: "succeeded", GeneratedAt: clock.Now(), Metrics: []MetricEvidence{
		{Selector: sel.Key(), TargetLabel: "name", TargetValue: "ledger", Before: Summary{Count: 15, Avg: before}, After: Summary{Count: 15, Avg: after},
			Threshold: 20, Direction: "decrease", DeltaPct: 100 * (1 - after/before), Verdict: VerdictPass},
	}}
	current.EvidenceID, current.Status, current.Evidence = ev.EvidenceID, ev.Verdict, &ev
	current.ReportedQuantiles = nil // snapshot from the previous service
	archived := model.VerificationAttempt{TaskID: current.ID, AttemptID: 1, SnapshotJSON: marshalJSON(current), StartedAt: clock.Now()}
	if err = db.GetDB().Create(&archived).Error; err != nil {
		t.Fatal(err)
	}
	ev.EvidenceID = "current"
	raw := marshalJSON(ev)
	if err = db.GetDB().Model(&model.VerificationTask{}).Where("id = ?", current.ID).Updates(map[string]any{
		"attempt_id": 2, "status": "succeeded", "evidence_id": ev.EvidenceID, "evidence_json": raw,
	}).Error; err != nil {
		t.Fatal(err)
	}
	fresh := NewService()
	item, err := fresh.Get(ctx, user, current.ID)
	if err != nil {
		t.Fatal(err)
	}
	assertScope(item)
	page, total, err := fresh.List(ctx, user, node.ProjectID, "", 1, 10)
	if err != nil || total != 1 || len(page) != 1 {
		t.Fatalf("list: %v, total %d", err, total)
	}
	assertScope(page[0])
	page, total, err = fresh.History(ctx, user, alert.ID, 1, 10)
	if err != nil || total != 2 || len(page) != 2 || !page[1].Archived {
		t.Fatalf("history: %v, total %d", err, total)
	}
	for _, item = range page {
		assertScope(item)
		if item.Status != "succeeded" || item.Evidence.Metrics[0].After.Avg != after || item.Evidence.Metrics[0].Before.Avg != before {
			t.Fatalf("changed result %+v", item.Evidence)
		}
	}
	var snap model.VerificationAttempt
	var live model.VerificationTask
	if err = db.GetDB().Where("task_id = ? AND attempt_id=1", current.ID).First(&snap).Error; err != nil || snap.SnapshotJSON != archived.SnapshotJSON {
		t.Fatalf("snapshot changed: %v", err)
	}
	if err = db.GetDB().First(&live, current.ID).Error; err != nil || live.EvidenceJSON != raw {
		t.Fatalf("evidence changed: %v", err)
	}
}
