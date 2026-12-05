// Package middleware 提供 HTTP 传输层中间件。
package middleware

import (
	"context"
	"strings"

	"github.com/cloudwego/hertz/pkg/app"

	authsvc "github.com/yi-nology/manage-service/internal/app/auth"
	apperrors "github.com/yi-nology/manage-service/internal/pkg/errors"
	"github.com/yi-nology/manage-service/internal/pkg/resp"
)

// RequireAuth 校验 Authorization: Bearer <jwt>，把已认证用户放入 ctx 供 handler 使用。
// skip 返回 true 的请求（登录、健康检查、agent 接入端点等）直接放行。
func RequireAuth(auth *authsvc.Service, skip func(c *app.RequestContext) bool) app.HandlerFunc {
	return func(ctx context.Context, c *app.RequestContext) {
		if skip != nil && skip(c) {
			c.Next(ctx)
			return
		}
		token, ok := bearerToken(string(c.GetHeader("Authorization")))
		if !ok {
			resp.Fail(ctx, c, apperrors.Unauthorized("missing bearer token"))
			c.Abort()
			return
		}
		user, err := auth.Authenticate(ctx, token)
		if err != nil {
			resp.Fail(ctx, c, err)
			c.Abort()
			return
		}
		c.Next(authsvc.WithUser(ctx, user))
	}
}

func bearerToken(header string) (string, bool) {
	token, ok := strings.CutPrefix(header, "Bearer ")
	if !ok {
		return "", false
	}
	token = strings.TrimSpace(token)
	return token, token != ""
}
