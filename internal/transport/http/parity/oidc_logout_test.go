// oidc_logout_test.go RP-Initiated Logout 端点：/logout 清本地会话并返回自动
// 提交的 POST 表单页（id_token_hint 或 client_id + post_logout_redirect_uri +
// state，均不进 URL）；/logout/callback 校验 logout state 后 302 回控制台登录页。
package parity

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/cloudwego/hertz/pkg/app/server"
	"github.com/cloudwego/hertz/pkg/common/ut"

	authsvc "github.com/tuxbuddy/manage-service/internal/app/auth"
	"github.com/tuxbuddy/manage-service/internal/conf"
	"github.com/tuxbuddy/manage-service/internal/repo/db"
)

func newOIDCLogoutEnv(t *testing.T) (*server.Hertz, *httptest.Server) {
	t.Helper()
	idp := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/.well-known/openid-configuration" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		base := "https://" + r.Host
		_ = json.NewEncoder(w).Encode(map[string]any{
			"issuer":                                base,
			"authorization_endpoint":                base + "/authorize",
			"token_endpoint":                        base + "/token",
			"userinfo_endpoint":                     base + "/userinfo",
			"jwks_uri":                              base + "/jwks",
			"end_session_endpoint":                  base + "/endsession",
			"revocation_endpoint":                   base + "/revoke",
			"introspection_endpoint":                base + "/introspect",
			"response_types_supported":              []string{"code"},
			"id_token_signing_alg_values_supported": []string{"RS256"},
			"code_challenge_methods_supported":      []string{"S256"},
		})
	}))
	t.Cleanup(idp.Close)

	if err := db.Init(&conf.DatabaseConfig{Driver: "sqlite", DBName: ":memory:"}); err != nil {
		t.Fatalf("db init: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.AutoMigrate(); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	old := conf.GlobalConfig
	conf.GlobalConfig = &conf.Config{Auth: conf.AuthConfig{
		JWTSecret: "oidc-logout-test", TokenTTLHours: 1, AdminInitialPassword: "x-pass",
		Cookie: conf.AuthCookieConfig{Enabled: true, SecureMode: "auto", SameSite: "lax", CSRFEnabled: true},
		OIDC: conf.AuthOIDCConfig{
			Enabled: true, IssuerURL: idp.URL, ClientID: "test-client", ClientSecret: "sec",
			RedirectURL: "https://console.example.com/api/v1/auth/oidc/callback",
			EmailClaim:  "email",
		},
	}}
	t.Cleanup(func() { conf.GlobalConfig = old })
	authsvc.ResetDefaultForTest()
	t.Cleanup(authsvc.ResetDefaultForTest)
	if _, err := authsvc.Default().EnsureAdmin(context.Background()); err != nil {
		t.Fatalf("ensure admin: %v", err)
	}
	authsvc.Default().SetOIDCHTTPClientForTest(idp.Client())
	h := server.New()
	RegisterOIDC(h)
	return h, idp
}

func parseParitySetCookies(t *testing.T, rec *ut.ResponseRecorder) map[string]string {
	t.Helper()
	out := map[string]string{}
	rec.Result().Header.VisitAllCookie(func(_ []byte, value []byte) {
		parts := strings.Split(string(value), "; ")
		if len(parts) == 0 || !strings.Contains(parts[0], "=") {
			return
		}
		name, val, _ := strings.Cut(parts[0], "=")
		out[name] = val
	})
	return out
}

// hiddenInputValue 从自动提交表单页中取隐藏字段值（html/template 转义后的值）。
func hiddenInputValue(t *testing.T, body, name string) string {
	t.Helper()
	marker := `name="` + name + `" value="`
	i := strings.Index(body, marker)
	if i < 0 {
		return ""
	}
	rest := body[i+len(marker):]
	j := strings.Index(rest, `"`)
	if j < 0 {
		return ""
	}
	return rest[:j]
}

func TestOIDCLogoutFlow(t *testing.T) {
	h, idp := newOIDCLogoutEnv(t)
	auth := authsvc.Default()
	ctx := context.Background()

	sess, err := auth.CreateSession(1, authsvc.SessionMeta{
		Source: authsvc.SessionSourceOIDC, OIDCIssuer: idp.URL, OIDCSub: "u-1", OIDCIDToken: "header.payload.sig",
	})
	if err != nil {
		t.Fatalf("create session: %v", err)
	}
	// 发起统一身份登出：清本地会话 + 200 自动提交 POST 表单到 zeus endsession。
	rec := ut.PerformRequest(h.Engine, http.MethodGet, "/api/v1/auth/oidc/logout", nil,
		ut.Header{Key: "Cookie", Value: "manage_session=" + sess.ID})
	if rec.Code != http.StatusOK {
		t.Fatalf("logout code=%d body=%s", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/html") {
		t.Fatalf("logout content-type=%q, want text/html", ct)
	}
	if csp := rec.Header().Get("Content-Security-Policy"); !strings.Contains(csp, "form-action 'self' "+idp.URL) {
		t.Fatalf("logout CSP form-action must allow self redirect and IdP origin: %q", csp)
	}
	body := rec.Body.String()
	if !strings.Contains(body, `method="post" action="`+idp.URL+`/endsession"`) {
		t.Fatalf("logout form action missing: %s", body)
	}
	state := hiddenInputValue(t, body, "state")
	if state == "" {
		t.Fatalf("logout form state missing: %s", body)
	}
	if got := hiddenInputValue(t, body, "id_token_hint"); got != "header.payload.sig" {
		t.Fatalf("id_token_hint = %q, want stored id_token", got)
	}
	if got := hiddenInputValue(t, body, "client_id"); got != "" {
		t.Fatalf("client_id must not be sent: %q", got)
	}
	if got := hiddenInputValue(t, body, "post_logout_redirect_uri"); got != "https://console.example.com/api/v1/auth/oidc/logout/callback" {
		t.Fatalf("post_logout_redirect_uri = %q", got)
	}
	if strings.Contains(hiddenInputValue(t, body, "post_logout_redirect_uri"), "#") {
		t.Fatal("post_logout_redirect_uri must not contain fragment")
	}
	if strings.Contains(strings.ToLower(rec.Header().Get("Location")), "state=") {
		t.Fatal("logout must not 302 with state in URL")
	}
	if _, _, err := auth.ValidateSession(ctx, sess.ID); err == nil {
		t.Fatal("local session must be revoked before submitting logout form")
	}
	cookies := parseParitySetCookies(t, rec)
	cookieName := authsvc.OIDCLogoutStateCookieNameFor(state)
	if cookies[cookieName] != state {
		t.Fatalf("logout state cookie %q = %q, want %q", cookieName, cookies[cookieName], state)
	}
	if _, ok := cookies["manage_session"]; !ok {
		t.Fatal("local session cookie must be expired on logout")
	}

	// 回调：state 不匹配 → 拒绝且不清本地会话。
	active, err := auth.CreateSession(1)
	if err != nil {
		t.Fatalf("create active session: %v", err)
	}
	rec = ut.PerformRequest(h.Engine, http.MethodGet,
		"/api/v1/auth/oidc/logout/callback?state=wrong-state", nil,
		ut.Header{Key: "Cookie", Value: "manage_session=" + active.ID + "; " +
			cookieName + "=" + state})
	if rec.Code < 400 {
		t.Fatalf("mismatched logout state code=%d, want 4xx", rec.Code)
	}
	if _, _, err := auth.ValidateSession(ctx, active.ID); err != nil {
		t.Fatalf("invalid logout callback must not revoke active session: %v", err)
	}

	// 回调：state 匹配 → 302 /#/manage/login，不影响另一个标签页的新会话。
	rec = ut.PerformRequest(h.Engine, http.MethodGet,
		"/api/v1/auth/oidc/logout/callback?state="+state, nil,
		ut.Header{Key: "Cookie", Value: "manage_session=" + active.ID + "; " +
			cookieName + "=" + state})
	if rec.Code != http.StatusFound {
		t.Fatalf("logout callback code=%d body=%s", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("Location"); got != authsvc.OIDCLogoutLandingURL {
		t.Fatalf("logout callback location = %q, want %q", got, authsvc.OIDCLogoutLandingURL)
	}
	if _, _, err := auth.ValidateSession(ctx, active.ID); err != nil {
		t.Fatalf("delayed callback revoked a newer session: %v", err)
	}
	cbCookies := parseParitySetCookies(t, rec)
	if _, ok := cbCookies["manage_session"]; ok {
		t.Fatal("delayed callback must not overwrite the new session cookie")
	}
	if _, ok := cbCookies[cookieName]; !ok {
		t.Fatal("logout state cookie must be cleared on callback")
	}
}

// TestOIDCLogoutSendsIDTokenHint OIDC 会话登录时加密保存 id_token；登出表单只提交
// id_token_hint（标准 §4.3），不再回退 client_id，且 hint 不出现在 URL 中。
func TestOIDCLogoutSendsIDTokenHint(t *testing.T) {
	h, idp := newOIDCLogoutEnv(t)
	auth := authsvc.Default()
	sess, err := auth.CreateSession(1, authsvc.SessionMeta{
		Source: authsvc.SessionSourceOIDC, OIDCIssuer: idp.URL, OIDCSub: "u-1", OIDCSID: "sid-1",
		TokenJTI: "jti-1", OIDCIDToken: "header.payload.signature",
	})
	if err != nil {
		t.Fatalf("create oidc session: %v", err)
	}
	rec := ut.PerformRequest(h.Engine, http.MethodGet, "/api/v1/auth/oidc/logout", nil,
		ut.Header{Key: "Cookie", Value: "manage_session=" + sess.ID})
	if rec.Code != http.StatusOK {
		t.Fatalf("logout code=%d body=%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if got := hiddenInputValue(t, body, "id_token_hint"); got != "header.payload.signature" {
		t.Fatalf("id_token_hint = %q, want stored id_token", got)
	}
	if got := hiddenInputValue(t, body, "client_id"); got != "" {
		t.Fatalf("client_id must not be sent alongside id_token_hint: %q", got)
	}
	if strings.Contains(strings.ToLower(rec.Header().Get("Location")), "id_token_hint") {
		t.Fatal("id_token_hint must not appear in URL")
	}
}

// TestOIDCLogoutWithoutIDTokenGoesLocal：会话没有保存 id_token（升级前旧会话）时
// 不向 IdP 提交缺失 hint 的表单，只清本地会话并回本站登录页。
func TestOIDCLogoutWithoutIDTokenGoesLocal(t *testing.T) {
	h, _ := newOIDCLogoutEnv(t)
	auth := authsvc.Default()
	sess, err := auth.CreateSession(1)
	if err != nil {
		t.Fatalf("create session: %v", err)
	}
	rec := ut.PerformRequest(h.Engine, http.MethodGet, "/api/v1/auth/oidc/logout", nil,
		ut.Header{Key: "Cookie", Value: "manage_session=" + sess.ID})
	if rec.Code != http.StatusFound || rec.Header().Get("Location") != authsvc.OIDCLogoutLandingURL {
		t.Fatalf("no-hint logout code=%d location=%q", rec.Code, rec.Header().Get("Location"))
	}
	if _, _, err := auth.ValidateSession(context.Background(), sess.ID); err == nil {
		t.Fatal("local session must be revoked without id_token")
	}
	cookies := parseParitySetCookies(t, rec)
	if _, ok := cookies["manage_session"]; !ok {
		t.Fatal("session cookie must be expired on local logout")
	}
}

func TestOIDCLogoutForwardedOrigin(t *testing.T) {
	h, idp := newOIDCLogoutEnv(t)
	cfg := &conf.GlobalConfig.Auth.OIDC
	cfg.RedirectURL = ""
	cfg.PublicOrigins = []string{"https://console.example.com", "https://ops.example.com"}
	authsvc.ResetDefaultForTest()
	auth := authsvc.Default()
	auth.SetOIDCHTTPClientForTest(idp.Client())
	sess, err := auth.CreateSession(1, authsvc.SessionMeta{
		Source: authsvc.SessionSourceOIDC, OIDCIssuer: idp.URL, OIDCSub: "u-1", OIDCIDToken: "header.payload.sig",
	})
	if err != nil {
		t.Fatalf("create session: %v", err)
	}
	req := func(path, host string) *ut.ResponseRecorder {
		return ut.PerformRequest(h.Engine, http.MethodGet, "http://"+host+"/api/v1/auth/oidc/"+path, nil,
			ut.Header{Key: "X-Forwarded-Proto", Value: "https, http"},
			ut.Header{Key: "Cookie", Value: "manage_session=" + sess.ID})
	}
	rec := req("logout", "ops.example.com")
	body := rec.Body.String()
	got := hiddenInputValue(t, body, "post_logout_redirect_uri")
	if rec.Code != http.StatusOK || got != "https://ops.example.com/api/v1/auth/oidc/logout/callback" ||
		!strings.Contains(body, `action="`+idp.URL+`/endsession"`) {
		t.Fatalf("forwarded origin ignored: status=%d post_logout=%q", rec.Code, got)
	}
	if rec := req("login", "unregistered.example.com"); rec.Code != 400 {
		t.Fatalf("unexpected login status for disallowed origin: %d", rec.Code)
	}
	// 上一步登出已吊销首个会话：重新登录拿带 hint 的会话再验证 logout origin 拒绝。
	sess2, err := auth.CreateSession(1, authsvc.SessionMeta{
		Source: authsvc.SessionSourceOIDC, OIDCIssuer: idp.URL, OIDCSub: "u-1", OIDCIDToken: "header.payload.sig",
	})
	if err != nil {
		t.Fatalf("create session: %v", err)
	}
	if rec := ut.PerformRequest(h.Engine, http.MethodGet, "http://unregistered.example.com/api/v1/auth/oidc/logout", nil,
		ut.Header{Key: "X-Forwarded-Proto", Value: "https, http"},
		ut.Header{Key: "Cookie", Value: "manage_session=" + sess2.ID}); rec.Code != 400 {
		t.Fatalf("unexpected logout status for disallowed origin: %d", rec.Code)
	}
}

// TestOIDCNoLegacyCompat：旧固定名 state Cookie 不再被读取；无 id_token 的会话
// 不再回退 client_id；back-channel 不再接收裸 body（RFC 4.1 表单字段）。
func TestOIDCNoLegacyCompat(t *testing.T) {
	h, _ := newOIDCLogoutEnv(t)

	// 旧固定名登录 state Cookie 不被采用 → state_invalid。
	rec := ut.PerformRequest(h.Engine, http.MethodGet, "/api/v1/auth/oidc/callback?code=x&state=legacy", nil,
		ut.Header{Key: "Cookie", Value: authsvc.OIDCStateCookieName + "=legacy"})
	if rec.Code != http.StatusFound || !strings.Contains(rec.Header().Get("Location"), "sso_error=state_invalid") {
		t.Fatalf("legacy login state cookie accepted? code=%d location=%q", rec.Code, rec.Header().Get("Location"))
	}
	// 旧固定名登出 state Cookie 不被采用 → 400。
	rec = ut.PerformRequest(h.Engine, http.MethodGet, "/api/v1/auth/oidc/logout/callback?state=st", nil,
		ut.Header{Key: "Cookie", Value: authsvc.OIDCLogoutStateCookieName + "=st"})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("legacy logout state cookie accepted? code=%d", rec.Code)
	}
	// 裸 body 不再被解析为 logout_token → 400。
	rec = ut.PerformRequest(h.Engine, http.MethodPost, "/api/v1/auth/oidc/backchannel-logout",
		&ut.Body{Body: strings.NewReader("logout_token=raw"), Len: len("logout_token=raw")},
		ut.Header{Key: "Content-Type", Value: "text/plain"})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("raw body backchannel token accepted? code=%d body=%s", rec.Code, rec.Body.String())
	}
}
