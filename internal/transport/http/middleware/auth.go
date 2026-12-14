// Package middleware 提供 HTTP 传输层中间件。
package middleware

import (
	"context"
	"strings"

	"github.com/cloudwego/hertz/pkg/app"

	authsvc "github.com/tuxbuddy/manage-service/internal/app/auth"
	apperrors "github.com/tuxbuddy/manage-service/internal/pkg/errors"
	"github.com/tuxbuddy/manage-service/internal/pkg/resp"
)

// RequireAuth 校验 Authorization: Bearer <jwt>，把已认证用户放入 ctx 供 handler 使用。
// skip 返回 true 的请求（登录、健康检查、agent 接入端点等）直接放行。
//
// Bearer 头之后接受 Cookie 会话兜底（issue #3 / manage-frontend#3，仅
// AUTH_COOKIE_ENABLED 时生效）：浏览器自动携带的 HttpOnly 会话让 cookie 模式
// 前端（VITE_AUTH_MODE=cookie，不带 Authorization 头）可用；storage 模式
// 客户端行为不变。Cookie 会话的写方法另做 CSRF 双提交校验（见 requireCSRF）。
func RequireAuth(auth *authsvc.Service, skip func(c *app.RequestContext) bool) app.HandlerFunc {
	return func(ctx context.Context, c *app.RequestContext) {
		if skip != nil && skip(c) {
			c.Next(ctx)
			return
		}
		token, ok := BearerToken(string(c.GetHeader("Authorization")))
		if !ok {
			// 服务账号（issue #17）：无 Bearer 时接受 X-API-Key: msk_... 作为
			// 机器面替代凭据（scope 校验 + 合成主体在 authenticateServiceAccount
			// 内完成；失败已写响应并 Abort，不回落到 Cookie/401 文案）。
			if apiKey := strings.TrimSpace(string(c.GetHeader(APIKeyHeader))); apiKey != "" {
				authenticateServiceAccount(ctx, c, auth, apiKey)
				return
			}
			// Cookie 会话兜底：仅在启用且确实携带会话 Cookie 时生效；两者皆无
			// 时保持既有错误文案，storage 客户端 401 语义不变。
			if sid := SessionCookieValue(c); sid != "" {
				sess, user, err := auth.ValidateSession(ctx, sid)
				if err != nil {
					resp.Fail(ctx, c, err)
					c.Abort()
					return
				}
				if err := requireCSRF(auth, c, sess); err != nil {
					resp.Fail(ctx, c, err)
					c.Abort()
					return
				}
				// Cookie 会话不存 JWT，这里按当前用户现签一枚短命 JWT 放入 ctx，
				// 让 AI 兼容层（issue #4）的凭据透传在两种模式下行为一致。
				jwt, meta, issueErr := auth.IssueToken(ctx, user)
				if issueErr != nil {
					resp.Fail(ctx, c, issueErr)
					c.Abort()
					return
				}
				c.Next(authsvc.WithTokenInfo(authsvc.WithToken(authsvc.WithUser(ctx, user), jwt), meta))
				return
			}
			resp.Fail(ctx, c, apperrors.Unauthorized("missing bearer token"))
			c.Abort()
			return
		}
		user, meta, err := auth.AuthenticateWithMeta(ctx, token)
		if err != nil {
			resp.Fail(ctx, c, err)
			c.Abort()
			return
		}
		// 原始 JWT 与令牌审计元信息（jti/来源，issue #32）一并放入 ctx：
		// AI 兼容层向 ai-service 透传用户凭据（共用同一 HS256 密钥），审计
		// 中间件记录「用哪一枚令牌操作」，业务 handler 不接触令牌本身。
		c.Next(authsvc.WithTokenInfo(authsvc.WithToken(authsvc.WithUser(ctx, user), token), meta))
	}
}

// requireCSRF 对 Cookie 会话的写方法做 CSRF 双提交校验：X-CSRF-Token 与
// csrf_token Cookie、且与会话存储的令牌一致（常量时间比对，见
// authsvc.CSRFTokenValid）。安全方法（GET/HEAD/OPTIONS）与豁免路径（登录等）
// 不校验；CSRF 只防「浏览器自动携带 Cookie」的跨站写，Bearer 头请求不受其约束。
func requireCSRF(auth *authsvc.Service, c *app.RequestContext, sess *authsvc.Session) error {
	method := string(c.Method())
	switch method {
	case "GET", "HEAD", "OPTIONS":
		return nil
	}
	path := string(c.Path())
	if auth.ExemptFromCSRF(path) || !auth.CSRFEnabled() {
		return nil
	}
	header, cookie := CSRFValues(c)
	if auth.CSRFTokenValid(sess, header, cookie) {
		return nil
	}
	return apperrors.Forbidden("CSRF token missing or mismatched")
}

// BearerToken 从 Authorization 头提取 Bearer 令牌（无 Bearer 前缀或空值
// 返回 ok=false）。RequireAuth 与登出（parity AuthLogout）共用同一取法。
func BearerToken(header string) (string, bool) {
	token, ok := strings.CutPrefix(header, "Bearer ")
	if !ok {
		return "", false
	}
	token = strings.TrimSpace(token)
	return token, token != ""
}
