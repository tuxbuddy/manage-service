package metric

import (
	"context"
	"testing"
	"time"

	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

func TestLatestSeparatesAgentsAndKeepsNewestSample(t *testing.T) {
	svc, _, _, a := setup(t)
	second := &model.Agent{AgentUUID: "m-2", Hostname: "node-2", IP: "10.0.0.10", ProjectID: a.ProjectID,
		Status: model.AgentStatusAllowed, AgentInstalled: true}
	if err := dao.NewAgentRepository().Create(context.Background(), second); err != nil {
		t.Fatal(err)
	}
	b := second.ID
	now := time.Now().UTC().Truncate(time.Second)
	sample := func(id uint64, value float64, delta int) *model.MetricSample {
		return &model.MetricSample{AgentID: id, Metric: "cpu_usage", Value: value, TS: now.Add(time.Duration(delta) * time.Second)}
	}
	ctx := context.Background()
	if err := svc.InsertSamples(ctx, []*model.MetricSample{
		sample(b, 20, -8), sample(a.ID, 80, -1), sample(a.ID, 50, -4), sample(b, 30, -5),
	}); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		id    uint64
		value float64
		delta int
	}{{a.ID, 80, -1}, {b, 30, -5}} {
		rows, err := svc.metrics.LatestFromTable(ctx, tc.id)
		if err != nil || len(rows) != 1 || rows[0].Value != tc.value || rows[0].TS.Unix() != now.Unix()+int64(tc.delta) {
			t.Errorf("agent %d latest = %+v, err = %v, want value %v at delta %d", tc.id, rows, err, tc.value, tc.delta)
		}
	}
}

func TestLatestDoesNotRegressOnDelayedIngest(t *testing.T) {
	svc, _, _, agent := setup(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	for i, value := range []float64{61, 35} {
		err := svc.Ingest(ctx, agent.ID, []Sample{{Metric: "load1", Value: value, TS: now.Unix() - int64(i)*60}})
		if err != nil {
			t.Fatal(err)
		}
	}
	rows, err := svc.metrics.LatestFromTable(ctx, agent.ID)
	if err != nil || len(rows) != 1 {
		t.Fatalf("latest count = %d, err = %v", len(rows), err)
	}
	if rows[0].Value != 61 || !rows[0].TS.Equal(now) {
		t.Errorf("late sample replaced latest: got %v at %s, want 61 at %s", rows[0].Value, rows[0].TS, now)
	}
	raw, err := svc.metrics.QueryByAgents(ctx, []uint64{agent.ID}, "load1", time.Time{}, time.Time{}, 10)
	if err != nil || len(raw) != 2 || raw[0].Value != 35 || raw[1].Value != 61 {
		t.Errorf("raw history = %+v, err = %v", raw, err)
	}
}
