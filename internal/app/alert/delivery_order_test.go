package alert

import (
	"testing"
	"time"

	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// A prior status must not arrive as fresh after a later state reached the receiver.
func TestDutyStatusRetryCannotUndoSignalClose(t *testing.T) {
	t.Setenv("ALERT_NOTIFY_RETRY", "true")
	s, _, _, admin, project, node, advance := setup(t)
	s.notify = nil
	ctx := t.Context()
	receiver := newDutyReceiver(t)
	receiver.hook(t, s, admin, model.ChannelScope{ProjectID: project.ID, StatusOnly: true}, "retry")
	_, err := s.SetDuty(ctx, admin, project.ID, model.DutyPolicy{DefaultGroup: "primary", ExternalOnly: true})
	noDutyError(t, err)

	// Do not dispatch the opening message. The first delivery (claim) gets a 503.
	a := dutyAlert(t, s, node, "container_cpu_throttled")
	_, err = s.Act(ctx, admin, project.ID, a.IncidentID, DutyAction{Action: "claim", Version: 1})
	noDutyError(t, err)
	pending, err := s.Deliveries(ctx, admin, project.ID, a.IncidentID, a.ID, 0)
	noDutyError(t, err)
	if len(pending) != 1 || pending[0].Status != "retry" || pending[0].Event != "claim" {
		t.Fatalf("expected claim in retry, got %+v", pending)
	}
	_, err = s.CloseAlert(ctx, admin, a.ID, "人工关闭原信号")
	noDutyError(t, err)
	(*advance)(s.now().Add(10 * time.Second))
	next := NewService()
	next.now = s.now
	noDutyError(t, next.processDeliveries(ctx, nil))
	got := receiver.got("retry")
	if len(got) != 2 || got[1]["state"] != "closed" {
		for _, v := range got {
			t.Log("receiver", v["event"], v["state"], v["incident_status"])
		}
		t.Fatal("late retry after the closed signal")
	}
	history, err := s.Deliveries(ctx, admin, project.ID, a.IncidentID, a.ID, 0)
	noDutyError(t, err)
	if len(history) != 2 || history[0].Status != "sent" || history[1].Status != "skipped" {
		t.Fatalf("missing superseded receipt: %+v", history)
	}
}

// The first external change failed. A note must not cancel a retry, but a
// subsequent assignment (even to the same person) makes that change obsolete.
func TestDutyStatusRetryFollowsTransitionsNotNotes(t *testing.T) {
	for _, action := range []string{"note", "assign", "transfer", "handoff"} {
		t.Run(action, func(t *testing.T) {
			t.Setenv("ALERT_NOTIFY_RETRY", "true")
			s, _, _, admin, p, n, tick := setup(t)
			s.notify = nil
			ctx := t.Context()
			sink := newDutyReceiver(t)
			sink.hook(t, s, admin, model.ChannelScope{ProjectID: p.ID, StatusOnly: true}, "retry")
			op := dutyUser(t, p.ID, "duty")
			a := dutyAlert(t, s, n, "container_cpu_throttled")
			i, err := s.Act(ctx, op, p.ID, a.IncidentID, DutyAction{Action: "claim", Version: 1})
			noDutyError(t, err)
			_, err = s.Act(ctx, op, p.ID, i.ID, DutyAction{Action: action, Version: i.Version, OwnerID: op.ID,
				GroupName: i.GroupName, Impact: "支付接口", NextStep: "核对请求量", Note: "核对通知"})
			noDutyError(t, err)
			(*tick)(s.now().Add(10 * time.Second))
			noDutyError(t, s.processDeliveries(ctx, nil))
			got := sink.got("retry")
			rows, err := s.Deliveries(ctx, op, p.ID, i.ID, 0, 0)
			noDutyError(t, err)
			if len(got) != 2 || got[0]["event"] != "claim" {
				t.Fatalf("sent %d messages for %s", len(got), action)
			}
			if action == "note" || action == "handoff" {
				if got[1]["event"] != "claim" || got[0]["delivery_id"] != got[1]["delivery_id"] ||
					len(rows) != 1 || rows[0].Status != "sent" || rows[0].Attempts != 2 {
					t.Fatalf("a note suppressed a real retry: %+v", rows)
				}
			} else if got[1]["event"] != action || len(rows) != 2 || rows[1].Reason != "superseded" ||
				rows[1].Status != "skipped" || rows[1].Attempts != 1 {
				t.Fatalf("old claim wasn't superseded: %+v", rows)
			}
			for _, msg := range got {
				if msg["owner_id"] != nil || msg["note"] != nil || msg["group_name"] != nil {
					t.Fatal("local assignment details reached the external schedule")
				}
			}
		})
	}
}

func TestDutyInFlightStatusOrdersOnlyTheSameDestinationAndCase(t *testing.T) {
	s, _, _, admin, p, n, tick := setup(t)
	ctx := t.Context()
	s.notify = nil
	sink := newDutyReceiver(t)
	sink.hook(t, s, admin, model.ChannelScope{ProjectID: p.ID, StatusOnly: true}, "A")
	sink.hook(t, s, admin, model.ChannelScope{ProjectID: p.ID, StatusOnly: true}, "B")
	one := dutyAlert(t, s, n, "x")
	routes, err := s.routes(ctx, p.ID, s.now())
	noDutyError(t, err)
	opening, err := s.plans(ctx, one, nil, routes, s.now())
	noDutyError(t, err)
	noDutyError(t, s.rules.StageDeliveries(ctx, opening, nil))
	due, err := s.rules.DueDeliveries(ctx, s.now(), []uint64{one.ID}, 5)
	noDutyError(t, err)
	if len(due) != 2 {
		t.Fatalf("pending count=%d", len(due))
	}
	inflight := due[0]
	if inflight.ChannelName != "A" {
		inflight = due[1]
	}
	took, err := s.rules.ClaimDelivery(ctx, &inflight, s.now())
	noDutyError(t, err)
	if !took {
		t.Fatal("expected a send lease")
	}
	_, err = s.CloseAlert(ctx, admin, one.ID, "关闭")
	noDutyError(t, err)
	two := dutyAlert(t, s, n, "y")
	s.notifyAlert(ctx, two)
	noDutyError(t, s.processDeliveries(ctx, nil))
	a, b := sink.got("A"), sink.got("B")
	if len(a) != 1 || a[0]["alert_id"] != float64(two.ID) || len(b) != 2 || b[0]["event"] != "closed" {
		t.Fatalf("in-flight status should only block destination A and case one, A=%d B=%d", len(a), len(b))
	}
	(*tick)(s.now().Add(121 * time.Second))
	successor := NewService()
	successor.now = s.now
	noDutyError(t, successor.processDeliveries(ctx, nil))
	noDutyError(t, s.finishDelivery(ctx, &inflight, "sent", ""))
	noDutyError(t, successor.processDeliveries(ctx, nil))
	a = sink.got("A")
	if len(a) != 2 || a[1]["alert_id"] != float64(one.ID) || a[1]["event"] != "closed" {
		t.Fatalf("claim after lease expiry delivered %d messages", len(a))
	}
	rows, err := s.Deliveries(ctx, admin, p.ID, one.IncidentID, one.ID, 0)
	noDutyError(t, err)
	if len(rows) != 4 {
		t.Fatalf("wanted four receipts, got %d", len(rows))
	}
	for _, r := range rows {
		if r.Event == "closed" && (r.Attempts != 1 || r.Status != "sent") {
			t.Fatal("terminal message missing")
		}
		if r.Event == "firing" {
			want := 0
			if r.ChannelName == "A" {
				want = 1
			}
			if r.Status != "skipped" || r.Attempts != want {
				t.Fatalf("counted an unsent call %+v", r)
			}
		}
	}
}

// A signal close can be the only terminal event for an individual member.
// Keep its retry, using the latest incident status without leaking ownership.
func TestDutyStatusRetryKeepsTerminalSignalAndCurrentDisposition(t *testing.T) {
	t.Setenv("ALERT_NOTIFY_RETRY", "true")
	s, _, _, admin, p, n, tick := setup(t)
	ctx := t.Context()
	s.notify = nil
	sink := newDutyReceiver(t)
	sink.hook(t, s, admin, model.ChannelScope{ProjectID: p.ID, StatusOnly: true}, "retry")
	a := dutyAlert(t, s, n, "a")
	_, err := s.CloseAlert(ctx, admin, a.ID, "人工关闭")
	noDutyError(t, err)
	_, err = s.Act(ctx, admin, p.ID, a.IncidentID, DutyAction{Action: "close", Version: 1, Note: "业务已确认"})
	noDutyError(t, err)
	(*tick)(s.now().Add(10 * time.Second))
	noDutyError(t, s.processDeliveries(ctx, nil))
	got := sink.got("retry")
	if len(got) != 3 || got[0]["incident_status"] != "open" || got[1]["event"] != "close" ||
		got[2]["delivery_id"] != got[0]["delivery_id"] || got[2]["state"] != "closed" ||
		got[2]["incident_status"] != "closed" || got[2]["owner_id"] != nil {
		t.Fatal("retry lost the signal close or reopened the case")
	}
}

func TestDutyRetryDoesNotReplayAssignmentAfterSignalClose(t *testing.T) {
	t.Setenv("ALERT_NOTIFY_RETRY", "true")
	s, _, _, admin, p, n, tick := setup(t)
	s.notify = nil
	ctx := t.Context()
	sink := newDutyReceiver(t)
	sink.hook(t, s, admin, model.ChannelScope{ProjectID: p.ID}, "retry")
	op := dutyUser(t, p.ID, "owner")
	a := dutyAlert(t, s, n, "a")
	_, err := s.Act(ctx, admin, p.ID, a.IncidentID, DutyAction{Action: "assign", Version: 1, OwnerID: op.ID})
	noDutyError(t, err)
	_, err = s.CloseAlert(ctx, admin, a.ID, "人工关闭")
	noDutyError(t, err)
	(*tick)(s.now().Add(10 * time.Second))
	noDutyError(t, s.processDeliveries(ctx, nil))
	got := sink.got("retry")
	if len(got) != 2 || got[0]["event"] != "assign" || got[1]["event"] != "closed" {
		t.Fatal("stale local assignment sent")
	}
	rows, err := s.Deliveries(ctx, op, p.ID, a.IncidentID, a.ID, 0)
	noDutyError(t, err)
	if len(rows) != 2 || rows[1].Reason != "superseded" || rows[1].Attempts != 1 || rows[1].NextAt != nil {
		t.Fatalf("invalid local receipt %+v", rows)
	}
}
