package auth

import (
	"context"
	"net/url"
	"strings"
	"testing"

	"github.com/tuxbuddy/manage-service/internal/conf"
)

// TestOIDCStateCookieNameFor 并发登录隔离：不同 state 派生不同 Cookie 名，
// 旧回调只清除自己的 Cookie，不会清掉新登录的 state。
func TestOIDCStateCookieNameFor(t *testing.T) {
	a := OIDCStateCookieNameFor("state-a")
	b := OIDCStateCookieNameFor("state-b")
	if a == b {
		t.Fatal("different states must map to different cookie names")
	}
	if a == OIDCStateCookieName || b == OIDCStateCookieName {
		t.Fatal("non-empty state must use a derived cookie name")
	}
	if !strings.HasPrefix(a, OIDCStateCookieName+"_") {
		t.Fatalf("cookie name %q must keep prefix", a)
	}
	if OIDCStateCookieNameFor("state-a") != a {
		t.Fatal("cookie name derivation must be deterministic")
	}
	if OIDCStateCookieNameFor("") != OIDCStateCookieName {
		t.Fatal("empty state falls back to legacy cookie name")
	}
}

// TestOIDCLogoutStart zeus endsession 地址：带 client_id / state 与无 fragment
// 的 post_logout_redirect_uri（同源推导为登出中转端点）。
func TestOIDCLogoutStart(t *testing.T) {
	m := newMockOIDCProvider(t)
	s := newOIDCTestService(t, m, nil)
	ctx := context.Background()

	raw, state, err := s.OIDCLogoutStart(ctx)
	if err != nil {
		t.Fatalf("logout start: %v", err)
	}
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatalf("parse logout url: %v", err)
	}
	if !strings.HasSuffix(u.Path, "/endsession") {
		t.Fatalf("logout endpoint = %q, want discovery end_session_endpoint", raw)
	}
	q := u.Query()
	if q.Get("client_id") != mockClientID || q.Get("state") == "" || q.Get("state") != state {
		t.Fatalf("logout query = %v, want client_id + state", q)
	}
	postLogout := q.Get("post_logout_redirect_uri")
	want := "http://localhost/api/v1/auth/oidc/logout/callback"
	if postLogout != want {
		t.Fatalf("post_logout_redirect_uri = %q, want %q", postLogout, want)
	}
	if strings.Contains(postLogout, "#") {
		t.Fatal("post_logout_redirect_uri must not contain fragment")
	}
	if q.Get("id_token_hint") != "" {
		t.Fatal("current flow has no id_token_hint; must not put one in URL")
	}

	// 显式配置优先。
	s.oidc.PostLogoutRedirectURL = "https://console.example.com/custom/logout-cb"
	raw2, _, err := s.OIDCLogoutStart(ctx)
	if err != nil {
		t.Fatalf("logout start explicit: %v", err)
	}
	u2, _ := url.Parse(raw2)
	if got := u2.Query().Get("post_logout_redirect_uri"); got != "https://console.example.com/custom/logout-cb" {
		t.Fatalf("explicit post_logout_redirect_uri = %q", got)
	}

	// 带 fragment 的配置被拒绝（zeus 不接受 `#`）。
	s.oidc.PostLogoutRedirectURL = "http://localhost/#/manage/login"
	if _, _, err := s.OIDCLogoutStart(ctx); err == nil {
		t.Fatal("fragment-bearing post_logout_redirect_uri must be rejected")
	}
}

// TestOIDCLogoutCallback logout state 校验：一致才通过，缺失/不一致/停用拒绝。
func TestOIDCLogoutCallback(t *testing.T) {
	m := newMockOIDCProvider(t)
	s := newOIDCTestService(t, m, nil)
	if err := s.OIDCLogoutCallback("st-1", "st-1"); err != nil {
		t.Fatalf("matching state should pass: %v", err)
	}
	if err := s.OIDCLogoutCallback("st-1", "st-2"); err == nil {
		t.Fatal("mismatched state must be rejected")
	}
	if err := s.OIDCLogoutCallback("", "st-1"); err == nil {
		t.Fatal("missing query state must be rejected")
	}
	if err := s.OIDCLogoutCallback("st-1", ""); err == nil {
		t.Fatal("missing cookie state must be rejected")
	}
	old := conf.GlobalConfig
	conf.GlobalConfig = &conf.Config{Auth: conf.AuthConfig{
		JWTSecret: "logout-test-secret", OIDC: conf.AuthOIDCConfig{Enabled: false},
	}}
	defer func() { conf.GlobalConfig = old }()
	disabled := NewService()
	if err := disabled.OIDCLogoutCallback("st-1", "st-1"); err == nil {
		t.Fatal("disabled OIDC must reject logout callback")
	}
}
