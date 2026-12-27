// channels_test.go 通知渠道 CRUD/脱敏/发送 与 规则模板测试。
package alert

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

func TestChannelCRUDAndMasking(t *testing.T) {
	svc, _, _, admin, _, _, _ := setup(t)
	ctx := context.Background()
	nonAdmin := &model.User{ID: 999, Username: "member", IsSuperAdmin: false}

	if _, err := svc.ListChannels(ctx, nonAdmin); err == nil {
		t.Fatal("non-super-admin should not list alert channels")
	}
	if _, err := svc.CreateChannel(ctx, nonAdmin, ChannelInput{
		Name: "x", Type: "webhook", Config: json.RawMessage(`{"url":"http://127.0.0.1:9/x"}`),
	}); err == nil {
		t.Fatal("non-super-admin should not create alert channel")
	}

	// 创建钉钉渠道：secret 落库保存但输出脱敏。
	view, err := svc.CreateChannel(ctx, admin, ChannelInput{
		Name: "运维钉钉群", Type: "dingtalk",
		Config: json.RawMessage(`{"webhook_url":"https://oapi.dingtalk.com/robot/send?access_token=t","secret":"SECabc"}`),
	})
	if err != nil {
		t.Fatalf("create dingtalk channel: %v", err)
	}
	if view.Config["secret"] != secretMask {
		t.Fatalf("secret not masked in view: %v", view.Config["secret"])
	}
	if view.Config["webhook_url"] == "" {
		t.Fatalf("webhook_url missing in view: %v", view.Config)
	}
	row, err := dao.NewAlertRepository().GetChannel(ctx, view.ID)
	if err != nil {
		t.Fatalf("load channel row: %v", err)
	}
	if got := parseChannelConfig(row).Secret; got != "SECabc" {
		t.Fatalf("secret not stored: %q", got)
	}

	// 更新时提交脱敏占位 → 保留原 secret；改名生效。
	disabled := false
	updated, err := svc.UpdateChannel(ctx, admin, view.ID, ChannelInput{
		Name: "运维钉钉群2", Type: "dingtalk", Enabled: &disabled,
		Config: json.RawMessage(`{"webhook_url":"https://oapi.dingtalk.com/robot/send?access_token=t2","secret":"******"}`),
	})
	if err != nil {
		t.Fatalf("update channel: %v", err)
	}
	if updated.Name != "运维钉钉群2" || updated.Enabled {
		t.Fatalf("update fields not applied: %+v", updated)
	}
	row, _ = dao.NewAlertRepository().GetChannel(ctx, view.ID)
	if got := parseChannelConfig(row).Secret; got != "SECabc" {
		t.Fatalf("masked secret overwritten on update: %q", got)
	}

	// 校验失败用例。
	bad := []ChannelInput{
		{Name: "", Type: "webhook", Config: json.RawMessage(`{"url":"http://x.example"}`)},
		{Name: "bad-type", Type: "sms", Config: json.RawMessage(`{}`)},
		{Name: "bad-url", Type: "webhook", Config: json.RawMessage(`{"url":"ftp://x.example"}`)},
		{Name: "bad-email", Type: "email", Config: json.RawMessage(`{"smtp_host":"smtp.example.com","from":"a@b.com","to":[]}`)},
		{Name: "bad-ding", Type: "dingtalk", Config: json.RawMessage(`{"webhook_url":""}`)},
	}
	for _, in := range bad {
		if _, err := svc.CreateChannel(ctx, admin, in); err == nil {
			t.Fatalf("invalid channel accepted: %+v", in)
		}
	}

	// 删除。
	if err := svc.DeleteChannel(ctx, admin, view.ID); err != nil {
		t.Fatalf("delete channel: %v", err)
	}
	if _, err := dao.NewAlertRepository().GetChannel(ctx, view.ID); err == nil {
		t.Fatal("channel still present after delete")
	}
}

func TestChannelTypeEnabledToggleIsolation(t *testing.T) {
	svc, _, _, admin, _, _, _ := setup(t)
	ctx := context.Background()
	ch, err := svc.CreateChannel(ctx, admin, ChannelInput{
		Name: "hook", Type: "webhook", Config: json.RawMessage(`{"url":"http://127.0.0.1:9/hook"}`),
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if !ch.Enabled {
		t.Fatal("channel should default enabled")
	}
	enabled := false
	if _, err := svc.UpdateChannel(ctx, admin, ch.ID, ChannelInput{
		Name: "hook", Type: "webhook", Enabled: &enabled,
		Config: json.RawMessage(`{"url":"http://127.0.0.1:9/hook"}`),
	}); err != nil {
		t.Fatalf("disable: %v", err)
	}
	rows, err := dao.NewAlertRepository().ListEnabledChannels(ctx)
	if err != nil {
		t.Fatalf("list enabled: %v", err)
	}
	for _, row := range rows {
		if row.ID == ch.ID {
			t.Fatal("disabled channel still returned by ListEnabledChannels")
		}
	}
}

func TestChannelSenders(t *testing.T) {
	type captured struct {
		path  string
		query string
		body  map[string]any
	}
	var mu sync.Mutex
	var got []captured
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		_ = json.Unmarshal(raw, &body)
		mu.Lock()
		got = append(got, captured{path: r.URL.Path, query: r.URL.RawQuery, body: body})
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"errcode":0,"code":0}`))
	}))
	defer srv.Close()

	ctx := context.Background()
	msg := noticeFromPayload([]byte(`{"rule_name":"cpu-high","kind":"cpu_usage","severity":"critical","state":"firing","value":95,"threshold":90,"summary":"节点 a 命中"}`))

	if err := sendChannel(ctx, ChannelTypeWebhook, ChannelConfig{URL: srv.URL + "/hook"}, msg, msg.payloadMap()); err != nil {
		t.Fatalf("webhook send: %v", err)
	}
	if err := sendChannel(ctx, ChannelTypeDingTalk, ChannelConfig{WebhookURL: srv.URL + "/ding", Secret: "SECxyz"}, msg, msg.payloadMap()); err != nil {
		t.Fatalf("dingtalk send: %v", err)
	}
	if err := sendChannel(ctx, ChannelTypeWeCom, ChannelConfig{WebhookURL: srv.URL + "/wecom"}, msg, msg.payloadMap()); err != nil {
		t.Fatalf("wecom send: %v", err)
	}
	if err := sendChannel(ctx, ChannelTypeFeishu, ChannelConfig{WebhookURL: srv.URL + "/feishu"}, msg, msg.payloadMap()); err != nil {
		t.Fatalf("feishu send: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(got) != 4 {
		t.Fatalf("expected 4 captures, got %d", len(got))
	}
	if got[0].path != "/hook" || got[0].body["rule_name"] != "cpu-high" || got[0].body["title"] == nil {
		t.Fatalf("webhook payload unexpected: %+v", got[0].body)
	}
	if got[1].path != "/ding" || !strings.Contains(got[1].query, "timestamp=") || !strings.Contains(got[1].query, "sign=") {
		t.Fatalf("dingtalk signed query missing: %q", got[1].query)
	}
	if got[1].body["msgtype"] != "markdown" {
		t.Fatalf("dingtalk msgtype unexpected: %+v", got[1].body)
	}
	if got[2].path != "/wecom" || got[2].body["msgtype"] != "markdown" {
		t.Fatalf("wecom payload unexpected: %+v", got[2].body)
	}
	if got[3].path != "/feishu" || got[3].body["msg_type"] != "text" {
		t.Fatalf("feishu payload unexpected: %+v", got[3].body)
	}

	// 业务错误码（HTTP 200 + errcode != 0）必须视为发送失败。
	badSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"errcode":310000,"errmsg":"keywords not in content"}`))
	}))
	defer badSrv.Close()
	if err := sendChannel(ctx, ChannelTypeDingTalk, ChannelConfig{WebhookURL: badSrv.URL}, msg, msg.payloadMap()); err == nil {
		t.Fatal("dingtalk errcode!=0 should be reported as error")
	}
}

func TestChannelNotifierDispatchAndTestChannel(t *testing.T) {
	svc, _, _, admin, project, _, _ := setup(t)
	ctx := context.Background()
	var mu sync.Mutex
	var count int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		count++
		mu.Unlock()
		_, _ = w.Write([]byte(`{"errcode":0}`))
	}))
	defer srv.Close()

	view, err := svc.CreateChannel(ctx, admin, ChannelInput{
		Name: "测试 Webhook", Type: "webhook", ChannelScope: model.ChannelScope{ProjectID: project.ID},
		Config: json.RawMessage(`{"url":"` + srv.URL + `/hook"}`),
	})
	if err != nil {
		t.Fatalf("create channel: %v", err)
	}
	if err := svc.TestChannel(ctx, admin, view.ID); err != nil {
		t.Fatalf("test channel: %v", err)
	}
	// 多渠道分发（DB 渠道）应把触发 payload 送达。
	payload := []byte(`{"project_id":1,"rule_name":"磁盘告警","kind":"disk_usage","severity":"critical","state":"firing","value":95,"threshold":90,"summary":"磁盘使用率过高"}`)
	channel, err := svc.rules.GetChannel(ctx, view.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := (channelNotifier{channel: channel}).Notify(ctx, payload); err != nil {
		t.Fatalf("notify dispatch: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if count < 2 {
		t.Fatalf("expected test + notify deliveries, got %d", count)
	}
}

func TestRulePresets(t *testing.T) {
	presets := RulePresets()
	if len(presets) < 4 {
		t.Fatalf("expected at least 4 presets, got %d", len(presets))
	}
	seen := map[string]bool{}
	for _, p := range presets {
		kind, _ := p["kind"].(string)
		seen[kind] = true
		if p["source"] != model.AlertSourceMetric {
			t.Fatalf("preset %v source should be metric", p["key"])
		}
		if p["threshold"].(int) <= 0 {
			t.Fatalf("preset %v threshold must be positive", p["key"])
		}
	}
	for _, want := range []string{"cpu_usage", "mem_usage", "disk_usage", "load1"} {
		if !seen[want] {
			t.Fatalf("preset missing for metric %s", want)
		}
	}
}

// TestBizCodeOnlyAppliesToKnownChannelShapes 业务码判定只对 IM 渠道生效（#93）：
// 通用 webhook 返回 {"code":200}（HTTP 200）必须判成功；wecom errcode!=0、
// 飞书 code!=0 与旧版 StatusCode!=0 仍判失败；飞书旧版 StatusCode=0 判成功。
func TestBizCodeOnlyAppliesToKnownChannelShapes(t *testing.T) {
	ctx := context.Background()
	msg := noticeFromPayload([]byte(`{"rule_name":"cpu-high","state":"firing","value":95}`))

	serving := func(t *testing.T, body string) string {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(body))
		}))
		t.Cleanup(srv.Close)
		return srv.URL
	}

	// 通用 webhook：HTTP 200 + 业务码 200 = 成功（此前被误判为失败）。
	if err := sendChannel(ctx, ChannelTypeWebhook, ChannelConfig{URL: serving(t, `{"code":200,"message":"ok"}`)},
		msg, msg.payloadMap()); err != nil {
		t.Fatalf("generic webhook code:200 must succeed: %v", err)
	}
	// 通用 webhook：HTTP 200 + StatusCode 200 = 成功。
	if err := sendChannel(ctx, ChannelTypeWebhook, ChannelConfig{URL: serving(t, `{"StatusCode":200}`)},
		msg, msg.payloadMap()); err != nil {
		t.Fatalf("generic webhook StatusCode:200 must succeed: %v", err)
	}
	// wecom：errcode != 0 = 失败。
	if err := sendChannel(ctx, ChannelTypeWeCom, ChannelConfig{WebhookURL: serving(t, `{"errcode":94000,"errmsg":"api unauthorized"}`)},
		msg, msg.payloadMap()); err == nil {
		t.Fatal("wecom errcode!=0 must fail")
	}
	// 飞书新版：code != 0 = 失败。
	if err := sendChannel(ctx, ChannelTypeFeishu, ChannelConfig{WebhookURL: serving(t, `{"code":19021,"msg":"sign match fail"}`)},
		msg, msg.payloadMap()); err == nil {
		t.Fatal("feishu code!=0 must fail")
	}
	// 飞书旧版：StatusCode != 0 = 失败。
	if err := sendChannel(ctx, ChannelTypeFeishu, ChannelConfig{WebhookURL: serving(t, `{"StatusCode":500}`)},
		msg, msg.payloadMap()); err == nil {
		t.Fatal("feishu legacy StatusCode!=0 must fail")
	}
	// 飞书旧版：StatusCode = 0 = 成功。
	if err := sendChannel(ctx, ChannelTypeFeishu, ChannelConfig{WebhookURL: serving(t, `{"StatusCode":0}`)},
		msg, msg.payloadMap()); err != nil {
		t.Fatalf("feishu legacy StatusCode:0 must succeed: %v", err)
	}
	// dingtalk：errcode != 0 = 失败（既有语义保持）。
	if err := sendChannel(ctx, ChannelTypeDingTalk, ChannelConfig{WebhookURL: serving(t, `{"errcode":310000,"errmsg":"keywords"}`)},
		msg, msg.payloadMap()); err == nil {
		t.Fatal("dingtalk errcode!=0 must fail")
	}
}
