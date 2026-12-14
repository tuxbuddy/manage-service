// fallback_test.go issue #77：未知路由 / 方法不匹配的 JSON 信封与 405 Allow。
package middleware

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/app/server"
	"github.com/cloudwego/hertz/pkg/common/ut"
	"github.com/cloudwego/hertz/pkg/protocol/consts"

	mw "github.com/oekit/middleware"

	"github.com/tuxbuddy/manage-service/internal/conf"
)

// fallbackEnvelope 与 resp/mw.Fail 写出的错误信封同构（含 trace_id）。
type fallbackEnvelope struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	TraceID string `json:"trace_id"`
}

// newFallbackEngine 构造带全局栈 + 404/405 出口的测试引擎。
func newFallbackEngine(t *testing.T) *server.Hertz {
	t.Helper()
	h := server.New(server.WithHandleMethodNotAllowed(true))
	h.Use(mw.MinimalMiddleware()...)
	echo := func(ctx context.Context, c *app.RequestContext) {
		c.String(consts.StatusOK, "ok")
	}
	h.GET("/api/v1/only-get", echo)
	h.GET("/api/v1/items/:id", echo)
	h.POST("/api/v1/only-get", echo)
	RegisterFallbackHandlers(h)
	return h
}

// decodeEnvelope 解析错误响应体并做基础断言（JSON、信封字段齐全）。
func decodeEnvelope(t *testing.T, body []byte) fallbackEnvelope {
	t.Helper()
	var env fallbackEnvelope
	if err := json.Unmarshal(body, &env); err != nil {
		t.Fatalf("响应体不是 JSON 信封: %v\nbody=%s", err, body)
	}
	if env.Code == 0 || env.Message == "" {
		t.Fatalf("信封缺少 code/message: %+v", env)
	}
	if env.TraceID == "" {
		t.Fatalf("信封缺少 trace_id（与 X-Request-Id 同源的排障链路断了）: %s", body)
	}
	return env
}

// TestUnknownRouteJSONEnvelope 未知路由 → 404 + JSON 信封（不再是纯文本
// "Not Found"），trace_id 与响应头链路同源。
func TestUnknownRouteJSONEnvelope(t *testing.T) {
	h := newFallbackEngine(t)
	w := ut.PerformRequest(h.Engine, "GET", "/api/v1/definitely-not-registered", nil)

	if w.Result().StatusCode() != consts.StatusNotFound {
		t.Fatalf("status = %d, want 404", w.Result().StatusCode())
	}
	if ct := string(w.Result().Header.ContentType()); !strings.Contains(ct, "application/json") {
		t.Fatalf("Content-Type = %q, want application/json", ct)
	}
	body := w.Result().Body()
	if string(body) == "Not Found" || !strings.Contains(string(body), `"code"`) {
		t.Fatalf("未知路由必须回 JSON 信封而非纯文本: %s", body)
	}
	env := decodeEnvelope(t, body)
	if env.Code != 1004 {
		t.Fatalf("code = %d, want 1004 (not found)", env.Code)
	}
	if env.Message != "route not found" {
		t.Fatalf("message = %q, want %q", env.Message, "route not found")
	}
}

// TestMethodNotAllowedEnvelopeAndAllow 方法不匹配 → 405 + Allow 头 +
// JSON 信封（业务码 1010），与「路径不存在」（404/1004）可区分。
func TestMethodNotAllowedEnvelopeAndAllow(t *testing.T) {
	h := newFallbackEngine(t)

	cases := []struct {
		name      string
		method    string
		path      string
		wantAllow string
	}{
		{"PUT 一个只支持 GET/POST 的路径", "PUT", "/api/v1/only-get", "GET, POST"},
		{"DELETE 参数路由（模式反查 :id）", "DELETE", "/api/v1/items/3", "GET"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w := ut.PerformRequest(h.Engine, tc.method, tc.path, nil)
			if w.Result().StatusCode() != consts.StatusMethodNotAllowed {
				t.Fatalf("status = %d, want 405", w.Result().StatusCode())
			}
			allow := string(w.Result().Header.Peek("Allow"))
			if allow != tc.wantAllow {
				t.Fatalf("Allow = %q, want %q", allow, tc.wantAllow)
			}
			env := decodeEnvelope(t, w.Result().Body())
			if env.Code != 1010 {
				t.Fatalf("code = %d, want 1010 (method not allowed)", env.Code)
			}
			if env.Message != "method not allowed" {
				t.Fatalf("message = %q, want %q", env.Message, "method not allowed")
			}
		})
	}
}

// TestFallbackKeepsMatchedRoutes 正常路由不受 404/405 出口影响。
func TestFallbackKeepsMatchedRoutes(t *testing.T) {
	h := newFallbackEngine(t)
	w := ut.PerformRequest(h.Engine, "GET", "/api/v1/only-get", nil)
	if w.Result().StatusCode() != consts.StatusOK {
		t.Fatalf("status = %d, want 200", w.Result().StatusCode())
	}
	w = ut.PerformRequest(h.Engine, "GET", "/api/v1/items/7", nil)
	if w.Result().StatusCode() != consts.StatusOK {
		t.Fatalf("param route status = %d, want 200", w.Result().StatusCode())
	}
}

// TestUnknownRouteAuthOrder 鉴权先于路由（issue #77 实测第 3 条）：
// 无凭据访问未注册路径 → 401 JSON 信封（先鉴权后路由的顺序不变）；
// 带凭据 → 404 JSON 信封。两个状态码的响应体都必须是信封而非纯文本。
func TestUnknownRouteAuthOrder(t *testing.T) {
	auth := newCookieTestEnv(t, conf.AuthCookieConfig{})
	h := server.New(server.WithHandleMethodNotAllowed(true))
	h.Use(mw.MinimalMiddleware()...)
	h.Use(RequireAuth(auth, nil))
	h.GET("/api/v1/known", func(ctx context.Context, c *app.RequestContext) {
		c.String(consts.StatusOK, "ok")
	})
	RegisterFallbackHandlers(h)

	// 无凭据：401（鉴权中间件先于路由执行）。
	w := ut.PerformRequest(h.Engine, "GET", "/api/v1/definitely-not-registered", nil)
	if w.Result().StatusCode() != consts.StatusUnauthorized {
		t.Fatalf("unauthenticated status = %d, want 401", w.Result().StatusCode())
	}
	env := decodeEnvelope(t, w.Result().Body())
	if env.Code != 1002 {
		t.Fatalf("unauthenticated code = %d, want 1002", env.Code)
	}

	// 带凭据：404 + 统一信封。
	_, token, err := auth.Login(context.Background(), "admin", "admin-test-pass")
	if err != nil {
		t.Fatalf("login: %v", err)
	}
	w = ut.PerformRequest(h.Engine, "GET", "/api/v1/definitely-not-registered", nil,
		ut.Header{Key: "Authorization", Value: "Bearer " + token})
	if w.Result().StatusCode() != consts.StatusNotFound {
		t.Fatalf("authenticated status = %d, want 404", w.Result().StatusCode())
	}
	env = decodeEnvelope(t, w.Result().Body())
	if env.Code != 1004 || env.Message != "route not found" {
		t.Fatalf("authenticated envelope = %+v, want code 1004 route not found", env)
	}
}
