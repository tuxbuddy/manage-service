package event

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"time"

	"gorm.io/gorm"

	"github.com/oekit/concurrency/breaker"
	"github.com/oekit/concurrency/retry"
	"github.com/oekit/logx"
	"github.com/oekit/pkg/stringx"

	"github.com/tuxbuddy/manage-service/internal/pkg/upstream"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// 投递参数缺省值（conf.EventConfig 可覆盖，见 runtime.go）。
const (
	DefaultDispatchIntervalSec = 5
	DefaultMaxAttempts         = 8
	DefaultRetryBaseSec        = 5
	DefaultWebhookTimeoutSec   = 10

	// retryBackoffCap 单次退避上限：5s 基数翻到第 9 次已远超 15 分钟，封顶。
	retryBackoffCap = 15 * time.Minute
	// deliveryBatchSize 单轮投递批量上限（防一次 worker 轮次被积压拖死）。
	deliveryBatchSize = 50
	// webhookBodyLimit 响应体读取上限（签名失败排障只需状态码与短错误体）。
	webhookBodyLimit = 64 << 10
)

// Dispatcher 订阅事件 → 幂等落投递行 → 异步投递（重试退避 + 熔断）。
type Dispatcher struct {
	bus *Bus

	client      *http.Client
	maxAttempts int
	retryBase   time.Duration
	// claimLease 投递行抢占租约：须大于单次 Webhook 超时，保证处理中行不被
	// 其他副本重复领取；持有者崩溃时租约到期后自动可接管。
	claimLease time.Duration

	// breakers 按订阅维度熔断（镜像 repositoryNodeBreaker：目标端点挂掉时
	// 快速失败，不把重试打成对故障端点的持续压力）。
	breakers sync.Map // subscription_id → breaker.Breaker

	// kick 打断轮询等待：入队后立即投递（低延迟），ticker 只做重试兜底。
	kick chan struct{}
}

// DispatcherConfig 投递器参数（零值取缺省）。
type DispatcherConfig struct {
	MaxAttempts      int
	RetryBase        time.Duration
	WebhookTimeout   time.Duration
	DispatchInterval time.Duration
}

// NewDispatcher 构造投递器并把它挂到事件总线（订阅事件即入队）。
func NewDispatcher(bus *Bus, cfg DispatcherConfig) *Dispatcher {
	if cfg.MaxAttempts <= 0 {
		cfg.MaxAttempts = DefaultMaxAttempts
	}
	if cfg.RetryBase <= 0 {
		cfg.RetryBase = DefaultRetryBaseSec * time.Second
	}
	if cfg.WebhookTimeout <= 0 {
		cfg.WebhookTimeout = DefaultWebhookTimeoutSec * time.Second
	}
	if cfg.DispatchInterval <= 0 {
		cfg.DispatchInterval = DefaultDispatchIntervalSec * time.Second
	}
	claimLease := cfg.WebhookTimeout + 20*time.Second
	if claimLease < 30*time.Second {
		claimLease = 30 * time.Second
	}
	d := &Dispatcher{
		bus:         bus,
		client:      &http.Client{Timeout: cfg.WebhookTimeout},
		maxAttempts: cfg.MaxAttempts,
		retryBase:   cfg.RetryBase,
		claimLease:  claimLease,
		kick:        make(chan struct{}, 1),
	}
	bus.direct.Add(d.enqueue)
	bus.wake.Add(func(struct{}) { d.wake() })
	return d
}

// enqueue 事件 → 为每个命中的启用订阅幂等插入投递行（同步快操作，
// 插入后踢醒 worker 立即投递）。
func (d *Dispatcher) enqueue(ev Event) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	repo := dao.NewEventRepository()
	subs, err := repo.ListEnabledSubscriptions(ctx)
	if err != nil {
		logx.Warn("event enqueue: list subscriptions failed", logx.ErrKey, err)
		return
	}
	payload, err := json.Marshal(ev)
	if err != nil {
		logx.Warn("event enqueue: marshal failed", logx.ErrKey, err)
		return
	}
	created := false
	for _, sub := range subs {
		if !MatchSubscription(sub.EventTypes, sub.ProjectID, ev) {
			continue
		}
		row := &model.EventDelivery{
			EventID:        ev.ID,
			SubscriptionID: sub.ID,
			EventType:      ev.Type,
			ProjectID:      ev.ProjectID,
			Payload:        string(payload),
			Status:         model.EventDeliveryPending,
			NextAttemptAt:  time.Now(),
		}
		ok, err := repo.InsertDeliveryIfAbsent(ctx, row)
		if err != nil {
			logx.Warn("event enqueue: insert delivery failed",
				"event_id", ev.ID, "subscription_id", sub.ID, logx.ErrKey, err)
			continue
		}
		created = created || ok
	}
	if created {
		d.wake()
	}
}

func (d *Dispatcher) wake() {
	select {
	case d.kick <- struct{}{}:
	default:
	}
}

// Run 常驻轮询：kick 即时投递 + 周期兜底（重试退避到点的行）。
func (d *Dispatcher) Run(ctx context.Context, interval time.Duration) {
	if interval <= 0 {
		interval = DefaultDispatchIntervalSec * time.Second
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-d.kick:
		case <-ticker.C:
		}
		if err := d.RunOnce(ctx); err != nil && ctx.Err() == nil {
			logx.Warn("event dispatch pass failed", logx.ErrKey, err)
		}
	}
}

// RunOnce 处理一轮到期待投递的行（测试直接调用断言重试/退避/终态）。
func (d *Dispatcher) RunOnce(ctx context.Context) error {
	repo := dao.NewEventRepository()
	due, err := repo.ListDueDeliveries(ctx, time.Now(), deliveryBatchSize)
	if err != nil {
		return err
	}
	for _, row := range due {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		d.deliver(ctx, repo, row)
	}
	return nil
}

// deliver 单条投递：先原子抢占该投递行（多副本只有一个能抢到），再执行
// HTTP 投递；成功落 delivered，失败按指数退避重排，达到上限置 dead。
func (d *Dispatcher) deliver(ctx context.Context, repo *dao.EventRepository, row *model.EventDelivery) {
	claimed, err := repo.ClaimDelivery(ctx, row.ID, time.Now(), d.claimLease)
	if err != nil {
		logx.Warn("event deliver: claim delivery failed",
			"delivery_id", row.ID, logx.ErrKey, err)
		return
	}
	if !claimed {
		return // 其他副本已抢占/已完成
	}
	sub, err := repo.GetSubscription(ctx, row.SubscriptionID)
	if reason, dead := subscriptionUnavailableReason(sub, err); dead {
		// 订阅被删/停用：终止投递（记录原因，失败列表可见）。
		_ = repo.UpdateDelivery(ctx, row.ID, map[string]any{
			"status": model.EventDeliveryDead, "last_error": truncate(reason, 512),
			"attempts": row.Attempts + 1, "updated_at": time.Now(),
		})
		return
	} else if err != nil {
		// 瞬时 DB 错误：不要永久置 dead；ClaimDelivery 已把 next_attempt_at
		// 推后一个租约，等租约到期由下一轮重试。
		logx.Warn("event deliver: load subscription failed; retry after lease",
			"delivery_id", row.ID, "subscription_id", row.SubscriptionID, logx.ErrKey, err)
		return
	}

	// The filters used to create the row belong to a prior scan. Always
	// re-check the live scope, including on manual retries, before HTTP.
	if !MatchSubscription(sub.EventTypes, sub.ProjectID, Event{ProjectID: row.ProjectID, Type: row.EventType}) {
		if err := repo.UpdateDelivery(ctx, row.ID, map[string]any{
			"status": model.EventDeliveryDead, "last_error": "subscription filter changed",
			"attempts": row.Attempts + 1, "updated_at": time.Now(),
		}); err != nil {
			logx.Warn("event deliver: failed to stop stale delivery", "delivery_id", row.ID, logx.ErrKey, err)
		}
		return
	}

	status, httpStatus, errMsg := d.post(ctx, sub, row)

	attempts := row.Attempts + 1
	fields := map[string]any{"attempts": attempts, "last_status": httpStatus, "updated_at": time.Now()}
	switch status {
	case model.EventDeliveryDelivered:
		now := time.Now()
		fields["status"] = model.EventDeliveryDelivered
		fields["delivered_at"] = now
		fields["last_error"] = ""
	case model.EventDeliveryDead:
		fields["status"] = model.EventDeliveryDead
		fields["last_error"] = truncate(errMsg, 512)
	default: // 失败：退避重排或耗尽置 dead
		fields["last_error"] = truncate(errMsg, 512)
		if attempts >= d.maxAttempts {
			fields["status"] = model.EventDeliveryDead
		} else {
			fields["status"] = model.EventDeliveryPending
			fields["next_attempt_at"] = time.Now().Add(d.backoff(attempts))
		}
	}
	if err := repo.UpdateDelivery(ctx, row.ID, fields); err != nil {
		logx.Warn("event deliver: update delivery failed",
			"delivery_id", row.ID, logx.ErrKey, err)
	}
}

// subscriptionUnavailableReason 判定订阅是否已不可投递（删除/停用），
// 瞬时读取错误返回 dead=false 由调用方保留重试。
func subscriptionUnavailableReason(sub *model.EventSubscription, err error) (string, bool) {
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return "subscription missing", true
		}
		return "", false
	}
	if sub == nil {
		return "subscription missing", true
	}
	if !sub.Enabled {
		return "subscription disabled", true
	}
	return "", false
}

// post 执行一次 webhook 投递（熔断保护，upstream.Call 骨架）。
// 返回（投递状态, HTTP 状态码, 错误描述——成功为空串）。
func (d *Dispatcher) post(ctx context.Context, sub *model.EventSubscription,
	row *model.EventDelivery,
) (string, int, string) {
	b := d.breakerFor(sub.ID)
	timestamp := time.Now().Unix()
	body := []byte(row.Payload)
	signature := Sign(sub.Secret, timestamp, body)
	_, err := upstream.Call(ctx, b, d.client, webhookBodyLimit, "event-webhook",
		func() (*http.Request, error) {
			req, reqErr := http.NewRequestWithContext(ctx, http.MethodPost, sub.URL,
				bytes.NewReader(body))
			if reqErr != nil {
				return nil, reqErr
			}
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set(HeaderEventID, row.EventID)
			req.Header.Set(HeaderEventType, row.EventType)
			req.Header.Set(HeaderEventTimestamp, fmt.Sprintf("%d", timestamp))
			req.Header.Set(HeaderEventSignature, signature)
			return req, nil
		})
	if err == nil {
		// 2xx 统一记 200（upstream.Call 不回传状态码；具体码只在失败时有意义）。
		return model.EventDeliveryDelivered, 200, ""
	}
	var statusErr *upstream.StatusError
	if errors.As(err, &statusErr) {
		// 4xx 为订阅方明确拒绝（不可接受但不推熔断）；同样按失败重试。
		return model.EventDeliveryPending, statusErr.Code, err.Error()
	}
	// 网络错误 / 熔断打开：无状态码，退避后重试。
	return model.EventDeliveryPending, 0, err.Error()
}

// truncate 截断字符串（错误描述落列前防超长，UTF-8 安全）。
func truncate(s string, max int) string {
	out, _ := stringx.TruncBytes(s, max)
	return out
}

// backoff 指数退避：retryBase * 2^(attempts-1)，封顶 retryBackoffCap。
func (d *Dispatcher) backoff(attempts int) time.Duration {
	return retry.SaturatedBackoff(d.retryBase, retryBackoffCap, attempts)
}

// breakerFor 取（或建）订阅维度熔断器。
func (d *Dispatcher) breakerFor(subID uint64) breaker.Breaker {
	if b, ok := d.breakers.Load(subID); ok {
		return b.(breaker.Breaker)
	}
	b, _ := d.breakers.LoadOrStore(subID, breaker.NewBreaker(
		fmt.Sprintf("event-webhook-%d", subID),
		breaker.WithCooldown(30*time.Second),
		breaker.WithProbeTimeout(10*time.Second)))
	return b.(breaker.Breaker)
}
