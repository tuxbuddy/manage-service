// auth.go 控制台会话补充接口（issue #3 / manage-frontend#3 后端配套）。
// 登录与 /auth/me 由 IDL 生成路由提供；这里只补充登出——吊销服务端会话并
// 下发过期 Cookie，路径 /api/v1/auth/logout（前端 cookie 模式登出固定调用）。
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

// AuthLogout 处理 POST /api/v1/auth/logout：
//   - cookie 模式：吊销服务端会话（登出后原 Cookie 即使被复制也无法再调用
//     受保护接口——迁移文档验收标准 #2），并过期下发 manage_session / csrf_token；
//   - storage 模式：JWT 无状态、无服务端会话可吊销（前端仅清本地副本），
//     该接口对其恒为幂等成功，不改变任何行为。
func AuthLogout(ctx context.Context, c *app.RequestContext) {
	auth := authsvc.Default()
	if auth.CookieSessionsEnabled() {
		if sid := authmw.SessionCookieValue(c); sid != "" {
			auth.RevokeSession(sid)
		}
		authmw.ClearSessionCookies(c, auth)
	}
	resp.Success(c, map[string]any{"ok": true})
}
