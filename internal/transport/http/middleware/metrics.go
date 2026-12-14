// metrics.go 进程级 /metrics 抓取面鉴权（issue #66）。
//
// 背景：/metrics 挂在主监听器上，NodePort 场景集群外可达且此前免凭据——
// app_build_info（commit/go 版本）与 app_http_* 按路由模板维度的全量 API
// 路径/调用量/延迟曲线直接外泄。
//
// 口径（issue #66 期望 1 的「Bearer 鉴权」路线）：
//   - METRICS_TOKEN 未配置：端点默认关闭——任何请求 401，判据「未带凭据
//     访问 /metrics 必须非 200」在所有配置下恒成立；
//   - 已配置：要求 Authorization: Bearer <token>（常量时间比较），
//     Prometheus scrape_configs 的 authorization.credentials 直接对接；
//   - 与控制台 JWT（RequireAuth）无关：/metrics 仍走 RequireAuth 豁免，
//     由本中间件单独守门，抓取面不依赖控制台会话。
package middleware

import (
	"context"
	"crypto/subtle"
	"strings"

	"github.com/cloudwego/hertz/pkg/app"

	apperrors "github.com/tuxbuddy/manage-service/internal/pkg/errors"
	"github.com/tuxbuddy/manage-service/internal/pkg/resp"
)

// MetricsAuth /metrics 守门中间件：只对 /metrics 路径生效，其余原样放行。
func MetricsAuth(token string) app.HandlerFunc {
	expected := []byte(strings.TrimSpace(token))
	enabled := len(expected) > 0
	return func(ctx context.Context, c *app.RequestContext) {
		if string(c.Path()) != "/metrics" {
			c.Next(ctx)
			return
		}
		if !enabled {
			resp.Fail(ctx, c, apperrors.Unauthorized(
				"metrics endpoint disabled: METRICS_TOKEN is not set"))
			return
		}
		got := strings.TrimSpace(strings.TrimPrefix(
			strings.TrimSpace(string(c.GetHeader("Authorization"))), "Bearer "))
		if subtle.ConstantTimeCompare([]byte(got), expected) != 1 {
			resp.Fail(ctx, c, apperrors.Unauthorized("invalid metrics token"))
			return
		}
		c.Next(ctx)
	}
}
