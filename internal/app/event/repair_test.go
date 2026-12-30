package event

import (
	"errors"
	"testing"
	"time"

	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
	"gorm.io/gorm"
)

func TestLateTerminalReconciliationBeyondOverlap(t *testing.T) {
	g := deliveryDB(t)
	addHook(t, g, "http://127.0.0.1", "task.terminal.*", 4)
	bus := NewBus()
	NewDispatcher(bus, DispatcherConfig{})
	c := &eventCollector{}
	defer c.subscribe(bus)()
	w := NewWatcher(bus, WatcherConfig{})
	start := time.Now().UTC().Add(-time.Hour)
	if err := g.Model(&model.EventSubscription{}).Where("id>0").UpdateColumns(map[string]any{
		"created_at": start, "updated_at": start}).Error; err != nil {
		t.Fatal(err)
	}
	held := start.Add(5 * time.Minute)
	w.repair.seed = start
	w.taskWatermark = time.Now().UTC().Add(-time.Second)
	rows := make([]model.OpsTask, 1001)
	for i := range rows {
		rows[i] = model.OpsTask{ID: uint64(i + 2), ProjectID: 4, Status: model.OpsTaskSuccess, FinishedAt: &held}
	}
	if err := g.CreateInBatches(rows, 20).Error; err != nil {
		t.Fatal(err)
	}
	poll := func() {
		t.Helper()
		if err := w.RunTaskOnce(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	first := WatchSnapshot().Recovery
	poll() // commands
	poll() // first 500 operations
	if w.repair.source != 1 || w.repair.afterID != 501 || len(deliveries(t, g)) != 500 {
		t.Fatalf("first recovery cursor %+v", w.repair)
	}
	if err := g.Exec("CREATE TRIGGER fixture_repair BEFORE INSERT ON event_deliveries WHEN (SELECT count(*) FROM event_deliveries)>=517 BEGIN SELECT RAISE(ABORT,'insert fixture'); END").Error; err != nil {
		t.Fatal(err)
	}
	until := w.repair.through
	if err := w.RunTaskOnce(t.Context()); !errors.Is(err, errDeliveryWrite) || len(deliveries(t, g)) != 500 ||
		!w.repair.through.Equal(until) || w.repair.afterID != 501 || w.repair.source != 1 {
		t.Fatalf("failed repair changed cursor or receipts, err=%v", err)
	}
	if err := g.Exec("DROP TRIGGER fixture_repair").Error; err != nil {
		t.Fatal(err)
	}
	// A task with a smaller ID appears after the first page and another
	// new task becomes visible ahead of the failed page's retry.
	current := w.taskWatermark.Add(time.Nanosecond)
	if err := g.Create(&[]model.OpsTask{
		{ID: 1, ProjectID: 4, Status: model.OpsTaskSuccess, FinishedAt: &held},
		{ID: 1003, ProjectID: 4, Status: model.OpsTaskSuccess, FinishedAt: &current},
	}).Error; err != nil {
		t.Fatal(err)
	}
	for range 4 {
		poll()
	}
	if n := len(deliveries(t, g)); n != 1002 || !w.repair.through.IsZero() || w.repair.source != 0 || len(c.types()) != 1 {
		t.Fatalf("first sweep ended with %d deliveries, cursor %+v, SSE %d", n, w.repair, len(c.types()))
	}
	// A delivery marked dead or delivered must not become pending again.
	if err := g.Model(&model.EventDelivery{}).Where("id = 1").UpdateColumns(map[string]any{"status": model.EventDeliveryDead, "attempts": 5}).Error; err != nil {
		t.Fatal(err)
	}
	if err := g.Model(&model.EventDelivery{}).Where("id = 2").UpdateColumn("status", model.EventDeliveryDelivered).Error; err != nil {
		t.Fatal(err)
	}
	w.repair.next = time.Time{}
	for range 6 {
		poll()
	}
	stored := deliveries(t, g)
	after := WatchSnapshot().Recovery
	if len(stored) != 1003 || stored[0].Status != model.EventDeliveryDead || stored[0].Attempts != 5 || stored[1].Status != model.EventDeliveryDelivered ||
		len(c.types()) != 1 || after.Missing-first.Missing != 1002 || after.Historical-first.Historical != 1002 ||
		after.Pages-first.Pages != 12 || after.LastFound == nil || after.LastThrough == nil || after.LastThrough.Before(until) {
		t.Fatalf("long sweep, count=%d, before=%+v after=%+v, SSE=%d", len(stored), first, after, len(c.types()))
	}
	*after.LastFound = time.Time{}
	*after.LastThrough = time.Time{}
	actual := WatchSnapshot().Recovery
	if actual.LastFound.IsZero() || actual.LastThrough.IsZero() {
		t.Fatal("caller modified status")
	}
}

func TestLateTerminalFailedReceiptReadAndFilterEdit(t *testing.T) {
	g := deliveryDB(t)
	wanted := addHook(t, g, "http://127.0.0.1", "*", 4)
	edited := addHook(t, g, "http://127.0.0.2", "*", 4)
	bus := NewBus()
	NewDispatcher(bus, DispatcherConfig{})
	w := NewWatcher(bus, WatcherConfig{})
	held := terminalFixtureClock(t, g, w)
	if err := w.RunTaskOnce(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := g.Model(&model.EventSubscription{}).Where("id=?", edited).UpdateColumn("updated_at", time.Now().UTC()).Error; err != nil {
		t.Fatal(err)
	}
	if err := g.Create(&model.OpsTask{ProjectID: 4, Status: model.OpsTaskFailed, FinishedAt: &held}).Error; err != nil {
		t.Fatal(err)
	}
	pending := true
	if err := g.Callback().Query().Before("gorm:query").Register("fixture:deny-history", func(tx *gorm.DB) {
		if pending && tx.Statement.Table == "event_deliveries" {
			pending = false
			_ = tx.AddError(errors.New("unavailable"))
		}
	}); err != nil {
		t.Fatal(err)
	}
	bound := w.taskWatermark
	if err := w.RunTaskOnce(t.Context()); !errors.Is(err, errDeliveryWrite) || pending || w.emitted.size() != 0 ||
		!w.taskWatermark.Equal(bound) || len(deliveries(t, g)) != 0 {
		t.Fatalf("missed read failure %v", err)
	}
	for range 2 {
		if err := w.RunTaskOnce(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	if rows := deliveries(t, g); len(rows) != 1 || rows[0].SubscriptionID != wanted {
		t.Fatal("filter edited after the task received a replay")
	}
}

func TestLateTerminalNoPriorBootReplayOrReverseClock(t *testing.T) {
	g := deliveryDB(t)
	addHook(t, g, "http://127.0.0.1", "*", 4)
	bus := NewBus()
	NewDispatcher(bus, DispatcherConfig{})
	w := NewWatcher(bus, WatcherConfig{})
	wall := terminalFixtureClock(t, g, w)
	historical := w.taskWatermark
	if err := g.Create(&model.OpsTask{ProjectID: 4, Status: model.OpsTaskFailed, FinishedAt: &historical}).Error; err != nil {
		t.Fatal(err)
	}
	if err := w.RunTaskOnce(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := g.Create(&model.OpsTask{ProjectID: 4, Status: model.OpsTaskSuccess, FinishedAt: &wall}).Error; err != nil {
		t.Fatal(err)
	}
	future := time.Now().UTC().Add(time.Hour)
	w.taskWatermark = future
	if err := w.RunTaskOnce(t.Context()); err == nil || !w.taskWatermark.Equal(future) || len(deliveries(t, g)) != 0 {
		t.Fatal("clock adjustment advanced a window")
	}
	w.taskWatermark = wall
	if err := w.RunTaskOnce(t.Context()); err != nil {
		t.Fatal(err)
	}
	if len(deliveries(t, g)) != 1 {
		t.Fatal("boot bound or equality at last poll was not respected")
	}
}
