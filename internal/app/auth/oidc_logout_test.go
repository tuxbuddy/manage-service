package auth

import (
	"context"
	"net/url"
	"strings"
	"testing"

	"github.com/tuxbuddy/manage-service/internal/conf"
	"github.com/tuxbuddy/manage-service/internal/repo/db"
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

	raw, state, err := s.OIDCLogoutStart(ctx, "http://localhost")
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
	raw2, _, err := s.OIDCLogoutStart(ctx, "http://localhost")
	if err != nil {
		t.Fatalf("logout start explicit: %v", err)
	}
	u2, _ := url.Parse(raw2)
	if got := u2.Query().Get("post_logout_redirect_uri"); got != "https://console.example.com/custom/logout-cb" {
		t.Fatalf("explicit post_logout_redirect_uri = %q", got)
	}

	// 带 fragment 的配置被拒绝（zeus 不接受 `#`）。
	s.oidc.PostLogoutRedirectURL = "http://localhost/#/manage/login"
	if _, _, err := s.OIDCLogoutStart(ctx, "http://localhost"); err == nil {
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

func TestOIDCLogoutUsesAllowedOrigin(t *testing.T) {
	m := newMockOIDCProvider(t)
	s := newOIDCTestService(t, m, func(c *conf.AuthOIDCConfig) {
		c.RedirectURL = ""
		c.PublicOrigins = []string{"https://console.example.test", "https://ops.example.test"}
	})
	ctx := context.Background()
	for _, origin := range s.oidc.PublicOrigins {
		raw, _, err := s.OIDCLogoutStart(ctx, origin)
		if err != nil {
			t.Fatal(err)
		}
		u, err := url.Parse(raw)
		if err != nil || u.Query().Get("post_logout_redirect_uri") != origin+"/api/v1/auth/oidc/logout/callback" {
			t.Fatalf("unexpected logout redirect: %s (%v)", raw, err)
		}
	}
	for _, origin := range []string{"", "https://unregistered.example.test"} {
		if _, _, err := s.OIDCLogoutStart(ctx, origin); err == nil {
			t.Errorf("accepted origin %q", origin)
		}
	}
}

func TestOIDCIncompleteConfiguration(t *testing.T) {
	s := newOIDCTestService(t, newMockOIDCProvider(t), nil)
	base := s.oidc
	for name, change := range map[string]func(*conf.AuthOIDCConfig){
		"secret":   func(c *conf.AuthOIDCConfig) { c.ClientSecret = " " },
		"issuer":   func(c *conf.AuthOIDCConfig) { c.IssuerURL = "missing-host" },
		"callback": func(c *conf.AuthOIDCConfig) { c.RedirectURL = "" },
		"fragment": func(c *conf.AuthOIDCConfig) { c.RedirectURL += "#/login" },
		"origins": func(c *conf.AuthOIDCConfig) {
			c.RedirectURL = ""
			c.PublicOrigins = []string{"https://example.org/path"}
		},
	} {
		t.Run(name, func(t *testing.T) {
			s.oidc = base
			change(&s.oidc)
			if s.OIDCEnabled() || s.OIDCStatus("http://localhost")["enabled"] != false {
				t.Fatal("invalid configuration advertised as enabled")
			}
		})
	}
}

func TestOIDCBackChannelRollbackAndRetryAcrossReplicas(t *testing.T) {
	ctx := context.Background()
	m := newMockOIDCProvider(t)
	a := newOIDCTestService(t, m, nil)
	b := NewService()
	state, sealed := startOIDCFlow(t, a, m, map[string]any{"sid": "session-x"})
	view, _, meta, err := b.OIDCCallback(ctx, "valid-code", state, sealed)
	if err != nil {
		t.Fatal(err)
	}
	sess, err := b.CreateSession(view.ID, SessionMeta{Source: SessionSourceOIDC, OIDCIssuer: m.issuer, OIDCSub: m.sub, OIDCSID: meta.OIDCSID, TokenJTI: meta.JTI})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := a.ValidateSession(ctx, sess.ID); err != nil {
		t.Fatal(err)
	}
	t.Log("A initiated, B handled callback and A restored session successfully")
	token := signLogoutTokenFor(t, m, m.sub, "session-x")
	if e := db.GetDB().Exec("CREATE TRIGGER review_transient BEFORE DELETE ON user_sessions BEGIN SELECT RAISE(ABORT, 'test temporarily unavailable'); END").Error; e != nil {
		t.Fatal(e)
	}
	if e := a.OIDCBackChannelLogout(ctx, token); e == nil {
		t.Error("session delete failed but service acknowledged logout")
	}
	if _, _, err := b.ValidateSession(ctx, sess.ID); err != nil {
		t.Fatalf("session should remain until commit: %v", err)
	}
	if e := db.GetDB().Exec("DROP TRIGGER review_transient").Error; e != nil {
		t.Fatal(e)
	}
	if e := b.OIDCBackChannelLogout(ctx, token); e != nil {
		t.Fatal(e)
	}
	if _, _, err := b.ValidateSession(ctx, sess.ID); err == nil {
		t.Error("after DB recovery and successful retry session is still active")
	}
}
