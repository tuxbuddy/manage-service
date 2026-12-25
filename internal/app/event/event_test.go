package event

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tuxbuddy/manage-service/internal/conf"
	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
	"gorm.io/gorm"
)

func ptrTime(t time.Time) *time.Time { return &t }

// newEventTestEnv 内存 SQLite + 事件表迁移（订阅/投递/watcher 查询都落库）。
func newEventTestEnv(t *testing.T) {
	t.Helper()
	if err := db.Init(&conf.DatabaseConfig{Driver: "sqlite", DBName: ":memory:"}); err != nil {
		t.Fatalf("init db: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.AutoMigrate(); err != nil {
		t.Fatalf("auto migrate: %v", err)
	}
}

// TestMatchEventTypeAndSubscription 过滤语义：通配与精确匹配 + 项目作用域。
func TestMatchEventTypeAndSubscription(t *testing.T) {
	cases := []struct {
		pattern, typ string
		want         bool
	}{
		{"*", "agent.online", true},
		{"agent.*", "agent.online", true},
		{"agent.*", "task.terminal.command", false},
		{"task.terminal.*", "task.terminal.repository", true},
		{"agent.online", "agent.online", true},
		{"agent.online", "agent.offline", false},
		{"", "agent.online", false},
	}
	for _, tc := range cases {
		if got := MatchEventType(tc.pattern, tc.typ); got != tc.want {
			t.Errorf("MatchEventType(%q, %q) = %v, want %v", tc.pattern, tc.typ, got, tc.want)
		}
	}
	// 项目作用域：订阅限定项目时只收同项目事件；0 = 全部。
	ev := Event{Type: "agent.online", ProjectID: 7}
	if !MatchSubscription("agent.*", 0, ev) {
		t.Error("全局订阅应命中")
	}
	if !MatchSubscription("agent.*", 7, ev) {
		t.Error("同项目订阅应命中")
	}
	if MatchSubscription("agent.*", 8, ev) {
		t.Error("异项目订阅不应命中")
	}
	if MatchSubscription("task.*", 0, ev) {
		t.Error("类型不匹配不应命中")
	}
}

// TestSignature HMAC 签名与重放窗口（issue #18 判据 2）。
func TestSignature(t *testing.T) {
	secret := "sub-secret"
	body := []byte(`{"event_id":"abc","type":"agent.online"}`)
	ts := time.Now().Unix()

	sig := Sign(secret, ts, body)
	if !strings.HasPrefix(sig, "sha256=") {
		t.Fatalf("signature = %q, want sha256= 前缀", sig)
	}
	if !VerifySignature(secret, ts, body, sig, time.Time{}) {
		t.Fatal("合法签名应通过")
	}
	// 篡改 body / 换 secret / 换时间戳 任一即失败。
	if VerifySignature(secret, ts, append(body, ' '), sig, time.Time{}) {
		t.Error("篡改 body 应失败")
	}
	if VerifySignature("other", ts, body, sig, time.Time{}) {
		t.Error("错误 secret 应失败")
	}
	if VerifySignature(secret, ts-SignatureWindowSec-1, body, sig, time.Time{}) {
		t.Error("超重放窗口的时间戳应失败")
	}
	if VerifySignature(secret, ts+SignatureWindowSec+1, body, sig, time.Time{}) {
		t.Error("未来时间戳超窗应失败")
	}
}

// collectEvents 订阅总线收集事件（测试断言用）。
type eventCollector struct {
	mu     sync.Mutex
	events []Event
}

func (c *eventCollector) subscribe(bus *Bus) func() {
	_, cancel := bus.Subscribe(func(ev Event) {
		c.mu.Lock()
		c.events = append(c.events, ev)
		c.mu.Unlock()
	})
	return cancel
}

func (c *eventCollector) types() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]string, 0, len(c.events))
	for _, ev := range c.events {
		out = append(out, ev.Type)
	}
	return out
}

// TestDispatcherRetryBackoffAndIdempotency 重试/退避/幂等（issue #18 判据 2/3）：
// 前两次 500 → 指数退避重排；第三次 2xx → delivered；同 event_id 重放不产生
// 第二条投递行；签名在接收端可验证。
func TestDispatcherRetryBackoffAndIdempotency(t *testing.T) {
	newEventTestEnv(t)

	var mu sync.Mutex
	var gotSignatures []string
	var gotTimestamps []int64
	var gotBodies []string
	attempt := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		attempt++
		n := attempt
		gotSignatures = append(gotSignatures, r.Header.Get(HeaderEventSignature))
		ts := r.Header.Get(HeaderEventTimestamp)
		tsInt, _ := strconv.ParseInt(ts, 10, 64)
		gotTimestamps = append(gotTimestamps, tsInt)
		payload, _ := io.ReadAll(r.Body)
		gotBodies = append(gotBodies, string(payload))
		mu.Unlock()
		if n < 3 {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	repo := dao.NewEventRepository()
	sub := &model.EventSubscription{
		Name: "fuxi", URL: srv.URL, Secret: "s3cr3t",
		EventTypes: "*", Enabled: true,
	}
	if err := repo.CreateSubscription(context.Background(), sub); err != nil {
		t.Fatalf("create subscription: %v", err)
	}

	bus := NewBus()
	dispatcher := NewDispatcher(bus, DispatcherConfig{
		MaxAttempts: 5, RetryBase: 30 * time.Millisecond, WebhookTimeout: 2 * time.Second,
	})

	ev := Event{ID: "evt-1", Type: TypeAgentOnline, ProjectID: 3,
		Time: time.Now().UTC(), Data: map[string]any{"agent_id": 1}}
	bus.Publish(ev)

	// 幂等：同 event_id 重放不产生第二条投递行。
	bus.Publish(ev)
	rows, _, err := repo.ListDeliveries(context.Background(), 1, 10, "", "")
	if err != nil {
		t.Fatalf("list deliveries: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("投递行数 = %d, want 1（event_id 幂等）", len(rows))
	}
	row := rows[0]
	if row.Status != model.EventDeliveryPending || row.Attempts != 0 {
		t.Fatalf("初始行 = status %s attempts %d", row.Status, row.Attempts)
	}

	// 第一次：失败 → attempts=1 且退避到未来。
	if err := dispatcher.RunOnce(context.Background()); err != nil {
		t.Fatalf("run once #1: %v", err)
	}
	row, _ = repo.GetDelivery(context.Background(), row.ID)
	if row.Attempts != 1 || row.Status != model.EventDeliveryPending {
		t.Fatalf("after #1: attempts=%d status=%s", row.Attempts, row.Status)
	}
	if !row.NextAttemptAt.After(time.Now()) {
		t.Fatalf("退避未生效: next_attempt=%v", row.NextAttemptAt)
	}
	if row.LastStatus != 500 || !strings.Contains(row.LastError, "500") {
		t.Fatalf("last_status=%d last_error=%q, want 500 记录", row.LastStatus, row.LastError)
	}

	// 手动把退避拨到现在（测试不等真实退避）→ 第二次仍失败。
	forceDue(t, row.ID)
	if err := dispatcher.RunOnce(context.Background()); err != nil {
		t.Fatalf("run once #2: %v", err)
	}
	row, _ = repo.GetDelivery(context.Background(), row.ID)
	if row.Attempts != 2 || row.Status != model.EventDeliveryPending {
		t.Fatalf("after #2: attempts=%d status=%s", row.Attempts, row.Status)
	}

	// 第三次成功 → delivered。
	forceDue(t, row.ID)
	if err := dispatcher.RunOnce(context.Background()); err != nil {
		t.Fatalf("run once #3: %v", err)
	}
	row, _ = repo.GetDelivery(context.Background(), row.ID)
	if row.Status != model.EventDeliveryDelivered || row.Attempts != 3 {
		t.Fatalf("after #3: status=%s attempts=%d", row.Status, row.Attempts)
	}
	if row.DeliveredAt == nil {
		t.Fatal("delivered_at 应落库")
	}

	// 接收端拿到的签名可验证（用订阅 secret 与收到的 body/timestamp）。
	mu.Lock()
	defer mu.Unlock()
	if len(gotBodies) != 3 {
		t.Fatalf("服务端收到 %d 次请求, want 3", len(gotBodies))
	}
	body := []byte(gotBodies[2])
	if !VerifySignature("s3cr3t", gotTimestamps[2], body, gotSignatures[2], time.Time{}) {
		t.Fatal("接收端按契约应能验证签名")
	}
	if !strings.Contains(string(body), `"event_id":"evt-1"`) {
		t.Fatalf("请求体 = %s", body)
	}
}

// TestDispatcherDeadAfterMaxAttempts 重试耗尽置 dead（判据 4：失败可观测）。
func TestDispatcherDeadAfterMaxAttempts(t *testing.T) {
	newEventTestEnv(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer srv.Close()

	repo := dao.NewEventRepository()
	sub := &model.EventSubscription{Name: "dead", URL: srv.URL, Secret: "x",
		EventTypes: "*", Enabled: true}
	if err := repo.CreateSubscription(context.Background(), sub); err != nil {
		t.Fatalf("create sub: %v", err)
	}
	bus := NewBus()
	dispatcher := NewDispatcher(bus, DispatcherConfig{
		MaxAttempts: 2, RetryBase: time.Millisecond, WebhookTimeout: 2 * time.Second,
	})
	bus.Publish(Event{ID: "evt-dead", Type: TypeAgentOffline, Time: time.Now().UTC()})

	for i := 0; i < 3; i++ {
		if err := dispatcher.RunOnce(context.Background()); err != nil {
			t.Fatalf("run: %v", err)
		}
		// 到期拨盘（退避真实等待太慢）。
		rows, _, _ := repo.ListDeliveries(context.Background(), 1, 10, "", "")
		if len(rows) == 1 && rows[0].Status == model.EventDeliveryPending {
			forceDue(t, rows[0].ID)
		}
	}
	rows, _, _ := repo.ListDeliveries(context.Background(), 1, 10, "", "")
	if len(rows) != 1 {
		t.Fatalf("rows = %d", len(rows))
	}
	if rows[0].Status != model.EventDeliveryDead || rows[0].Attempts != 2 {
		t.Fatalf("status=%s attempts=%d, want dead/2", rows[0].Status, rows[0].Attempts)
	}
	if !strings.Contains(rows[0].LastError, "502") {
		t.Fatalf("last_error = %q, want 502", rows[0].LastError)
	}
}

// TestDispatcherSubscriptionGone 订阅停用后投递终止为 dead。
func TestDispatcherSubscriptionGone(t *testing.T) {
	newEventTestEnv(t)
	repo := dao.NewEventRepository()
	sub := &model.EventSubscription{Name: "gone", URL: "http://127.0.0.1:1/x",
		Secret: "x", EventTypes: "*", Enabled: true}
	if err := repo.CreateSubscription(context.Background(), sub); err != nil {
		t.Fatalf("create sub: %v", err)
	}
	bus := NewBus()
	dispatcher := NewDispatcher(bus, DispatcherConfig{RetryBase: time.Millisecond})
	bus.Publish(Event{ID: "evt-gone", Type: TypeAgentOnline, Time: time.Now().UTC()})
	// 停用订阅。
	if err := repo.DeleteSubscription(context.Background(), sub.ID); err != nil {
		t.Fatalf("delete sub: %v", err)
	}
	if err := dispatcher.RunOnce(context.Background()); err != nil {
		t.Fatalf("run: %v", err)
	}
	rows, _, _ := repo.ListDeliveries(context.Background(), 1, 10, "", "")
	if len(rows) != 1 || rows[0].Status != model.EventDeliveryDead {
		t.Fatalf("rows = %+v, want dead", rows)
	}
}

// TestWatcherAgentTransitions 在线状态迁移：首轮播种不发事件，之后
// 离线/在线翻转各发一条（issue #18 判据 1）。
func TestWatcherAgentTransitions(t *testing.T) {
	newEventTestEnv(t)
	ctx := context.Background()
	now := time.Now().UTC()
	agent := &model.Agent{
		AgentUUID: "uuid-evt-1", ProjectID: 5, Hostname: "node-evt",
		IP: "10.1.1.1", Status: model.AgentStatusAllowed, AgentInstalled: true,
		RegisteredAt: now, LastSeenAt: now,
	}
	if err := dao.NewAgentRepository().Create(ctx, agent); err != nil {
		t.Fatalf("create agent: %v", err)
	}

	bus := NewBus()
	w := NewWatcher(bus, WatcherConfig{AgentThreshold: time.Minute})
	collector := &eventCollector{}
	cancel := collector.subscribe(bus)
	defer cancel()

	// 首轮：只播种。
	if err := w.RunAgentOnce(ctx); err != nil {
		t.Fatalf("seed: %v", err)
	}
	if got := collector.types(); len(got) != 0 {
		t.Fatalf("首轮不应发事件, got %v", got)
	}

	// 心跳过期 → agent.offline。
	stale := time.Now().UTC().Add(-10 * time.Minute)
	if err := dao.NewAgentRepository().UpdateFields(ctx, agent.ID, map[string]any{
		"last_seen_at": stale,
	}); err != nil {
		t.Fatalf("backdate: %v", err)
	}
	if err := w.RunAgentOnce(ctx); err != nil {
		t.Fatalf("run offline: %v", err)
	}
	if got := collector.types(); len(got) != 1 || got[0] != TypeAgentOffline {
		t.Fatalf("events = %v, want [%s]", got, TypeAgentOffline)
	}

	// 心跳恢复 → agent.online。
	if err := dao.NewAgentRepository().UpdateFields(ctx, agent.ID, map[string]any{
		"last_seen_at": time.Now().UTC(),
	}); err != nil {
		t.Fatalf("touch: %v", err)
	}
	if err := w.RunAgentOnce(ctx); err != nil {
		t.Fatalf("run online: %v", err)
	}
	got := collector.types()
	if len(got) != 2 || got[1] != TypeAgentOnline {
		t.Fatalf("events = %v, want second %s", got, TypeAgentOnline)
	}
	// 稳态重复巡检不再发事件。
	if err := w.RunAgentOnce(ctx); err != nil {
		t.Fatalf("run steady: %v", err)
	}
	if got := collector.types(); len(got) != 2 {
		t.Fatalf("稳态不应追加事件: %v", got)
	}
}

// TestWatcherTaskTerminal 任务终态：播种水位后进入终态的命令/仓库任务
// 各发一条 task.terminal.*，重复巡检与重放幂等（内容哈希 event_id）。
func TestWatcherTaskTerminal(t *testing.T) {
	newEventTestEnv(t)
	ctx := context.Background()
	bus := NewBus()
	w := NewWatcher(bus, WatcherConfig{})
	collector := &eventCollector{}
	cancel := collector.subscribe(bus)
	defer cancel()

	// 播种水位。
	if err := w.RunTaskOnce(ctx); err != nil {
		t.Fatalf("seed: %v", err)
	}
	if got := collector.types(); len(got) != 0 {
		t.Fatalf("播种轮不应发事件: %v", got)
	}
	time.Sleep(20 * time.Millisecond) // 保证 updated_at 严格大于水位

	// 命令执行进入 success 终态。
	action := &model.CommandAction{
		BatchID: "batch-1", ProjectID: 9, CommandID: 1, CommandTitle: "df -h",
		AgentID: 3, AgentHostname: "node-a", CommandLine: "df -h",
		Status: model.CommandActionSuccess, UpdatedAt: time.Now().UTC(),
	}
	if err := db.GetDB().WithContext(ctx).Create(action).Error; err != nil {
		t.Fatalf("create action: %v", err)
	}
	if err := w.RunTaskOnce(ctx); err != nil {
		t.Fatalf("run tasks: %v", err)
	}
	events := collector.types()
	if len(events) != 1 || events[0] != TypeTerminalCommand {
		t.Fatalf("events = %v, want [%s]", events, TypeTerminalCommand)
	}

	// 重复巡检：水位推进 + emitted 去重，不再发。
	if err := w.RunTaskOnce(ctx); err != nil {
		t.Fatalf("rerun: %v", err)
	}
	if got := collector.types(); len(got) != 1 {
		t.Fatalf("重复巡检不应重发: %v", got)
	}

	// 仓库任务终态（finished_at 水位）。
	time.Sleep(20 * time.Millisecond)
	task := &model.RepositoryTask{
		RepositoryID: 1, ProjectID: 9, Type: "sync",
		Status: model.TaskStatusSuccess, FinishedAt: ptrTime(time.Now().UTC()),
	}
	if err := db.GetDB().WithContext(ctx).Create(task).Error; err != nil {
		t.Fatalf("create repo task: %v", err)
	}
	if err := w.RunTaskOnce(ctx); err != nil {
		t.Fatalf("run repo tasks: %v", err)
	}
	events = collector.types()
	if len(events) != 2 || events[1] != TypeTerminalRepository {
		t.Fatalf("events = %v, want second %s", events, TypeTerminalRepository)
	}

	// 事件内容：状态与项目作用域在 data/project_id 里。
	col := collector.snapshot()
	last := col[len(col)-1]
	if last.ProjectID != 9 {
		t.Fatalf("event project_id = %d, want 9", last.ProjectID)
	}
	raw, _ := json.Marshal(last)
	if !strings.Contains(string(raw), `"status":"success"`) {
		t.Fatalf("event payload = %s", raw)
	}
}

// forceDue 把投递行的 next_attempt_at 拨到过去（测试不等真实退避）。
func forceDue(t *testing.T, id uint64) {
	t.Helper()
	if err := dao.NewEventRepository().UpdateDelivery(context.Background(), id,
		map[string]any{"next_attempt_at": time.Now().Add(-time.Second)}); err != nil {
		t.Fatalf("force due: %v", err)
	}
}

// snapshot 取当前收集到的事件拷贝。
func (c *eventCollector) snapshot() []Event {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]Event, len(c.events))
	copy(out, c.events)
	return out
}

// TestEmittedSetBounded issue #101：任务终态去重集合有上界——超过上限后
// FIFO 淘汰最旧条目，size 不随写入次数无界增长；重复 id 仍判重。
func TestEmittedSetBounded(t *testing.T) {
	var s emittedSet
	for i := 0; i < emittedMaxEntries+500; i++ {
		if !s.add("event-" + strconv.Itoa(i)) {
			t.Fatalf("new id %d must be added", i)
		}
	}
	if got := s.size(); got != emittedMaxEntries {
		t.Fatalf("size after overflow = %d, want bounded at %d", got, emittedMaxEntries)
	}
	// 淘汰的是最旧条目：event-0 应已不在集合内。
	if s.add("event-0") != true {
		t.Fatal("evicted oldest id must be addable again")
	}
	// 未淘汰的近期条目仍去重。
	if s.add("event-" + strconv.Itoa(emittedMaxEntries+400)) {
		t.Fatal("recent id must be deduplicated")
	}
	if s.add("event-0") {
		t.Fatal("just re-added id must be deduplicated")
	}
}

// TestEventListPagingNormalizesBounds 回归：事件订阅列表分页参数必须归一，
// 负数/超大 page_size 不能用 -1 取消 LIMIT 或放大查询；默认 20、上限 100。
func TestEventListPagingNormalizesBounds(t *testing.T) {
	newEventTestEnv(t)
	ctx := context.Background()
	repo := dao.NewEventRepository()
	for i := 0; i < 105; i++ {
		if err := repo.CreateSubscription(ctx, &model.EventSubscription{
			Name: "sub-" + strconv.Itoa(i), URL: "http://127.0.0.1:1/hook",
			Secret: "secret", EventTypes: "*", Enabled: true,
			CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC(),
		}); err != nil {
			t.Fatalf("create subscription %d: %v", i, err)
		}
	}
	rows, total, err := repo.ListSubscriptions(ctx, 1, 500)
	if err != nil {
		t.Fatalf("list huge page_size: %v", err)
	}
	if total != 105 || len(rows) != 100 {
		t.Fatalf("page_size=500: total=%d rows=%d, want 105/100 (cap)", total, len(rows))
	}
	rows, _, err = repo.ListSubscriptions(ctx, 0, -1)
	if err != nil {
		t.Fatalf("list negative page_size: %v", err)
	}
	if len(rows) != 20 {
		t.Fatalf("page_size=-1: rows=%d, want default 20 (must not cancel LIMIT)", len(rows))
	}
	rows, _, err = repo.ListSubscriptions(ctx, 2, 20)
	if err != nil {
		t.Fatalf("list page 2: %v", err)
	}
	if len(rows) != 20 {
		t.Fatalf("page 2: rows=%d, want 20", len(rows))
	}
}

// TestSubscriptionUnavailableReason 区分不可恢复（删除/停用→dead）与瞬时 DB 错误（保留重试）。
func TestSubscriptionUnavailableReason(t *testing.T) {
	enabled := &model.EventSubscription{Enabled: true}
	disabled := &model.EventSubscription{Enabled: false}
	if reason, dead := subscriptionUnavailableReason(enabled, nil); dead || reason != "" {
		t.Fatalf("enabled subscription: reason=%q dead=%v, want retryable", reason, dead)
	}
	if reason, dead := subscriptionUnavailableReason(disabled, nil); !dead || reason != "subscription disabled" {
		t.Fatalf("disabled subscription: reason=%q dead=%v", reason, dead)
	}
	if reason, dead := subscriptionUnavailableReason(nil, gorm.ErrRecordNotFound); !dead || reason != "subscription missing" {
		t.Fatalf("missing subscription: reason=%q dead=%v", reason, dead)
	}
	if reason, dead := subscriptionUnavailableReason(nil, errors.New("db temp timeout")); dead || reason != "" {
		t.Fatalf("transient error: reason=%q dead=%v, want retryable", reason, dead)
	}
}

// TestRetryDeliveryDoesNotOverwriteDelivered 重试投递只复活未送达行：
// 已送达行的条件更新不命中，不会被覆盖回 pending（避免重复 Webhook）。
func TestRetryDeliveryDoesNotOverwriteDelivered(t *testing.T) {
	newEventTestEnv(t)
	ctx := context.Background()
	repo := dao.NewEventRepository()
	sub := &model.EventSubscription{Name: "retry", URL: "https://example.com/hook",
		Secret: "x", EventTypes: "*", Enabled: true}
	if err := repo.CreateSubscription(ctx, sub); err != nil {
		t.Fatalf("create sub: %v", err)
	}
	delivered := &model.EventDelivery{EventID: "evt-retry-1", SubscriptionID: sub.ID,
		EventType: TypeAgentOffline, Payload: "{}", Status: model.EventDeliveryDelivered, Attempts: 1}
	if _, err := repo.InsertDeliveryIfAbsent(ctx, delivered); err != nil {
		t.Fatalf("insert delivered: %v", err)
	}
	if ok, err := repo.RetryDelivery(ctx, delivered.ID, time.Now()); err != nil || ok {
		t.Fatalf("retry delivered = %v err %v, want false", ok, err)
	}
	row, err := repo.GetDelivery(ctx, delivered.ID)
	if err != nil {
		t.Fatalf("get delivered: %v", err)
	}
	if row.Status != model.EventDeliveryDelivered {
		t.Fatalf("delivered status = %q, want delivered", row.Status)
	}

	dead := &model.EventDelivery{EventID: "evt-retry-2", SubscriptionID: sub.ID,
		EventType: TypeAgentOffline, Payload: "{}", Status: model.EventDeliveryDead, Attempts: 8}
	if _, err := repo.InsertDeliveryIfAbsent(ctx, dead); err != nil {
		t.Fatalf("insert dead: %v", err)
	}
	if ok, err := repo.RetryDelivery(ctx, dead.ID, time.Now()); err != nil || !ok {
		t.Fatalf("retry dead = %v err %v, want true", ok, err)
	}
	row, err = repo.GetDelivery(ctx, dead.ID)
	if err != nil {
		t.Fatalf("get dead: %v", err)
	}
	if row.Status != model.EventDeliveryPending || row.Attempts != 0 {
		t.Fatalf("retried row = %+v, want pending/0", row)
	}
}
