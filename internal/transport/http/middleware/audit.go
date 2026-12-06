package middleware

import (
	"context"

	"github.com/cloudwego/hertz/pkg/app"

	auditsvc "github.com/yi-nology/manage-service/internal/app/audit"
	authsvc "github.com/yi-nology/manage-service/internal/app/auth"
	"github.com/yi-nology/manage-service/internal/repo/db/model"
)

// Audit 记录控制台的写操作（POST/PATCH/PUT/DELETE）。
// 只记录已认证请求；agent 端点、健康检查、登录不进入审计。
func Audit(svc *auditsvc.Service) app.HandlerFunc {
	return func(ctx context.Context, c *app.RequestContext) {
		path := string(c.Path())
		method := string(c.Method())
		if method == "GET" || method == "HEAD" || method == "OPTIONS" ||
			IsAgentEndpoint(method, path) || path == "/api/v1/auth/login" {
			c.Next(ctx)
			return
		}
		c.Next(ctx)
		user, ok := authsvc.UserFrom(ctx)
		if !ok {
			return
		}
		entry := auditsvc.Entry{
			UserID: user.ID, Username: user.Username, Action: model.AuditActionWrite,
			Method: method, Path: path, Status: c.Response.StatusCode(),
			IP: c.ClientIP(), UserAgent: string(c.UserAgent()),
		}
		// 异步落库，避免审计写放大拖慢主请求；失败不影响业务。
		go svc.Record(context.Background(), entry)
	}
}
