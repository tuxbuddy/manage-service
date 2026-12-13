package middleware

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

	authsvc "github.com/tuxbuddy/manage-service/internal/app/auth"
	"github.com/tuxbuddy/manage-service/internal/conf"
	"github.com/tuxbuddy/manage-service/internal/repo/db"
)

// newCookieTestEnv 用内存 SQLite 构造 Cookie 会话测试环境：管理员账号 + 认证
// 服务。cookieConf 控制会话开关与参数（秒级窗口经分钟/小时粒度折算）。
func newCookieTestEnv(t *testing.T, cookieConf conf.AuthCookieConfig) *authsvc.Service {
	t.Helper()
	if err := db.Init(&conf.DatabaseConfig{Driver: "sqlite", DBName: ":memory:"}); err != nil {
		t.Fatalf("init db: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.AutoMigrate(); err != nil {
		t.Fatalf("auto migrate: %v", err)
	}
	old := conf.GlobalConfig
	conf.GlobalConfig = &conf.Config{Auth: conf.AuthConfig{
		JWTSecret:            "cookie-test-secret",
		TokenTTLHours:        1,
		AdminInitialPassword: "admin-test-pass",
		Cookie:               cookieConf,
	}}
	t.Cleanup(func() { conf.GlobalConfig = old })

	auth := authsvc.NewService()
	if _, err := auth.EnsureAdmin(context.Background()); err != nil {
		t.Fatalf("ensure admin: %v", err)
	}
	return auth
}

// enabledCookieConf 返回默认开启的 Cookie 会话配置（auto Secure / lax SameSite / CSRF 开）。
func enabledCookieConf() conf.AuthCookieConfig {
	return conf.AuthCookieConfig{Enabled: true, SecureMode: "auto", SameSite: "lax", IdleMinutes: 30, MaxHours: 12, CSRFEnabled: true}
}

// parseSetCookies 从响应头解析全部 Set-Cookie。hertz 把多条 Set-Cookie 聚合
// 存储，VisitAllCookie 按 Cookie 逐条给出完整序列化串（"name=value; attrs"）；
// net/http.ParseCookie 只接受请求 Cookie 头语义，这里对测试关心的属性做
// 最小手写解析（序列化完全由 hertz SetCookie 生成，格式可控）。
func parseSetCookies(t *testing.T, rec *ut.ResponseRecorder) []*http.Cookie {
	t.Helper()
	var out []*http.Cookie
	rec.Result().Header.VisitAllCookie(func(_ []byte, value []byte) {
		out = append(out, parseSetCookieRaw(t, string(value)))
	})
	return out
}

// parseSetCookieRaw 解析单条 Set-Cookie 序列化串的 name/value 与关键属性。
func parseSetCookieRaw(t *testing.T, raw string) *http.Cookie {
	t.Helper()
	c := &http.Cookie{}
	parts := strings.Split(raw, "; ")
	if len(parts) == 0 || !strings.Contains(parts[0], "=") {
		t.Fatalf("malformed set-cookie %q", raw)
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
	return c
}

// findCookie 按名取 Cookie，找不到报错。
func findCookie(t *testing.T, cookies []*http.Cookie, name string) *http.Cookie {
	t.Helper()
	for _, c := range cookies {
		if c.Name == name {
			return c
		}
	}
	t.Fatalf("set-cookie missing %q: %v", name, cookies)
	return nil
}

// sessionCookieHeader 组装请求 Cookie 头（manage_session + csrf_token）。
func sessionCookieHeader(sid, csrf string) string {
	parts := make([]string, 0, 2)
	if sid != "" {
		parts = append(parts, SessionCookieName+"="+sid)
	}
	if csrf != "" {
		parts = append(parts, CSRFCookieName+"="+csrf)
	}
	return strings.Join(parts, "; ")
}

// TestRequireAuthAcceptsSessionCookie：控制台路由接受 HttpOnly 会话 Cookie
// 鉴权（cookie 模式浏览器自动携带、不带 Authorization 头），无效/缺失会话
// 与既有 401 语义一致。
func TestRequireAuthAcceptsSessionCookie(t *testing.T) {
	auth := newCookieTestEnv(t, enabledCookieConf())
	sess, err := auth.CreateSession(1)
	if err != nil {
		t.Fatalf("create session: %v", err)
	}

	h := server.New()
	h.Use(RequireAuth(auth, nil))
	h.GET("/api/v1/auth/me", func(ctx context.Context, c *app.RequestContext) {
		user, ok := authsvc.UserFrom(ctx)
		if !ok {
			c.String(500, "no user in ctx")
			return
		}
		c.String(200, "user="+user.Username)
	})

	// 有效会话 Cookie：200 且注入用户。
	rec := ut.PerformRequest(h.Engine, http.MethodGet, "/api/v1/auth/me", nil,
		ut.Header{Key: "Cookie", Value: sessionCookieHeader(sess.ID, "")})
	assert.DeepEqual(t, consts.StatusOK, rec.Code)
	assert.DeepEqual(t, "user=admin", string(rec.Body.Bytes()))

	// 无会话无 Bearer：保持既有 401 文案（storage 客户端语义不变）。
	rec = ut.PerformRequest(h.Engine, http.MethodGet, "/api/v1/auth/me", nil)
	assert.DeepEqual(t, consts.StatusUnauthorized, rec.Code)
	if !strings.Contains(string(rec.Body.Bytes()), "missing bearer token") {
		t.Fatalf("unauthorized body = %s, want missing bearer token", rec.Body.String())
	}

	// 无效会话：401（吊销/过期的 Cookie 即使还在浏览器里也不可用）。
	rec = ut.PerformRequest(h.Engine, http.MethodGet, "/api/v1/auth/me", nil,
		ut.Header{Key: "Cookie", Value: sessionCookieHeader("revoked-session-id", "")})
	assert.DeepEqual(t, consts.StatusUnauthorized, rec.Code)
}

// TestRequireAuthCSRFEnforcement：Cookie 会话的写方法必须通过 CSRF 双提交
// （X-CSRF-Token 与 csrf_token Cookie 一致，且与会话存储令牌一致）；
// GET 等安全方法与豁免路径不受影响；Bearer 头请求完全不走 CSRF。
func TestRequireAuthCSRFEnforcement(t *testing.T) {
	auth := newCookieTestEnv(t, enabledCookieConf())
	sess, err := auth.CreateSession(1)
	if err != nil {
		t.Fatalf("create session: %v", err)
	}

	h := server.New()
	h.Use(RequireAuth(auth, nil))
	h.POST("/api/v1/favorites", func(ctx context.Context, c *app.RequestContext) { c.String(200, "written") })
	h.GET("/api/v1/favorites", func(ctx context.Context, c *app.RequestContext) { c.String(200, "read") })
	// 默认豁免清单里的登录路径（实际部署中该路径还在 RequireAuth skip 内）。
	h.POST("/api/v1/auth/login", func(ctx context.Context, c *app.RequestContext) { c.String(200, "login-ok") })

	write := func(cookie, csrfHeader string) int {
		headers := []ut.Header{
			{Key: "Content-Type", Value: "application/json"},
			{Key: "Cookie", Value: cookie},
		}
		if csrfHeader != "" {
			headers = append(headers, ut.Header{Key: CSRFHeaderName, Value: csrfHeader})
		}
		body := `{}`
		rec := ut.PerformRequest(h.Engine, http.MethodPost, "/api/v1/favorites",
			&ut.Body{Body: strings.NewReader(body), Len: len(body)}, headers...)
		return rec.Code
	}

	// 只有会话 Cookie（跨站写请求的典型形态）：403。
	if got := write(sessionCookieHeader(sess.ID, ""), ""); got != consts.StatusForbidden {
		t.Fatalf("cookie-only write = %d, want 403", got)
	}
	// 头与 Cookie 不一致：403。
	if got := write(sessionCookieHeader(sess.ID, "csrf-a"), "csrf-b"); got != consts.StatusForbidden {
		t.Fatalf("mismatched csrf = %d, want 403", got)
	}
	// 有 Cookie 无头：403（前端拦截器缺失时的兜底拒绝）。
	if got := write(sessionCookieHeader(sess.ID, sess.CSRFToken), ""); got != consts.StatusForbidden {
		t.Fatalf("missing csrf header = %d, want 403", got)
	}
	// 双提交一致：200。
	if got := write(sessionCookieHeader(sess.ID, sess.CSRFToken), sess.CSRFToken); got != consts.StatusOK {
		t.Fatalf("valid csrf write = %d, want 200", got)
	}
	// GET 安全方法无需 CSRF：200。
	rec := ut.PerformRequest(h.Engine, http.MethodGet, "/api/v1/favorites", nil,
		ut.Header{Key: "Cookie", Value: sessionCookieHeader(sess.ID, "")})
	assert.DeepEqual(t, consts.StatusOK, rec.Code)
	// 豁免路径（登录）：无 CSRF 头也放行。
	rec = ut.PerformRequest(h.Engine, http.MethodPost, "/api/v1/auth/login",
		&ut.Body{Body: strings.NewReader(`{}`), Len: 2},
		ut.Header{Key: "Content-Type", Value: "application/json"},
		ut.Header{Key: "Cookie", Value: sessionCookieHeader(sess.ID, "")})
	assert.DeepEqual(t, consts.StatusOK, rec.Code)
}

// TestSessionCookieAttributes：登录签发的两条 Cookie 属性对齐前端迁移文档——
// manage_session 为 HttpOnly、csrf_token 非 HttpOnly；SameSite=Lax、Path=/；
// Secure 按 auto 模式跟随请求 scheme（HTTPS 反代头或 always 配置时携带）；
// 未启用时登录零变化（不设置任何 Cookie）。
func TestSessionCookieAttributes(t *testing.T) {
	loginHandler := func(auth *authsvc.Service) app.HandlerFunc {
		return func(ctx context.Context, c *app.RequestContext) {
			IssueSessionCookies(c, auth, 1)
			c.String(200, "ok")
		}
	}

	t.Run("http_auto_no_secure", func(t *testing.T) {
		auth := newCookieTestEnv(t, enabledCookieConf())
		h := server.New()
		h.POST("/api/v1/auth/login", loginHandler(auth))
		rec := ut.PerformRequest(h.Engine, http.MethodPost, "/api/v1/auth/login", nil)
		assert.DeepEqual(t, consts.StatusOK, rec.Code)

		cookies := parseSetCookies(t, rec)
		session := findCookie(t, cookies, SessionCookieName)
		csrf := findCookie(t, cookies, CSRFCookieName)
		if !session.HttpOnly {
			t.Fatal("manage_session must be HttpOnly")
		}
		if session.SameSite != http.SameSiteLaxMode {
			t.Fatalf("manage_session SameSite = %v, want Lax", session.SameSite)
		}
		if session.Path != "/" {
			t.Fatalf("manage_session Path = %q, want /", session.Path)
		}
		if session.Secure {
			t.Fatal("manage_session must not be Secure on plain http (auto mode)")
		}
		if session.Value == "" {
			t.Fatal("manage_session value must be the opaque session id")
		}
		// csrf_token 非 HttpOnly（前端 document.cookie 必须可读），其余属性一致。
		if csrf.HttpOnly {
			t.Fatal("csrf_token must NOT be HttpOnly (double-submit requires JS read)")
		}
		if csrf.SameSite != http.SameSiteLaxMode || csrf.Path != "/" || csrf.Secure {
			t.Fatalf("csrf_token attrs = %+v, want SameSite=Lax Path=/ non-Secure on http", csrf)
		}
		// 浏览器侧 Max-Age 跟随绝对过期（默认 12h）。
		if session.MaxAge <= 0 {
			t.Fatalf("manage_session Max-Age = %d, want positive", session.MaxAge)
		}
	})

	t.Run("forwarded_https_secure", func(t *testing.T) {
		auth := newCookieTestEnv(t, enabledCookieConf())
		h := server.New()
		h.POST("/api/v1/auth/login", loginHandler(auth))
		rec := ut.PerformRequest(h.Engine, http.MethodPost, "/api/v1/auth/login", nil,
			ut.Header{Key: "X-Forwarded-Proto", Value: "https"})
		session := findCookie(t, parseSetCookies(t, rec), SessionCookieName)
		if !session.Secure {
			t.Fatal("auto mode must set Secure behind X-Forwarded-Proto: https")
		}
	})

	t.Run("always_mode_secure", func(t *testing.T) {
		auth := newCookieTestEnv(t, func() conf.AuthCookieConfig {
			c := enabledCookieConf()
			c.SecureMode = "always"
			return c
		}())
		h := server.New()
		h.POST("/api/v1/auth/login", loginHandler(auth))
		rec := ut.PerformRequest(h.Engine, http.MethodPost, "/api/v1/auth/login", nil)
		session := findCookie(t, parseSetCookies(t, rec), SessionCookieName)
		if !session.Secure {
			t.Fatal("secure=always must force Secure on http")
		}
	})

	t.Run("disabled_no_cookies", func(t *testing.T) {
		auth := newCookieTestEnv(t, conf.AuthCookieConfig{Enabled: false})
		h := server.New()
		h.POST("/api/v1/auth/login", loginHandler(auth))
		rec := ut.PerformRequest(h.Engine, http.MethodPost, "/api/v1/auth/login", nil)
		assert.DeepEqual(t, consts.StatusOK, rec.Code)
		if cookies := parseSetCookies(t, rec); len(cookies) != 0 {
			t.Fatalf("disabled mode must not set cookies, got %v", cookies)
		}
	})
}

// TestClearSessionCookies：登出响应过期下发两条 Cookie（max-age=0），浏览器
// 据此删除本地副本；未启用时不产生 Set-Cookie。
func TestClearSessionCookies(t *testing.T) {
	auth := newCookieTestEnv(t, enabledCookieConf())
	h := server.New()
	h.POST("/api/v1/auth/logout", func(ctx context.Context, c *app.RequestContext) {
		ClearSessionCookies(c, auth)
		c.String(200, "ok")
	})
	rec := ut.PerformRequest(h.Engine, http.MethodPost, "/api/v1/auth/logout", nil)
	cookies := parseSetCookies(t, rec)
	session := findCookie(t, cookies, SessionCookieName)
	csrf := findCookie(t, cookies, CSRFCookieName)
	if session.MaxAge != 0 || session.Value != "" {
		t.Fatalf("manage_session clear = %q maxAge %d, want empty value max-age=0", session.Value, session.MaxAge)
	}
	if csrf.MaxAge != 0 || csrf.Value != "" {
		t.Fatalf("csrf_token clear = %q maxAge %d, want empty value max-age=0", csrf.Value, csrf.MaxAge)
	}
}
