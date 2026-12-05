package middleware

import (
	"context"
	"crypto/subtle"
	"strings"

	"github.com/cloudwego/hertz/pkg/app"

	apperrors "github.com/yi-nology/manage-service/internal/pkg/errors"
	"github.com/yi-nology/manage-service/internal/pkg/resp"
)

// AgentTokenHeader 是 agent 接入端点使用的令牌头。
const AgentTokenHeader = "X-Agent-Token"

// RequireAgentToken 保护 agent 注册 / 心跳端点：配置了 register_token 时校验
// X-Agent-Token（常量时间比较）；未配置时放行（由 bootstrap 启动告警）。
func RequireAgentToken(token string) app.HandlerFunc {
	return func(ctx context.Context, c *app.RequestContext) {
		if !IsAgentEndpoint(string(c.Path())) {
			c.Next(ctx)
			return
		}
		if token != "" && !validAgentToken(token, string(c.GetHeader(AgentTokenHeader))) {
			resp.Fail(ctx, c, apperrors.Unauthorized("invalid agent token"))
			c.Abort()
			return
		}
		c.Next(ctx)
	}
}

// IsAgentEndpoint 判断是否为 agent 接入端点（注册 / 心跳）。
func IsAgentEndpoint(path string) bool {
	if path == "/api/v1/agents/register" {
		return true
	}
	return strings.HasPrefix(path, "/api/v1/agents/") && strings.HasSuffix(path, "/heartbeat")
}

func validAgentToken(configured, provided string) bool {
	return subtle.ConstantTimeCompare([]byte(provided), []byte(configured)) == 1
}
