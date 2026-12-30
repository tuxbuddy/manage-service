package alert

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// A closed case must not occupy one of the limited candidate slots. Reopening
// makes it a candidate again without rewriting any of its original alerts.
func TestDutyCandidateOpenCasesOnly(t *testing.T) {
	s, _, _, admin, p, n, _ := setup(t)
	ctx := t.Context()
	a := dutyAlert(t, s, n, "anchor")
	live := dutyAlert(t, s, n, "live")
	closed := dutyAlert(t, s, n, "closed")
	c, err := s.Act(ctx, admin, p.ID, closed.IncidentID, DutyAction{Action: "close", Version: 1, Note: "handled"})
	noDutyError(t, err)
	// Include enough newer alerts to exhaust a limit applied before filtering.
	for j := 0; j < 32; j++ {
		clone := *closed
		clone.ID = 0
		clone.Kind = fmt.Sprintf("other-%02d", j)
		if j == 31 {
			clone.IncidentID = 0
		}
		noDutyError(t, db.GetDB().Create(&clone).Error)
	}
	view, err := s.GetIncident(ctx, admin, p.ID, a.IncidentID, a.ID, 0)
	noDutyError(t, err)
	if len(view.Candidates) != 1 || view.Candidates[0].ID != live.ID {
		t.Fatalf("expected only the open peer, got %d candidates", len(view.Candidates))
	}
	_, err = s.Act(ctx, admin, p.ID, c.ID, DutyAction{Action: "reopen", Version: c.Version, Note: "investigate again"})
	noDutyError(t, err)
	view, err = s.GetIncident(ctx, admin, p.ID, a.IncidentID, 0, 0)
	noDutyError(t, err)
	if len(view.Candidates) != 2 || view.Candidates[0].IncidentID != c.ID || view.Candidates[1].ID != live.ID {
		t.Fatalf("reopening or distinct incident limit failed, got %d", len(view.Candidates))
	}
	reopened, err := s.GetIncident(ctx, admin, p.ID, c.ID, 0, 0)
	noDutyError(t, err)
	if len(reopened.Alerts) != 32 {
		t.Fatal("candidate selection must preserve original alerts")
	}
}

func TestDutyCandidateLateArrivalDoesNotChangeLink(t *testing.T) {
	s, _, _, admin, p, n, clock := setup(t)
	ctx := t.Context()
	t0 := s.now()
	a := dutyAlert(t, s, n, "first")
	(*clock)(t0.Add(10 * time.Minute))
	hit := dutyAlert(t, s, n, "recent")
	(*clock)(t0.Add(9 * time.Minute))
	next := dutyAlert(t, s, n, "also-recent")
	(*clock)(t0.Add(-time.Minute))
	late := dutyAlert(t, s, n, "late")
	_, err := s.Act(ctx, admin, p.ID, hit.IncidentID, DutyAction{Action: "merge", Version: 1, RelatedID: late.IncidentID, RelatedVersion: 1, Note: "same event"})
	noDutyError(t, err)
	rows, _, err := s.ListIncidents(ctx, admin, p.ID, "open", 1, 100)
	noDutyError(t, err)
	var ids []uint64
	for _, r := range rows {
		if r.ID == a.IncidentID {
			for _, peer := range r.Preview.Peers {
				ids = append(ids, peer.AlertID)
			}
		}
	}
	want := []uint64{hit.ID, next.ID}
	if !slices.Equal(ids, want) {
		t.Errorf("queue linked %v, want newest matching alert per incident %v", ids, want)
	}
	v, err := s.GetIncident(ctx, admin, p.ID, a.IncidentID, 0, 0)
	noDutyError(t, err)
	ids = nil
	for _, row := range v.Candidates {
		if row.DetailJSON != "" || row.EvidenceJSON != "" {
			t.Fatal("unexpected raw evidence in peer")
		}
		ids = append(ids, row.ID)
	}
	if !slices.Equal(ids, want) {
		t.Errorf("details linked %v, want %v", ids, want)
	}
}

// The reference uses plain time comparisons on the original events. This
// includes close and distant anchors, equal timestamps and both exact edges.
func TestDutyCandidateIndependentWindows(t *testing.T) {
	s, _, _, admin, p, n, clock := setup(t)
	t0 := s.now()
	var alerts []*model.AlertInstance
	for j, dt := range []int{-1200, -601, -600, -599, 0, 0, 2, 70, 599, 600, 601, 700, 1000, 1201, 3000} {
		(*clock)(t0.Add(time.Duration(dt) * time.Second))
		alerts = append(alerts, dutyAlert(t, s, n, fmt.Sprintf("signal-%02d", j)))
	}
	rows, total, err := s.ListIncidents(t.Context(), admin, p.ID, "open", 1, 100)
	noDutyError(t, err)
	if int(total) != len(alerts) || len(rows) != len(alerts) {
		t.Fatal("incomplete queue")
	}
	for _, r := range rows {
		var want, got []uint64
		for k := len(alerts) - 1; k >= 0; k-- {
			b := alerts[k]
			if r.ID != b.IncidentID && b.FiredAt.Sub(r.Preview.FiredAt).Abs() <= 10*time.Minute {
				want = append(want, b.ID)
			}
		}
		for _, peer := range r.Preview.Peers {
			got = append(got, peer.AlertID)
		}
		if !slices.Equal(got, want[:min(3, len(want))]) || r.Preview.More != (len(want) > 3) {
			t.Errorf("anchor %d queue got %v (more %v), expected prefix of %v", r.ID, got, r.Preview.More, want)
		}
		v, err := s.GetIncident(t.Context(), admin, p.ID, r.ID, 0, 0)
		noDutyError(t, err)
		got = nil
		for _, a := range v.Candidates {
			got = append(got, a.ID)
		}
		if !slices.Equal(got, want) {
			t.Errorf("anchor %d detail got %v, want %v", r.ID, got, want)
		}
	}
}

// The same incident can have a newer alert outside one anchor's range
// and inside another's. Reusing or merely trimming a shared prefix loses
// the older match for the first anchor.
func TestDutyCandidateWindowDoesNotMaskOlderMatch(t *testing.T) {
	s, _, _, admin, p, n, clock := setup(t)
	start := s.now().UTC().Truncate(10 * time.Minute)
	(*clock)(start)
	a := dutyAlert(t, s, n, "anchor")
	(*clock)(start.Add(time.Minute))
	b := dutyAlert(t, s, n, "second")
	(*clock)(start.Add(10 * time.Minute))
	old := dutyAlert(t, s, n, "inside")
	(*clock)(start.Add(10*time.Minute + time.Second))
	recent := dutyAlert(t, s, n, "one-second-outside")
	_, err := s.Act(t.Context(), admin, p.ID, old.IncidentID, DutyAction{Action: "merge", Version: 1, RelatedID: recent.IncidentID, RelatedVersion: 1, Note: "two samples"})
	noDutyError(t, err)
	want := map[uint64]uint64{a.IncidentID: old.ID, b.IncidentID: recent.ID}
	rows, _, err := s.ListIncidents(t.Context(), admin, p.ID, "open", 1, 100)
	noDutyError(t, err)
	for _, r := range rows {
		id, matched := want[r.ID]
		if !matched {
			continue
		}
		peers := r.Preview.Peers
		if r.Preview.More || len(peers) != 2 || peers[0].IncidentID != old.IncidentID || peers[0].AlertID != id {
			t.Fatalf("anchor %d should link to %d, got %+v", r.ID, id, peers)
		}
		v, err := s.GetIncident(t.Context(), admin, p.ID, r.ID, 0, 0)
		noDutyError(t, err)
		if len(v.Candidates) != 2 || v.Candidates[0].ID != id {
			t.Fatalf("anchor %d lost its own window", r.ID)
		}
		delete(want, r.ID)
	}
	if len(want) != 0 {
		t.Fatal("missing anchors", want)
	}
}

func TestDutyCandidateFullPageOfDistinctResources(t *testing.T) {
	s, _, _, admin, p, n, _ := setup(t)
	for j := 0; j < 100; j++ {
		node := *n
		node.ID += uint64(j)
		node.AgentUUID = fmt.Sprintf("isolated-%03d", j)
		dutyAlert(t, s, &node, "one-per-node")
	}
	rows, total, err := s.ListIncidents(t.Context(), admin, p.ID, "open", 1, 100)
	noDutyError(t, err)
	if total != 100 || len(rows) != 100 {
		t.Fatal("incomplete page", total, len(rows))
	}
	for _, r := range rows {
		if r.Preview == nil || r.Preview.More || len(r.Preview.Peers) > 0 {
			t.Fatalf("unrelated cases grouped %d", r.ID)
		}
	}
}
