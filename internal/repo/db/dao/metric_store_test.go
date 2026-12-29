package dao

import (
	"testing"
	"time"

	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

func TestLatestRowsOrderAndPacketIsolation(t *testing.T) {
	first := time.Unix(71, 0).UTC()
	rows := []*model.MetricSample{
		{AgentID: 20, Metric: "cpu_usage", TS: first, Value: 5},
		{AgentID: 10, Metric: "load", TSUnix: 41, Value: 1},
		{AgentID: 10, Metric: "cpu_usage", TS: first, Value: 9},
		{AgentID: 20, Metric: "cpu_usage", TS: first.Add(2 * time.Second), Value: 0},
		{AgentID: 20, Metric: "cpu_usage", TSUnix: 72, Value: 7},
	}
	got := latestRows(rows)
	want := []model.MetricLatest{
		{AgentID: 10, Metric: "cpu_usage", TS: 71, Value: 9},
		{AgentID: 10, Metric: "load", TS: 41, Value: 1},
		{AgentID: 20, Metric: "cpu_usage", TS: 73, Value: 0},
	}
	if len(got) != len(want) {
		t.Fatalf("got %d series, want %d", len(got), len(want))
	}
	for i, w := range want {
		v := got[i]
		if v.AgentID != w.AgentID || v.Metric != w.Metric || v.TS != w.TS || v.Value != w.Value ||
			v.UpdatedAt.IsZero() || !v.UpdatedAt.Equal(got[0].UpdatedAt) {
			t.Fatalf("series %d: got %+v, want %+v", i, v, w)
		}
	}
	if rows[0].AgentID != 20 || rows[0].TSUnix != 0 || rows[0].Value != 5 || rows[3].TSUnix != 0 {
		t.Fatal("receipt input was mutated or reordered")
	}
}
