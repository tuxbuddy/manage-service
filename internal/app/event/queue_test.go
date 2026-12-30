package event

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gorm.io/gorm"

	"github.com/tuxbuddy/manage-service/internal/conf"
	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

func deliveryDB(t *testing.T) *gorm.DB {
	t.Helper()
	if err := db.Init(&conf.DatabaseConfig{Driver: "sqlite", DBName: filepath.Join(t.TempDir(), "delivery.db")}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	g := db.GetDB()
	if err := g.AutoMigrate(&model.Agent{}, &model.AgentPresenceState{}, &model.EventSubscription{}, &model.EventDelivery{},
		&model.CommandAction{}, &model.OpsTask{}, &model.DiagnosisTask{}, &model.RepositoryTask{}); err != nil {
		t.Fatal(err)
	}
	return g
}

func addHook(t *testing.T, g *gorm.DB, url, types string, project uint64) uint64 {
	t.Helper()
	sub := &model.EventSubscription{Name: "observer", URL: url, Secret: "local-observation-only", EventTypes: types, ProjectID: project, Enabled: true}
	if err := g.Create(sub).Error; err != nil {
		t.Fatal(err)
	}
	return sub.ID
}

func offlineFixture(t *testing.T, g *gorm.DB, w ...*Watcher) *model.Agent {
	t.Helper()
	a := &model.Agent{AgentUUID: "qa-retry", Hostname: "node-a", Status: model.AgentStatusAllowed, AgentInstalled: true, ProjectID: 4, LastSeenAt: time.Now().UTC()}
	if err := g.Create(a).Error; err != nil {
		t.Fatal(err)
	}
	for _, v := range w {
		if err := v.RunAgentOnce(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	if err := g.Model(a).Update("last_seen_at", time.Now().UTC().Add(-48*time.Hour)).Error; err != nil {
		t.Fatal(err)
	}
	return a
}

func deliveries(t *testing.T, g *gorm.DB) []model.EventDelivery {
	t.Helper()
	var rows []model.EventDelivery
	if err := g.Order("id").Find(&rows).Error; err != nil {
		t.Fatal(err)
	}
	return rows
}

func TestEventQueueAgentReadRetry(t *testing.T) {
	g := deliveryDB(t)
	var hits atomic.Int32
	sink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var event Event
		if err := json.NewDecoder(r.Body).Decode(&event); err != nil || event.Type != TypeAgentOffline || event.ProjectID != 4 {
			t.Errorf("unexpected webhook %+v %v", event, err)
		}
		hits.Add(1)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer sink.Close()
	target := addHook(t, g, sink.URL, "agent.*", 4)
	addHook(t, g, sink.URL, "agent.*", 8)
	addHook(t, g, sink.URL, "task.terminal.*", 4)
	bus := NewBus()
	d := NewDispatcher(bus, DispatcherConfig{})
	c := &eventCollector{}
	defer c.subscribe(bus)()
	w := NewWatcher(bus, WatcherConfig{AgentThreshold: 24 * time.Hour})
	a := offlineFixture(t, g, w)
	var fail atomic.Bool
	fail.Store(true)
	if err := g.Callback().Query().Before("gorm:query").Register("fixture:deny-subscriptions", func(tx *gorm.DB) {
		if tx.Statement.Table == "event_subscriptions" && fail.Swap(false) {
			_ = tx.AddError(errors.New("read subscription fixture"))
		}
	}); err != nil {
		t.Fatal(err)
	}
	first := w.RunAgentOnce(t.Context())
	if fail.Load() {
		t.Fatal("subscription fault not exercised")
	}
	states, err := dao.NewEventRepository().ListPresenceStates(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if first == nil || !states[a.ID].Online || states[a.ID].Seq != 0 || len(c.types()) != 0 || len(deliveries(t, g)) != 0 {
		t.Errorf("uncommitted transition exposed err=%v state=%+v SSE=%v", first, states[a.ID], c.types())
	}
	for range 2 {
		if err := w.RunAgentOnce(t.Context()); err != nil {
			t.Fatal(err)
		}
		if err := d.RunOnce(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	rows := deliveries(t, g)
	t.Logf("recovered webhook hits=%d delivery rows=%d", hits.Load(), len(rows))
	if hits.Load() != 1 || len(c.types()) != 1 || len(rows) != 1 || rows[0].SubscriptionID != target ||
		rows[0].Status != model.EventDeliveryDelivered || rows[0].EventID != c.snapshot()[0].ID {
		t.Fatalf("lost or duplicate delivery hits=%d SSE=%v rows=%d", hits.Load(), c.types(), len(rows))
	}
}

func TestEventQueueAgentInsertRollback(t *testing.T) {
	g := deliveryDB(t)
	addHook(t, g, "http://127.0.0.1", "agent.*", 4)
	second := addHook(t, g, "http://127.0.0.1", "*", 0)
	bus := NewBus()
	NewDispatcher(bus, DispatcherConfig{})
	c := &eventCollector{}
	defer c.subscribe(bus)()
	w := NewWatcher(bus, WatcherConfig{AgentThreshold: 24 * time.Hour})
	a := offlineFixture(t, g, w)
	if err := g.Exec(fmt.Sprintf("CREATE TRIGGER fixture_stop BEFORE INSERT ON event_deliveries WHEN NEW.subscription_id=%d BEGIN SELECT RAISE(ABORT,'insert fixture'); END", second)).Error; err != nil {
		t.Fatal(err)
	}
	first := w.RunAgentOnce(t.Context())
	states, err := dao.NewEventRepository().ListPresenceStates(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if first == nil || !states[a.ID].Online || states[a.ID].Seq != 0 || len(c.types()) != 0 || len(deliveries(t, g)) != 0 {
		t.Errorf("presence and delivery must commit together err=%v state=%+v rows=%d", first, states[a.ID], len(deliveries(t, g)))
	}
	if err := g.Exec("DROP TRIGGER fixture_stop").Error; err != nil {
		t.Fatal(err)
	}
	if err := w.RunAgentOnce(t.Context()); err != nil {
		t.Fatal(err)
	}
	if rows := deliveries(t, g); len(c.types()) != 1 || len(rows) != 2 || rows[0].EventID != rows[1].EventID {
		t.Fatal("retry did not deliver once for each subscriber")
	}
}

func TestEventQueueTaskRetryAfterInsertError(t *testing.T) {
	g := deliveryDB(t)
	addHook(t, g, "http://127.0.0.1", "task.terminal.*", 4)
	addHook(t, g, "http://127.0.0.1", "*", 8)
	bus := NewBus()
	NewDispatcher(bus, DispatcherConfig{})
	c := &eventCollector{}
	defer c.subscribe(bus)()
	w := NewWatcher(bus, WatcherConfig{})
	base := time.Now().UTC().Add(-time.Hour)
	w.taskWatermark = base
	when := base.Add(time.Minute)
	rows := make([]model.OpsTask, 1001)
	for i := range rows {
		rows[i] = model.OpsTask{ProjectID: 4, Status: model.OpsTaskSuccess, FinishedAt: &when}
	}
	if err := g.CreateInBatches(rows, 24).Error; err != nil {
		t.Fatal(err)
	}
	if err := g.Exec("CREATE TRIGGER fixture_stop BEFORE INSERT ON event_deliveries WHEN (SELECT count(*) FROM event_deliveries)>=517 BEGIN SELECT RAISE(ABORT,'insert fixture'); END").Error; err != nil {
		t.Fatal(err)
	}
	first := w.RunTaskOnce(t.Context())
	n := len(deliveries(t, g))
	if first == nil || !w.taskWatermark.Equal(base) || n != 500 || len(c.types()) != n {
		t.Errorf("premature task scan advance err=%v count=%d streamed=%d", first, n, len(c.types()))
	}
	if err := g.Exec("DROP TRIGGER fixture_stop").Error; err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := w.RunTaskOnce(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	dest := deliveries(t, g)
	t.Logf("after retry task rows=%d streamed=%d", len(dest), len(c.types()))
	if len(dest) != len(rows) || len(c.types()) != len(rows) {
		t.Fatal("incomplete or duplicate delivery after retry")
	}
	want := map[string]bool{}
	for _, q := range c.snapshot() {
		want[q.ID] = true
	}
	for _, r := range dest {
		if !want[r.EventID] || r.ProjectID != 4 {
			t.Fatal("wrong subscriber or event")
		}
		delete(want, r.EventID)
	}
	if len(want) != 0 {
		t.Fatal("missing webhook rows")
	}
}

func TestEventQueueAllTerminalPages(t *testing.T) {
	g := deliveryDB(t)
	bus := NewBus()
	c := &eventCollector{}
	defer c.subscribe(bus)()
	w := NewWatcher(bus, WatcherConfig{})
	base := time.Now().UTC().Add(-time.Hour)
	w.taskWatermark = base
	when := base.Add(time.Minute)
	const n = 1001
	cmd, ops := make([]model.CommandAction, n), make([]model.OpsTask, n)
	diag, repo := make([]model.DiagnosisTask, n), make([]model.RepositoryTask, n)
	for i := range n {
		cmd[i] = model.CommandAction{CommandID: 1, AgentID: 1, BatchID: "batch", AttemptID: 3, CommandTitle: "test", AgentHostname: "node",
			ProjectID: 4, Status: model.CommandActionSuccess, UpdatedAt: when}
		ops[i] = model.OpsTask{ProjectID: 4, Status: model.OpsTaskFailed, FinishedAt: &when}
		diag[i] = model.DiagnosisTask{ProjectID: 4, AgentID: 1, Status: model.DiagnosisTaskSucceeded, UpdatedAt: when}
		repo[i] = model.RepositoryTask{ProjectID: 4, RepositoryID: 1, Status: model.TaskStatusFailed, FinishedAt: &when}
	}
	for _, data := range []any{cmd, ops, diag, repo} {
		if err := g.CreateInBatches(data, 15).Error; err != nil {
			t.Fatal(err)
		}
	}
	for range 2 {
		if err := w.RunTaskOnce(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	counts := map[string]int{}
	ids := map[string]bool{}
	wrong := 0
	for _, ev := range c.snapshot() {
		if ids[ev.ID] {
			t.Fatal("duplicate id")
		}
		ids[ev.ID] = true
		counts[ev.Type]++
		if ev.Type == TypeTerminalCommand && (ev.Data["batch_id"] != "batch" || ev.Data["attempt"] != 3 || ev.Data["title"] != "test" || ev.Data["hostname"] != "node") {
			wrong++
		}
	}
	t.Logf("terminal counts %v, wrong metadata %d", counts, wrong)
	for _, kind := range []string{TypeTerminalCommand, TypeTerminalOps, TypeTerminalDiagnosis, TypeTerminalRepository} {
		if counts[kind] != n {
			t.Errorf("%s emitted %d, want %d", kind, counts[kind], n)
		}
	}
	if wrong != 0 {
		t.Errorf("missing command metadata for %d rows", wrong)
	}
}

func TestEventQueueOneSubscriptionReadPerScan(t *testing.T) {
	g := deliveryDB(t)
	bus := NewBus()
	NewDispatcher(bus, DispatcherConfig{})
	c := &eventCollector{}
	defer c.subscribe(bus)()
	w := NewWatcher(bus, WatcherConfig{AgentThreshold: 24 * time.Hour})
	for i := range 12 {
		a := &model.Agent{AgentUUID: fmt.Sprintf("candidate-%d", i), Status: model.AgentStatusAllowed, ProjectID: 4, LastSeenAt: time.Now().UTC()}
		if err := g.Create(a).Error; err != nil {
			t.Fatal(err)
		}
	}
	if err := w.RunAgentOnce(t.Context()); err != nil {
		t.Fatal(err)
	}
	var reads atomic.Int32
	if err := g.Callback().Query().After("gorm:query").Register("fixture:count-subscriptions", func(tx *gorm.DB) {
		if tx.Statement.Table == "event_subscriptions" {
			reads.Add(1)
		}
	}); err != nil {
		t.Fatal(err)
	}
	update := func(stamp time.Time) {
		if err := g.Model(&model.Agent{}).Where("project_id=?", 4).Update("last_seen_at", stamp).Error; err != nil {
			t.Fatal(err)
		}
		if err := w.RunAgentOnce(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	update(time.Now().UTC().Add(-48 * time.Hour))
	if reads.Load() != 1 || len(c.types()) != 12 || len(deliveries(t, g)) != 0 {
		t.Errorf("12 changes, no recipients: %d reads", reads.Load())
	}
	addHook(t, g, "http://127.0.0.1", "agent.*", 4)
	update(time.Now().UTC())
	if reads.Load() != 2 || len(c.types()) != 24 || len(deliveries(t, g)) != 12 {
		t.Errorf("new subscriber not observed on next scan, reads=%d", reads.Load())
	}
}

func TestEventQueueTwoReplicasOneWebhook(t *testing.T) {
	g := deliveryDB(t)
	addHook(t, g, "http://127.0.0.1", "agent.*", 4)
	b1, b2 := NewBus(), NewBus()
	NewDispatcher(b1, DispatcherConfig{})
	NewDispatcher(b2, DispatcherConfig{})
	c1, c2 := &eventCollector{}, &eventCollector{}
	defer c1.subscribe(b1)()
	defer c2.subscribe(b2)()
	w1, w2 := NewWatcher(b1, WatcherConfig{AgentThreshold: 24 * time.Hour}), NewWatcher(b2, WatcherConfig{AgentThreshold: 24 * time.Hour})
	offlineFixture(t, g, w1, w2)
	var group sync.WaitGroup
	for _, w := range []*Watcher{w1, w2} {
		group.Add(1)
		go func() {
			defer group.Done()
			if err := w.RunAgentOnce(t.Context()); err != nil {
				t.Error(err)
			}
		}()
	}
	group.Wait()
	if len(deliveries(t, g)) != 1 || len(c1.types()) != 1 || len(c2.types()) != 1 || c1.snapshot()[0].ID != c2.snapshot()[0].ID {
		t.Fatal("replica delivery or local event mismatch")
	}
}

func TestEventQueueFirstPageAtomicAcrossBatches(t *testing.T) {
	g := deliveryDB(t)
	for range 83 {
		addHook(t, g, "http://127.0.0.1", "task.terminal.*", 4)
	}
	bus := NewBus()
	NewDispatcher(bus, DispatcherConfig{})
	c := &eventCollector{}
	defer c.subscribe(bus)()
	w := NewWatcher(bus, WatcherConfig{})
	base := time.Now().UTC().Add(-time.Hour)
	w.taskWatermark = base
	when := base.Add(time.Minute)
	row := model.OpsTask{ProjectID: 4, Status: model.OpsTaskSuccess, FinishedAt: &when}
	if err := g.Create(&row).Error; err != nil {
		t.Fatal(err)
	}
	if err := g.Exec("CREATE TRIGGER fixture_stop BEFORE INSERT ON event_deliveries WHEN (SELECT count(*) FROM event_deliveries)>=71 BEGIN SELECT RAISE(ABORT,'insert fixture'); END").Error; err != nil {
		t.Fatal(err)
	}
	if err := w.RunTaskOnce(t.Context()); err == nil || !w.taskWatermark.Equal(base) || len(deliveries(t, g)) != 0 || w.emitted.size() != 0 || len(c.types()) != 0 {
		t.Fatal("partial first page became visible")
	}
	if err := g.Exec("DROP TRIGGER fixture_stop").Error; err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := w.RunTaskOnce(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	rows := deliveries(t, g)
	if len(rows) != 83 || len(c.types()) != 1 {
		t.Fatalf("rows=%d stream=%d", len(rows), len(c.types()))
	}
	subs := map[uint64]bool{}
	for _, r := range rows {
		if subs[r.SubscriptionID] || r.EventID != c.snapshot()[0].ID {
			t.Fatal("mismatched subscription or event")
		}
		subs[r.SubscriptionID] = true
	}
}

func TestEventQueueRechecksFilterBeforeDelivery(t *testing.T) {
	g := deliveryDB(t)
	var hits atomic.Int32
	sink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer sink.Close()
	a := addHook(t, g, sink.URL, "agent.*", 4)
	b := addHook(t, g, sink.URL, "*", 0)
	stillMatches := addHook(t, g, sink.URL, "*", 0)
	bus := NewBus()
	d := NewDispatcher(bus, DispatcherConfig{})
	w := NewWatcher(bus, WatcherConfig{AgentThreshold: 24 * time.Hour})
	offlineFixture(t, g, w)
	if err := w.RunAgentOnce(t.Context()); err != nil {
		t.Fatal(err)
	}
	if rows := deliveries(t, g); len(rows) != 3 {
		t.Fatalf("expected 3 queued, got %d", len(rows))
	}
	if err := g.Model(&model.EventSubscription{}).Where("id=?", a).Update("project_id", 9).Error; err != nil {
		t.Fatal(err)
	}
	if err := g.Model(&model.EventSubscription{}).Where("id=?", b).Update("event_types", "agent.online").Error; err != nil {
		t.Fatal(err)
	}
	if err := d.RunOnce(t.Context()); err != nil {
		t.Fatal(err)
	}
	if hits.Load() != 1 {
		t.Fatalf("only one hook still matches, got %d sends", hits.Load())
	}
	for _, row := range deliveries(t, g) {
		if row.SubscriptionID == stillMatches {
			if row.Status != model.EventDeliveryDelivered {
				t.Fatal("matching filter did not receive delivery")
			}
		} else if row.Status != model.EventDeliveryDead || row.LastStatus != 0 || row.LastError != "subscription filter changed" {
			t.Fatal("changed subscription should stop before HTTP")
		}
	}
}
