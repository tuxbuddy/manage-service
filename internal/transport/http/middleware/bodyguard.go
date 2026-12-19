// bodyguard.go 请求体早拒（issue #102）。
//
// Hertz 缺省不流式：进入 handler/中间件链之前传输层就把整个请求体缓冲进
// 内存，全局上限（= 物料单文件上限，缺省 2 GiB）同时作用于所有路由——
// 免鉴权端点（注册、指标上报、404）也能被单个请求打满内存。本中间件只看
// Content-Length 头（零读取），对「无需大体的路由」提前 413；带分块传输
// （无 Content-Length）与豁免路由直接放行，由传输层全局上限兜底。
package middleware

import (
	"context"

	"github.com/cloudwego/hertz/pkg/app"

	apperrors "github.com/tuxbuddy/manage-service/internal/pkg/errors"
	"github.com/tuxbuddy/manage-service/internal/pkg/resp"
)

// bodyGuardChunkedSkip Content-Length 缺席（分块传输）时不判——低成本早拒
// 只对声明了长度的请求生效。
const bodyGuardChunkedSkip = -1

// BodySizeGuard 返回按 Content-Length 早拒超大请求体的中间件（limit≤0 = 关闭）。
// exempt(method, path) 返回 true 的路由跳过（大体积上传面：物料 multipart、
// 分片、发布制品——它们的上限在业务层与传输层各自把关）。
func BodySizeGuard(limit int64, exempt func(method, path string) bool) app.HandlerFunc {
	return func(ctx context.Context, c *app.RequestContext) {
		if limit <= 0 {
			c.Next(ctx)
			return
		}
		if exempt != nil && exempt(string(c.Method()), string(c.Path())) {
			c.Next(ctx)
			return
		}
		if length := int64(c.Request.Header.ContentLength()); length > bodyGuardChunkedSkip && length > limit {
			resp.Fail(ctx, c, apperrors.PayloadTooLarge(
				"request body exceeds the limit for this route; use chunked upload if applicable"))
			c.Abort()
			return
		}
		c.Next(ctx)
	}
}
