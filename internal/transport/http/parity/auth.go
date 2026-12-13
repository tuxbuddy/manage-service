// auth.go 控制台会话补充接口（issue #3 / manage-frontend#3 后端配套；
// issue #32 吊销面）。
// 登录与 /auth/me 由 IDL 生成路由提供；这里只补充登出——吊销服务端会话、
// 吊销 Bearer 令牌（jti 黑名单）并下发过期 Cookie，
// 路径 /api/v1/auth/logout（前端两种模式登出固定调用）。
package parity

import (
	"context"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/app/server"

	authsvc "github.com/tuxbuddy/manage-service/internal/app/auth"
	"github.com/tuxbuddy/manage-service/internal/pkg/resp"
	authmw "github.com/tuxbuddy/manage-service/internal/transport/http/middleware"
)

// RegisterAuthSession 注册登出接口。登出对 RequireAuth 豁免（见 bootstrap skip
// 列表）且幂等：无有效会话/未登录时也返回成功并尽力清 Cookie，前端无需区分
// 「未登录登出」。登出自身无危险副作用（SameSite=Lax 已阻断跨站写携带，
// 多余的 CSRF 校验反而可能造成「清不掉 Cookie」的死路），因此不做 CSRF 校验。
func RegisterAuthSession(h *server.Hertz) {
	g := h.Group("/api/v1")
	g.POST("/auth/logout", AuthLogout)
}

// AuthLogout 处理 POST /api/v1/auth/logout（issue #32 判据 2「用户登出」）：
//   - Bearer 模式：把该令牌的 jti 加入黑名单（TTL = 剩余有效期），即时失效
//     ——登出后旧令牌立即 401，不再等 TTL 自然过期；无 Bearer / 存量无 jti
//     令牌为幂等 no-op（保持「未登录登出也成功」的既有语义）；
//   - cookie 模式：吊销服务端会话（登出后原 Cookie 即使被复制也无法再调用
//     受保护接口——迁移文档验收标准 #2），并过期下发 manage_session / csrf_token。
func AuthLogout(ctx context.Context, c *app.RequestContext) {
	auth := authsvc.Default()
	if token, ok := authmw.BearerToken(string(c.GetHeader("Authorization"))); ok {
		// 登出吊销当前 Bearer 令牌；解析失败/已过期/无 jti 均为 no-op。
		_ = auth.RevokeToken(ctx, token)
	}
	if auth.CookieSessionsEnabled() {
		if sid := authmw.SessionCookieValue(c); sid != "" {
			auth.RevokeSession(sid)
		}
		authmw.ClearSessionCookies(c, auth)
	}
	resp.Success(c, map[string]any{"ok": true})
}
