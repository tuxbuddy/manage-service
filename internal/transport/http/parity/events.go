// events.go 出站变更事件的控制面端点（issue #18）：
//
//	POST   /api/v1/event-subscriptions       创建订阅（HMAC secret 一次性返回）
//	GET    /api/v1/event-subscriptions       订阅列表（secret 脱敏）
//	GET    /api/v1/event-subscriptions/:id   订阅详情
//	DELETE /api/v1/event-subscriptions/:id   删除订阅
//	GET    /api/v1/event-deliveries          投递记录 / 失败列表（判据 4）
//	POST   /api/v1/event-deliveries/:id/retry 手动重试（含 dead 复活）
//	GET    /api/v1/events/stream             SSE 流（与 Webhook 同一事件总线）
//
// 订阅管理按 admin 风险标注（写 hook 到外部 URL 等同数据出口配置，
// 见 middleware.RiskLevel 的 adminPathPrefixes）。
package parity

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"time"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/app/server"
	"github.com/cloudwego/hertz/pkg/protocol/consts"
	"gorm.io/gorm"

	eventapp "github.com/tuxbuddy/manage-service/internal/app/event"
	apperrors "github.com/tuxbuddy/manage-service/internal/pkg/errors"
	"github.com/tuxbuddy/manage-service/internal/pkg/resp"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// RegisterEvents 注册事件面路由（仅主监听器）。
func RegisterEvents(h *server.Hertz) {
	g := h.Group("/api/v1")
	g.POST("/event-subscriptions", CreateEventSubscription)
	g.GET("/event-subscriptions", ListEventSubscriptions)
	g.GET("/event-subscriptions/:id", GetEventSubscription)
	g.DELETE("/event-subscriptions/:id", DeleteEventSubscription)
	g.GET("/event-deliveries", ListEventDeliveries)
	g.POST("/event-deliveries/:id/retry", RetryEventDelivery)
	g.GET("/events/stream", EventStream)
}

// requireEventAdmin 事件面统一入口：人类/机器超管皆可（admin scope 的
// API Key 已过中间件 admin 风险闸），非超管一律 403。
func requireEventAdmin(ctx context.Context, c *app.RequestContext) bool {
	operator, ok := requireUser(ctx, c)
	if !ok {
		return false
	}
	if !operator.IsSuperAdmin {
		resp.Fail(ctx, c, forbidden("super admin required"))
		return false
	}
	return true
}

// CreateEventSubscription 处理 POST /api/v1/event-subscriptions：
// secret 服务端生成、一次性明文返回（此后列表只回脱敏值）。
func CreateEventSubscription(ctx context.Context, c *app.RequestContext) {
	if !requireEventAdmin(ctx, c) {
		return
	}
	var req struct {
		Name       string   `json:"name"`
		URL        string   `json:"url"`
		ProjectID  uint64   `json:"project_id"`
		EventTypes []string `json:"event_types"`
	}
	if err := bindJSON(c, &req); err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	req.Name = strings.TrimSpace(req.Name)
	req.URL = strings.TrimSpace(req.URL)
	if req.Name == "" || req.URL == "" {
		resp.BadRequest(c, "name and url are required")
		return
	}
	if !strings.HasPrefix(req.URL, "http://") && !strings.HasPrefix(req.URL, "https://") {
		resp.BadRequest(c, "url must be http(s)")
		return
	}
	if len(req.EventTypes) == 0 {
		req.EventTypes = []string{"*"}
	}
	secretBuf := make([]byte, 32)
	if _, err := rand.Read(secretBuf); err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	secret := base64.RawURLEncoding.EncodeToString(secretBuf)
	operator, _ := currentUser(ctx)
	sub := &model.EventSubscription{
		Name:       req.Name,
		URL:        req.URL,
		Secret:     secret,
		ProjectID:  req.ProjectID,
		EventTypes: strings.Join(req.EventTypes, ","),
		Enabled:    true,
		CreatedBy:  operator.ID,
	}
	if err := dao.NewEventRepository().CreateSubscription(ctx, sub); err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{
		"event_subscription": toSubscriptionView(sub, false),
		"secret":             secret,
		"secret_notice":      "save this secret now; it is shown only once (list responses mask it)",
	})
}

// ListEventSubscriptions 处理 GET /api/v1/event-subscriptions。
func ListEventSubscriptions(ctx context.Context, c *app.RequestContext) {
	if !requireEventAdmin(ctx, c) {
		return
	}
	page, pageSize := queryInt(c, "page", 1), queryInt(c, "page_size", 20)
	rows, total, err := dao.NewEventRepository().ListSubscriptions(ctx, page, pageSize)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	views := make([]map[string]any, 0, len(rows))
	for _, row := range rows {
		views = append(views, toSubscriptionView(row, true))
	}
	resp.Page(c, views, total, page, pageSize)
}

// GetEventSubscription 处理 GET /api/v1/event-subscriptions/:id。
func GetEventSubscription(ctx context.Context, c *app.RequestContext) {
	if !requireEventAdmin(ctx, c) {
		return
	}
	id, err := pathID(c, "id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	sub, err := dao.NewEventRepository().GetSubscription(ctx, id)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			resp.Fail(ctx, c, apperrors.NotFound("event subscription not found"))
			return
		}
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"event_subscription": toSubscriptionView(sub, true)})
}

// DeleteEventSubscription 处理 DELETE /api/v1/event-subscriptions/:id
// （投递记录保留作审计）。
func DeleteEventSubscription(ctx context.Context, c *app.RequestContext) {
	if !requireEventAdmin(ctx, c) {
		return
	}
	id, err := pathID(c, "id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	if err := dao.NewEventRepository().DeleteSubscription(ctx, id); err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"ok": true})
}

// toSubscriptionView 订阅视图；maskSecret=true 时 secret 脱敏（首 4 + … + 末 4）。
func toSubscriptionView(sub *model.EventSubscription, maskSecret bool) map[string]any {
	secret := sub.Secret
	if maskSecret {
		if len(secret) > 10 {
			secret = secret[:4] + "…" + secret[len(secret)-4:]
		} else {
			secret = "…"
		}
	}
	return map[string]any{
		"id": sub.ID, "name": sub.Name, "url": sub.URL,
		"project_id": sub.ProjectID, "event_types": sub.EventTypes,
		"enabled": sub.Enabled, "secret": secret,
		"created_by": sub.CreatedBy, "created_at": sub.CreatedAt,
	}
}

// ListEventDeliveries 处理 GET /api/v1/event-deliveries：
// status=event_type 过滤（status=failed/dead 即失败列表，判据 4）。
func ListEventDeliveries(ctx context.Context, c *app.RequestContext) {
	if !requireEventAdmin(ctx, c) {
		return
	}
	page, pageSize := queryInt(c, "page", 1), queryInt(c, "page_size", 20)
	rows, total, err := dao.NewEventRepository().ListDeliveries(ctx, page, pageSize,
		string(c.Query("status")), string(c.Query("event_type")))
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Page(c, rows, total, page, pageSize)
}

// RetryEventDelivery 处理 POST /api/v1/event-deliveries/:id/retry：
// 复活 pending（含 dead，尝试次数清零重新计）。
func RetryEventDelivery(ctx context.Context, c *app.RequestContext) {
	if !requireEventAdmin(ctx, c) {
		return
	}
	id, err := pathID(c, "id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	repo := dao.NewEventRepository()
	row, err := repo.GetDelivery(ctx, id)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			resp.Fail(ctx, c, apperrors.NotFound("event delivery not found"))
			return
		}
		resp.Fail(ctx, c, err)
		return
	}
	if row.Status == model.EventDeliveryDelivered {
		resp.Success(c, map[string]any{"ok": true, "status": row.Status})
		return
	}
	if err := repo.UpdateDelivery(ctx, id, map[string]any{
		"status": model.EventDeliveryPending, "attempts": 0,
		"next_attempt_at": time.Now(), "updated_at": time.Now(),
	}); err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"ok": true, "status": model.EventDeliveryPending})
}

// EventStream 处理 GET /api/v1/events/stream（SSE，判据 2 的长轮询形态）：
// 与 Webhook 订阅同一事件总线；按 type（支持 agent.* / task.terminal.*
// 通配）与项目作用域过滤——超管见全部，普通用户只见自己所属项目的事件。
//
// 传输形态与 AI 会话 SSE 同构（io.Pipe + 后台写协程 + 心跳行），客户端
// 断连由写失败驱动清理（心跳保证 15s 内发现）。
func EventStream(ctx context.Context, c *app.RequestContext) {
	operator, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	typeFilter := strings.TrimSpace(string(c.Query("type")))
	projectFilter := uint64(queryInt(c, "project_id", 0))

	// 可见范围：超管全量；普通用户按项目成员关系（project_id 指定时
	// 先校验成员身份，越权直接 403）。
	visibleAll := operator.IsSuperAdmin
	visible := map[uint64]bool{}
	if !visibleAll {
		ids, err := dao.NewEventRepository().ListUserProjectIDs(ctx, operator.ID)
		if err != nil {
			resp.Fail(ctx, c, err)
			return
		}
		for _, id := range ids {
			visible[id] = true
		}
		if projectFilter > 0 && !visible[projectFilter] {
			resp.Fail(ctx, c, forbidden("no permission for project"))
			return
		}
	}
	matchProject := func(pid uint64) bool {
		if projectFilter > 0 {
			return pid == projectFilter
		}
		if visibleAll {
			return true
		}
		return pid != 0 && visible[pid]
	}

	c.SetContentType("text/event-stream; charset=utf-8")
	c.Header("Cache-Control", "no-cache")
	c.Header("Connection", "keep-alive")
	c.Header("X-Accel-Buffering", "no")
	c.SetStatusCode(consts.StatusOK)
	reader, writer := io.Pipe()
	c.SetBodyStream(reader, -1)

	// 缓冲中转：总线 Publish 同步扇出，慢客户端不得阻塞事件源；
	// 缓冲满即丢弃（SSE 是尽力而为的实时面，可靠性由 Webhook 投递表承担）。
	pending := make(chan eventapp.Event, 64)
	_, cancel := eventapp.Default().Bus().Subscribe(func(ev eventapp.Event) {
		if typeFilter != "" && !eventapp.MatchEventType(typeFilter, ev.Type) {
			return
		}
		if !matchProject(ev.ProjectID) {
			return
		}
		select {
		case pending <- ev:
		default: // 溢出丢弃，不阻塞总线
		}
	})

	go func() {
		defer cancel()
		defer writer.Close()
		heartbeat := time.NewTicker(15 * time.Second)
		defer heartbeat.Stop()
		write := func(chunk string) bool {
			_, err := io.WriteString(writer, chunk)
			return err == nil
		}
		// 首字节立即写出：Hertz 对 body stream 是「读到首块才冲响应头」，
		// 不先发一行注释的话，客户端要等到首个事件或 15s 心跳才拿到 200。
		if !write(": connected\n\n") {
			return
		}
		for {
			select {
			case ev := <-pending:
				payload, err := json.Marshal(ev)
				if err != nil {
					continue
				}
				chunk := "id: " + ev.ID + "\nevent: " + ev.Type +
					"\ndata: " + string(payload) + "\n\n"
				if !write(chunk) {
					return // 客户端断连：写失败即清理
				}
			case <-heartbeat.C:
				if !write(": ping\n\n") {
					return
				}
			}
		}
	}()
}
