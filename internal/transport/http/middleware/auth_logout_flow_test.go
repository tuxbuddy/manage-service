// auth_logout_flow_test.go issue #32：登出接口的 Bearer 令牌吊销全链路——
// POST /api/v1/auth/logout 携带令牌 → 该令牌立即 401，同用户其它令牌不受
// 影响，未登录登出保持幂等成功。外部测试包（middleware_test）与
// auth_cookie_flow_test 同因：gen/parity handler 反向依赖本包。
package middleware_test

import (
	"context"
	"net/http"
	"testing"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/app/server"
	"github.com/cloudwego/hertz/pkg/common/ut"
	"github.com/cloudwego/hertz/pkg/protocol/consts"

	"github.com/tuxbuddy/manage-service/internal/conf"
	authmw "github.com/tuxbuddy/manage-service/internal/transport/http/middleware"
	parityhttp "github.com/tuxbuddy/manage-service/internal/transport/http/parity"
)

// TestLogoutRevokesBearerTokenFlow storage 模式（cookie 关闭）的登出链路。
func TestLogoutRevokesBearerTokenFlow(t *testing.T) {
	auth := newFlowTestEnv(t, conf.AuthCookieConfig{})
	ctx := context.Background()

	_, tokenA, err := auth.Login(ctx, "admin", "admin-test-pass")
	if err != nil {
		t.Fatalf("login A: %v", err)
	}
	_, tokenB, err := auth.Login(ctx, "admin", "admin-test-pass")
	if err != nil {
		t.Fatalf("login B: %v", err)
	}

	h := server.New()
	// 与生产一致的豁免面：登录 / 登出之外都要求 Bearer。
	h.Use(authmw.RequireAuth(auth, func(c *app.RequestContext) bool {
		path := string(c.Path())
		return path == "/api/v1/auth/login" || path == "/api/v1/auth/logout"
	}))
	h.GET("/api/v1/whoami", func(ctx context.Context, c *app.RequestContext) {
		c.String(consts.StatusOK, "ok")
	})
	parityhttp.RegisterAuthSession(h)

	whoami := func(token string) *ut.ResponseRecorder {
		t.Helper()
		return ut.PerformRequest(h.Engine, http.MethodGet, "/api/v1/whoami", nil,
			ut.Header{Key: "Authorization", Value: "Bearer " + token})
	}
	logout := func(token string) *ut.ResponseRecorder {
		t.Helper()
		headers := []ut.Header{}
		if token != "" {
			headers = append(headers, ut.Header{Key: "Authorization", Value: "Bearer " + token})
		}
		return ut.PerformRequest(h.Engine, http.MethodPost, "/api/v1/auth/logout", nil, headers...)
	}

	// 登出前：两枚令牌都可用。
	if rec := whoami(tokenA); rec.Code != consts.StatusOK {
		t.Fatalf("pre-logout A status = %d, want 200", rec.Code)
	}
	if rec := whoami(tokenB); rec.Code != consts.StatusOK {
		t.Fatalf("pre-logout B status = %d, want 200", rec.Code)
	}

	// 用令牌 A 登出：接口成功，A 立即失效，B 不受影响（判据 2）。
	if rec := logout(tokenA); rec.Code != consts.StatusOK {
		t.Fatalf("logout status = %d, want 200", rec.Code)
	}
	if rec := whoami(tokenA); rec.Code != consts.StatusUnauthorized {
		t.Fatalf("token A after logout status = %d, want 401", rec.Code)
	}
	if rec := whoami(tokenB); rec.Code != consts.StatusOK {
		t.Fatalf("token B unaffected status = %d, want 200", rec.Code)
	}

	// 未登录登出：幂等成功（既有语义不变）。
	if rec := logout(""); rec.Code != consts.StatusOK {
		t.Fatalf("anonymous logout status = %d, want 200", rec.Code)
	}
	// 重复登出已吊销令牌：仍幂等成功。
	if rec := logout(tokenA); rec.Code != consts.StatusOK {
		t.Fatalf("repeat logout status = %d, want 200", rec.Code)
	}

	// 用新令牌重新登录恢复访问（登出只影响被吊销的那枚）。
	_, tokenC, err := auth.Login(ctx, "admin", "admin-test-pass")
	if err != nil {
		t.Fatalf("login C: %v", err)
	}
	if rec := whoami(tokenC); rec.Code != consts.StatusOK {
		t.Fatalf("fresh token status = %d, want 200", rec.Code)
	}
}
