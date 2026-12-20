// oidc_logout_test.go 登出中转端点：/logout 清本地会话并 302 zeus endsession
// （post_logout_redirect_uri 无 fragment）；/logout/callback 校验 logout state
// 后 302 回控制台 hash 登录页。
package parity

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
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
	idp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/.well-known/openid-configuration" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"issuer":                 "http://" + r.Host,
			"authorization_endpoint": "http://" + r.Host + "/authorize",
			"token_endpoint":         "http://" + r.Host + "/token",
			"jwks_uri":               "http://" + r.Host + "/jwks",
			"end_session_endpoint":   "http://" + r.Host + "/endsession",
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
			RedirectURL: "http://console.example.com/api/v1/auth/oidc/callback",
			EmailClaim:  "email",
		},
	}}
	t.Cleanup(func() { conf.GlobalConfig = old })
	authsvc.ResetDefaultForTest()
	t.Cleanup(authsvc.ResetDefaultForTest)
	if _, err := authsvc.Default().EnsureAdmin(context.Background()); err != nil {
		t.Fatalf("ensure admin: %v", err)
	}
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

func TestOIDCLogoutFlow(t *testing.T) {
	h, idp := newOIDCLogoutEnv(t)
	auth := authsvc.Default()
	ctx := context.Background()

	sess, err := auth.CreateSession(1)
	if err != nil {
		t.Fatalf("create session: %v", err)
	}
	// 发起统一身份登出：清本地会话 + 302 zeus endsession（post_logout 无 #）。
	rec := ut.PerformRequest(h.Engine, http.MethodGet, "/api/v1/auth/oidc/logout", nil,
		ut.Header{Key: "Cookie", Value: "manage_session=" + sess.ID})
	if rec.Code != http.StatusFound {
		t.Fatalf("logout code=%d body=%s", rec.Code, rec.Body.String())
	}
	loc, err := url.Parse(rec.Header().Get("Location"))
	if err != nil {
		t.Fatalf("parse location: %v", err)
	}
	if loc.Scheme+"://"+loc.Host+loc.Path != idp.URL+"/endsession" {
		t.Fatalf("location = %q, want zeus endsession", loc.String())
	}
	q := loc.Query()
	if q.Get("client_id") != "test-client" || q.Get("state") == "" {
		t.Fatalf("endsession query = %v", q)
	}
	postLogout := q.Get("post_logout_redirect_uri")
	if postLogout != "http://console.example.com/api/v1/auth/oidc/logout/callback" {
		t.Fatalf("post_logout_redirect_uri = %q", postLogout)
	}
	if strings.Contains(postLogout, "#") {
		t.Fatal("post_logout_redirect_uri must not contain fragment")
	}
	if _, _, err := auth.ValidateSession(ctx, sess.ID); err == nil {
		t.Fatal("local session must be revoked before redirecting to zeus")
	}
	cookies := parseParitySetCookies(t, rec)
	if cookies[authsvc.OIDCLogoutStateCookieName] != q.Get("state") {
		t.Fatalf("logout state cookie = %q, want %q", cookies[authsvc.OIDCLogoutStateCookieName], q.Get("state"))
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
			authsvc.OIDCLogoutStateCookieName + "=" + q.Get("state")})
	if rec.Code < 400 {
		t.Fatalf("mismatched logout state code=%d, want 4xx", rec.Code)
	}
	if _, _, err := auth.ValidateSession(ctx, active.ID); err != nil {
		t.Fatalf("invalid logout callback must not revoke active session: %v", err)
	}

	// 回调：state 匹配 → 302 /#/manage/login，不影响另一个标签页的新会话。
	rec = ut.PerformRequest(h.Engine, http.MethodGet,
		"/api/v1/auth/oidc/logout/callback?state="+url.QueryEscape(q.Get("state")), nil,
		ut.Header{Key: "Cookie", Value: "manage_session=" + active.ID + "; " +
			authsvc.OIDCLogoutStateCookieName + "=" + q.Get("state")})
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
	if _, ok := cbCookies[authsvc.OIDCLogoutStateCookieName]; !ok {
		t.Fatal("logout state cookie must be cleared on callback")
	}
}

func TestOIDCLogoutForwardedOrigin(t *testing.T) {
	h, _ := newOIDCLogoutEnv(t)
	cfg := &conf.GlobalConfig.Auth.OIDC
	cfg.RedirectURL = ""
	cfg.PublicOrigins = []string{"https://console.example.com", "https://ops.example.com"}
	authsvc.ResetDefaultForTest()
	req := func(path, host string) *ut.ResponseRecorder {
		return ut.PerformRequest(h.Engine, http.MethodGet, "http://"+host+"/api/v1/auth/oidc/"+path, nil,
			ut.Header{Key: "X-Forwarded-Proto", Value: "https, http"})
	}
	rec := req("logout", "ops.example.com")
	u, err := url.Parse(rec.Header().Get("Location"))
	if err != nil || rec.Code != 302 || u.Query().Get("post_logout_redirect_uri") != "https://ops.example.com/api/v1/auth/oidc/logout/callback" {
		t.Fatalf("forwarded origin ignored: status=%d err=%v", rec.Code, err)
	}
	for _, path := range []string{"login", "logout"} {
		if rec := req(path, "unregistered.example.com"); rec.Code != 400 {
			t.Fatalf("unexpected %s status for disallowed origin: %d", path, rec.Code)
		}
	}
}
