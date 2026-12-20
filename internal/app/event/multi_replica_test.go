package event

import (
	"context"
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

// newEventFileTestEnv 用临时文件 SQLite（WAL + busy_timeout + immediate 事务）
// 模拟生产多连接/多进程并发，避免 :memory: shared-cache 的库级表锁假象。
func newEventFileTestEnv(t *testing.T) {
	t.Helper()
	if err := db.Init(&conf.DatabaseConfig{Driver: "sqlite", DBName: filepath.Join(t.TempDir(), "event.db")}); err != nil {
		t.Fatalf("init file db: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.AutoMigrate(); err != nil {
		t.Fatalf("auto migrate file db: %v", err)
	}
}

// TestDispatcherClaimPreventsDuplicateDelivery 双副本同时跑 RunOnce：
// 同一批到期待投递行只能被一个副本抢占并 POST，另一副本不得重复投递。
func TestDispatcherClaimPreventsDuplicateDelivery(t *testing.T) {
	newEventFileTestEnv(t)
	var hits int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
		time.Sleep(20 * time.Millisecond)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	repo := dao.NewEventRepository()
	sub := &model.EventSubscription{
		Name: "qa-claim", URL: srv.URL, Secret: "s3cr3t",
		EventTypes: "*", Enabled: true,
	}
	if err := repo.CreateSubscription(context.Background(), sub); err != nil {
		t.Fatalf("create subscription: %v", err)
	}
	bus1 := NewBus()
	d1 := NewDispatcher(bus1, DispatcherConfig{WebhookTimeout: 2 * time.Second})
	d2 := NewDispatcher(NewBus(), DispatcherConfig{WebhookTimeout: 2 * time.Second})
	for i := 0; i < 10; i++ {
		bus1.Publish(Event{
			ID: "evt-claim-" + itoa(uint64(i+1)), Type: TypeAgentOnline,
			Time: time.Now().UTC(), Data: map[string]any{"n": i},
		})
	}
	var wg sync.WaitGroup
	start := make(chan struct{})
	errs := make(chan error, 2)
	for _, d := range []*Dispatcher{d1, d2} {
		wg.Add(1)
		go func(disp *Dispatcher) {
			defer wg.Done()
			<-start
			errs <- disp.RunOnce(context.Background())
		}(d)
	}
	close(start)
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("RunOnce: %v", err)
		}
	}
	if got := atomic.LoadInt32(&hits); got != 10 {
		t.Fatalf("webhook hits = %d, want 10 (each delivery claimed exactly once)", got)
	}
	rows, _, err := repo.ListDeliveries(context.Background(), 1, 50, "", "")
	if err != nil || len(rows) != 10 {
		t.Fatalf("deliveries = %d err=%v", len(rows), err)
	}
	for _, row := range rows {
		if row.Status != model.EventDeliveryDelivered || row.Attempts != 1 || row.LastStatus != 200 {
			t.Fatalf("delivery %s status=%s attempts=%d last_status=%d",
				row.EventID, row.Status, row.Attempts, row.LastStatus)
		}
	}
}

// TestWatcherPresenceEventIDsDeterministicAcrossReplicas 两个副本各自运行
// watcher 检测到同一次在线/离线迁移时，必须生成同一个确定性 event_id，
// 避免重复事件与重复 Webhook 投递；同时各自本地总线仍收到事件（SSE 可用）。
func TestWatcherPresenceEventIDsDeterministicAcrossReplicas(t *testing.T) {
	newEventFileTestEnv(t)
	ctx := context.Background()
	now := time.Now().UTC()
	agent := &model.Agent{
		AgentUUID: "uuid-presence-1", ProjectID: 5, Hostname: "node-presence",
		IP: "10.1.1.2", Status: model.AgentStatusAllowed, AgentInstalled: true,
		RegisteredAt: now, LastSeenAt: now.Add(-10 * time.Minute),
	}
	if err := dao.NewAgentRepository().Create(ctx, agent); err != nil {
		t.Fatalf("create agent: %v", err)
	}
	bus1, bus2 := NewBus(), NewBus()
	c1, c2 := &eventCollector{}, &eventCollector{}
	defer c1.subscribe(bus1)()
	defer c2.subscribe(bus2)()
	w1 := NewWatcher(bus1, WatcherConfig{AgentThreshold: time.Minute, AgentInterval: time.Hour})
	w2 := NewWatcher(bus2, WatcherConfig{AgentThreshold: time.Minute, AgentInterval: time.Hour})

	// 首轮播种：不发事件。
	if err := w1.RunAgentOnce(ctx); err != nil {
		t.Fatalf("seed w1: %v", err)
	}
	if err := w2.RunAgentOnce(ctx); err != nil {
		t.Fatalf("seed w2: %v", err)
	}
	if len(c1.types()) != 0 || len(c2.types()) != 0 {
		t.Fatalf("seed emitted events: %v / %v", c1.types(), c2.types())
	}

	// 节点上线：两个副本各自检测到同一迁移。
	onlineAt := time.Now().UTC()
	if err := dao.NewAgentRepository().UpdateFields(ctx, agent.ID, map[string]any{"last_seen_at": onlineAt}); err != nil {
		t.Fatalf("update online: %v", err)
	}
	if err := w1.RunAgentOnce(ctx); err != nil {
		t.Fatalf("w1 online: %v", err)
	}
	if err := w2.RunAgentOnce(ctx); err != nil {
		t.Fatalf("w2 online: %v", err)
	}
	c1.mu.Lock()
	evs1 := append([]Event(nil), c1.events...)
	c1.events = nil
	c1.mu.Unlock()
	c2.mu.Lock()
	evs2 := append([]Event(nil), c2.events...)
	c2.events = nil
	c2.mu.Unlock()
	if len(evs1) != 1 || len(evs2) != 1 || evs1[0].Type != TypeAgentOnline || evs2[0].Type != TypeAgentOnline {
		t.Fatalf("online events = %+v / %+v", evs1, evs2)
	}
	if evs1[0].ID == "" || evs1[0].ID != evs2[0].ID {
		t.Fatalf("online event IDs differ across replicas: %q vs %q", evs1[0].ID, evs2[0].ID)
	}

	// 节点离线：两个副本同样必须得到同一 event_id。
	if err := dao.NewAgentRepository().UpdateFields(ctx, agent.ID, map[string]any{
		"last_seen_at": now.Add(-10 * time.Minute),
	}); err != nil {
		t.Fatalf("update offline: %v", err)
	}
	if err := w1.RunAgentOnce(ctx); err != nil {
		t.Fatalf("w1 offline: %v", err)
	}
	if err := w2.RunAgentOnce(ctx); err != nil {
		t.Fatalf("w2 offline: %v", err)
	}
	c1.mu.Lock()
	evs1 = append([]Event(nil), c1.events...)
	c1.mu.Unlock()
	c2.mu.Lock()
	evs2 = append([]Event(nil), c2.events...)
	c2.mu.Unlock()
	if len(evs1) != 1 || len(evs2) != 1 || evs1[0].Type != TypeAgentOffline || evs2[0].Type != TypeAgentOffline {
		t.Fatalf("offline events = %+v / %+v", evs1, evs2)
	}
	if evs1[0].ID == "" || evs1[0].ID != evs2[0].ID {
		t.Fatalf("offline event IDs differ across replicas: %q vs %q", evs1[0].ID, evs2[0].ID)
	}
}

// TestWatcherNewAgentAfterSeedHandlesOfflineTransition 回归：播种后新节点加入
// 时若未建持久化行，旧实现会在其离线迁移时 First 报 record not found 并让
// 整个 watcher 每轮中断；修复后新节点首次出现只建基线，离线可正常发事件。
func TestWatcherNewAgentAfterSeedHandlesOfflineTransition(t *testing.T) {
	newEventFileTestEnv(t)
	ctx := context.Background()
	now := time.Now().UTC()
	seed := &model.Agent{
		AgentUUID: "uuid-seed", ProjectID: 5, Hostname: "node-seed",
		IP: "10.1.1.10", Status: model.AgentStatusAllowed, AgentInstalled: true,
		RegisteredAt: now, LastSeenAt: now,
	}
	if err := dao.NewAgentRepository().Create(ctx, seed); err != nil {
		t.Fatalf("create seed agent: %v", err)
	}
	bus := NewBus()
	w := NewWatcher(bus, WatcherConfig{AgentThreshold: time.Minute, AgentInterval: time.Hour})
	collector := &eventCollector{}
	defer collector.subscribe(bus)()
	if err := w.RunAgentOnce(ctx); err != nil {
		t.Fatalf("initial scan: %v", err)
	}

	// 播种完成后新注册的节点首次出现：不得报错、不得补发历史事件。
	added := &model.Agent{
		AgentUUID: "uuid-added", ProjectID: 7, Hostname: "node-added",
		IP: "10.1.1.11", Status: model.AgentStatusAllowed, AgentInstalled: true,
		RegisteredAt: now, LastSeenAt: now,
	}
	if err := dao.NewAgentRepository().Create(ctx, added); err != nil {
		t.Fatalf("create new agent: %v", err)
	}
	if err := w.RunAgentOnce(ctx); err != nil {
		t.Fatalf("scan new agent: %v", err)
	}
	if got := collector.types(); len(got) != 0 {
		t.Fatalf("新节点首次观察不应发事件: %v", got)
	}

	// 新节点离线：应正常记录离线迁移并发布事件（旧实现此处返回 record not found）。
	if err := dao.NewAgentRepository().UpdateFields(ctx, added.ID, map[string]any{
		"last_seen_at": now.Add(-10 * time.Minute),
	}); err != nil {
		t.Fatalf("backdate new agent: %v", err)
	}
	if err := w.RunAgentOnce(ctx); err != nil {
		t.Fatalf("offline transition for new agent: %v", err)
	}
	if got := collector.types(); len(got) != 1 || got[0] != TypeAgentOffline {
		t.Fatalf("events = %v, want [%s]", got, TypeAgentOffline)
	}
	states, err := dao.NewEventRepository().ListPresenceStates(ctx)
	if err != nil {
		t.Fatalf("list presence states: %v", err)
	}
	st, ok := states[added.ID]
	if !ok || st.Online || st.Seq != 1 {
		t.Fatalf("presence state = %+v ok=%v, want offline seq=1", st, ok)
	}
}

// TestPresenceTransitionCASRejectsStaleReplica 回归：陈旧副本持旧快照在两次
// 迁移后尝试回写，必须被 (online, seq) CAS 拒绝，不能把状态复活或推进 seq。
func TestPresenceTransitionCASRejectsStaleReplica(t *testing.T) {
	newEventFileTestEnv(t)
	ctx := context.Background()
	repo := dao.NewEventRepository()
	now := time.Now().UTC()
	observed := dao.AgentPresence{ID: 42, LastSeenAt: now}
	if err := dao.NewAgentRepository().Create(ctx, &model.Agent{
		ID: observed.ID, AgentUUID: "agent-cas", LastSeenAt: now, RegisteredAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.EnsurePresenceState(ctx, 42, false, now); err != nil {
		t.Fatalf("ensure state: %v", err)
	}

	stale := observed
	stale.LastSeenAt = now.Add(-time.Minute)
	if seq, cur, applied, err := repo.RecordPresenceTransition(ctx, stale, false, 0, true, now); err != nil || applied || cur || seq != 0 {
		t.Fatalf("stale heartbeat advanced state: %d/%v/%v err=%v", seq, cur, applied, err)
	}

	// 副本 1：offline(seq0) → online(seq1)。
	seq, cur, applied, err := repo.RecordPresenceTransition(ctx, observed, false, 0, true, now)
	if err != nil || !applied || !cur || seq != 1 {
		t.Fatalf("transition 1 = seq=%d cur=%v applied=%v err=%v, want 1/true/true", seq, cur, applied, err)
	}
	// 副本 2 持同一旧快照处理同一次迁移：CAS 失败但能识别为同一迁移（seq=1）。
	seq, cur, applied, err = repo.RecordPresenceTransition(ctx, observed, false, 0, true, now)
	if err != nil || applied || !cur || seq != 1 {
		t.Fatalf("same transition race = seq=%d cur=%v applied=%v err=%v, want 1/true/false", seq, cur, applied, err)
	}
	// 副本 1 继续：online(seq1) → offline(seq2) → online(seq3)。
	if _, _, ok, err := repo.RecordPresenceTransition(ctx, observed, true, 1, false, now); err != nil || !ok {
		t.Fatalf("transition 2 failed: ok=%v err=%v", ok, err)
	}
	seq, cur, applied, err = repo.RecordPresenceTransition(ctx, observed, false, 2, true, now)
	if err != nil || !applied || !cur || seq != 3 {
		t.Fatalf("transition 3 = seq=%d cur=%v applied=%v err=%v, want 3/true/true", seq, cur, applied, err)
	}
	// 陈旧副本仍持 (online=true, seq=1) 尝试写 offline：seq 不匹配必须被拒。
	seq, cur, applied, err = repo.RecordPresenceTransition(ctx, observed, true, 1, false, now)
	if err != nil || applied || !cur || seq != 3 {
		t.Fatalf("stale CAS = seq=%d cur=%v applied=%v err=%v, want 3/true/false", seq, cur, applied, err)
	}
	states, err := repo.ListPresenceStates(ctx)
	if err != nil {
		t.Fatalf("list states: %v", err)
	}
	if st := states[42]; st == nil || !st.Online || st.Seq != 3 {
		t.Fatalf("persisted state after stale CAS = %+v, want online seq=3", st)
	}
}

// TestDispatcherClaimLeaseTakeover 回归：租约内其他副本不可重复抢占，
// 持有者崩溃后租约到期允许接管重试（at-least-once）。
func TestDispatcherClaimLeaseTakeover(t *testing.T) {
	newEventFileTestEnv(t)
	ctx := context.Background()
	repo := dao.NewEventRepository()
	sub := &model.EventSubscription{
		Name: "lease", URL: "http://127.0.0.1:1/x", Secret: "x",
		EventTypes: "*", Enabled: true,
	}
	if err := repo.CreateSubscription(ctx, sub); err != nil {
		t.Fatalf("create sub: %v", err)
	}
	bus := NewBus()
	NewDispatcher(bus, DispatcherConfig{WebhookTimeout: 2 * time.Second})
	bus.Publish(Event{ID: "evt-lease", Type: TypeAgentOnline, Time: time.Now().UTC()})
	rows, _, err := repo.ListDeliveries(ctx, 1, 10, "", "")
	if err != nil || len(rows) != 1 {
		t.Fatalf("deliveries = %d err=%v", len(rows), err)
	}
	now := time.Now()
	claimed, err := repo.ClaimDelivery(ctx, rows[0].ID, now, 30*time.Second)
	if err != nil || !claimed {
		t.Fatalf("first claim = %v err=%v", claimed, err)
	}
	claimed, err = repo.ClaimDelivery(ctx, rows[0].ID, now, 30*time.Second)
	if err != nil || claimed {
		t.Fatalf("claim within lease = %v err=%v, want false", claimed, err)
	}
	claimed, err = repo.ClaimDelivery(ctx, rows[0].ID, now.Add(31*time.Second), 30*time.Second)
	if err != nil || !claimed {
		t.Fatalf("claim after lease expiry = %v err=%v, want true", claimed, err)
	}
}

// TestDispatcherConcurrentReplicaEnqueueSameEvent 回归：两副本同时为同一
// 确定性事件投递入队时，唯一键幂等只落一行；并发 RunOnce 只 POST 一次。
func TestDispatcherConcurrentReplicaEnqueueSameEvent(t *testing.T) {
	newEventFileTestEnv(t)
	var hits int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
		time.Sleep(15 * time.Millisecond)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	repo := dao.NewEventRepository()
	sub := &model.EventSubscription{
		Name: "same-event", URL: srv.URL, Secret: "s3cr3t",
		EventTypes: "*", Enabled: true,
	}
	if err := repo.CreateSubscription(context.Background(), sub); err != nil {
		t.Fatalf("create sub: %v", err)
	}
	bus1, bus2 := NewBus(), NewBus()
	d1 := NewDispatcher(bus1, DispatcherConfig{WebhookTimeout: 2 * time.Second})
	d2 := NewDispatcher(bus2, DispatcherConfig{WebhookTimeout: 2 * time.Second})
	ev := Event{
		ID:   ContentEventID(TypeAgentOnline, "agent:99", "online", uint64(7)),
		Type: TypeAgentOnline, Time: time.Now().UTC(),
	}
	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); bus1.Publish(ev) }()
	go func() { defer wg.Done(); bus2.Publish(ev) }()
	wg.Wait()
	rows, _, err := repo.ListDeliveries(context.Background(), 1, 10, "", "")
	if err != nil || len(rows) != 1 {
		t.Fatalf("deliveries after dual enqueue = %d err=%v, want 1", len(rows), err)
	}
	wg.Add(2)
	go func() { defer wg.Done(); _ = d1.RunOnce(context.Background()) }()
	go func() { defer wg.Done(); _ = d2.RunOnce(context.Background()) }()
	wg.Wait()
	if got := atomic.LoadInt32(&hits); got != 1 {
		t.Fatalf("webhook hits = %d, want 1", got)
	}
	row, err := repo.GetDelivery(context.Background(), rows[0].ID)
	if err != nil || row.Status != model.EventDeliveryDelivered || row.Attempts != 1 {
		t.Fatalf("delivery = %+v err=%v", row, err)
	}
}

// TestWatcherConcurrentReplicasPreserveSeqAndEventIDs 三副本并发巡检：每轮
// 状态迁移只推进一个 seq，三副本发布同一确定性 event_id，持久化状态收敛。
func TestWatcherConcurrentReplicasPreserveSeqAndEventIDs(t *testing.T) {
	newEventFileTestEnv(t)
	ctx := context.Background()
	now := time.Now().UTC()
	agent := &model.Agent{
		AgentUUID: "uuid-concurrent", ProjectID: 3, Hostname: "node-concurrent",
		IP: "10.1.1.20", Status: model.AgentStatusAllowed, AgentInstalled: true,
		RegisteredAt: now, LastSeenAt: now,
	}
	if err := dao.NewAgentRepository().Create(ctx, agent); err != nil {
		t.Fatalf("create agent: %v", err)
	}
	const replicas = 3
	watchers := make([]*Watcher, replicas)
	collectors := make([]*eventCollector, replicas)
	for i := 0; i < replicas; i++ {
		bus := NewBus()
		watchers[i] = NewWatcher(bus, WatcherConfig{AgentThreshold: time.Minute, AgentInterval: time.Hour})
		collectors[i] = &eventCollector{}
		defer collectors[i].subscribe(bus)()
	}
	runAll := func() []error {
		errs := make([]error, replicas)
		var wg sync.WaitGroup
		start := make(chan struct{})
		for i := 0; i < replicas; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				<-start
				errs[idx] = watchers[idx].RunAgentOnce(ctx)
			}(i)
		}
		close(start)
		wg.Wait()
		return errs
	}
	drain := func() [][]Event {
		out := make([][]Event, replicas)
		for i := 0; i < replicas; i++ {
			c := collectors[i]
			c.mu.Lock()
			out[i] = append([]Event(nil), c.events...)
			c.events = nil
			c.mu.Unlock()
		}
		return out
	}

	// 并发首扫：只建基线，不得重放/重复建行。
	for i, err := range runAll() {
		if err != nil {
			t.Fatalf("seed replica %d: %v", i, err)
		}
	}
	for i, evs := range drain() {
		if len(evs) != 0 {
			t.Fatalf("seed replica %d emitted events: %+v", i, evs)
		}
	}

	// 连续 4 次迁移：三副本并发巡检，每轮 seq 恰 +1，事件 ID 完全一致。
	transitions := []bool{false, true, false, true}
	for cycle, online := range transitions {
		seen := time.Now().UTC()
		if !online {
			seen = now.Add(-10 * time.Minute)
		}
		if err := dao.NewAgentRepository().UpdateFields(ctx, agent.ID, map[string]any{
			"last_seen_at": seen,
		}); err != nil {
			t.Fatalf("update last_seen cycle %d: %v", cycle, err)
		}
		for i, err := range runAll() {
			if err != nil {
				t.Fatalf("cycle %d replica %d: %v", cycle, i, err)
			}
		}
		wantType := TypeAgentOffline
		if online {
			wantType = TypeAgentOnline
		}
		wantID := ""
		for i, evs := range drain() {
			if len(evs) != 1 || evs[0].Type != wantType || evs[0].ID == "" {
				t.Fatalf("cycle %d replica %d events = %+v, want one %s", cycle, i, evs, wantType)
			}
			if wantID == "" {
				wantID = evs[0].ID
			} else if evs[0].ID != wantID {
				t.Fatalf("cycle %d replica %d event_id=%s, want same as %s", cycle, i, evs[0].ID, wantID)
			}
		}
		states, err := dao.NewEventRepository().ListPresenceStates(ctx)
		if err != nil {
			t.Fatalf("list states: %v", err)
		}
		st := states[agent.ID]
		if st == nil || st.Online != online || st.Seq != uint64(cycle+1) {
			t.Fatalf("cycle %d persisted state = %+v, want online=%v seq=%d", cycle, st, online, cycle+1)
		}
	}
}

func TestWatcherDoesNotOverwriteNewHeartbeat(t *testing.T) {
	newEventFileTestEnv(t)
	ctx := context.Background()
	now := time.Now().UTC()
	agent := &model.Agent{AgentUUID: "interleaved", ProjectID: 1, Hostname: "sample", IP: "192.0.2.1", Status: model.AgentStatusAllowed, AgentInstalled: true, RegisteredAt: now, LastSeenAt: now.Add(-10 * time.Minute)}
	if e := dao.NewAgentRepository().Create(ctx, agent); e != nil {
		t.Fatal(e)
	}
	bus1, bus2 := NewBus(), NewBus()
	c1, c2 := &eventCollector{}, &eventCollector{}
	defer c1.subscribe(bus1)()
	defer c2.subscribe(bus2)()
	w1 := NewWatcher(bus1, WatcherConfig{AgentThreshold: time.Minute, AgentInterval: time.Hour})
	w2 := NewWatcher(bus2, WatcherConfig{AgentThreshold: time.Minute, AgentInterval: time.Hour})
	if e := w1.RunAgentOnce(ctx); e != nil {
		t.Fatal(e)
	}
	if e := w2.RunAgentOnce(ctx); e != nil {
		t.Fatal(e)
	}
	// Pause A after its first read. A new heartbeat and a full pass on B occur before A continues.
	did := false
	e := db.GetDB().Callback().Query().After("gorm:query").Register("interleave_heartbeat", func(tx *gorm.DB) {
		if _, ok := tx.Statement.Dest.(*[]dao.AgentPresence); !ok || did {
			return
		}
		did = true
		if e := dao.NewAgentRepository().UpdateFields(ctx, agent.ID, map[string]any{"last_seen_at": time.Now().UTC()}); e != nil {
			t.Fatal(e)
		}
		if e := w2.RunAgentOnce(ctx); e != nil {
			t.Fatal(e)
		}
	})
	if e != nil {
		t.Fatal(e)
	}
	if e := w1.RunAgentOnce(ctx); e != nil {
		t.Fatal(e)
	}
	if !did {
		t.Fatal("interleave not exercised")
	}
	states, e := dao.NewEventRepository().ListPresenceStates(ctx)
	if e != nil {
		t.Fatal(e)
	}
	stale := !states[agent.ID].Online || states[agent.ID].Seq != 1
	if e := w2.RunAgentOnce(ctx); e != nil {
		t.Fatal(e)
	}
	if stale || len(c2.types()) != 1 || c2.types()[0] != TypeAgentOnline {
		t.Errorf("single real heartbeat, delayed A persisted offline; events A=%v B=%v", c1.types(), c2.types())
	}
}
