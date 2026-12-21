// oidc_test.go OIDC 登录端点（issue #23）的 handler 层回归：
// 缺省关闭时的端点行为（status 恒可读、login/callback/登出联动全部拒绝）
// 与参数校验——完整授权链路（discovery/PKCE/nonce/JIT/登出联动）在
// internal/app/auth 的 mock IdP 测试覆盖。
package parity

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/cloudwego/hertz/pkg/app/server"
	"github.com/cloudwego/hertz/pkg/common/ut"

	authsvc "github.com/tuxbuddy/manage-service/internal/app/auth"
	"github.com/tuxbuddy/manage-service/internal/conf"
	"github.com/tuxbuddy/manage-service/internal/repo/db"
)

// newOIDCDisabledEnv 缺省（未配置 OIDC）的登录面环境。
func newOIDCDisabledEnv(t *testing.T) *server.Hertz {
	t.Helper()
	if err := db.Init(&conf.DatabaseConfig{Driver: "sqlite", DBName: ":memory:"}); err != nil {
		t.Fatalf("db init: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.AutoMigrate(); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	old := conf.GlobalConfig
	conf.GlobalConfig = &conf.Config{Auth: conf.AuthConfig{
		JWTSecret: "oidc-handler-test", TokenTTLHours: 1, AdminInitialPassword: "x-pass",
		// OIDC 零值 = 缺省关闭（issue #23 判据「disabled-by-default」）。
	}}
	t.Cleanup(func() { conf.GlobalConfig = old })
	authsvc.ResetDefaultForTest()
	t.Cleanup(authsvc.ResetDefaultForTest)

	h := server.New()
	RegisterOIDC(h)
	return h
}

// oidcRequest 发请求，返回状态与 JSON 载荷。
func oidcRequest(t *testing.T, h *server.Hertz, method, path, body string) (int, map[string]any) {
	t.Helper()
	var b *ut.Body
	if body != "" {
		b = &ut.Body{Body: strings.NewReader(body), Len: len(body)}
	}
	headers := []ut.Header{{Key: "Content-Type", Value: "application/x-www-form-urlencoded"}}
	rec := ut.PerformRequest(h.Engine, method, path, b, headers...)
	var envelope map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &envelope)
	return rec.Code, envelope
}

// TestOIDCHandlerDisabledByDefault 缺省关闭：status 公开可读（enabled=false），
// login/callback/back-channel 一律拒绝且不泄露内部细节。
func TestOIDCHandlerDisabledByDefault(t *testing.T) {
	h := newOIDCDisabledEnv(t)

	code, data := oidcRequest(t, h, http.MethodGet, "/api/v1/auth/oidc/status", "")
	if code != 200 {
		t.Fatalf("status code=%d data=%v", code, data)
	}
	payload, _ := data["data"].(map[string]any)
	if payload == nil || payload["enabled"] != false {
		t.Fatalf("status data = %v, want enabled=false", data)
	}

	// login：302 跳转被拒绝（缺省关闭 → 403 错误信封，非重定向）。
	code, data = oidcRequest(t, h, http.MethodGet, "/api/v1/auth/oidc/login", "")
	if code != 403 {
		t.Fatalf("login code=%d data=%v, want 403", code, data)
	}

	// callback：缺省关闭 → 302 登录页 sso_error=sso_disabled（不换票、不建会话）。
	rec := ut.PerformRequest(h.Engine, http.MethodGet,
		"/api/v1/auth/oidc/callback?code=x&state=y", nil)
	if rec.Code != http.StatusFound {
		t.Fatalf("callback code=%d, want 302 sso_error redirect", rec.Code)
	}
	if loc := rec.Header().Get("Location"); loc != "/#/manage/sso/callback?sso_error=sso_disabled" {
		t.Fatalf("callback location = %q, want sso_disabled redirect", loc)
	}

	// back-channel：缺省关闭 → 403；启用缺 token 的参数校验在 auth 层测试。
	code, data = oidcRequest(t, h, http.MethodPost,
		"/api/v1/auth/oidc/backchannel-logout", "logout_token=x")
	if code != 403 {
		t.Fatalf("back-channel code=%d data=%v, want 403", code, data)
	}
}

// TestOIDCBackChannelMissingToken 启用态下缺 logout_token → 400
// （参数校验先于验签，避免无谓的 discovery/验签开销）。
func TestOIDCBackChannelMissingToken(t *testing.T) {
	h := newOIDCDisabledEnv(t)
	// 直接以启用配置重建（issuer 指向不可达地址——本用例不触发 discovery）。
	old := conf.GlobalConfig
	conf.GlobalConfig = &conf.Config{Auth: conf.AuthConfig{
		JWTSecret: "oidc-handler-test", TokenTTLHours: 1,
		Cookie: conf.AuthCookieConfig{Enabled: true, SecureMode: "auto", SameSite: "lax", CSRFEnabled: true},
		OIDC: conf.AuthOIDCConfig{
			Enabled: true, IssuerURL: "http://127.0.0.1:1", ClientID: "c", ClientSecret: "test",
			RedirectURL: "http://localhost/cb",
		},
	}}
	t.Cleanup(func() { conf.GlobalConfig = old })
	authsvc.ResetDefaultForTest()
	t.Cleanup(authsvc.ResetDefaultForTest)

	code, data := oidcRequest(t, h, http.MethodPost,
		"/api/v1/auth/oidc/backchannel-logout", "")
	if code != 400 {
		t.Fatalf("code=%d data=%v, want 400", code, data)
	}
}

// TestOIDCCallbackRedirectURLs 回调落地页 URL：成功只带站内 redirect（不携带
// token），非法 redirect 回落 /manage/workbench；错误带白名单 code，state 已
// 验真时保留合法的 redirect 供重试。
func TestOIDCCallbackRedirectURLs(t *testing.T) {
	if got := oidcCallbackSuccessURL("/manage/dashboard?project_id=7"); got !=
		"/#/manage/sso/callback?redirect=%2Fmanage%2Fdashboard%3Fproject_id%3D7" {
		t.Fatalf("legacy deep link = %q", got)
	}
	if got := oidcCallbackSuccessURL("/manage/instances/1?tab=overview"); got !=
		"/#/manage/sso/callback?redirect=%2Fmanage%2Finstances%2F1%3Ftab%3Doverview" {
		t.Fatalf("success url = %q", got)
	}
	if got := oidcCallbackSuccessURL("//evil.example/x"); got !=
		"/#/manage/sso/callback?redirect=%2Fmanage%2Fworkbench" {
		t.Fatalf("illegal redirect fallback = %q", got)
	}
	if got := oidcCallbackSuccessURL(""); got !=
		"/#/manage/sso/callback?redirect=%2Fmanage%2Fworkbench" {
		t.Fatalf("empty redirect fallback = %q", got)
	}
	if got := oidcCallbackErrorURL(authsvc.OIDCErrStateInvalid, ""); got !=
		"/#/manage/sso/callback?sso_error=state_invalid" {
		t.Fatalf("error url = %q", got)
	}
	if got := oidcCallbackErrorURL(authsvc.OIDCErrExchangeFailed, "/manage/instances/1?tab=overview"); got !=
		"/#/manage/sso/callback?redirect=%2Fmanage%2Finstances%2F1%3Ftab%3Doverview&sso_error=exchange_failed" {
		t.Fatalf("error url with redirect = %q", got)
	}
	if got := oidcCallbackErrorURL(authsvc.OIDCErrExchangeFailed, "//evil.example/x"); got !=
		"/#/manage/sso/callback?sso_error=exchange_failed" {
		t.Fatalf("error url illegal redirect = %q", got)
	}
}
