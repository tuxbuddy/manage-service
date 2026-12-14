# rpcx/ - 对内 RPC 客户端适配

本包是**调用方**接入 manage-service 对内 RPC 的入口（平台纪律：被调服务提供客户端包）。

## 快速使用

```go
import "github.com/tuxbuddy/manage-service/rpcx"

opts := []rpcx.Option{rpcx.WithFallbackAddr("manage-service:9090")}
if sc := nnsClient; sc != nil {
    opts = append(opts, rpcx.WithNNS(sc))
}
cli, err := rpcx.NewClient(opts...)
```

## 导出面

| 符号 | 说明 |
|---|---|
| `DiscoveryName` | NNS 发现名（`manage-service-rpc`） |
| `DefaultFallbackAddr` | 无 NNS 时的静态回退地址（`manage-service:9090`） |
| `WithNNS` | 启用 NNS 服务发现（优先于静态回退） |
| `WithFallbackAddr` | 设置静态回退地址 |
| `WithRPCTimeout` | 覆盖 RPC 超时（缺省 60s） |
| `WithTraceMiddleware` | 启用 trace_id 跨 Kitex 边界透传 |
| `NewClient` | 构造客户端 |

## 发现链

NNS 开启时经 `oekit/kitex/nns/kitex` 的 resolver 按发现名取实例，
降级链为：**静态 → mock → 缓存 → discoverer(singleflight) → 降级缓存**。
未开启 NNS 时回退静态地址（`WithHostPorts`）。

## 两个易踩的点

### 1. 零权重归一

NNS Endpoint 模型没有权重字段，发现实例与未设权重的静态实例 weight 恒为 0，
而 kitex 的 WRR 负载均衡**会丢弃零权重实例**（表现 `ErrNoMoreInstance`）。
故 resolver 出口统一把 weight<=0 的实例归一到 `DefaultWeight`。

### 2. trace_id 跨 Kitex 边界

oekit hmw 产出的 trace_id 只在 HTTP 进程内有效，kitexotel suite 只传 OTel 头，
不传 X-Trace-Id —— 主链路 trace_id 会断在第一跳 RPC。
故用 TTHeader 持久 metainfo（键 `x-trace-id`）把 trace_id 带过 Kitex 边界，
两端做 OTel span 双源兜底（`ClientTraceMiddleware` / `ServerTraceMiddleware`）。

## 为什么不用平台共享库 fuxi_rpcx

该库在私有仓 `git.enjoye.top/enjoydream/fuxi_rpcx`，而本仓是**公开仓**：
引入私有依赖会让干净环境的 CI 拉不到（goproxy.cn 也供不出私有模块）。
故通用逻辑在此以公开 oekit 件自建，语义与平台对齐。
