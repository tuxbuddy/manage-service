// channels.go 告警通知渠道（全局配置，超管管理）与多渠道通知分发：
//
//   - 渠道类型：webhook / email / dingtalk / wecom / feishu；
//   - 配置落库 alert_channels（ConfigJSON），含密钥/密码等敏感字段；
//     API 列表输出一律脱敏（******），更新时提交脱敏占位或空值表示保留原密钥；
//   - 通知分发：按项目、责任组、环境和级别选取渠道。未绑定项目时停发业务消息。
//   - 通道测试：超管可对已保存渠道发一条测试通知，同步返回结果。
package alert

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/smtp"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"gorm.io/gorm"

	auditsvc "github.com/tuxbuddy/manage-service/internal/app/audit"
	"github.com/tuxbuddy/manage-service/internal/conf"
	apperrors "github.com/tuxbuddy/manage-service/internal/pkg/errors"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

const (
	ChannelTypeWebhook  = "webhook"
	ChannelTypeEmail    = "email"
	ChannelTypeDingTalk = "dingtalk"
	ChannelTypeWeCom    = "wecom"
	ChannelTypeFeishu   = "feishu"
	// secretMask 渠道配置中敏感字段的脱敏占位（同时作为「更新时保留原值」的哨兵）。
	secretMask = "******"
)

// ChannelConfig 通知渠道的结构化配置（按类型取用对应字段）。
type ChannelConfig struct {
	URL        string   `json:"url,omitempty"`
	WebhookURL string   `json:"webhook_url,omitempty"`
	Secret     string   `json:"secret,omitempty"`
	SMTPHost   string   `json:"smtp_host,omitempty"`
	SMTPPort   int      `json:"smtp_port,omitempty"`
	Username   string   `json:"username,omitempty"`
	Password   string   `json:"password,omitempty"`
	From       string   `json:"from,omitempty"`
	To         []string `json:"to,omitempty"`
	UseTLS     bool     `json:"use_tls,omitempty"`
	// SecurityMode 安全模式三态（#97）：none（明文）/ starttls（明文连接后按
	// 服务器广告升级，通常 587/25）/ tls（隐式 TLS，通常 465）。缺省空 = 按
	// UseTLS 派生（存量配置行为不变）；新建渠道由前端显式下发，缺省 starttls。
	SecurityMode string `json:"security_mode,omitempty"`
}

// ChannelInput 渠道创建/更新入参。
type ChannelInput struct {
	model.ChannelScope
	Name    string          `json:"name"`
	Type    string          `json:"type"`
	Enabled *bool           `json:"enabled"`
	Config  json.RawMessage `json:"config"`
}

// ChannelView 渠道对外视图（Config 已脱敏）。
type ChannelView struct {
	model.ChannelScope
	ID            uint64         `json:"id"`
	Name          string         `json:"name"`
	Type          string         `json:"type"`
	Enabled       bool           `json:"enabled"`
	Config        map[string]any `json:"config"`
	CreatedByID   uint64         `json:"created_by_id"`
	CreatedByName string         `json:"created_by_name,omitempty"`
	CreatedAt     time.Time      `json:"created_at"`
	UpdatedAt     time.Time      `json:"updated_at"`
}

func requireChannelAdmin(operator *model.User) error {
	if operator == nil || !operator.IsSuperAdmin {
		return apperrors.Forbidden("only super admin can manage alert channels")
	}
	return nil
}

func channelTypeValid(typ string) bool {
	switch typ {
	case ChannelTypeWebhook, ChannelTypeEmail, ChannelTypeDingTalk, ChannelTypeWeCom, ChannelTypeFeishu:
		return true
	}
	return false
}

func isHTTPURL(raw string) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	return err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Host != ""
}

// normalizeChannelConfig 校验入参并回填缺省；existing 非空时保留被脱敏/留空
// 的密钥类字段（更新不要求重新输入密钥）。
func normalizeChannelConfig(typ string, raw json.RawMessage, existing *ChannelConfig) (ChannelConfig, error) {
	var cfg ChannelConfig
	if len(bytes.TrimSpace(raw)) > 0 && string(bytes.TrimSpace(raw)) != "null" {
		if err := json.Unmarshal(raw, &cfg); err != nil {
			return cfg, apperrors.BadRequest("channel config is not a valid JSON object")
		}
	}
	if existing != nil {
		if cfg.Secret == "" || cfg.Secret == secretMask {
			cfg.Secret = existing.Secret
		}
		if cfg.Password == "" || cfg.Password == secretMask {
			cfg.Password = existing.Password
		}
	}
	cfg.URL = strings.TrimSpace(cfg.URL)
	cfg.WebhookURL = strings.TrimSpace(cfg.WebhookURL)
	cfg.Secret = strings.TrimSpace(cfg.Secret)
	cfg.SMTPHost = strings.TrimSpace(cfg.SMTPHost)
	cfg.Username = strings.TrimSpace(cfg.Username)
	cfg.From = strings.TrimSpace(cfg.From)
	if cfg.URL == "" && typ == ChannelTypeWebhook {
		cfg.URL = cfg.WebhookURL
	}
	switch typ {
	case ChannelTypeWebhook:
		if !isHTTPURL(cfg.URL) {
			return cfg, apperrors.BadRequest("webhook channel requires an http(s) url")
		}
	case ChannelTypeDingTalk, ChannelTypeWeCom, ChannelTypeFeishu:
		if !isHTTPURL(cfg.WebhookURL) {
			return cfg, apperrors.BadRequest(typ + " channel requires an http(s) webhook_url")
		}
	case ChannelTypeEmail:
		if cfg.SMTPHost == "" || strings.ContainsAny(cfg.SMTPHost, " \t\r\n") {
			return cfg, apperrors.BadRequest("email channel requires smtp_host")
		}
		// 安全模式校验与派生（#97）：显式值优先；空 = 按 UseTLS 派生
		// （true=tls 隐式，false=starttls），存量渠道行为不变。
		switch cfg.SecurityMode {
		case "", "none", "starttls", "tls":
		default:
			return cfg, apperrors.BadRequest("email channel security_mode must be none, starttls or tls")
		}
		if cfg.SecurityMode == "" && cfg.UseTLS {
			cfg.SecurityMode = "tls"
		}
		if cfg.SMTPPort == 0 {
			cfg.SMTPPort = 587
			if cfg.SecurityMode == "tls" {
				cfg.SMTPPort = 465
			}
		}
		if cfg.SMTPPort < 1 || cfg.SMTPPort > 65535 {
			return cfg, apperrors.BadRequest("email channel smtp_port must be 1-65535")
		}
		if cfg.From == "" || !strings.Contains(cfg.From, "@") {
			return cfg, apperrors.BadRequest("email channel requires a valid from address")
		}
		cleaned := make([]string, 0, len(cfg.To))
		for _, to := range cfg.To {
			to = strings.TrimSpace(to)
			if to == "" {
				continue
			}
			if !strings.Contains(to, "@") {
				return cfg, apperrors.BadRequest("email channel to contains invalid address: " + to)
			}
			cleaned = append(cleaned, to)
		}
		if len(cleaned) == 0 {
			return cfg, apperrors.BadRequest("email channel requires at least one recipient in to")
		}
		cfg.To = cleaned
	default:
		return cfg, apperrors.BadRequest("channel type must be webhook, email, dingtalk, wecom or feishu")
	}
	return cfg, nil
}

func parseChannelConfig(row *model.AlertChannel) ChannelConfig {
	var cfg ChannelConfig
	if row != nil && strings.TrimSpace(row.ConfigJSON) != "" {
		_ = json.Unmarshal([]byte(row.ConfigJSON), &cfg)
	}
	return cfg
}

// maskChannelConfig 把配置序列化为 map 并脱敏敏感字段。
func maskChannelConfig(cfg ChannelConfig) map[string]any {
	raw, _ := json.Marshal(cfg)
	out := map[string]any{}
	_ = json.Unmarshal(raw, &out)
	for _, key := range []string{"secret", "password"} {
		if v, ok := out[key].(string); ok && v != "" {
			out[key] = secretMask
		}
	}
	return out
}

func channelView(row *model.AlertChannel) *ChannelView {
	cfg := parseChannelConfig(row)
	return &ChannelView{
		ChannelScope: row.ChannelScope,
		ID:           row.ID, Name: row.Name, Type: row.Type, Enabled: row.Enabled,
		Config: maskChannelConfig(cfg), CreatedByID: row.CreatedByID,
		CreatedByName: row.CreatedByName, CreatedAt: row.CreatedAt, UpdatedAt: row.UpdatedAt,
	}
}

// ListChannels 通知渠道列表（仅超管；密钥脱敏）。
func (s *Service) ListChannels(ctx context.Context, operator *model.User) ([]*ChannelView, error) {
	if err := requireChannelAdmin(operator); err != nil {
		return nil, err
	}
	rows, err := s.rules.ListChannels(ctx)
	if err != nil {
		return nil, apperrors.Wrap(apperrors.CodeDBError, "list alert channels failed", err)
	}
	views := make([]*ChannelView, 0, len(rows))
	for _, row := range rows {
		views = append(views, channelView(row))
	}
	return views, nil
}

// CreateChannel 新建通知渠道（仅超管）。
func (s *Service) CreateChannel(ctx context.Context, operator *model.User, in ChannelInput,
) (*ChannelView, error) {
	if err := requireChannelAdmin(operator); err != nil {
		return nil, err
	}
	name := strings.TrimSpace(in.Name)
	if name == "" || len(name) > 128 {
		return nil, apperrors.BadRequest("channel name is required (max 128 chars)")
	}
	typ := strings.ToLower(strings.TrimSpace(in.Type))
	if !channelTypeValid(typ) {
		return nil, apperrors.BadRequest("channel type must be webhook, email, dingtalk, wecom or feishu")
	}
	scope, err := s.scopeChannel(ctx, operator, in.ChannelScope)
	if err != nil {
		return nil, err
	}
	if scope.StatusOnly && typ != ChannelTypeWebhook {
		return nil, apperrors.BadRequest("外部状态同步仅支持 Webhook")
	}
	cfg, err := normalizeChannelConfig(typ, in.Config, nil)
	if err != nil {
		return nil, err
	}
	raw, _ := json.Marshal(cfg)
	enabled := true
	if in.Enabled != nil {
		enabled = *in.Enabled
	}
	now := s.now()
	row := &model.AlertChannel{
		ChannelScope: scope,
		Name:         name, Type: typ, Enabled: enabled, ConfigJSON: string(raw),
		CreatedByID: operator.ID, CreatedByName: operatorDisplayName(operator),
		CreatedAt: now, UpdatedAt: now,
	}
	if err := s.rules.CreateChannel(ctx, row); err != nil {
		return nil, apperrors.Wrap(apperrors.CodeDBError, "create alert channel failed", err)
	}
	s.auditChannel(ctx, operator, "create", row, 200)
	return channelView(row), nil
}

// UpdateChannel 更新通知渠道（仅超管；脱敏/空密钥保留原值）。
func (s *Service) UpdateChannel(ctx context.Context, operator *model.User, channelID uint64,
	in ChannelInput,
) (*ChannelView, error) {
	if err := requireChannelAdmin(operator); err != nil {
		return nil, err
	}
	row, err := s.loadChannel(ctx, channelID)
	if err != nil {
		return nil, err
	}
	name := strings.TrimSpace(in.Name)
	if name == "" || len(name) > 128 {
		return nil, apperrors.BadRequest("channel name is required (max 128 chars)")
	}
	typ := strings.ToLower(strings.TrimSpace(in.Type))
	if !channelTypeValid(typ) {
		return nil, apperrors.BadRequest("channel type must be webhook, email, dingtalk, wecom or feishu")
	}
	scope, err := s.scopeChannel(ctx, operator, in.ChannelScope)
	if err != nil {
		return nil, err
	}
	if scope.StatusOnly && typ != ChannelTypeWebhook {
		return nil, apperrors.BadRequest("外部状态同步仅支持 Webhook")
	}
	if row.ProjectID != 0 && scope.ProjectID != row.ProjectID {
		return nil, apperrors.BadRequest("已绑定的渠道不能移交到其他项目，请新建渠道")
	}
	oldCfg := parseChannelConfig(row)
	cfg, err := normalizeChannelConfig(typ, in.Config, &oldCfg)
	if err != nil {
		return nil, err
	}
	raw, _ := json.Marshal(cfg)
	fields := map[string]any{
		"name": name, "type": typ, "config_json": string(raw), "updated_at": s.now(),
		"project_id": scope.ProjectID, "group_name": scope.GroupName, "environment": scope.Environment, "min_severity": scope.MinSeverity, "status_only": scope.StatusOnly,
	}
	if in.Enabled != nil {
		fields["enabled"] = *in.Enabled
	}
	if err := s.rules.UpdateChannel(ctx, channelID, row.ProjectID, fields); err != nil {
		if errors.Is(err, dao.ErrDutyConflict) {
			return nil, dutyError(err)
		}
		return nil, apperrors.Wrap(apperrors.CodeDBError, "update alert channel failed", err)
	}
	fresh, err := s.loadChannel(ctx, channelID)
	if err != nil {
		return nil, err
	}
	s.auditChannel(ctx, operator, "update", fresh, 200)
	return channelView(fresh), nil
}

// DeleteChannel 删除通知渠道（仅超管）。
func (s *Service) DeleteChannel(ctx context.Context, operator *model.User, channelID uint64) error {
	if err := requireChannelAdmin(operator); err != nil {
		return err
	}
	row, err := s.loadChannel(ctx, channelID)
	if err != nil {
		return err
	}
	if err := s.rules.DeleteChannel(ctx, channelID); err != nil {
		return apperrors.Wrap(apperrors.CodeDBError, "delete alert channel failed", err)
	}
	s.auditChannel(ctx, operator, "delete", row, 200)
	return nil
}

// TestChannel 向已保存渠道发送一条测试通知（仅超管）。
func (s *Service) TestChannel(ctx context.Context, operator *model.User, channelID uint64) error {
	if err := requireChannelAdmin(operator); err != nil {
		return err
	}
	row, err := s.loadChannel(ctx, channelID)
	if err != nil {
		return err
	}
	n := testNotice()
	if err := sendChannel(ctx, row.Type, parseChannelConfig(row), n, n.payloadMap()); err != nil {
		return apperrors.BadRequest("test notification failed: " + err.Error())
	}
	return nil
}

func (s *Service) loadChannel(ctx context.Context, channelID uint64) (*model.AlertChannel, error) {
	row, err := s.rules.GetChannel(ctx, channelID)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, apperrors.NotFound("alert channel not found")
		}
		return nil, apperrors.Wrap(apperrors.CodeDBError, "load alert channel failed", err)
	}
	return row, nil
}

func (s *Service) auditChannel(ctx context.Context, operator *model.User, action string,
	row *model.AlertChannel, status int,
) {
	detail, _ := json.Marshal(map[string]any{
		"human":      fmt.Sprintf("alert channel %s: %s (%s)", action, row.Name, row.Type),
		"channel_id": row.ID, "name": row.Name, "type": row.Type,
		"enabled": row.Enabled, "result_action": action,
	})
	s.audit.Record(ctx, auditsvc.Entry{
		UserID: userIDOrZero(operator), Username: operatorDisplayName(operator),
		Action: model.AuditActionWrite, Method: "POST",
		Path: "/api/v1/alert-channels/" + action, ModuleID: "alert",
		ResourceType: "alert_channel", ResourceID: fmt.Sprintf("%d", row.ID),
		Status: status, Detail: string(detail),
		ActorType: actorTypeOf(operator), ActorID: actorIDOf(operator),
	})
}

// ---- 通知消息与发送 ----

// alertNotice 渠道无关的通知消息（由告警 payload 或测试消息构造）。
type alertNotice struct {
	Event  string // fired | resolved | failed | diagnosing | test
	Title  string
	Text   string
	fields map[string]any
}

func stateLabel(state string) string {
	switch state {
	case model.AlertStateClosed:
		return "人工关闭"
	case model.AlertStateResolved:
		return "已恢复"
	case model.AlertStateFailed:
		return "处理失败"
	case model.AlertStateDiagnosing:
		return "诊断中"
	default:
		return "告警触发"
	}
}

func noticeFromPayload(payload []byte) alertNotice {
	fields := map[string]any{}
	_ = json.Unmarshal(payload, &fields)
	str := func(key string) string {
		if v, ok := fields[key]; ok && v != nil {
			return fmt.Sprintf("%v", v)
		}
		return ""
	}
	state := str("state")
	ruleName := str("rule_name")
	kind := str("kind")
	summary := str("summary")
	severity := str("severity")
	title := fmt.Sprintf("[TuxBuddy告警] %s %s", ruleName, stateLabel(state))
	if strings.TrimSpace(ruleName) == "" {
		title = "[TuxBuddy告警] " + stateLabel(state)
	}
	switch str("event") {
	case "escalate":
		title = "[TuxBuddy告警] 超时转派 · " + str("group_name") + " · " + ruleName
	case "transfer":
		title = "[TuxBuddy告警] 转至 " + str("group_name") + " · " + ruleName
	case "assign":
		title = "[TuxBuddy告警] 已指派 · " + str("group_name") + " · " + ruleName
	case "reopen":
		title = "[TuxBuddy告警] 故障重开 · " + ruleName
	}
	var b strings.Builder
	b.WriteString(title)
	b.WriteString("\n")
	if summary != "" {
		b.WriteString("摘要: " + summary + "\n")
	}
	fmt.Fprintf(&b, "规则: %s | 类型: %s | 级别: %s\n", ruleName, kind, severity)
	if ids, ok := fields["alert_ids"].([]any); ok && len(ids) > 1 {
		// Chat and mail deliver text, so their recipients need an explicit
		// way to find the affected targets too. Keep long batches bounded.
		shown := make([]string, 0, min(len(ids), 8))
		for _, id := range ids[:min(len(ids), 8)] {
			shown = append(shown, fmt.Sprintf("#%v", id))
		}
		suffix := ""
		if len(ids) > len(shown) {
			suffix = fmt.Sprintf(" 等 %d 条", len(ids))
		}
		fmt.Fprintf(&b, "告警编号 %s%s\n", strings.Join(shown, "、"), suffix)
	} else {
		fmt.Fprintf(&b, "观测值: %s | 阈值: %s\n", str("value"), str("threshold"))
	}
	if s := str("fired_at"); s != "" {
		b.WriteString("触发时间: " + s + "\n")
	}
	if s := str("closed_at"); s != "" {
		b.WriteString("关闭时间 " + s + "  操作人 " + str("closed_by_name") + "\n")
	}
	if s := str("resolved_at"); s != "" {
		b.WriteString("恢复时间: " + s + "\n")
	}
	if s := str("suppressed_reason"); s != "" {
		b.WriteString("自动诊断: " + s + "\n")
	}
	return alertNotice{Event: state, Title: title, Text: strings.TrimRight(b.String(), "\n"), fields: fields}
}

func testNotice() alertNotice {
	return alertNotice{
		Event: "test",
		Title: "[TuxBuddy告警] 通知渠道测试",
		Text:  "[TuxBuddy告警] 通知渠道测试\n这是一条来自 TuxBuddy manage 的测试通知；收到即表示渠道配置可用。",
		fields: map[string]any{
			"event": "test", "title": "通知渠道测试",
			"text": "这是一条来自 TuxBuddy manage 的测试通知；收到即表示渠道配置可用。",
		},
	}
}

func (n alertNotice) payloadMap() map[string]any {
	out := map[string]any{}
	for k, v := range n.fields {
		out[k] = v
	}
	out["title"] = n.Title
	out["text"] = n.Text
	return out
}

func (n alertNotice) markdown() string {
	return "### " + n.Title + "\n\n" + strings.ReplaceAll(n.Text, n.Title+"\n", "")
}

// A worker receives one project-scoped destination. A queued message never
// reuses an old process-wide list of enabled channels.
type channelNotifier struct{ channel *model.AlertChannel }

// channelRateWindow 每渠道固定窗口分钟计数（key → 窗口起点 + 已发条数）。
var channelRateState = struct {
	mu   sync.Mutex
	sent map[string][2]int64 // key → [窗口起点 unix 分钟, 计数]
}{sent: map[string][2]int64{}}

func channelRatePerMinute() int {
	return alertSwitchInt("ALERT_NOTIFY_RATE_PER_MIN", 0,
		func(a conf.AlertConfig) int { return a.NotifyRateLimitPerMinute })
}

// allowChannelSend 每渠道限速判定；0 = 不限速。
func allowChannelSend(key string) bool {
	limit := channelRatePerMinute()
	if limit <= 0 {
		return true
	}
	minute := time.Now().Unix() / 60
	channelRateState.mu.Lock()
	defer channelRateState.mu.Unlock()
	cur, ok := channelRateState.sent[key]
	if !ok || cur[0] != minute {
		channelRateState.sent[key] = [2]int64{minute, 1}
		return true
	}
	if cur[1] >= int64(limit) {
		return false
	}
	channelRateState.sent[key] = [2]int64{minute, cur[1] + 1}
	return true
}

// Only a selected destination may be called. Never broadcast a payload with
// missing project information, even when no policy has been configured.
func (dest channelNotifier) Notify(ctx context.Context, payload []byte) error {
	ch := dest.channel
	var scope struct {
		ProjectID uint64 `json:"project_id"`
	}
	if ch == nil || !ch.Enabled || ch.ProjectID == 0 || json.Unmarshal(payload, &scope) != nil || scope.ProjectID != ch.ProjectID {
		return errors.New("channel project mismatch")
	}
	key := fmt.Sprintf("%d:%d", ch.ProjectID, ch.ID)
	if !allowChannelSend(key) {
		return errors.New("rate limited")
	}
	if ch.StatusOnly {
		if ch.Type != ChannelTypeWebhook {
			return errors.New("invalid sync channel")
		}
		var status map[string]any
		if err := json.Unmarshal(payload, &status); err != nil {
			return err
		}
		return sendChannel(ctx, ch.Type, parseChannelConfig(ch), alertNotice{}, status)
	}
	n := noticeFromPayload(payload)
	if href, ok := n.fields["link"].(string); ok && href != "" {
		n.Text += "\n故障记录 " + href
	}
	return sendChannel(ctx, ch.Type, parseChannelConfig(ch), n, n.payloadMap())
}

func sendChannel(ctx context.Context, typ string, cfg ChannelConfig, n alertNotice, payload map[string]any) error {
	switch typ {
	case ChannelTypeWebhook:
		// 通用 webhook 只看 HTTP 状态码（#93）：很多内部网关/运维平台以
		// {"code":200,"message":"ok"} 表示成功，业务码判定误判为失败会让
		// 告警挂上 notify_error 且多渠道分发整体报错。业务码只对已知形态
		// 的 IM 渠道生效。
		return postJSON(ctx, cfg.URL, payload, nil)
	case ChannelTypeDingTalk:
		target := cfg.WebhookURL
		if cfg.Secret != "" {
			ts := strconv.FormatInt(time.Now().UnixMilli(), 10)
			sign := dingTalkSign(ts, cfg.Secret)
			sep := "?"
			if strings.Contains(target, "?") {
				sep = "&"
			}
			target = target + sep + "timestamp=" + ts + "&sign=" + url.QueryEscape(sign)
		}
		return postJSON(ctx, target, map[string]any{
			"msgtype":  "markdown",
			"markdown": map[string]any{"title": n.Title, "text": n.markdown()},
		}, []string{"errcode"})
	case ChannelTypeWeCom:
		return postJSON(ctx, cfg.WebhookURL, map[string]any{
			"msgtype":  "markdown",
			"markdown": map[string]any{"content": n.markdown()},
		}, []string{"errcode"})
	case ChannelTypeFeishu:
		// 新版群机器人返回 {"code":0}，旧版返回 {"StatusCode":0}：两个键都看
		//（缺失的键不算失败）。
		return postJSON(ctx, cfg.WebhookURL, map[string]any{
			"msg_type": "text",
			"content":  map[string]any{"text": n.Text},
		}, []string{"code", "StatusCode"})
	case ChannelTypeEmail:
		return sendEmail(ctx, cfg, n)
	default:
		return fmt.Errorf("unsupported channel type %q", typ)
	}
}

func dingTalkSign(timestamp, secret string) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(timestamp + "\n" + secret))
	return base64.StdEncoding.EncodeToString(mac.Sum(nil))
}

var channelHTTPClient = &http.Client{Timeout: 10 * time.Second}

// postJSON 发送一条 JSON 通知；bizCodeKeys 非空时对响应体里的这些键做
// 「非 0 即失败」判定（IM 群机器人常以 HTTP 200 + 业务码返回失败），缺失
// 的键不算失败；通用 webhook 传 nil = 只看 HTTP 状态码（#93）。
func postJSON(ctx context.Context, target string, body any, bizCodeKeys []string) error {
	data, err := json.Marshal(body)
	if err != nil {
		return fmt.Errorf("marshal payload: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(data))
	if err != nil {
		return fmt.Errorf("build request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := channelHTTPClient.Do(req)
	if err != nil {
		return fmt.Errorf("post: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return fmt.Errorf("http %d: %s", resp.StatusCode, strings.TrimSpace(string(respBody)))
	}
	if len(bizCodeKeys) == 0 {
		return nil
	}
	var result map[string]any
	if json.Unmarshal(respBody, &result) == nil {
		for _, key := range bizCodeKeys {
			if v, ok := result[key]; ok {
				if num, ok := v.(float64); ok && num != 0 {
					return fmt.Errorf("webhook rejected: %s=%v (%v)", key, v, result["errmsg"])
				}
			}
		}
	}
	return nil
}

// emailSendTimeout 单封邮件的整体预算：连接、TLS 握手与整个 SMTP 会话共用
// 一条连接 deadline（#92：net/smtp 无超时，SMTP 黑洞曾可把评估器永久卡死）。
const emailSendTimeout = 15 * time.Second

func sendEmail(ctx context.Context, cfg ChannelConfig, n alertNotice) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	to := make([]string, 0, len(cfg.To))
	for _, addr := range cfg.To {
		if addr = strings.TrimSpace(addr); addr != "" {
			to = append(to, addr)
		}
	}
	if len(to) == 0 || cfg.From == "" {
		return errors.New("email channel missing from/to")
	}
	subject := mime.QEncoding.Encode("utf-8", n.Title)
	// Date / Message-ID：反垃圾的基本要素，此前一直缺失（#97）。
	msgIDHost := "localhost"
	if h, herr := os.Hostname(); herr == nil && h != "" {
		msgIDHost = h
	}
	msgID := fmt.Sprintf("<alert.%d@%s>", time.Now().UnixNano(), msgIDHost)
	msg := []byte("To: " + strings.Join(to, ", ") + "\r\n" +
		"From: " + cfg.From + "\r\n" +
		"Subject: " + subject + "\r\n" +
		"Date: " + time.Now().Format(time.RFC1123Z) + "\r\n" +
		"Message-ID: " + msgID + "\r\n" +
		"MIME-Version: 1.0\r\n" +
		"Content-Type: text/plain; charset=UTF-8\r\n\r\n" +
		n.Text + "\r\n")
	// 安全模式解析（#97）：显式 security_mode 优先；空 = 按 UseTLS 派生
	// （存量配置行为不变）。none=明文不升级；starttls=按广告升级；
	// tls=隐式 TLS。
	mode := cfg.SecurityMode
	if mode == "" {
		if cfg.UseTLS {
			mode = "tls"
		} else {
			mode = "starttls"
		}
	}
	addr := net.JoinHostPort(cfg.SMTPHost, strconv.Itoa(cfg.SMTPPort))
	// ctx 已带更近的 deadline 时沿用；否则给整体预算。
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, emailSendTimeout)
		defer cancel()
	}
	dialer := &net.Dialer{}
	conn, err := dialer.DialContext(ctx, "tcp", addr)
	if err != nil {
		return fmt.Errorf("smtp dial: %w", err)
	}
	if d, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(d)
	}
	if mode == "tls" {
		conn = tls.Client(conn, &tls.Config{ServerName: cfg.SMTPHost, MinVersion: tls.VersionTLS12})
	}
	client, err := smtp.NewClient(conn, cfg.SMTPHost)
	if err != nil {
		_ = conn.Close()
		return fmt.Errorf("smtp client: %w", err)
	}
	defer func() { _ = client.Close() }()
	if mode == "starttls" {
		if ok, _ := client.Extension("STARTTLS"); ok {
			if err := client.StartTLS(&tls.Config{ServerName: cfg.SMTPHost, MinVersion: tls.VersionTLS12}); err != nil {
				return fmt.Errorf("smtp starttls: %w", err)
			}
		}
	}
	var auth smtp.Auth
	if cfg.Username != "" {
		auth = smtp.PlainAuth("", cfg.Username, cfg.Password, cfg.SMTPHost)
	}
	if auth != nil {
		if ok, _ := client.Extension("AUTH"); ok {
			if err := client.Auth(auth); err != nil {
				return fmt.Errorf("smtp auth: %w", err)
			}
		}
	}
	if err := client.Mail(cfg.From); err != nil {
		return fmt.Errorf("smtp mail from: %w", err)
	}
	for _, rcpt := range to {
		if err := client.Rcpt(rcpt); err != nil {
			return fmt.Errorf("smtp rcpt: %w", err)
		}
	}
	w, err := client.Data()
	if err != nil {
		return fmt.Errorf("smtp data: %w", err)
	}
	if _, err := w.Write(msg); err != nil {
		return fmt.Errorf("smtp write: %w", err)
	}
	if err := w.Close(); err != nil {
		return fmt.Errorf("smtp close data: %w", err)
	}
	return client.Quit()
}

// RulePresets 常用基础监控告警规则模板（前端「从模板创建」一键填充）：
// CPU / 内存 / 磁盘使用率阈值与 1 分钟负载。
func RulePresets() []map[string]any {
	return []map[string]any{
		{
			"key": "cpu_usage_high", "name": "CPU 使用率过高",
			"description": "CPU 使用率持续高于 90%",
			"source":      model.AlertSourceMetric, "kind": "cpu_usage",
			"comparator": model.AlertComparatorAbove, "threshold": 90,
			"duration_sec": 300, "severity": "critical",
		},
		{
			"key": "mem_usage_high", "name": "内存使用率过高",
			"description": "内存使用率持续高于 90%",
			"source":      model.AlertSourceMetric, "kind": "mem_usage",
			"comparator": model.AlertComparatorAbove, "threshold": 90,
			"duration_sec": 300, "severity": "critical",
		},
		{
			"key": "disk_usage_high", "name": "磁盘使用率过高",
			"description": "根文件系统使用率持续高于 90%",
			"source":      model.AlertSourceMetric, "kind": "disk_usage",
			"comparator": model.AlertComparatorAbove, "threshold": 90,
			"duration_sec": 300, "severity": "critical",
		},
		{
			"key": "load1_high", "name": "1 分钟负载过高",
			"description": "1 分钟负载持续高于 8",
			"source":      model.AlertSourceMetric, "kind": "load1",
			"comparator": model.AlertComparatorAbove, "threshold": 8,
			"duration_sec": 300, "severity": "warning",
		},
	}
}
