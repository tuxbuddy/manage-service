package event

import (
	"testing"
	"time"

	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// The finish time is assigned before COMMIT. A later task can be visible
// while an earlier transaction is still in flight.
func TestLateTerminalVisibleAfterNextSuccessfulPoll(t *testing.T) {
	g := deliveryDB(t)
	addHook(t, g, "http://127.0.0.1", "task.terminal.*", 4)
	bus := NewBus()
	NewDispatcher(bus, DispatcherConfig{})
	c := &eventCollector{}
	defer c.subscribe(bus)()
	w := NewWatcher(bus, WatcherConfig{})
	poll := func() {
		t.Helper()
		if err := w.RunTaskOnce(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	poll()
	late := time.Now().UTC()
	newer := time.Now().UTC()
	if err := g.Create(&model.OpsTask{ID: 1002, ProjectID: 4, Status: model.OpsTaskFailed, FinishedAt: &newer}).Error; err != nil {
		t.Fatal(err)
	}
	poll()
	poll()
	if len(deliveries(t, g)) != 1 {
		t.Fatal("newer task not delivered")
	}
	rows := make([]model.OpsTask, 1001)
	for i := range rows {
		rows[i] = model.OpsTask{ID: uint64(i + 1), ProjectID: 4, Status: model.OpsTaskSuccess, FinishedAt: &late}
	}
	if err := g.CreateInBatches(rows, 20).Error; err != nil {
		t.Fatal(err)
	}
	for range 3 {
		poll()
	}
	if n := len(deliveries(t, g)); n != 1002 || len(c.types()) != 1002 {
		t.Fatalf("committed 1002 tasks, queued %d and published %d", n, len(c.types()))
	}
}

func TestLateTerminalSourcesAndScope(t *testing.T) {
	g := deliveryDB(t)
	hook := addHook(t, g, "http://127.0.0.1", "task.terminal.*", 4)
	addHook(t, g, "http://127.0.0.2", "task.terminal.*", 7)
	bus := NewBus()
	NewDispatcher(bus, DispatcherConfig{})
	w := NewWatcher(bus, WatcherConfig{})
	poll := func() {
		t.Helper()
		if err := w.RunTaskOnce(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	previous := time.Now().UTC().Add(-time.Hour)
	poll()
	late := time.Now().UTC()
	poll()
	addHook(t, g, "http://127.0.0.3", "task.terminal.*", 4)
	for _, row := range []any{
		&model.CommandAction{CommandID: 1, AgentID: 1, ProjectID: 4, Status: model.CommandActionSuccess, UpdatedAt: late},
		&model.OpsTask{ProjectID: 4, Status: model.OpsTaskCanceled, FinishedAt: &late},
		&model.DiagnosisTask{AgentID: 1, ProjectID: 4, Status: model.DiagnosisTaskFailed, UpdatedAt: late},
		&model.RepositoryTask{RepositoryID: 1, ProjectID: 4, Status: model.TaskStatusSuccess, FinishedAt: &late},
		&model.OpsTask{ProjectID: 4, Status: model.OpsTaskFailed, FinishedAt: &previous},
	} {
		if err := g.Create(row).Error; err != nil {
			t.Fatal(err)
		}
	}
	poll()
	poll()
	records := deliveries(t, g)
	if len(records) != 4 {
		t.Fatalf("got %d deliveries, want 4", len(records))
	}
	seen := map[string]bool{}
	for _, r := range records {
		if seen[r.EventType] || r.SubscriptionID != hook || r.ProjectID != 4 {
			t.Fatal("duplicate or misrouted event")
		}
		seen[r.EventType] = true
	}
}
