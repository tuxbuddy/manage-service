# internal/transport/http/ - HTTP 传输层

## 现状（v1.4.0 / oekit 演进后）

标准中间件栈已由 **oekit/middleware** 在 `cmd/server/bootstrap/bootstrap.go` 统一装配：

| 能力 | 提供方 |
|------|--------|
| TraceID / Recovery / AccessLog | `mw.DefaultMiddleware` |
| Prometheus HTTP 指标 | `mw.NewPrometheusMetrics` |
| CORS | `middleware.NewCORS`（包装 `hertz-contrib/cors`，oekit middleware 官方边界） |
| 健康探针 / 版本 | `oekit/hertz/health` |
| `/metrics` | `oekit/hertz/metrics` |

本目录仅保留**业务特有** handler / middleware；不要在此重写 Recovery/Logger/CORS。

## CORS 口径（issue #28）

`CORS_ALLOW_ORIGINS`（`conf.CORSAllowOrigins`，CSV）是唯一旋钮，语义三态：

| 配置 | 行为 |
|------|------|
| 空（缺省） | **不装配** CORS 中间件：任何跨域请求都拿不到 `Access-Control-Allow-*` 头，浏览器侧明确拒绝；同源/无 Origin 请求不受影响 |
| 显式白名单 | 按列表渲染 `Access-Control-Allow-Origin`；未命中 Origin 由 `hertz-contrib/cors` 拒绝（403）；预检（OPTIONS）与实际请求同一份策略 |
| 含 `*` | 放行任意 Origin（等价开放 CORS）；`SERVER_MODE=release` 启动时显式告警 |

生产模式（release）对「空白单」与「通配 `*`」都会在启动日志打显式告警——不再存在
「设了配置以为收紧了跨域、实际静默通配」的误导性缺省。装配逻辑与告警在
`middleware.NewCORS`，接线在 `cmd/server/bootstrap/bootstrap.go`；测试见
`middleware/cors_test.go`（允许域 / 拒绝域 / 无 Origin 头 / 缺省关闭逐字节一致）。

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
