package auth

import (
	"context"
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
	if empty := OIDCStateCookieNameFor(""); empty == OIDCStateCookieName || !strings.HasPrefix(empty, OIDCStateCookieName+"_") {
		t.Fatalf("cookie name must always be state-derived: %q", empty)
	}
}

// TestOIDCLogoutStart RP-Initiated Logout：标准 POST 表单必须携带 id_token_hint
// 与无 fragment 的 post_logout_redirect_uri；无 hint 直接拒绝（无兼容回退）。
func TestOIDCLogoutStart(t *testing.T) {
	m := newMockOIDCProvider(t)
	s := newOIDCTestService(t, m, nil)
	ctx := context.Background()

	if _, err := s.OIDCLogoutStart(ctx, "http://localhost", ""); err == nil {
		t.Fatal("logout without id_token_hint must be rejected")
	}

	p, err := s.OIDCLogoutStart(ctx, "http://localhost", "header.payload.sig")
	if err != nil {
		t.Fatalf("logout start: %v", err)
	}
	if p.EndSessionEndpoint != m.issuer+"/endsession" {
		t.Fatalf("logout endpoint = %q, want discovery end_session_endpoint", p.EndSessionEndpoint)
	}
	if p.Form.Get("id_token_hint") != "header.payload.sig" || p.Form.Get("client_id") != "" ||
		p.State == "" || p.Form.Get("state") != p.State {
		t.Fatalf("logout form = %v", p.Form)
	}
	postLogout := p.Form.Get("post_logout_redirect_uri")
	want := "https://app.example.test/api/v1/auth/oidc/logout/callback"
	if postLogout != want {
		t.Fatalf("post_logout_redirect_uri = %q, want %q", postLogout, want)
	}
	if strings.Contains(postLogout, "#") {
		t.Fatal("post_logout_redirect_uri must not contain fragment")
	}

	// 显式配置优先。
	s.oidc.PostLogoutRedirectURL = "https://console.example.com/custom/logout-cb"
	p3, err := s.OIDCLogoutStart(ctx, "http://localhost", "header.payload.sig")
	if err != nil {
		t.Fatalf("logout start explicit: %v", err)
	}
	if got := p3.Form.Get("post_logout_redirect_uri"); got != "https://console.example.com/custom/logout-cb" {
		t.Fatalf("explicit post_logout_redirect_uri = %q", got)
	}

	// 带 fragment 的配置被拒绝（zeus 不接受 `#`）。
	s.oidc.PostLogoutRedirectURL = "http://console.example.com/logout"
	if _, err := s.OIDCLogoutStart(ctx, "http://localhost", "header.payload.sig"); err == nil {
		t.Fatal("insecure post_logout_redirect_uri must be rejected")
	}
	s.oidc.PostLogoutRedirectURL = "http://localhost/#/manage/login"
	if _, err := s.OIDCLogoutStart(ctx, "http://localhost", "header.payload.sig"); err == nil {
		t.Fatal("fragment-bearing post_logout_redirect_uri must be rejected")
	}
}

// TestOIDCLogoutStateCookieNameFor 并发退出隔离：不同 state 派生不同 Cookie 名。
func TestOIDCLogoutStateCookieNameFor(t *testing.T) {
	a, b := OIDCLogoutStateCookieNameFor("st-a"), OIDCLogoutStateCookieNameFor("st-b")
	if a == b || !strings.HasPrefix(a, OIDCLogoutStateCookieName+"_") {
		t.Fatalf("cookie names must derive from state: %q %q", a, b)
	}
	if empty := OIDCLogoutStateCookieNameFor(""); empty == OIDCLogoutStateCookieName || !strings.HasPrefix(empty, OIDCLogoutStateCookieName+"_") {
		t.Fatalf("logout cookie name must always be state-derived: %q", empty)
	}
}

// TestOIDCSessionIDTokenEncrypted：id_token 落库为密文（AAD 绑定会话 ID），
// 跨会话挪用的密文解密失败。
func TestOIDCSessionIDTokenEncrypted(t *testing.T) {
	m := newMockOIDCProvider(t)
	s := newOIDCTestService(t, m, nil)
	sealed, err := s.sealSessionIDToken("sess-a", "raw.id.token")
	if err != nil || sealed == "" || strings.Contains(sealed, "raw.id.token") || strings.Contains(sealed, "eyJ") {
		t.Fatalf("id_token must be sealed at rest: %q err=%v", sealed, err)
	}
	if got := s.openSessionIDToken("sess-a", sealed); got != "raw.id.token" {
		t.Fatalf("open own sealed token = %q", got)
	}
	if got := s.openSessionIDToken("sess-b", sealed); got != "" {
		t.Fatal("sealed token from another session must not open")
	}
	if got := s.openSessionIDToken("sess-a", sealed+"x"); got != "" {
		t.Fatal("tampered ciphertext must not open")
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
		p, err := s.OIDCLogoutStart(ctx, origin, "header.payload.sig")
		if err != nil {
			t.Fatal(err)
		}
		if got := p.Form.Get("post_logout_redirect_uri"); got != origin+"/api/v1/auth/oidc/logout/callback" {
			t.Fatalf("unexpected logout redirect form: %q", got)
		}
	}
	for _, origin := range []string{"", "https://unregistered.example.test"} {
		if _, err := s.OIDCLogoutStart(ctx, origin, "header.payload.sig"); err == nil {
			t.Errorf("accepted origin %q", origin)
		}
	}
}

func TestOIDCIncompleteConfiguration(t *testing.T) {
	s := newOIDCTestService(t, newMockOIDCProvider(t), nil)
	base := s.oidc
	for name, change := range map[string]func(*conf.AuthOIDCConfig){
		"secret":              func(c *conf.AuthOIDCConfig) { c.ClientSecret = " " },
		"issuer":              func(c *conf.AuthOIDCConfig) { c.IssuerURL = "missing-host" },
		"callback":            func(c *conf.AuthOIDCConfig) { c.RedirectURL = "" },
		"insecure callback":   func(c *conf.AuthOIDCConfig) { c.RedirectURL = "http://console.example.com/cb" },
		"callback with query": func(c *conf.AuthOIDCConfig) { c.RedirectURL += "?return=foo" },
		"insecure origin": func(c *conf.AuthOIDCConfig) {
			c.RedirectURL = ""
			c.PublicOrigins = []string{"http://console.example.com"}
		},
		"fragment": func(c *conf.AuthOIDCConfig) { c.RedirectURL += "#/login" },
		"origins": func(c *conf.AuthOIDCConfig) {
			c.RedirectURL = ""
			c.PublicOrigins = []string{"https://example.org/path"}
		},
		"duplicate scope": func(c *conf.AuthOIDCConfig) { c.Scopes = []string{"openid", "openid"} },
		"combined scope":  func(c *conf.AuthOIDCConfig) { c.Scopes = []string{"openid", "profile email"} },
		"no openid scope": func(c *conf.AuthOIDCConfig) { c.Scopes = []string{"profile", "email"} },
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

// TestOIDCUserInfoSubChecked：UserInfo sub 与 id_token 不一致时拒绝登录（不建立会话）。
func TestOIDCUserInfoSubChecked(t *testing.T) {
	ctx := context.Background()
	m := newMockOIDCProvider(t)
	s := newOIDCTestService(t, m, nil)
	m.userinfoSub = "other-user"
	state, sealed := startOIDCFlow(t, s, m, nil)
	res, err := s.OIDCCallbackResult(ctx, "valid-code", state, sealed)
	if OIDCErrorCode(err) != OIDCErrIDTokenInvalid || res == nil || res.View != nil {
		t.Fatalf("userinfo sub mismatch res=%v err=%v code=%q, want %q without session", res, err, OIDCErrorCode(err), OIDCErrIDTokenInvalid)
	}
	// 正常一致路径已在既有登录流程用例覆盖；显式断言 sub 一致可用。
	m2 := newMockOIDCProvider(t)
	s2 := newOIDCTestService(t, m2, nil)
	state2, sealed2 := startOIDCFlow(t, s2, m2, nil)
	if res2, err := s2.OIDCCallbackResult(ctx, "valid-code", state2, sealed2); err != nil || res2.View == nil {
		t.Fatalf("userinfo sub match should pass: %v", err)
	}
}

// TestOIDCDiscoveryRequiresStrictMetadata：discovery 缺 response_type=code / PKCE S256 /
// RS256 / userinfo 端点时 fail-closed（provider_unavailable）。
func TestOIDCDiscoveryRequiresStrictMetadata(t *testing.T) {
	for name, mutate := range map[string]func(map[string]any){
		"no code":                     func(d map[string]any) { d["response_types_supported"] = []string{"token"} },
		"no S256":                     func(d map[string]any) { d["code_challenge_methods_supported"] = []string{"plain"} },
		"no RS256":                    func(d map[string]any) { d["id_token_signing_alg_values_supported"] = []string{"HS256"} },
		"unsupported auth":            func(d map[string]any) { d["token_endpoint_auth_methods_supported"] = []string{"none"} },
		"other issuer":                func(d map[string]any) { d["issuer"] = "https://other.example.test" },
		"cross-origin token endpoint": func(d map[string]any) { d["token_endpoint"] = "https://other.example.test/token" },
		"cross-origin UserInfo":       func(d map[string]any) { d["userinfo_endpoint"] = "https://other.example.test/userinfo" },
		"cross-origin logout":         func(d map[string]any) { d["end_session_endpoint"] = "https://other.example.test/end" },
		"token endpoint query":        func(d map[string]any) { d["token_endpoint"] = "https://id.example.test/token?client_id=other" },
		"insecure token endpoint":     func(d map[string]any) { d["token_endpoint"] = "http://id.example.test/token" },
		"no JWKS":                     func(d map[string]any) { delete(d, "jwks_uri") },
		"no end session":              func(d map[string]any) { delete(d, "end_session_endpoint") },
		"no userinfo":                 func(d map[string]any) { delete(d, "userinfo_endpoint") },
	} {
		t.Run(name, func(t *testing.T) {
			m := newMockOIDCProvider(t)
			m.mutateDoc = mutate
			s := newOIDCTestService(t, m, nil)
			if _, _, _, err := s.OIDCAuthorizeURL(context.Background()); OIDCErrorCode(err) != OIDCErrProviderUnavailable {
				t.Fatalf("err=%v code=%q, want provider_unavailable", err, OIDCErrorCode(err))
			}
		})
	}
}

// TestSanitizeReturnToExcludesLoginAndSSO：后端与前端同口径排除登录与 SSO 过渡页。
func TestSanitizeReturnToExcludesLoginAndSSO(t *testing.T) {
	for _, in := range []string{"/manage/login", "/manage/login?redirect=x", "/manage/sso/redirect?redirect=/manage", "/manage/sso/callback", "/login"} {
		if got := SanitizeReturnTo(in); got != "" {
			t.Errorf("SanitizeReturnTo(%q) = %q, want empty", in, got)
		}
	}
	for _, in := range []string{"/manage/workbench", "/manage/instances/1?tab=overview", "/manage/ssox"} {
		if got := SanitizeReturnTo(in); got != in {
			t.Errorf("SanitizeReturnTo(%q) = %q, want kept", in, got)
		}
	}
}

func TestOIDCBackChannelRollbackAndRetryAcrossReplicas(t *testing.T) {
	ctx := context.Background()
	m := newMockOIDCProvider(t)
	a := newOIDCTestService(t, m, nil)
	b := NewService()
	b.oidcHTTP = m.srv.Client()
	state, sealed := startOIDCFlow(t, a, m, map[string]any{"sid": "session-x"})
	res, err := b.OIDCCallbackResult(ctx, "valid-code", state, sealed)
	var view *View
	var meta TokenMeta
	if res != nil {
		view = res.View
		meta = res.Meta
	}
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
