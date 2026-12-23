package auth

import (
	"context"
	"net/url"
	"testing"

	"github.com/tuxbuddy/manage-service/internal/conf"
	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

func TestSanitizeReturnTo(t *testing.T) {
	valid := []string{"/", "/manage/dashboard", "/manage/dashboard?project_id=1", "/manage/instances/1"}
	for _, v := range valid {
		if got := SanitizeReturnTo(v); got != v {
			t.Fatalf("SanitizeReturnTo(%q) = %q, want unchanged", v, got)
		}
	}
	invalid := []string{"", "//evil.example/x", "https://evil.example", "javascript:alert(1)", "/a\nb", "/a\\b", "/a\tb"}
	for _, v := range invalid {
		if got := SanitizeReturnTo(v); got != "" {
			t.Fatalf("SanitizeReturnTo(%q) = %q, want empty", v, got)
		}
	}
}

// TestOIDCStatusRequiresCookieMode OIDC 只支持 cookie 会话：cookie 关闭时
// OIDCEnabled=false（status.enabled=false），登录入口整体不可用。
func TestOIDCStatusRequiresCookieMode(t *testing.T) {
	m := newMockOIDCProvider(t)
	s := newOIDCTestService(t, m, nil)
	if !s.OIDCEnabled() {
		t.Fatal("cookie enabled + OIDC configured should enable OIDC")
	}
	s.cookie.enabled = false
	if s.OIDCEnabled() {
		t.Fatal("cookie disabled must disable OIDC")
	}
	if status := s.OIDCStatus("http://localhost"); status["enabled"] != false {
		t.Fatalf("status.enabled = %v, want false", status["enabled"])
	}
	if _, _, _, err := s.OIDCAuthorizeURL(context.Background()); err == nil {
		t.Fatal("login must fail when cookie mode is disabled")
	}
}

// TestOIDCAuthorizeOriginWhitelistAndStateContext origin 白名单选定 redirect_uri，
// redirect_uri 与 return_to 写入加密 state；非法 origin 拒绝、非法 return_to 丢弃。
func TestOIDCAuthorizeOriginWhitelistAndStateContext(t *testing.T) {
	m := newMockOIDCProvider(t)
	s := newOIDCTestService(t, m, func(c *conf.AuthOIDCConfig) {
		c.RedirectURL = ""
		c.PublicOrigins = []string{"https://console.example.com/ "}
	})
	ctx := context.Background()

	if s.OIDCStatus("https://console.example.com")["enabled"] != true || s.OIDCStatus("https://other.example.com")["enabled"] != false {
		t.Fatal("status must reflect the request origin")
	}
	authURL, sealed, state, err := s.OIDCAuthorizeURL(ctx, OIDCAuthorizeOption{
		RequestOrigin: "https://console.example.com",
		ReturnTo:      "/manage/instances/1?tab=overview",
	})
	if err != nil {
		t.Fatalf("authorize with allowed origin: %v", err)
	}
	u, err := url.Parse(authURL)
	if err != nil {
		t.Fatalf("parse auth url: %v", err)
	}
	if got := u.Query().Get("redirect_uri"); got != "https://console.example.com/api/v1/auth/oidc/callback" {
		t.Fatalf("redirect_uri = %q", got)
	}
	rec, err := s.openOIDCState(sealed)
	if err != nil {
		t.Fatalf("open state: %v", err)
	}
	if rec.State != state || rec.RedirectURI != "https://console.example.com/api/v1/auth/oidc/callback" ||
		rec.ReturnTo != "/manage/instances/1?tab=overview" {
		t.Fatalf("state context wrong: %+v", rec)
	}

	// origin 不在白名单 → 400 且不产生跳转。
	if _, _, _, err := s.OIDCAuthorizeURL(ctx, OIDCAuthorizeOption{RequestOrigin: "https://evil.example"}); err == nil {
		t.Fatal("unlisted origin must be rejected")
	}
	// 非法 return_to 被丢弃，不影响发起授权。
	_, sealed2, _, err := s.OIDCAuthorizeURL(ctx, OIDCAuthorizeOption{
		RequestOrigin: "https://console.example.com",
		ReturnTo:      "//evil.example/x",
	})
	if err != nil {
		t.Fatalf("authorize with invalid return_to should still work: %v", err)
	}
	rec2, err := s.openOIDCState(sealed2)
	if err != nil || rec2.ReturnTo != "" {
		t.Fatalf("invalid return_to must be dropped: %+v err=%v", rec2, err)
	}
}

// TestOIDCCallbackUsesStoredRedirectAndReturnTo 回调换票只用 state 内保存的
// redirect_uri（无请求 origin 也不重算），并返回 state 内的 return_to。
func TestOIDCCallbackUsesStoredRedirectAndReturnTo(t *testing.T) {
	m := newMockOIDCProvider(t)
	s := newOIDCTestService(t, m, func(c *conf.AuthOIDCConfig) {
		c.RedirectURL = ""
		c.PublicOrigins = []string{"https://console.example.com"}
	})
	ctx := context.Background()
	const storedRedirect = "https://console.example.com/api/v1/auth/oidc/callback"
	authURL, sealed, state, err := s.OIDCAuthorizeURL(ctx, OIDCAuthorizeOption{
		RequestOrigin: "https://console.example.com",
		ReturnTo:      "/manage/dashboard?project_id=1",
	})
	if err != nil {
		t.Fatalf("authorize: %v", err)
	}
	u, err := url.Parse(authURL)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	q := u.Query()
	m.setFlow(q.Get("nonce"), q.Get("code_challenge"), "", "", nil)
	m.mu.Lock()
	m.wantRedirect = storedRedirect
	m.mu.Unlock()
	res, err := s.OIDCCallbackResult(ctx, "valid-code", state, sealed)
	if err != nil {
		t.Fatalf("callback: %v", err)
	}
	if res.ReturnTo != "/manage/dashboard?project_id=1" {
		t.Fatalf("return_to = %q", res.ReturnTo)
	}
	if got := s.OIDCStateReturnTo(state, sealed); got != "/manage/dashboard?project_id=1" {
		t.Fatalf("OIDCStateReturnTo = %q", got)
	}
	if got := s.OIDCStateReturnTo("forged", sealed); got != "" {
		t.Fatalf("OIDCStateReturnTo forged = %q, want empty", got)
	}
}

// TestOIDCCallbackErrorCodes 各失败路径映射到 §4.3 白名单错误码。
func TestOIDCCallbackErrorCodes(t *testing.T) {
	ctx := context.Background()

	// sso_disabled：OIDC 未启用。
	mDisabled := newMockOIDCProvider(t)
	sDisabled := newOIDCTestService(t, mDisabled, func(c *conf.AuthOIDCConfig) { c.Enabled = false })
	if _, err := sDisabled.OIDCCallbackResult(ctx, "code", "state", "sealed"); OIDCErrorCode(err) != OIDCErrSSODisabled {
		t.Fatalf("disabled code = %s err=%v", OIDCErrorCode(err), err)
	}

	m := newMockOIDCProvider(t)
	s := newOIDCTestService(t, m, nil)
	state, sealed := startOIDCFlow(t, s, m, nil)
	if res, err := s.OIDCCallbackResult(ctx, "", state, sealed); OIDCErrorCode(err) != OIDCErrExchangeFailed {
		t.Fatalf("empty code = %s", OIDCErrorCode(err))
	} else if res == nil {
		t.Fatal("empty code should retain partial result for redirect")
	}
	if _, err := s.OIDCCallbackResult(ctx, "valid-code", "state", ""); OIDCErrorCode(err) != OIDCErrStateInvalid {
		t.Fatalf("missing cookie = %s", OIDCErrorCode(err))
	}

	// nonce 不匹配 → id_token_invalid。
	state, sealed = startOIDCFlow(t, s, m, nil)
	m.setFlow("wrong-nonce", m.challenge, "", "", nil)
	if _, err := s.OIDCCallbackResult(ctx, "valid-code", state, sealed); OIDCErrorCode(err) != OIDCErrIDTokenInvalid {
		t.Fatalf("nonce mismatch = %s err=%v", OIDCErrorCode(err), err)
	}

	// 禁用账号 → account_disabled。
	state, sealed = startOIDCFlow(t, s, m, nil)
	res, err := s.OIDCCallbackResult(ctx, "valid-code", state, sealed)
	var view *View
	if res != nil {
		view = res.View
	}
	if err != nil {
		t.Fatalf("first login: %v", err)
	}
	if err := db.GetDB().Table("users").Where("id = ?", view.ID).
		Update("status", model.UserStatusDisabled).Error; err != nil {
		t.Fatalf("disable user: %v", err)
	}
	s.InvalidateAuthCache(view.ID)
	state, sealed = startOIDCFlow(t, s, m, nil)
	if _, err := s.OIDCCallbackResult(ctx, "valid-code", state, sealed); OIDCErrorCode(err) != OIDCErrAccountDisabled {
		t.Fatalf("disabled account = %s err=%v", OIDCErrorCode(err), err)
	}

	// 管理员账号 email 自动绑定 → account_link_denied。
	mAdmin := newMockOIDCProvider(t)
	sAdmin := newOIDCTestService(t, mAdmin, func(c *conf.AuthOIDCConfig) { c.LinkByEmail = true })
	if _, err := sAdmin.EnsureAdmin(ctx); err != nil {
		t.Fatalf("ensure admin: %v", err)
	}
	repo := dao.NewUserRepository()
	admin, err := repo.GetByUsername(ctx, "admin")
	if err != nil {
		t.Fatalf("load admin: %v", err)
	}
	if err := repo.Update(ctx, admin.ID, map[string]any{"email": "admin@example.com"}); err != nil {
		t.Fatalf("admin email: %v", err)
	}
	state, sealed = startOIDCFlow(t, sAdmin, mAdmin, nil)
	mAdmin.setFlow(mAdmin.nonce, mAdmin.challenge, "admin@example.com", "sub-admin", nil)
	if _, err := sAdmin.OIDCCallbackResult(ctx, "valid-code", state, sealed); OIDCErrorCode(err) != OIDCErrAccountLinkDenied {
		t.Fatalf("admin link = %s err=%v", OIDCErrorCode(err), err)
	}

	// provider 不可达 → provider_unavailable。
	mBad := newMockOIDCProvider(t)
	sBad := newOIDCTestService(t, mBad, func(c *conf.AuthOIDCConfig) {
		c.IssuerURL = "http://127.0.0.1:1"
	})
	if _, _, _, err := sBad.OIDCAuthorizeURL(ctx); OIDCErrorCode(err) != OIDCErrProviderUnavailable {
		t.Fatalf("provider unreachable = %s err=%v", OIDCErrorCode(err), err)
	}
}

func TestOIDCZeusProfileOnlyNamesNewUsers(t *testing.T) {
	m := newMockOIDCProvider(t)
	s := newOIDCTestService(t, m, nil)
	for _, tc := range []struct{ sub, preferred, nickname, want string }{
		{"first", "alice", "Alice", "alice"},
		{"first", "renamed", "", "alice"},
		{"second", " ", "AliceTwo", "AliceTwo"},
	} {
		user, err := s.upsertOIDCUser(context.Background(), m.issuer, tc.sub, map[string]any{
			"preferred_username": tc.preferred, "nickname": tc.nickname, "email": "test@example.test",
		})
		if err != nil || user.Username != tc.want || user.DisplayName != tc.want {
			t.Fatalf("expected %q for sub %s, err=%v", tc.want, tc.sub, err)
		}
	}
}
