package metric

import (
	"testing"
	"time"

	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

func TestReceiptLatestUsesActualHostTimes(t *testing.T) {
	svc, admin, _, agent := setup(t)
	ctx := t.Context()
	clock := time.Now().UTC().Unix() - 180
	newer, older := hostSnapshot(clock+90, "local"), hostSnapshot(clock+20, "local")
	older[0].Value, newer[0].Value = 4, 78
	send := func(rows []Sample, inserted, replay int) {
		t.Helper()
		r, err := svc.IngestWithResult(ctx, agent.ID, rows)
		if err != nil || !r.Protected || r.Accepted != len(rows) || r.Inserted != inserted || r.Deduplicated != replay {
			t.Fatalf("receipt %+v, err=%v", r, err)
		}
	}
	verify := func(ts int64, want float64) {
		t.Helper()
		list, err := svc.Latest(ctx, admin, agent.ID)
		if err != nil || len(list) != 4 {
			t.Fatalf("latest len=%d err=%v", len(list), err)
		}
		seen := false
		for _, row := range list {
			if row.TS.Unix() != ts || row.AgentID != agent.ID {
				t.Errorf("wrong timestamp or agent for %s: %v, want %d", row.Metric, row.TS, ts)
			}
			if row.Metric == "cpu_usage" {
				seen = true
				if row.Value != want {
					t.Errorf("cpu=%v want %v", row.Value, want)
				}
			}
		}
		if !seen {
			t.Fatal("missing cpu_usage")
		}
	}
	send(older, 4, 0)
	verify(clock+20, 4)
	// The old client includes previously committed rows in the next request.
	send(append(append([]Sample{}, older...), newer...), 4, 4)
	verify(clock+90, 78)
	send(newer, 4, 0)
	verify(clock+90, 78)
	// A separate stream may have older data and a larger primary key.
	outside := hostSnapshot(clock+10, "other")
	outside[0].Value = 99
	send(outside, 4, 0)
	send(outside, 0, 4)
	verify(clock+90, 78)
	// Corrections at the same second must still be accepted.
	corrected := hostSnapshot(clock+90, "local")
	corrected[0].Value = 0
	send(corrected, 4, 0)
	verify(clock+90, 0)
}

func TestReceiptLatestIgnoresExpiredInvalidEntry(t *testing.T) {
	svc, admin, _, agent := setup(t)
	ctx := t.Context()
	rows := []model.MetricLatest{
		{AgentID: agent.ID, Metric: "bad_time", Value: 91, TS: 0},
		{AgentID: agent.ID, Metric: "valid_zero", Value: 0, TS: 1700000201},
	}
	if err := db.GetDB().Create(&rows).Error; err != nil {
		t.Fatal(err)
	}
	got, err := svc.Latest(ctx, admin, agent.ID)
	if err != nil || len(got) != 1 || got[0].Metric != "valid_zero" || got[0].Value != 0 || got[0].TS.Unix() != 1700000201 {
		t.Fatalf("zero-time cache must not be disclosed as a sample: %#v %v", got, err)
	}
}
