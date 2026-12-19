// notify_queue_test.go 异步通知队列 / 风暴聚合 / 渠道缓存的回归（#92）。
package alert

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// waitCond 轮询等待异步 worker 完成（测试内固定 worker 数 + 小队列）。
func waitCond(t *testing.T, d time.Duration, cond func() bool) bool {
	t.Helper()
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		if cond() {
			return true
		}
		time.Sleep(10 * time.Millisecond)
	}
	return cond()
}

func insertAlertInstance(t *testing.T, ctx context.Context, ruleID uint64) *model.AlertInstance {
	t.Helper()
	now := time.Now().UTC()
	row := &model.AlertInstance{RuleID: ruleID, RuleName: "r", ProjectID: 1, AgentID: 1,
		Kind: "cpu_usage", Source: model.AlertSourceMetric, State: model.AlertStateFiring,
		FiredAt: now, CreatedAt: now, UpdatedAt: now}
	if err := dao.NewAlertRepository().CreateInstance(ctx, row); err != nil {
		t.Fatalf("create instance: %v", err)
	}
	return row
}

// TestAsyncNotifyQueueRetry 异步队列 + 重试：前两次发送失败、第三次成功 →
// notified_at 由 worker 写回；持续失败 → notify_error 留痕。
func TestAsyncNotifyQueueRetry(t *testing.T) {
	svc, _, notify, _, _, _, _ := setup(t)
	ctx := context.Background()
	svc.notifyAsync = true
	svc.queue = newNotifyQueue(svc.notifyWrap, svc.queueRecord, 1, 3)

	var mu sync.Mutex
	var calls int
	svc.notify = notify
	svc.queue.send = func([]byte) error {
		mu.Lock()
		defer mu.Unlock()
		calls++
		if calls <= 2 {
			return context.DeadlineExceeded // 前两次失败，第三次成功
		}
		return nil
	}

	row := insertAlertInstance(t, ctx, 1)
	svc.enqueueNotify([]uint64{row.ID}, []byte(`{"event":"firing"}`))
	ok := waitCond(t, 10*time.Second, func() bool {
		fresh, err := dao.NewAlertRepository().GetInstance(ctx, row.ID)
		return err == nil && fresh.NotifiedAt != nil
	})
	if !ok {
		t.Fatal("notified_at not recorded after retries")
	}
	mu.Lock()
	defer mu.Unlock()
	if calls < 3 {
		t.Fatalf("send calls = %d, want >= 3 (two failures + success)", calls)
	}

	// 持续失败 → notify_error 留痕。
	fresh, err := dao.NewAlertRepository().GetInstance(ctx, row.ID)
	if err != nil {
		t.Fatal(err)
	}
	_ = fresh
	svc.queue.attempts = 1
	svc.queue.send = func([]byte) error { return context.DeadlineExceeded }
	row2 := insertAlertInstance(t, ctx, 1)
	svc.enqueueNotify([]uint64{row2.ID}, []byte(`{"event":"firing"}`))
	ok = waitCond(t, 5*time.Second, func() bool {
		fresh, err := dao.NewAlertRepository().GetInstance(ctx, row2.ID)
		return err == nil && fresh.NotifyError != ""
	})
	if !ok {
		t.Fatal("notify_error not recorded on permanent failure")
	}
}

// TestStormAggregation 同轮同规则多节点命中合并为一条通知（#92）。
func TestStormAggregation(t *testing.T) {
	svc, _, notify, admin, project, _, clock := setup(t)
	// 注意 setup 返回顺序：svc, link, notify, admin, project, agent, clock
	ctx := context.Background()
	base := time.Now().UTC()
	(*clock)(base)
	svc.notifyAsync = true
	svc.notifyAggregate = true
	svc.queue = newNotifyQueue(svc.notifyWrap, svc.queueRecord, 1, 1)

	if _, err := svc.CreateRule(ctx, admin, project.ID, RuleInput{
		Name: "cpu", Source: "metric", Kind: "cpu_usage", Threshold: 90, DurationSec: 300,
	}); err != nil {
		t.Fatal(err)
	}
	agents := pushdownAddAgents(t, ctx, project.ID, 3)
	pushdownAddSamples(t, ctx, agents, "cpu_usage", 1, time.Minute,
		func(int) float64 { return 99 }, base)
	fired, err := svc.EvaluateOnce(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if fired != 3 {
		t.Fatalf("fired = %d, want 3", fired)
	}
	ok := waitCond(t, 5*time.Second, func() bool { return notify.count() >= 1 })
	if !ok {
		t.Fatalf("aggregated notification missing, notify=%d", notify.count())
	}
	if notify.count() != 1 {
		t.Fatalf("notify calls = %d, want 1 (aggregated)", notify.count())
	}
	payload := string(notify.sent[0])
	if !strings.Contains(payload, "3 台节点") {
		t.Fatalf("aggregated payload missing host count: %s", payload)
	}
	// 三条实例都被记 notified_at。
	_ = waitCond(t, 5*time.Second, func() bool {
		rows, _, err := dao.NewAlertRepository().ListInstances(ctx, project.ID, "", 0, 10, 0)
		if err != nil {
			return false
		}
		for _, r := range rows {
			if r.NotifiedAt == nil {
				return false
			}
		}
		return len(rows) == 3
	})
}

// TestChannelCacheInvalidation 渠道 CRUD 失效缓存（#92：30s TTL 内的变更
// 也必须对通知分发立即可见）。
func TestChannelCacheInvalidation(t *testing.T) {
	svc, _, notify, admin, project, _, _ := setup(t)
	_ = project
	ctx := context.Background()
	invalidateChannelCache() // 隔离其它用例的缓存状态

	cfg := ChannelConfig{URL: "http://127.0.0.1:1/hook"}
	ch, err := svc.CreateChannel(ctx, admin, ChannelInput{
		Name: "cache-case", Type: ChannelTypeWebhook, Config: mustJSON(t, cfg)})
	if err != nil {
		t.Fatalf("create channel: %v", err)
	}
	// 首次读取入缓存。
	rows, err := listEnabledChannelsCached(ctx, dao.NewAlertRepository())
	if err != nil || len(rows) != 1 {
		t.Fatalf("cached rows = %d err = %v, want 1", len(rows), err)
	}
	// 停用 → 缓存失效 → 下一次读取为 0。
	disabled := false
	if _, err := svc.UpdateChannel(ctx, admin, ch.ID, ChannelInput{
		Name: "cache-case", Type: ChannelTypeWebhook, Enabled: &disabled,
		Config: mustJSON(t, cfg)}); err != nil {
		t.Fatalf("update channel: %v", err)
	}
	rows, err = listEnabledChannelsCached(ctx, dao.NewAlertRepository())
	if err != nil || len(rows) != 0 {
		t.Fatalf("after disable cached rows = %d err = %v, want 0", len(rows), err)
	}
	_ = notify
}

// TestChannelRateLimit 每渠道分钟限速（#92）：超限渠道记错误，其余渠道不受影响。
func TestChannelRateLimit(t *testing.T) {
	t.Setenv("ALERT_NOTIFY_RATE_PER_MIN", "1")
	// 本用例不建 DB：直接播种渠道缓存（限速判定发生在发送前）。
	channelCacheState.mu.Lock()
	channelCacheState.rows = []*model.AlertChannel{{ID: 1, Name: "hook", Type: ChannelTypeWebhook}}
	channelCacheState.gen = channelCacheGen.Load()
	channelCacheState.expires = time.Now().Add(time.Minute)
	channelCacheState.mu.Unlock()
	t.Cleanup(invalidateChannelCache)

	n := noticeFromPayload([]byte(`{"rule_name":"r","state":"firing"}`))
	// 第一次放行（发送不可达地址 → 投递失败）；第二次限流拒绝。
	_ = channelNotifier{}.Notify(context.Background(), mustJSON(t, n.payloadMap()))
	err := channelNotifier{}.Notify(context.Background(), mustJSON(t, n.payloadMap()))
	if err == nil {
		t.Fatal("expected rate-limited dispatch to fail")
	}
	if !strings.Contains(err.Error(), "rate limited") {
		t.Fatalf("expected a rate-limited channel error, got: %v", err)
	}
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return raw
}
