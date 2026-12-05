# internal/transport/http/ - HTTP 传输层

## 现状（v1.4.0 / oekit 演进后）

标准中间件栈已由 **oekit/middleware** 在 `cmd/server/bootstrap/bootstrap.go` 统一装配：

| 能力 | 提供方 |
|------|--------|
| TraceID / Recovery / AccessLog | `mw.DefaultMiddleware` |
| Prometheus HTTP 指标 | `mw.NewPrometheusMetrics` |
| CORS | `hertz-contrib/cors`（oekit middleware 官方边界） |
| 健康探针 / 版本 | `oekit/hertz/health` |
| `/metrics` | `oekit/hertz/metrics` |

本目录仅保留**业务特有** handler / middleware；不要在此重写 Recovery/Logger/CORS。

## 添加业务中间件

```go
package middleware

import (
    "context"
    "github.com/cloudwego/hertz/pkg/app"
)

func RequireTenant() app.HandlerFunc {
    return func(ctx context.Context, c *app.RequestContext) {
        // 前置
        c.Next(ctx)
        // 后置
    }
}
```

在 `bootstrap.go` 路由注册前 `h.Use(middleware.RequireTenant())`。

详见 [docs/OEKIT_OAGENTKIT.md](../../../docs/OEKIT_OAGENTKIT.md)。
