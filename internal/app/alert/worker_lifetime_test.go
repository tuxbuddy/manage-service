package alert

import (
	"context"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

type leaseLogger struct{}

func (leaseLogger) Info(string, ...any) {}
func (leaseLogger) Warn(string, ...any) {}

// The old evaluator owns its worker only for the duration of the leadership term.
// A committed but unsent delivery must remain available to its successor.
func TestEvaluatorStopsWorkersAndHandsOffPendingReceipt(t *testing.T) {
	s, _, _, admin, p, n, _ := setup(t)
	s.notify = nil
	s.notifyAsync = true
	s.queue = newNotifyQueue(nil, nil, 1, 1)
	sink := newDutyReceiver(t)
	sink.hook(t, s, admin, model.ChannelScope{ProjectID: p.ID}, "local")
	a := dutyAlert(t, s, n, "cpu_usage")
	entered, leaving, release, exited := make(chan struct{}), make(chan struct{}), make(chan struct{}), make(chan struct{})
	term, lose := context.WithCancel(t.Context())
	allow := sync.OnceFunc(func() { close(release) })
	s.queue.enqueue(notifyJob{run: func(ctx context.Context) {
		close(entered)
		<-ctx.Done()
		close(leaving)
		<-release
	}})
	go func() { s.RunEvaluator(term, leaseLogger{}); close(exited) }()
	wait := func(stage string, ch <-chan struct{}) {
		t.Helper()
		select {
		case <-ch:
		case <-time.After(3 * time.Second):
			t.Fatal("timeout waiting for " + stage)
		}
	}
	t.Cleanup(func() { lose(); allow(); wait("worker cleanup", exited) })
	wait("notification worker to start under evaluator", entered)
	s.planNotifications(t.Context(), []*model.AlertInstance{a}, nil)
	lose()
	wait("worker cancellation", leaving)
	select {
	case <-exited:
		t.Fatal("evaluator exited with a live worker")
	default:
	}
	allow()
	wait("old evaluator exit", exited)
	if len(sink.got("local")) != 0 {
		t.Fatal("retired evaluator sent the queued job")
	}
	successor := NewService()
	successor.now = s.now
	pending, err := successor.rules.DueDeliveries(t.Context(), s.now(), nil, 10)
	noDutyError(t, err)
	if len(pending) != 1 || pending[0].AlertID != a.ID || pending[0].Attempts != 0 {
		t.Fatalf("pending count=%d, want one untouched receipt", len(pending))
	}
	for i := 0; i < 2; i++ {
		noDutyError(t, successor.processDeliveries(t.Context(), nil))
	}
	if len(sink.got("local")) != 1 {
		t.Fatal("new evaluator must deliver exactly once in this scenario")
	}
	receipts, err := successor.rules.Deliveries(t.Context(), p.ID, a.IncidentID, a.ID, 0, 10)
	noDutyError(t, err)
	if len(receipts) != 1 || receipts[0].Attempts != 1 || receipts[0].Status != "sent" {
		t.Fatal("successor receipt missing")
	}
}

// Exercise the real, multi-connection SQLite path and an HTTP receiver. One
// aggregate request must update all three outbox receipts on both attempts.
func TestDutyAsyncWALAggregationRetriesEveryReceipt(t *testing.T) {
	t.Setenv("ALERT_NOTIFY_RETRY", "true")
	s, _, _, admin, p, _, clock := setupWithDB(t, filepath.Join(t.TempDir(), "duty.db"))
	pool, err := db.GetDB().DB()
	noDutyError(t, err)
	var journal string
	noDutyError(t, pool.QueryRow("PRAGMA journal_mode").Scan(&journal))
	if pool.Stats().MaxOpenConnections != 8 || journal != "wal" {
		t.Fatalf("SQLite file pool=%d journal=%s", pool.Stats().MaxOpenConnections, journal)
	}
	s.notify = nil
	s.notifyAsync = true
	s.notifyAggregate = true
	s.queue = newNotifyQueue(nil, nil, 1, 1)
	sink := newDutyReceiver(t)
	sink.hook(t, s, admin, model.ChannelScope{ProjectID: p.ID}, "retry")
	t.Cleanup(s.StartNotificationWorkers(t.Context()))
	ctx := t.Context()
	base := time.Now().UTC()
	(*clock)(base)
	_, err = s.CreateRule(ctx, admin, p.ID, RuleInput{Name: "cpu", Source: "metric", Kind: "cpu_usage", Threshold: 90, DurationSec: 300})
	noDutyError(t, err)
	agents := pushdownAddAgents(t, ctx, p.ID, 3)
	pushdownAddSamples(t, ctx, agents, "cpu_usage", 1, time.Minute, func(int) float64 { return 99 }, base)
	fired, err := s.EvaluateOnce(ctx)
	noDutyError(t, err)
	if fired != 3 {
		t.Fatalf("fired=%d, want 3", fired)
	}
	done := make(chan struct{})
	s.queue.enqueue(notifyJob{run: func(context.Context) { close(done) }})
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("queue did not drain")
	}
	first, err := s.rules.Deliveries(ctx, p.ID, 0, 0, 0, 10)
	noDutyError(t, err)
	if len(first) != 3 {
		t.Fatalf("receipts=%d", len(first))
	}
	for _, d := range first {
		if d.Status != "retry" || d.Attempts != 1 || d.NextAt == nil {
			t.Fatalf("first receipt %d status=%s attempts=%d", d.ID, d.Status, d.Attempts)
		}
	}
	(*clock)(base.Add(4 * time.Second))
	for i := 0; i < 2; i++ {
		noDutyError(t, s.processDeliveries(ctx, nil))
	}
	last, err := s.rules.Deliveries(ctx, p.ID, 0, 0, 0, 10)
	noDutyError(t, err)
	if len(last) != 3 {
		t.Fatalf("after retry receipts=%d", len(last))
	}
	for _, d := range last {
		if d.Status != "sent" || d.Attempts != 2 || d.NextAt != nil {
			t.Fatalf("final receipt %d status=%s attempts=%d", d.ID, d.Status, d.Attempts)
		}
		row, err := s.rules.GetInstance(ctx, d.AlertID)
		noDutyError(t, err)
		if row.NotifiedAt == nil || row.NotifyError != "" {
			t.Errorf("alert %d did not reflect successful retry", d.AlertID)
		}
	}
	msgs := sink.got("retry")
	if len(msgs) != 2 {
		t.Fatalf("HTTP posts=%d, want two", len(msgs))
	}
	for _, msg := range msgs {
		ids, _ := msg["delivery_ids"].([]any)
		alerts, _ := msg["alert_ids"].([]any)
		if msg["count"] != float64(3) || len(ids) != 3 || len(alerts) != 3 {
			t.Fatalf("count=%v IDs=%v alerts=%v", msg["count"], ids, alerts)
		}
		pairs := make(map[any]any)
		for i, id := range ids {
			pairs[id] = alerts[i]
		}
		for _, d := range first {
			if pairs[float64(d.ID)] != float64(d.AlertID) {
				t.Errorf("missing receipt %d for alert %d", d.ID, d.AlertID)
			}
		}
	}
}
