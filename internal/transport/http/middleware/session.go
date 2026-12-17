// session.go 控制台 Cookie 会话的传输层细节（issue #3 / manage-frontend#3）：
// Cookie 名称/属性、Secure 判定与签发/清除。会话状态与校验在 internal/app/auth
// （session.go），本文件只做 Cookie 与请求头的读写，不解析会话语义。
package middleware

import (
	"strings"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/protocol"
	"github.com/oekit/logx"

	authsvc "github.com/tuxbuddy/manage-service/internal/app/auth"
)

// Cookie 会话与 CSRF 双提交的固定标识，与前端 src/manage/auth.ts（CSRF_COOKIE_NAME /
// CSRF_HEADER_NAME）及 docs/auth-cookie-migration.md 的契约一致。
const (
	// SessionCookieName 是 HttpOnly 会话 Cookie 名（值为服务端不透明会话 ID）。
	SessionCookieName = "manage_session"
	// CSRFCookieName 是非 HttpOnly 的双提交 Cookie 名（前端 readCsrfToken 读取）。
	CSRFCookieName = "csrf_token"
	// CSRFHeaderName 是双提交校验的请求头名（前端写请求自动回显）。
	CSRFHeaderName = authsvc.CSRFHeaderName
)

// IssueSessionCookies 登录成功后签发两条 Cookie（仅 AUTH_COOKIE_ENABLED 时）：
//   - manage_session：HttpOnly + SameSite + Path=/，值为服务端不透明会话 ID
//     （非 JWT 明文），Secure 按 secure 模式（auto 时跟随请求 scheme）；
//   - csrf_token：非 HttpOnly 的双提交令牌，供前端回显 X-CSRF-Token。
//
// 未启用时为 no-op：storage 模式登录零变化。会话签发失败仅告警不阻断登录——
// 响应体仍带 token，前端可按 storage 语义继续（迁移期双模式并存）。
func IssueSessionCookies(c *app.RequestContext, auth *authsvc.Service, userID uint64) {
	settings := auth.CookieSettings()
	if !settings.Enabled {
		return
	}
	sess, err := auth.CreateSession(userID)
	if err != nil {
		// 不泄露任何会话细节到日志（仅错误类型）；登录本身已成功。
		logx.Warn("issue session cookie failed", logx.ErrKey, err)
		return
	}
	sameSite := sameSiteProto(settings.SameSite)
	secure := secureCookie(c, settings.SecureMode)
	// SameSite=None 必须带 Secure，否则现代浏览器直接丢弃该 Cookie。
	if sameSite == protocol.CookieSameSiteNoneMode {
		secure = true
	}
	c.SetCookie(SessionCookieName, sess.ID, settings.MaxAgeSec, "/", "", sameSite, secure, true)
	c.SetCookie(CSRFCookieName, sess.CSRFToken, settings.MaxAgeSec, "/", "", sameSite, secure, false)
}

// ClearSessionCookies 登出时过期下发两条会话 Cookie（幂等；未启用时 no-op）。
// max-age=0 让浏览器立即删除本地副本；服务端会话由 handler 先行吊销。
func ClearSessionCookies(c *app.RequestContext, auth *authsvc.Service) {
	settings := auth.CookieSettings()
	if !settings.Enabled {
		return
	}
	sameSite := sameSiteProto(settings.SameSite)
	secure := secureCookie(c, settings.SecureMode)
	c.SetCookie(SessionCookieName, "", -1, "/", "", sameSite, secure, true)
	c.SetCookie(CSRFCookieName, "", -1, "/", "", sameSite, secure, false)
}

// SessionCookieValue 读取请求中的会话 Cookie 值（未携带时为空）。
func SessionCookieValue(c *app.RequestContext) string {
	return strings.TrimSpace(string(c.Cookie(SessionCookieName)))
}

// CSRFValues 返回 CSRF 双提交的两个输入：请求头 X-CSRF-Token 与 Cookie csrf_token。
func CSRFValues(c *app.RequestContext) (headerValue, cookieValue string) {
	return strings.TrimSpace(string(c.GetHeader(CSRFHeaderName))),
		strings.TrimSpace(string(c.Cookie(CSRFCookieName)))
}

// secureCookie 决定 Secure 属性：auto 跟随请求 scheme（TLS 直连或
// X-Forwarded-Proto=https 反代均视为 HTTPS），always 恒开，never 恒关
// （仅本地明文调试，生产不得使用）。
func secureCookie(c *app.RequestContext, mode string) bool {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case "always":
		return true
	case "never":
		return false
	default: // auto（含未配置/非法值）
		return requestIsHTTPS(c)
	}
}

// RequestIsHTTPS 供其他登录态 Cookie（OIDC state）复用同一 HTTPS 判定。
func RequestIsHTTPS(c *app.RequestContext) bool { return requestIsHTTPS(c) }

// requestIsHTTPS 判断请求是否经 HTTPS 到达：TLS 直连（hertz 在 URI scheme 中
// 标记 https，或连接持有 TLS 状态），或反代按约定附加 X-Forwarded-Proto: https。
func requestIsHTTPS(c *app.RequestContext) bool {
	if string(c.Request.URI().Scheme()) == "https" {
		return true
	}
	if _, ok := connectionTLSState(c); ok {
		return true
	}
	return strings.EqualFold(strings.TrimSpace(string(c.GetHeader("X-Forwarded-Proto"))), "https")
}

// sameSiteProto 把配置值映射为 hertz Cookie 的 SameSite 枚举；非法值回落 Lax
// （迁移文档缺省）。
func sameSiteProto(attr string) protocol.CookieSameSite {
	switch strings.ToLower(strings.TrimSpace(attr)) {
	case "strict":
		return protocol.CookieSameSiteStrictMode
	case "none":
		return protocol.CookieSameSiteNoneMode
	default:
		return protocol.CookieSameSiteLaxMode
	}
}
