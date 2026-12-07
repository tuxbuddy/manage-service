package middleware

import (
	"context"
	"strings"

	"github.com/cloudwego/hertz/pkg/app"

	auditsvc "github.com/tuxbuddy/manage-service/internal/app/audit"
	authsvc "github.com/tuxbuddy/manage-service/internal/app/auth"
	"github.com/tuxbuddy/manage-service/internal/conf"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// Audit 记录控制台写操作；AUDIT_READ_ENABLED=true 时也记录 GET 读操作。
// 只记录已认证请求；agent 端点、健康检查、登录不进入审计。
func Audit(svc *auditsvc.Service) app.HandlerFunc {
	return func(ctx context.Context, c *app.RequestContext) {
		path := string(c.Path())
		method := string(c.Method())
		isRead := method == "GET"
		if method == "HEAD" || method == "OPTIONS" ||
			IsAgentEndpoint(method, path) || path == "/api/v1/auth/login" {
			c.Next(ctx)
			return
		}
		if isRead {
			enabled := conf.GlobalConfig != nil && conf.GlobalConfig.Audit.ReadEnabled
			if !enabled || strings.HasPrefix(path, "/health") || strings.HasPrefix(path, "/ping") ||
				strings.HasPrefix(path, "/metrics") || strings.HasPrefix(path, "/repo/") ||
				strings.HasPrefix(path, "/api/v1/audit/") {
				c.Next(ctx)
				return
			}
		}
		c.Next(ctx)
		user, ok := authsvc.UserFrom(ctx)
		if !ok {
			return
		}
		action := model.AuditActionWrite
		if isRead {
			action = model.AuditActionRead
		}
		entry := auditsvc.Entry{
			UserID: user.ID, Username: user.Username, Action: action,
			Method: method, Path: path, Status: c.Response.StatusCode(),
			IP: c.ClientIP(), UserAgent: string(c.UserAgent()),
		}
		// 异步落库，避免审计写放大拖慢主请求；失败不影响业务。
		go svc.Record(context.Background(), entry)
	}
}
