// alert_inbound.go 外部告警入站端点（issue #38）：
//   - POST /api/v1/integrations/alertmanager：Alertmanager webhook 格式
//     （status/alerts[]/labels/annotations/fingerprint）；
//   - POST /api/v1/integrations/prometheus：Prometheus 告警推送格式
//     （alerts[]，fingerprint 缺省由 labels 计算）。
//
// 鉴权：共享令牌（ALERT_INBOUND_TOKEN，AM 无 JWT）——X-Inbound-Token 或
// Authorization: Bearer；令牌未配置 = 端点禁用（404，不暴露存在性）。
// 幂等：同 fingerprint 开口告警只更新不重建；resolved 收敛开口告警。
package parity

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"strings"
	"time"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/app/server"

	alertapp "github.com/tuxbuddy/manage-service/internal/app/alert"
	"github.com/tuxbuddy/manage-service/internal/conf"
	apperrors "github.com/tuxbuddy/manage-service/internal/pkg/errors"
	"github.com/tuxbuddy/manage-service/internal/pkg/resp"
)

// RegisterAlertInbound 注册外部告警入站端点（共享令牌鉴权，见 bootstrap
// RequireAuth skip 与 routeinv authFor 的同路径豁免）。
func RegisterAlertInbound(h *server.Hertz) {
	g := h.Group("/api/v1")
	g.POST("/integrations/alertmanager", inboundAlertmanager)
	g.POST("/integrations/prometheus", inboundPrometheus)
}

// inboundToken 校验入站共享令牌：未配置 → 端点禁用；不匹配 → 401。
func inboundToken(ctx context.Context, c *app.RequestContext) bool {
	configured := ""
	if conf.GlobalConfig != nil {
		configured = strings.TrimSpace(conf.GlobalConfig.Alert.InboundToken)
	}
	if configured == "" {
		resp.Fail(ctx, c, apperrors.NotFound("alert inbound endpoint disabled"))
		return false
	}
	provided := strings.TrimSpace(string(c.GetHeader("X-Inbound-Token")))
	if provided == "" {
		if auth := strings.TrimSpace(string(c.GetHeader("Authorization"))); auth != "" {
			provided = strings.TrimPrefix(auth, "Bearer ")
		}
	}
	if provided == "" ||
		subtle.ConstantTimeCompare([]byte(provided), []byte(configured)) != 1 {
		resp.Fail(ctx, c, apperrors.Unauthorized("invalid inbound token"))
		return false
	}
	return true
}

// amWebhook 是 Alertmanager webhook 线格式（issue #38 契约面）。
type amWebhook struct {
	Status string       `json:"status"`
	Alerts []amAlertFmt `json:"alerts"`
}

// amAlertFmt 是 AM webhook / Prometheus 推送共用的单条告警线格式。
// Prometheus 推送缺 status/fingerprint/startsAt 时按缺省处理（firing、
// 由 labels 计算指纹、入站时刻）。
type amAlertFmt struct {
	Status       string            `json:"status"`
	Labels       map[string]string `json:"labels"`
	Annotations  map[string]string `json:"annotations"`
	StartsAt     string            `json:"startsAt"`
	EndsAt       string            `json:"endsAt"`
	GeneratorURL string            `json:"generatorURL"`
	Fingerprint  string            `json:"fingerprint"`
}

// parseInboundAlerts 解析线格式 → 归一化告警列表（空列表 = 400）。
func parseInboundAlerts(body []byte, source string) ([]alertapp.InboundAlert, error) {
	var payload amWebhook
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, apperrors.BadRequest("request body is not valid JSON")
	}
	if len(payload.Alerts) == 0 {
		return nil, apperrors.BadRequest("alerts is required and must be non-empty")
	}
	out := make([]alertapp.InboundAlert, 0, len(payload.Alerts))
	for _, raw := range payload.Alerts {
		if raw.Labels == nil {
			raw.Labels = map[string]string{}
		}
		if raw.Annotations == nil {
			raw.Annotations = map[string]string{}
		}
		status := strings.ToLower(strings.TrimSpace(raw.Status))
		if status == "" {
			status = strings.ToLower(strings.TrimSpace(payload.Status))
		}
		out = append(out, alertapp.InboundAlert{
			Fingerprint:  strings.TrimSpace(raw.Fingerprint),
			Status:       status,
			Labels:       raw.Labels,
			Annotations:  raw.Annotations,
			StartsAt:     parseInboundTime(raw.StartsAt),
			EndsAt:       parseInboundTime(raw.EndsAt),
			GeneratorURL: raw.GeneratorURL,
			Source:       source,
		})
	}
	return out, nil
}

// parseInboundTime 宽松解析 RFC3339 时间（缺失/非法 → 零值，服务端回落入站时刻）。
func parseInboundTime(raw string) time.Time {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return time.Time{}
	}
	if ts, err := time.Parse(time.RFC3339, raw); err == nil {
		return ts.UTC()
	}
	return time.Time{}
}

// serveInbound 入站端点公共骨架：令牌校验 → 解析 → 服务层幂等摄取 →
// 逐条结果回显（AM/Prometheus 只以 source 区分审计标注）。
func serveInbound(ctx context.Context, c *app.RequestContext, source string) {
	if !inboundToken(ctx, c) {
		return
	}
	body, err := c.Body()
	if err != nil || len(body) == 0 {
		resp.Fail(ctx, c, apperrors.BadRequest("read request body failed"))
		return
	}
	alerts, err := parseInboundAlerts(body, source)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	summary, err := S().Alert.IngestExternal(ctx, alerts)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{
		"created": summary.Created, "updated": summary.Updated,
		"resolved": summary.Resolved, "skipped": summary.Skipped,
		"rejected": summary.Rejected, "results": summary.Results,
	})
}

func inboundAlertmanager(ctx context.Context, c *app.RequestContext) {
	serveInbound(ctx, c, "alertmanager")
}

func inboundPrometheus(ctx context.Context, c *app.RequestContext) {
	serveInbound(ctx, c, "prometheus")
}
