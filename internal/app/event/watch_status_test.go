package event

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"gorm.io/gorm"

	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

func TestEventQueueStatusStages(t *testing.T) {
	var c watchCounts
	c.finish(false, fmt.Errorf("%w: private information", errSubscriptionLookup))
	c.finish(true, fmt.Errorf("%w: private information", errDeliveryWrite))
	first := c.snapshot()
	if first.Presence.Consecutive != 1 || first.Presence.Stage != "subscriptions" ||
		first.Tasks.Stage != "enqueue" || first.Tasks.Completed != 0 || first.Tasks.LastCompleted != nil {
		t.Fatal("wrong stage or failure classified as completion")
	}
	b, err := json.Marshal(first)
	if err != nil || strings.Contains(string(b), "private") {
		t.Fatal("error text leaked")
	}
	c.finish(false, errors.New("scan"))
	c.finish(true, nil)
	v := c.snapshot()
	if v.Tasks.Consecutive != 0 || v.Tasks.Failed != 1 || v.Tasks.Completed != 1 || v.Tasks.LastCompleted == nil || v.Tasks.LastFailure == nil ||
		v.Presence.Stage != "scan" || v.Presence.Consecutive != 2 || first.Presence.Consecutive != 1 {
		t.Fatal("incorrect recovery accounting")
	}
	*v.Tasks.LastFailure = time.Time{}
	if c.snapshot().Tasks.LastFailure.IsZero() {
		t.Fatal("snapshot aliases live state")
	}
}

func TestEventQueueConcurrentSnapshots(t *testing.T) {
	var c watchCounts
	var wg sync.WaitGroup
	for k := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 50 {
				c.finish(k%2 == 0, nil)
				c.finish(k%2 == 0, errDeliveryWrite)
				snap := c.snapshot()
				if snap.Tasks.Consecutive > snap.Tasks.Failed || snap.Presence.Consecutive > snap.Presence.Failed {
					t.Error("inconsistent status")
				}
			}
		}()
	}
	wg.Wait()
	v := c.snapshot()
	for _, status := range []ScanStatus{v.Presence, v.Tasks} {
		if status.Completed != 200 || status.Failed != 200 {
			t.Fatalf("lost updates %+v", status)
		}
	}
}

func TestEventQueueRechecksProjectWhenLockingAgent(t *testing.T) {
	g := deliveryDB(t)
	addHook(t, g, "http://127.0.0.1", "agent.*", 4)
	dest := addHook(t, g, "http://127.0.0.1", "agent.*", 5)
	bus := NewBus()
	NewDispatcher(bus, DispatcherConfig{})
	c := &eventCollector{}
	defer c.subscribe(bus)()
	w := NewWatcher(bus, WatcherConfig{AgentThreshold: 24 * time.Hour})
	a := offlineFixture(t, g, w)
	switched := false
	if err := g.Callback().Query().After("gorm:query").Register("fixture:agent-reassigned", func(tx *gorm.DB) {
		if tx.Statement.Table != "event_subscriptions" || switched {
			return
		}
		switched = true
		if err := g.Model(a).Update("project_id", 5).Error; err != nil {
			t.Fatal(err)
		}
	}); err != nil {
		t.Fatal(err)
	}
	if err := w.RunAgentOnce(t.Context()); err != nil {
		t.Fatal(err)
	}
	if !switched || len(deliveries(t, g)) != 0 || len(c.types()) != 0 {
		t.Fatal("stale project received the transition")
	}
	if err := w.RunAgentOnce(t.Context()); err != nil {
		t.Fatal(err)
	}
	if rows := deliveries(t, g); len(rows) != 1 || rows[0].SubscriptionID != dest || rows[0].ProjectID != 5 ||
		len(c.types()) != 1 || c.snapshot()[0].ProjectID != 5 {
		t.Fatal("transition did not reach the current project")
	}
}

func TestEventQueueTracksSeedAndReadFailures(t *testing.T) {
	g := deliveryDB(t)
	addHook(t, g, "http://127.0.0.1", "task.terminal.*", 4)
	bus := NewBus()
	NewDispatcher(bus, DispatcherConfig{})
	w := NewWatcher(bus, WatcherConfig{})
	first := WatchSnapshot().Tasks
	if err := w.RunTaskOnce(t.Context()); err != nil {
		t.Fatal(err)
	}
	if WatchSnapshot().Tasks.Completed != first.Completed {
		t.Fatal("seeding is not a completed scan")
	}
	w.taskWatermark = time.Now().UTC().Add(-time.Hour)
	at := time.Now().UTC().Add(-time.Minute)
	if err := g.Create(&model.OpsTask{ProjectID: 4, Status: model.OpsTaskFailed, FinishedAt: &at}).Error; err != nil {
		t.Fatal(err)
	}
	fail := true
	if err := g.Callback().Query().Before("gorm:query").Register("fixture:task-subs", func(tx *gorm.DB) {
		if tx.Statement.Table == "event_subscriptions" && fail {
			fail = false
			_ = tx.AddError(errors.New("temporary"))
		}
	}); err != nil {
		t.Fatal(err)
	}
	if err := w.RunTaskOnce(t.Context()); !errors.Is(err, errSubscriptionLookup) {
		t.Fatalf("lookup error %v", err)
	}
	bad := WatchSnapshot().Tasks
	if bad.Failed-first.Failed != 1 || bad.Stage != "subscriptions" || bad.Consecutive == 0 || len(deliveries(t, g)) != 0 {
		t.Fatal("failure was hidden")
	}
	if err := w.RunTaskOnce(t.Context()); err != nil {
		t.Fatal(err)
	}
	good := WatchSnapshot().Tasks
	if good.Completed-first.Completed != 1 || good.Failed != bad.Failed || good.Consecutive != 0 || len(deliveries(t, g)) != 1 {
		t.Fatal("retry did not converge")
	}
}
