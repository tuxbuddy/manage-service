# internal/transport/rpcserver/ - 对内 RPC 服务面装配

本目录负责**把 Kitex RPC 服务跑起来**，并接管其与 NNS 的注册发现生命周期。
RPC 处理器实现见 `internal/transport/rpc/`。

## 职责

- 构造 Kitex server（端口来自配置，缺省 9090）；
- 装配服务中间件：trace_id 恢复（issue #36）+ **服务身份校验**（`auth.go`，issue #19 判据 4）；
- 构造 NNS 客户端（Nacos provider，`oekit/nns` + `oekit/nns/nacos`）；
- 注册 / 反注册（就绪门之后注册；关停时先反注册）；
- 关闭 NNS 客户端（kitex server 的关闭由 `oekit/kitex.RunServer` 托管）。

## 口径

| 项 | 值 |
|---|---|
| 端口 | RPC 9090（HTTP 另口） |
| 发现名 | `manage-service-rpc`（与 HTTP 发现名 `manage-service` 分离） |
| 注册名 | `RegisterAs` 显式注册（RPC 与 HTTP 双端口双发现名，`bootstrap/nacos` 的 `WithNNS` 只覆盖单端口） |
| 注册时机 | **就绪门之后**（RPC 端口探活可建连才进注册中心） |
| 关停序 | 反注册 → 关闭 server → 关闭 NNS 客户端 |
| 静态实例 | `WithStaticFallback`（注册中心优先、静态兜底） |
| 服务身份 | metadata `x-api-key` → #17 服务账号库（与 HTTP 面同一 `Auth` 实例）；缺省拒绝，`Ping` 豁免，人类 JWT 显式拒绝（详见 `internal/transport/rpcserver/auth.go`） |

## 生命周期

启动与关闭由 `cmd/server/bootstrap/bootstrap.go` 托管：

```
// 启动：交给 oekit/kitex.RunServer（自动挂 app 资源 + 就绪门 + 探活）
oekitkitex.RunServer(app, "kitex-rpc", rpcSrv.Server(),
    oekitkitex.WithOnReady(func(ctx context.Context) {
        // 就绪门之后再注册进 NNS
        _ = rpcSrv.Register(ctx)
    }))
```

## 配置

| 环境变量 | 缺省 | 说明 |
|---|---|---|
| `RPC_ENABLED` | false | 是否启用 RPC 服务面 |
| `RPC_HOST` | 0.0.0.0 | 监听地址 |
| `RPC_PORT` | 9090 | 监听端口 |
| `RPC_TIMEOUT` | 0 | 读写超时（0 = 不限制） |
| `NNS_ENABLED` | false | 是否启用 NNS |
| `NNS_MOCK_MODE` | false | 本地开发：零 Nacos 依赖 |
| `NNS_NAMESPACE` | 空 | 命名空间（按环境隔离） |
| `NNS_GROUP` | 空 | 分组 |
| `NNS_SERVER_ADDR` | 空 | Nacos 地址（host:port） |
| `NNS_DEP_SERVICES` | 空 | 依赖服务名列表（CSV） |
| `NNS_STATIC_INSTANCES` | 空 | 静态实例兜底（`svc=ip:port,ip:port;svc2=ip:port`） |

完整形态见 `configs/config.yaml.example` 的 `rpc:` / `nns:` 两段。
