// oidc.go OIDC RP 登录端点（issue #23）：
//
//	GET  /api/v1/auth/oidc/status             登录入口形态（前端 SSO 按钮）
//	GET  /api/v1/auth/oidc/login              302 跳 IdP（state/nonce/PKCE）
//	GET  /api/v1/auth/oidc/callback           换 token → 建户/绑定 → 本服务
//	                                         JWT + Cookie 会话 → 302 回控制台
//	GET  /api/v1/auth/oidc/logout             清本地会话 → 自动提交 POST 表单到 zeus endsession
//	GET  /api/v1/auth/oidc/logout/callback    校验 logout state → 302 登录页
//	POST /api/v1/auth/oidc/backchannel-logout IdP 登出联动（按 sid 精确吊销）
//
// 全部对 RequireAuth 豁免（公开登录面，见 bootstrap skip 与 routeinv
// authFor 同一规则）；AUTH_OIDC_ENABLED 缺省关闭 = 登录面零变化。
package parity

import (
	"bytes"
	"context"
	"html/template"
	"net/url"
	"strings"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/app/server"
	"github.com/cloudwego/hertz/pkg/protocol"
	"github.com/cloudwego/hertz/pkg/protocol/consts"
	"github.com/oekit/logx"

	authsvc "github.com/tuxbuddy/manage-service/internal/app/auth"
	apperrors "github.com/tuxbuddy/manage-service/internal/pkg/errors"
	"github.com/tuxbuddy/manage-service/internal/pkg/resp"
	authmw "github.com/tuxbuddy/manage-service/internal/transport/http/middleware"
)

// RegisterOIDC 注册 OIDC RP 登录路由（仅主监听器）。
func RegisterOIDC(h *server.Hertz) {
	g := h.Group("/api/v1/auth/oidc")
	g.GET("/status", OIDCStatus)
	g.GET("/login", OIDCLogin)
	g.GET("/callback", OIDCCallback)
	g.GET("/logout", OIDCLogout)
	g.GET("/logout/callback", OIDCLogoutCallback)
	g.POST("/backchannel-logout", OIDCBackChannelLogout)
	// 用户管理列表补齐绑定状态（IDL UserInfo 不含 OIDC 字段）。
	g.GET("/user-bindings", ListUserOIDCBindings)
	// 已有本地账号的统一身份显式绑定（仅超管，控制台用户管理使用）。
	h.PUT("/api/v1/users/:user_id/oidc-binding", BindUserOIDCIdentity)
	h.DELETE("/api/v1/users/:user_id/oidc-binding", UnbindUserOIDCIdentity)
}

// ListUserOIDCBindings 处理 GET /api/v1/auth/oidc/user-bindings：
// 超级管理员读取「本地用户 ID → Zeus sub」的绑定映射，供用户管理列表展示。
func ListUserOIDCBindings(ctx context.Context, c *app.RequestContext) {
	operator, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	bindings, err := authsvc.Default().ListOIDCBindings(ctx, operator)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"bindings": bindings})
}

// BindUserOIDCIdentity 处理 PUT /api/v1/users/:user_id/oidc-binding：
// 超级管理员把已有本地账号绑定到当前 issuer 下的 Zeus 用户 sub。绑定成功后，
// 该账号通过统一身份登录时按 (issuer, sub) 直接命中既有账号并保留原有角色/部门权限。
func BindUserOIDCIdentity(ctx context.Context, c *app.RequestContext) {
	operator, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	userID, err := pathID(c, "user_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	var req struct {
		Sub string `json:"sub"`
	}
	if err := bindJSON(c, &req); err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	view, err := authsvc.Default().BindOIDCIdentity(ctx, operator, userID, req.Sub)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"user": view})
}

// UnbindUserOIDCIdentity 处理 DELETE /api/v1/users/:user_id/oidc-binding：
// 超级管理员解除已有本地账号的统一身份绑定，不影响本地口令与部门权限。
func UnbindUserOIDCIdentity(ctx context.Context, c *app.RequestContext) {
	operator, ok := requireUser(ctx, c)
	if !ok {
		return
	}
	userID, err := pathID(c, "user_id")
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	view, err := authsvc.Default().UnbindOIDCIdentity(ctx, operator, userID)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	resp.Success(c, map[string]any{"user": view})
}

// OIDCStatus 处理 GET /api/v1/auth/oidc/status：前端据此决定是否展示
// 「统一身份登录」入口（enabled=false 时本地口令登录完全不受影响）。
func OIDCStatus(ctx context.Context, c *app.RequestContext) {
	c.Header("Cache-Control", "no-store")
	auth := authsvc.Default()
	out := auth.OIDCStatus(oidcRequestOrigin(c))
	if auth.CookieSessionsEnabled() {
		row, err := auth.BrowserSession(ctx, authmw.SessionCookieValue(c))
		if err != nil {
			c.AbortWithStatus(503)
			return
		}
		out["session_source"] = "none"
		if row != nil {
			out["session_source"] = row.Source
		}
	}
	resp.Success(c, out)
}

// oidcRequestOrigin 取登录请求的 origin（X-Forwarded-Proto 优先，回退请求
// scheme + Host）；未配置 RedirectURL 时用于匹配 PublicOrigins 白名单。
func oidcRequestOrigin(c *app.RequestContext) string {
	proto := strings.TrimSpace(string(c.GetHeader("X-Forwarded-Proto")))
	if i := strings.IndexByte(proto, ','); i >= 0 {
		proto = strings.TrimSpace(proto[:i])
	}
	if proto == "" {
		proto = strings.ToLower(string(c.Request.URI().Scheme()))
	}
	if proto == "" {
		proto = "http"
	}
	return strings.ToLower(proto) + "://" + string(c.Request.Host())
}

// oidcParamCount 返回 query 中某参数出现次数（重复参数拒绝用）。
func oidcParamCount(c *app.RequestContext, key string) int {
	return len(c.QueryArgs().PeekAll(key))
}

// oidcErrorRedirect 回调失败统一 302 回 SSO 回调过渡页，URL 只带白名单
// sso_error 码；state 已验真时附加已清理的 redirect，供“重新登录”保留原深链。
func oidcErrorRedirect(c *app.RequestContext, code, redirect string) {
	c.Redirect(consts.StatusFound, []byte(oidcCallbackErrorURL(code, redirect)))
}

// oidcCallbackSuccessURL 回调成功落地页：会话 Cookie 已种下，跳到 SSO 回调过渡页，
// 由前端 restoreSession 恢复用户后再进入 redirect 目标（不在 URL 放 token）。
func oidcCallbackSuccessURL(target string) string {
	t := authsvc.SanitizeReturnTo(target)
	if t == "" {
		t = "/manage/workbench"
	}
	return authsvc.OIDCSSOCallbackURL + "?redirect=" + url.QueryEscape(t)
}

func oidcCallbackErrorURL(code, redirect string) string {
	q := url.Values{}
	q.Set("sso_error", code)
	if r := authsvc.SanitizeReturnTo(redirect); r != "" {
		q.Set("redirect", r)
	}
	return authsvc.OIDCSSOCallbackURL + "?" + q.Encode()
}

// OIDCLogin 处理 GET /api/v1/auth/oidc/login：生成 state/nonce/PKCE，
// 按 RedirectURL 或请求 origin 白名单选定 redirect_uri、校验 redirect（return_to），
// 把上下文加密进按 state 派生的 HttpOnly state Cookie（防同浏览器并发登录互相覆盖），
// 并 302 跳转 IdP 授权端点。
func OIDCLogin(ctx context.Context, c *app.RequestContext) {
	auth := authsvc.Default()
	url, sealedState, state, err := auth.OIDCAuthorizeURL(ctx, authsvc.OIDCAuthorizeOption{
		RequestOrigin: oidcRequestOrigin(c),
		ReturnTo:      string(c.Query("redirect")),
	})
	if err != nil {
		code := authsvc.OIDCErrorCode(err)
		if code == authsvc.OIDCErrSSODisabled || apperrors.GetErrorCode(err) == apperrors.CodeBadRequest {
			resp.Fail(ctx, c, err)
			return
		}
		logx.Warn("oidc login failed", "code", code, logx.ErrKey, err)
		oidcErrorRedirect(c, code, c.Query("redirect"))
		return
	}
	secure := authmw.RequestIsHTTPS(c)
	c.SetCookie(authsvc.OIDCStateCookieNameFor(state), sealedState, authsvc.OIDCStateCookieMaxAge,
		authsvc.OIDCStateCookiePath, "", protocol.CookieSameSiteLaxMode, secure, true)
	c.Redirect(consts.StatusFound, []byte(url))
}

// OIDCCallback 处理 GET /api/v1/auth/oidc/callback：
//   - state 校验（Cookie 名按 query state 派生，回调解封比对；成功后清除），
//     拒绝重复参数；PKCE 换 token（redirect_uri 只用 state 内保存值），
//     id_token 验签 + nonce 比对；
//   - 身份映射按 (iss, sub)（见 auth 包）；
//   - 签发本服务 JWT + Cookie 会话（带 OIDC 身份元信息，供 back-channel 精确吊销）；
//   - 成功 302 `/#/manage/sso/callback?redirect=<return_to 或 AUTH_OIDC_LOGIN_REDIRECT>`
//     （URL 不含 token）；失败 302 `/#/manage/sso/callback?sso_error=<白名单 code>`
//     （state 已验真时附带 redirect），原始细节只写服务端日志。
func OIDCCallback(ctx context.Context, c *app.RequestContext) {
	auth := authsvc.Default()
	state := string(c.Query("state"))
	cookieName := authsvc.OIDCStateCookieNameFor(state)
	sealedState := strings.TrimSpace(string(c.Cookie(cookieName)))
	// state Cookie 一次性使用：无论成功失败都立即清除本 flow 的 Cookie。
	secure := authmw.RequestIsHTTPS(c)
	c.SetCookie(cookieName, "", -1,
		authsvc.OIDCStateCookiePath, "", protocol.CookieSameSiteLaxMode, secure, true)
	if !auth.OIDCEnabled() {
		oidcErrorRedirect(c, authsvc.OIDCErrSSODisabled, "")
		return
	}
	if oidcParamCount(c, "state") > 1 {
		oidcErrorRedirect(c, authsvc.OIDCErrStateInvalid, "")
		return
	}
	if oidcParamCount(c, "code") > 1 {
		oidcErrorRedirect(c, authsvc.OIDCErrExchangeFailed, "")
		return
	}
	if idpErr := strings.TrimSpace(string(c.Query("error"))); idpErr != "" {
		logx.Warn("oidc callback idp error", "error", idpErr)
		oidcErrorRedirect(c, authsvc.OIDCErrIDPError, auth.OIDCStateReturnTo(state, sealedState))
		return
	}
	code := string(c.Query("code"))
	result, err := auth.OIDCCallbackResult(ctx, code, state, sealedState)
	if err != nil {
		errCode := authsvc.OIDCErrorCode(err)
		logx.Warn("oidc callback failed", "code", errCode, logx.ErrKey, err)
		redirect := ""
		if result != nil {
			redirect = result.ReturnTo
		}
		oidcErrorRedirect(c, errCode, redirect)
		return
	}
	if err := authmw.IssueSessionCookies(c, auth, result.View.ID, authsvc.SessionMeta{
		Source:      authsvc.SessionSourceOIDC,
		OIDCIssuer:  result.Meta.OIDCIssuer,
		OIDCSub:     result.Meta.OIDCSub,
		OIDCSID:     result.Meta.OIDCSID,
		TokenJTI:    result.Meta.JTI,
		OIDCIDToken: result.OIDCIDToken,
	}); err != nil {
		// 会话存储故障 fail-closed：不得 302 成功伪装已登录。
		logx.Warn("oidc issue session failed", logx.ErrKey, err)
		oidcErrorRedirect(c, authsvc.OIDCErrInternal, result.ReturnTo)
		return
	}
	target := result.ReturnTo
	if target == "" {
		target = authsvc.OIDCLoginRedirect(auth)
	}
	c.Redirect(consts.StatusFound, []byte(oidcCallbackSuccessURL(target)))
}

// oidcLogoutField / oidcLogoutPage 是 RP-Initiated Logout 自动提交页的数据模型。
type oidcLogoutField struct{ Name, Value string }
type oidcLogoutPage struct {
	Action string
	Fields []oidcLogoutField
}

// oidcLogoutFormTmpl 标准 POST 表单：浏览器顶层提交到 zeus endsession，
// id_token_hint 只在表单正文字段，不进入 URL。所有值经 html/template 自动转义。
var oidcLogoutFormTmpl = template.Must(template.New("oidc-logout").Parse(`<!doctype html>
<html lang="zh-CN">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>正在退出统一身份登录</title>
</head>
<body>
<p>正在退出统一身份登录，如页面没有自动跳转，请点击下面的按钮。</p>
<form id="oidc-logout-form" method="post" action="{{.Action}}">
{{- range .Fields}}
<input type="hidden" name="{{.Name}}" value="{{.Value}}">
{{- end}}
<noscript><button type="submit">继续退出</button></noscript>
</form>
<script>document.getElementById("oidc-logout-form").submit();</script>
</body>
</html>
`))

// renderOIDCLogoutForm 输出 200 text/html 自动提交表单页（无 store、无来源页、禁框）。
func renderOIDCLogoutForm(c *app.RequestContext, p *authsvc.OIDCLogoutParams) {
	page := oidcLogoutPage{Action: p.EndSessionEndpoint}
	for _, name := range []string{"id_token_hint", "post_logout_redirect_uri", "state"} {
		if v := p.Form.Get(name); v != "" {
			page.Fields = append(page.Fields, oidcLogoutField{Name: name, Value: v})
		}
	}
	var buf bytes.Buffer
	if err := oidcLogoutFormTmpl.Execute(&buf, page); err != nil {
		logx.Warn("render oidc logout form failed", logx.ErrKey, err)
		c.AbortWithStatus(500)
		return
	}
	c.Header("Cache-Control", "no-store")
	c.Header("Referrer-Policy", "no-referrer")
	c.Header("X-Frame-Options", "DENY")
	if u, err := url.Parse(p.EndSessionEndpoint); err == nil && u.Scheme != "" && u.Host != "" {
		// form-action 同时覆盖表单提交目标（IdP endsession）与回跳本站（'self'）：
		// 浏览器 CSP 会校验表单提交重定向链上的每一跳，只放 IdP 会拦截 endsession
		// 302 回本站 /oidc/logout/callback 的回跳。
		c.Header("Content-Security-Policy", "default-src 'none'; script-src 'unsafe-inline'; form-action 'self' "+
			u.Scheme+"://"+u.Host+"; base-uri 'none'")
	}
	c.Data(consts.StatusOK, "text/html; charset=utf-8", buf.Bytes())
}

// OIDCLogout 处理 GET /api/v1/auth/oidc/logout（RP-Initiated Logout）：
// 先清本地会话（Cookie + Bearer），按标准 §4.3 返回自动提交的 POST 表单页，
// 表单携带 id_token_hint（登录时保存在服务端会话，不进入 URL）、
// post_logout_redirect_uri 与 state；state 写入按 state 派生的 HttpOnly Cookie。
// 会话没有保存 id_token 时（升级前旧会话/非 OIDC 会话）只清本地并回到本站登录页。
func OIDCLogout(ctx context.Context, c *app.RequestContext) {
	auth := authsvc.Default()
	if !auth.OIDCEnabled() {
		resp.Fail(ctx, c, apperrors.Forbidden("OIDC login is disabled"))
		return
	}
	c.Header("Cache-Control", "no-store")
	c.Header("Referrer-Policy", "no-referrer")
	if site := string(c.GetHeader("Sec-Fetch-Site")); site != "" && site != "same-origin" && site != "none" {
		c.AbortWithStatus(403)
		return
	}
	sid := authmw.SessionCookieValue(c)
	hint := auth.OIDCLogoutIDToken(ctx, sid)
	if sid != "" {
		auth.RevokeSession(sid)
	}
	authmw.ClearSessionCookies(c, auth)
	if token, ok := authmw.BearerToken(string(c.GetHeader("Authorization"))); ok {
		_ = auth.RevokeToken(ctx, token)
	}
	if hint == "" {
		// 无 id_token_hint 不能发起标准 RP-Initiated Logout：本地会话已吊销，
		// 直接回本站登录页（不向 IdP 发送缺失 hint 的表单）。
		c.Redirect(consts.StatusFound, []byte(authsvc.OIDCLogoutLandingURL))
		return
	}
	params, err := auth.OIDCLogoutStart(ctx, oidcRequestOrigin(c), hint)
	if err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	c.SetCookie(authsvc.OIDCLogoutStateCookieNameFor(params.State), params.State, authsvc.OIDCLogoutStateCookieMaxAge,
		authsvc.OIDCLogoutStateCookiePath, "", protocol.CookieSameSiteLaxMode, authmw.RequestIsHTTPS(c), true)
	renderOIDCLogoutForm(c, params)
}

// OIDCLogoutCallback 处理 GET /api/v1/auth/oidc/logout/callback：校验 logout
// state → 302 控制台登录页。发起时已清会话，迟到的回调不能清掉后续新登录。
// Cookie 按 state 派生取名（并发退出互不覆盖）。
func OIDCLogoutCallback(ctx context.Context, c *app.RequestContext) {
	auth := authsvc.Default()
	c.Header("Cache-Control", "no-store")
	c.Header("Referrer-Policy", "no-referrer")
	secure := authmw.RequestIsHTTPS(c)
	if oidcParamCount(c, "state") != 1 {
		c.AbortWithStatus(400)
		return
	}
	state := string(c.Query("state"))
	cookieName := authsvc.OIDCLogoutStateCookieNameFor(state)
	cookieState := strings.TrimSpace(string(c.Cookie(cookieName)))
	// logout state Cookie 一次性使用：无论校验结果都清除。
	c.SetCookie(cookieName, "", -1,
		authsvc.OIDCLogoutStateCookiePath, "", protocol.CookieSameSiteLaxMode, secure, true)
	if err := auth.OIDCLogoutCallback(state, cookieState); err != nil {
		resp.Fail(ctx, c, err)
		return
	}
	c.Redirect(consts.StatusFound, []byte(authsvc.OIDCLogoutLandingURL))
}

// OIDCBackChannelLogout 处理 POST /api/v1/auth/oidc/backchannel-logout：
// 按 RFC 4.1 只接收 application/x-www-form-urlencoded 表单字段 logout_token；
// 验签 + typ/aud/iat/jti/nonce/events 校验后按 sid 精确吊销 OIDC 会话。
// 未启用 OIDC 时返回 403（不暴露端点语义）。
func OIDCBackChannelLogout(ctx context.Context, c *app.RequestContext) {
	logoutToken := strings.TrimSpace(string(c.FormValue("logout_token")))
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
