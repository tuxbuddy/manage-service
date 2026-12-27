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

const throttleMetric = "container_cpu_throttled"

func containerInput(agentID uint64, id string) CreateInput {
	sel := Selector{Source: "metric", Name: throttleMetric, Agg: "avg", TargetLabel: "container_id", TargetValue: id}
	return CreateInput{AgentID: agentID, BaselineWindowSec: 120, VerifyAfterSec: 60, VerifyWindowSec: 120,
		Selectors: []Selector{sel}, Thresholds: []Threshold{{Selector: sel.Key(), Direction: "decrease", MinPct: 20}}}
}

// The historical node mean was 50 -> 30 (or 50 -> 0). The real metric
// plane must use only A, regardless of interleaving, order or replacement.
func TestTargetVerificationEndToEnd(t *testing.T) {
	for _, tc := range []struct {
		name       string
		afterValue float64
		afterCount int
		want       string
	}{
		{"unchanged", 60, 4, "failed"}, {"replaced", 0, 0, "inconclusive"},
		{"improved", 30, 4, "succeeded"}, {"vanished_halfway", 0, 2, "inconclusive"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			svc, user, agent, c := newVerifyEnv(t, nil)
			svc.plane = NewDefaultPlane()
			c.t = c.t.Truncate(time.Second)
			var rows []*model.MetricSample
			add := func(id uint64, sec int, tags string, v float64) {
				rows = append(rows, &model.MetricSample{AgentID: id, Metric: throttleMetric, Tags: tags, Value: v, TS: c.t.Add(time.Duration(sec) * time.Second)})
			}
			for i := 3; i >= 0; i-- {
				add(agent.ID, -120+i*30, "container_id=A,pod_uid=same-name", 60)
				add(agent.ID, -120+i*30, "container_id=B,pod_uid=same-name", 40)
				if i < tc.afterCount {
					add(agent.ID, 60+i*30, "pod_uid=same-name,container_id=A", tc.afterValue)
				}
				for _, tags := range []string{"container_id=B", "container_id=AA", "container_id=a", "container_id=A,container_id=B", "container_id=recreated,pod_uid=same-name", "name=container_id=A", ""} {
					add(agent.ID, 60+i*30, tags, 0)
				}
				add(agent.ID+1, 60+i*30, "container_id=A", 0)
			}
			add(agent.ID, 0, "container_id=A", 999)
			add(agent.ID, 180, "container_id=A", 999)
			if err := dao.NewMetricRepository().Insert(ctx, rows); err != nil {
				t.Fatal(err)
			}
			input := containerInput(agent.ID, "A")
			view, err := svc.Create(ctx, user, agent.ProjectID, input)
			if err != nil {
				t.Fatal(err)
			}
			if err := svc.StepOnce(ctx); err != nil {
				t.Fatal(err)
			}
			c.Advance(180 * time.Second)
			if err := svc.StepOnce(ctx); err != nil {
				t.Fatal(err)
			}
			got, err := svc.Get(ctx, user, view.ID)
			if err != nil || got.Status != tc.want || got.Evidence == nil || len(got.Evidence.Metrics) != 1 {
				t.Fatalf("got=%+v err=%v", got, err)
			}
			m := got.Evidence.Metrics[0]
			if m.Selector != input.Selectors[0].Key() || m.TargetLabel != "container_id" || m.TargetValue != "A" || m.Before.Count != 4 || m.Before.Avg != 60 || m.After.Count != tc.afterCount || m.After.Avg != tc.afterValue {
				t.Fatalf("mixed or discarded evidence: %+v", m)
			}
			t.Logf("A=%.0f (%d) -> %.0f (%d), verdict=%s, reason=%s", m.Before.Avg, m.Before.Count, m.After.Avg, m.After.Count, got.Status, m.Reason)
		})
	}
}

func TestTargetBindingRejectsWrongScopeAndRestoresTask(t *testing.T) {
	ctx := context.Background()
	svc, user, agent, c := newVerifyEnv(t, nil)
	svc.plane = NewDefaultPlane()
	row := &model.AlertInstance{ProjectID: agent.ProjectID, AgentID: agent.ID, ResourceID: agent.AgentUUID,
		Source: "metric", Kind: throttleMetric, TargetLabel: "container_id", TargetValue: "A", State: "firing", FiredAt: c.Now()}
	if err := dao.NewAlertRepository().CreateInstance(ctx, row); err != nil {
		t.Fatal(err)
	}
	input := func(id string) CreateInput {
		in := containerInput(agent.ID, id)
		in.CaseRef = fmt.Sprintf("alert:%d", row.ID)
		return in
	}
	for name, mutate := range map[string]func(*CreateInput){
		"other container":     func(i *CreateInput) { *i = input("B") },
		"missing ID":          func(i *CreateInput) { *i = input("") },
		"different metric":    func(i *CreateInput) { i.Selectors[0].Name = "cpu_usage" },
		"different diagnosis": func(i *CreateInput) { i.DiagnosisTaskID = 123 },
		"missing alert":       func(i *CreateInput) { i.CaseRef = "alert:999" },
		"old selector":        func(i *CreateInput) { i.Selectors[0].TargetLabel = ""; i.Selectors[0].TargetValue = "" },
		"wrong label":         func(i *CreateInput) { i.Selectors[0].TargetLabel = "pod_uid" },
	} {
		i := input("A")
		mutate(&i)
		i.Thresholds[0].Selector = i.Selectors[0].Key()
		if _, err := svc.Create(ctx, user, agent.ProjectID, i); err == nil {
			t.Errorf("accepted %s", name)
		}
	}
	for range 2 {
		v, err := svc.Create(ctx, user, agent.ProjectID, input("A"))
		if err != nil {
			t.Fatal(err)
		}
		got, err := svc.tasks.LatestForAlert(ctx, row)
		if err != nil || got != v.ID {
			t.Fatalf("latest id=%d want=%d err=%v", got, v.ID, err)
		}
	}
	row.ResourceID = "different-node"
	if got, err := svc.tasks.LatestForAlert(ctx, row); err != nil || got != 0 {
		t.Fatalf("wrong resource id=%d err=%v", got, err)
	}
	if err := svc.StepOnce(ctx); err != nil {
		t.Fatal(err)
	}
	c.Advance(2 * time.Minute)
	if err := svc.StepOnce(ctx); err != nil {
		t.Fatal(err)
	}
	v, err := svc.Get(ctx, user, 1)
	if err != nil || v.Status != "inconclusive" || v.VerifyAt != nil || v.Evidence.Metrics[0].TargetValue != "A" {
		t.Fatalf("missing baseline did not finish: %+v err=%v", v, err)
	}
}

func TestTargetBeyondRawSeriesCap(t *testing.T) {
	ctx := context.Background()
	_, _, agent, c := newVerifyEnv(t, nil)
	at := c.t.Truncate(time.Second)
	rows := make([]model.MetricSample, 0, 10005)
	for i := 0; i < 10005; i++ {
		v, tags := 0.0, "container_id=B"
		if i == 0 || i == 10004 {
			v, tags = 60, "container_id=A"
		}
		rows = append(rows, model.MetricSample{AgentID: agent.ID, Metric: throttleMetric, Value: v, Tags: tags, TS: at.Add(time.Duration(i) * 10 * time.Millisecond)})
	}
	if err := db.GetDB().CreateInBatches(rows, 500).Error; err != nil {
		t.Fatal(err)
	}
	sel := containerInput(agent.ID, "A").Selectors[0]
	result, ok, err := NewDefaultPlane().Aggregate(ctx, agent.ProjectID, agent.ID, sel, at, at.Add(119*time.Second))
	if err != nil || !ok || result.Count != 2 || result.Avg != 60 || result.Incomplete {
		t.Fatalf("lost first sample: %+v ok=%v err=%v", result, ok, err)
	}
	sel.TargetLabel, sel.TargetValue = "", ""
	if _, ok, err := NewDefaultPlane().Aggregate(ctx, agent.ProjectID, agent.ID, sel, at, at.Add(119*time.Second)); ok || err != nil {
		t.Fatalf("pre-upgrade container task got mixed evidence ok=%v err=%v", ok, err)
	}
}

func TestWorkerPagesPastWaitingTargetsAndLongWindows(t *testing.T) {
	svc, user, agent, clock := newVerifyEnv(t, nil)
	ctx := context.Background()
	svc.plane = FuncPlane(func(_ context.Context, _, _ uint64, sel Selector, _, _ time.Time) (Summary, bool, error) {
		if sel.TargetValue == "absent" {
			return Summary{}, false, nil
		}
		return Summary{Count: 4, Avg: 60}, true, nil
	})
	create := func(id string, seconds int) *View {
		t.Helper()
		input := containerInput(agent.ID, id)
		input.VerifyWindowSec = seconds
		v, err := svc.Create(ctx, user, agent.ProjectID, input)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	for range workerBatch {
		create("absent", 600)
	}
	for range workerBatch {
		create("waiting", 600)
	}
	tail := create("ready", 30)
	if err := svc.StepOnce(ctx); err != nil {
		t.Fatal(err)
	}
	running, err := svc.Get(ctx, user, tail.ID)
	if err != nil || running.Status != "running" {
		t.Fatalf("starved waiting for baseline: %+v err=%v", running, err)
	}
	clock.Advance(90 * time.Second)
	if err := svc.StepOnce(ctx); err != nil {
		t.Fatal(err)
	}
	ended, err := svc.Get(ctx, user, tail.ID)
	if err != nil || ended.Status != "failed" {
		t.Fatalf("starved behind long windows: %+v err=%v", ended, err)
	}
	retry, err := svc.Retry(ctx, user, tail.ID)
	if err != nil || retry.AttemptID != 2 {
		t.Fatalf("retry: %+v %v", retry, err)
	}
	now := clock.Now()
	if ok, err := svc.tasks.MarkRunning(ctx, tail.ID, 1, "{}", now, now); ok || err != nil {
		t.Fatalf("stale baseline accepted: %v %v", ok, err)
	}
	if err := svc.StepOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if ok, err := svc.tasks.Finish(ctx, tail.ID, 1, "succeeded", "wrong", "{}", "", now); ok || err != nil {
		t.Fatalf("stale result accepted: %v %v", ok, err)
	}
}

func TestMovedAgentCannotSupplyAfterEvidence(t *testing.T) {
	svc, user, agent, c := newVerifyEnv(t, FuncPlane(func(_ context.Context, _, _ uint64, _ Selector, _, _ time.Time) (Summary, bool, error) {
		return Summary{Count: 5, Avg: 60}, true, nil
	}))
	ctx := context.Background()
	v, err := svc.Create(ctx, user, agent.ProjectID, containerInput(agent.ID, "same-id"))
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.StepOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if err := db.GetDB().Model(&model.Agent{}).Where("id = ?", agent.ID).Update("agent_uuid", "replacement").Error; err != nil {
		t.Fatal(err)
	}
	c.Advance(180 * time.Second)
	if err := svc.StepOnce(ctx); err != nil {
		t.Fatal(err)
	}
	got, err := svc.Get(ctx, user, v.ID)
	if err != nil || got.Status != "inconclusive" || got.Evidence.Metrics[0].After.Count != 0 {
		t.Fatalf("replacement used as evidence: %+v err=%v", got, err)
	}
}

func TestTargetHalfOpenWithFractionalWorkerTick(t *testing.T) {
	ctx := context.Background()
	svc, _, agent, clock := newVerifyEnv(t, nil)
	svc.plane = NewDefaultPlane()
	end := clock.Now().Truncate(time.Second).Add(625 * time.Millisecond)
	start := end.Add(-time.Minute)
	sel := containerInput(agent.ID, "A").Selectors[0]
	row := &model.VerificationTask{ProjectID: agent.ProjectID, AgentID: agent.ID, ResourceID: agent.AgentUUID, SelectorsJSON: marshalJSON([]Selector{sel})}
	var rows []*model.MetricSample
	for _, p := range []struct {
		ts    time.Time
		value float64
	}{
		{start.Add(-time.Millisecond), 999}, {start, 60}, {end.Truncate(time.Second), 60}, {end.Add(-time.Millisecond), 60}, {end, 999},
	} {
		rows = append(rows, &model.MetricSample{AgentID: agent.ID, Metric: sel.Name, Tags: "container_id=A", TS: p.ts, Value: p.value})
	}
	if err := dao.NewMetricRepository().Insert(ctx, rows); err != nil {
		t.Fatal(err)
	}
	got, err := svc.sampleWindow(ctx, row, start, end)
	if g := got[sel.Key()]; err != nil || g.Count != 3 || g.Avg != 60 || g.Incomplete {
		t.Fatalf("wrong boundary: %+v err=%v", g, err)
	}
}
