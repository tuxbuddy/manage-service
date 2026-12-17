// oidc.go OIDC RP 登录端点（issue #23）：
//
//	GET  /api/v1/auth/oidc/status             登录入口形态（前端 SSO 按钮）
//	GET  /api/v1/auth/oidc/login              302 跳 IdP（state/nonce/PKCE）
//	GET  /api/v1/auth/oidc/callback           换 token → 建户/绑定 → 本服务
//	                                         JWT + Cookie 会话 → 302 回控制台
//	POST /api/v1/auth/oidc/backchannel-logout IdP 登出联动（吊销该用户
//	                                         全部 JWT 与会话）
//
// 四个端点对 RequireAuth 豁免（公开登录面，见 bootstrap skip 与 routeinv
// authFor 同一规则）；AUTH_OIDC_ENABLED 缺省关闭 = 登录面零变化。
package parity

import (
	"context"
	"strings"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/app/server"
	"github.com/cloudwego/hertz/pkg/protocol"
	"github.com/cloudwego/hertz/pkg/protocol/consts"

	authsvc "github.com/tuxbuddy/manage-service/internal/app/auth"
	"github.com/tuxbuddy/manage-service/internal/pkg/resp"
	authmw "github.com/tuxbuddy/manage-service/internal/transport/http/middleware"
)

// RegisterOIDC 注册 OIDC RP 登录路由（仅主监听器）。
func RegisterOIDC(h *server.Hertz) {
	g := h.Group("/api/v1/auth/oidc")
	g.GET("/status", OIDCStatus)
	g.GET("/login", OIDCLogin)
	g.GET("/callback", OIDCCallback)
	g.POST("/backchannel-logout", OIDCBackChannelLogout)
}

// OIDCStatus 处理 GET /api/v1/auth/oidc/status：前端据此决定是否展示
// 「统一身份登录」入口（enabled=false 时本地口令登录完全不受影响）。
func OIDCStatus(ctx context.Context, c *app.RequestContext) {
	resp.Success(c, authsvc.Default().OIDCStatus())
}

// OIDCLogin 处理 GET /api/v1/auth/oidc/login：生成 state/nonce/PKCE，
// 把上下文加密进 state Cookie（HttpOnly/SameSite=Lax，按请求 scheme 决定
// Secure），并 302 跳转 IdP 授权端点。
func OIDCLogin(ctx context.Context, c *app.RequestContext) {
	auth := authsvc.Default()
	url, sealedState, err := auth.OIDCAuthorizeURL(ctx)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	secure := authmw.RequestIsHTTPS(c)
	c.SetCookie(authsvc.OIDCStateCookieName, sealedState, authsvc.OIDCStateCookieMaxAge,
		authsvc.OIDCStateCookiePath, "", protocol.CookieSameSiteLaxMode, secure, true)
	c.Redirect(consts.StatusFound, []byte(url))
}

// OIDCCallback 处理 GET /api/v1/auth/oidc/callback：
//   - state 单次消费（伪造/重放 401），PKCE 换 token，id_token 验签 + nonce 比对；
//   - email 匹配/绑定本地账号，无则 JIT 建户（角色映射见 auth 包）；
//   - 签发本服务 JWT（Src=oidc，入 jti 吊销索引）+ Cookie 会话
//     （AUTH_COOKIE_ENABLED 时，与口令登录同一套 Cookie）；
//   - 302 回控制台：cookie 模式直接带会话；storage 模式前端从 fragment
//     取 #oidc_token=<jwt> 后自行清理地址栏（fragment 不进 Referer/日志）。
func OIDCCallback(ctx context.Context, c *app.RequestContext) {
	auth := authsvc.Default()
	sealedState := strings.TrimSpace(string(c.Cookie(authsvc.OIDCStateCookieName)))
	// state Cookie 一次性使用：无论成功失败都立即清除。
	c.SetCookie(authsvc.OIDCStateCookieName, "", -1,
		authsvc.OIDCStateCookiePath, "", protocol.CookieSameSiteLaxMode, authmw.RequestIsHTTPS(c), true)
	code := string(c.Query("code"))
	state := string(c.Query("state"))
	view, token, _, err := auth.OIDCCallback(ctx, code, state, sealedState)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	authmw.IssueSessionCookies(c, auth, view.ID)
	target := "/"
	if cfg := authsvc.OIDCLoginRedirect(auth); strings.TrimSpace(cfg) != "" {
		target = cfg
	}
	c.Redirect(consts.StatusFound, []byte(target+"#oidc_token="+token))
}

// OIDCBackChannelLogout 处理 POST /api/v1/auth/oidc/backchannel-logout：
// 接收 IdP 的 logout token（RFC 4.1 表单 logout_token=...，兼容裸 body），
// 验签 + events 声明校验后吊销该用户全部 JWT 与会话（判据 3）。
// 未启用 OIDC 时返回 403（不暴露端点语义）。
func OIDCBackChannelLogout(ctx context.Context, c *app.RequestContext) {
	logoutToken := strings.TrimSpace(string(c.FormValue("logout_token")))
	if logoutToken == "" {
		body, err := c.Body()
		if err == nil {
			logoutToken = strings.TrimSpace(string(body))
		}
	}
	if logoutToken == "" {
		resp.BadRequest(c, "logout_token is required")
		return
	}
	if err := authsvc.Default().OIDCBackChannelLogout(ctx, logoutToken); err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"ok": true})
}
