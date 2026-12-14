// auth_cookie_flow_test.go 走真实 gen 登录/Me 与 parity 登出 handler 的
// 全链路测试。gen handler 反向依赖 middleware 包，因此该文件用外部测试包
// middleware_test（避免 import cycle），helper 在本文件独立声明。
package middleware_test

import (
	"context"
	"net/http"
	"strconv"
	"strings"
	"testing"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/app/server"
	"github.com/cloudwego/hertz/pkg/common/test/assert"
	"github.com/cloudwego/hertz/pkg/common/ut"
	"github.com/cloudwego/hertz/pkg/protocol/consts"

	genauth "github.com/tuxbuddy/manage-service/gen/http/handler/auth"
	authsvc "github.com/tuxbuddy/manage-service/internal/app/auth"
	"github.com/tuxbuddy/manage-service/internal/conf"
	"github.com/tuxbuddy/manage-service/internal/repo/db"
	authmw "github.com/tuxbuddy/manage-service/internal/transport/http/middleware"
	parityhttp "github.com/tuxbuddy/manage-service/internal/transport/http/parity"
)

// newFlowTestEnv 用内存 SQLite 构造配置环境（管理员 + Cookie 会话开关）。
// gen 登录 handler 经 authsvc.Default() 取实例，测试用 ResetDefaultForTest
// 让单例按当前 conf 重建，与 RequireAuth 使用同一实例（生产拓扑一致）。
func newFlowTestEnv(t *testing.T, cookieConf conf.AuthCookieConfig) *authsvc.Service {
	t.Helper()
	return newFlowTestEnvWithAuth(t, conf.AuthConfig{
		JWTSecret:            "cookie-flow-test-secret",
		TokenTTLHours:        1,
		AdminInitialPassword: "admin-test-pass",
		Cookie:               cookieConf,
	})
}

// newFlowTestEnvWithAuth 同上但可覆盖整个 AuthConfig（分层节流阈值等）。
func newFlowTestEnvWithAuth(t *testing.T, authCfg conf.AuthConfig) *authsvc.Service {
	t.Helper()
	if err := db.Init(&conf.DatabaseConfig{Driver: "sqlite", DBName: ":memory:"}); err != nil {
		t.Fatalf("init db: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.AutoMigrate(); err != nil {
		t.Fatalf("auto migrate: %v", err)
	}
	old := conf.GlobalConfig
	conf.GlobalConfig = &conf.Config{Auth: authCfg}
	t.Cleanup(func() { conf.GlobalConfig = old })

	authsvc.ResetDefaultForTest()
	t.Cleanup(authsvc.ResetDefaultForTest)
	auth := authsvc.Default()
	if _, err := auth.EnsureAdmin(context.Background()); err != nil {
		t.Fatalf("ensure admin: %v", err)
	}
	return auth
}

func enabledFlowCookieConf() conf.AuthCookieConfig {
	return conf.AuthCookieConfig{Enabled: true, SecureMode: "auto", SameSite: "lax", IdleMinutes: 30, MaxHours: 12, CSRFEnabled: true}
}

// parseFlowSetCookies 解析响应中的全部 Set-Cookie（含 SameSite 等属性）。
// hertz 把多条 Set-Cookie 聚合存储，VisitAllCookie 按 Cookie 逐条给出完整
// 序列化串（"name=value; attrs"）；net/http.ParseCookie 只接受请求 Cookie
// 头语义，这里做最小手写解析（格式由 hertz SetCookie 可控生成）。
func parseFlowSetCookies(t *testing.T, rec *ut.ResponseRecorder) []*http.Cookie {
	t.Helper()
	var out []*http.Cookie
	rec.Result().Header.VisitAllCookie(func(_ []byte, value []byte) {
		c := &http.Cookie{}
		parts := strings.Split(string(value), "; ")
		if len(parts) == 0 || !strings.Contains(parts[0], "=") {
			t.Fatalf("malformed set-cookie %q", value)
		}
		c.Name, c.Value, _ = strings.Cut(parts[0], "=")
		for _, part := range parts[1:] {
			key, val, hasVal := strings.Cut(strings.ToLower(part), "=")
			switch key {
			case "max-age":
				if hasVal {
					if n, err := strconv.Atoi(val); err == nil {
						c.MaxAge = n
					}
				}
			case "path":
				c.Path = val
			case "secure":
				c.Secure = true
			case "httponly":
				c.HttpOnly = true
			case "samesite":
				switch val {
				case "lax":
					c.SameSite = http.SameSiteLaxMode
				case "strict":
					c.SameSite = http.SameSiteStrictMode
				case "none":
					c.SameSite = http.SameSiteNoneMode
				}
			}
		}
		out = append(out, c)
	})
	return out
}

func findFlowCookie(t *testing.T, cookies []*http.Cookie, name string) *http.Cookie {
	t.Helper()
	for _, c := range cookies {
		if c.Name == name {
			return c
		}
	}
	t.Fatalf("set-cookie missing %q: %v", name, cookies)
	return nil
}

func extractBearer(t *testing.T, body string) string {
	t.Helper()
	i := strings.Index(body, `"token":"`)
	if i < 0 {
		t.Fatalf("login body missing token: %s", body)
	}
	rest := body[i+len(`"token":"`):]
	return rest[:strings.Index(rest, `"`)]
}

// TestCookieSessionFlowWithRealHandlers：真实 gen 登录/Me 与 parity 登出
// 全链路——登录同时返回 token（storage 兼容）并签发会话 Cookie；会话恢复
// 走 /auth/me；写方法强制 CSRF 双提交；登出吊销会话并清 Cookie，旧 Cookie
// 复制后亦不可用（迁移文档验收标准 #2）。
func TestCookieSessionFlowWithRealHandlers(t *testing.T) {
	auth := newFlowTestEnv(t, enabledFlowCookieConf())

	h := server.New()
	h.Use(authmw.RequireAuth(auth, func(c *app.RequestContext) bool {
		path := string(c.Path())
		return path == "/api/v1/auth/login" || path == "/api/v1/auth/logout"
	}))
	h.POST("/api/v1/auth/login", genauth.Login)
	h.GET("/api/v1/auth/me", genauth.Me)
	h.POST("/api/v1/auth/logout", parityhttp.AuthLogout)
	h.POST("/api/v1/console-write", func(ctx context.Context, c *app.RequestContext) { c.String(200, "ok") })

	loginBody := `{"username":"admin","password":"admin-test-pass"}`
	rec := ut.PerformRequest(h.Engine, http.MethodPost, "/api/v1/auth/login",
		&ut.Body{Body: strings.NewReader(loginBody), Len: len(loginBody)},
		ut.Header{Key: "Content-Type", Value: "application/json"})
	assert.DeepEqual(t, consts.StatusOK, rec.Code)

	// 迁移期兼容：响应体仍带 token（storage 模式前端按模式取用）。
	bearer := extractBearer(t, rec.Body.String())
	cookies := parseFlowSetCookies(t, rec)
	sid := findFlowCookie(t, cookies, authmw.SessionCookieName).Value
	csrf := findFlowCookie(t, cookies, authmw.CSRFCookieName).Value

	// 会话恢复：GET /auth/me 仅凭 HttpOnly 会话 Cookie 返回用户摘要。
	rec = ut.PerformRequest(h.Engine, http.MethodGet, "/api/v1/auth/me", nil,
		ut.Header{Key: "Cookie", Value: authmw.SessionCookieName + "=" + sid})
	assert.DeepEqual(t, consts.StatusOK, rec.Code)
	if !strings.Contains(rec.Body.String(), `"admin"`) {
		t.Fatalf("me body = %s, want admin user summary", rec.Body.String())
	}

	// 写方法：无 CSRF 403 → 双提交正确 200。
	rec = ut.PerformRequest(h.Engine, http.MethodPost, "/api/v1/console-write",
		&ut.Body{Body: strings.NewReader(`{}`), Len: 2},
		ut.Header{Key: "Cookie", Value: authmw.SessionCookieName + "=" + sid})
	assert.DeepEqual(t, consts.StatusForbidden, rec.Code)
	rec = ut.PerformRequest(h.Engine, http.MethodPost, "/api/v1/console-write",
		&ut.Body{Body: strings.NewReader(`{}`), Len: 2},
		ut.Header{Key: "Cookie", Value: authmw.SessionCookieName + "=" + sid + "; " + authmw.CSRFCookieName + "=" + csrf},
		ut.Header{Key: authmw.CSRFHeaderName, Value: csrf})
	assert.DeepEqual(t, consts.StatusOK, rec.Code)

	// storage 兼容：登录返回的 Bearer token 依旧可用（不带 Cookie）。
	rec = ut.PerformRequest(h.Engine, http.MethodGet, "/api/v1/auth/me", nil,
		ut.Header{Key: "Authorization", Value: "Bearer " + bearer})
	assert.DeepEqual(t, consts.StatusOK, rec.Code)

	// 登出：200 + 过期 Cookie + 服务端吊销（复制的旧 Cookie 再也不可用）。
	rec = ut.PerformRequest(h.Engine, http.MethodPost, "/api/v1/auth/logout",
		&ut.Body{Body: strings.NewReader(`{}`), Len: 2},
		ut.Header{Key: "Content-Type", Value: "application/json"},
		ut.Header{Key: "Cookie", Value: authmw.SessionCookieName + "=" + sid + "; " + authmw.CSRFCookieName + "=" + csrf})
	assert.DeepEqual(t, consts.StatusOK, rec.Code)
	logoutCookies := parseFlowSetCookies(t, rec)
	if c := findFlowCookie(t, logoutCookies, authmw.SessionCookieName); c.MaxAge != 0 || c.Value != "" {
		t.Fatalf("logout manage_session = %q maxAge %d, want cleared", c.Value, c.MaxAge)
	}
	if c := findFlowCookie(t, logoutCookies, authmw.CSRFCookieName); c.MaxAge != 0 || c.Value != "" {
		t.Fatalf("logout csrf_token = %q maxAge %d, want cleared", c.Value, c.MaxAge)
	}
	rec = ut.PerformRequest(h.Engine, http.MethodGet, "/api/v1/auth/me", nil,
		ut.Header{Key: "Cookie", Value: authmw.SessionCookieName + "=" + sid})
	assert.DeepEqual(t, consts.StatusUnauthorized, rec.Code)

	// 幂等：未登录/无会话登出同样 200。
	rec = ut.PerformRequest(h.Engine, http.MethodPost, "/api/v1/auth/logout",
		&ut.Body{Body: strings.NewReader(`{}`), Len: 2},
		ut.Header{Key: "Content-Type", Value: "application/json"})
	assert.DeepEqual(t, consts.StatusOK, rec.Code)
}

// TestCookieModeStorageClientsUnaffected：AUTH_COOKIE_ENABLED=false（默认）时
// 登录不签发 Cookie、会话 Cookie 不被控制台鉴权接受、Bearer 流程照旧。
func TestCookieModeStorageClientsUnaffected(t *testing.T) {
	auth := newFlowTestEnv(t, conf.AuthCookieConfig{Enabled: false})

	h := server.New()
	h.Use(authmw.RequireAuth(auth, func(c *app.RequestContext) bool {
		return string(c.Path()) == "/api/v1/auth/login"
	}))
	h.POST("/api/v1/auth/login", genauth.Login)
	h.GET("/api/v1/auth/me", genauth.Me)

	loginBody := `{"username":"admin","password":"admin-test-pass"}`
	rec := ut.PerformRequest(h.Engine, http.MethodPost, "/api/v1/auth/login",
		&ut.Body{Body: strings.NewReader(loginBody), Len: len(loginBody)},
		ut.Header{Key: "Content-Type", Value: "application/json"})
	assert.DeepEqual(t, consts.StatusOK, rec.Code)
	if cookies := parseFlowSetCookies(t, rec); len(cookies) != 0 {
		t.Fatalf("disabled mode login must not set cookies, got %v", cookies)
	}
	bearer := extractBearer(t, rec.Body.String())

	// 伪造的会话 Cookie 在未启用时无效：401。
	rec = ut.PerformRequest(h.Engine, http.MethodGet, "/api/v1/auth/me", nil,
		ut.Header{Key: "Cookie", Value: authmw.SessionCookieName + "=forged-session-id"})
	assert.DeepEqual(t, consts.StatusUnauthorized, rec.Code)
	// Bearer 流程照旧：200。
	rec = ut.PerformRequest(h.Engine, http.MethodGet, "/api/v1/auth/me", nil,
		ut.Header{Key: "Authorization", Value: "Bearer " + bearer})
	assert.DeepEqual(t, consts.StatusOK, rec.Code)
}
