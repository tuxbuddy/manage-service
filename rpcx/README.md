# rpcx/ - 对内 RPC 客户端适配

已有服务可继续使用本包。新服务建议使用[独立 SDK](../sdk/README.md)，单独锁定依赖版本。Fuxi 预检使用单项目 `agents:observe` 账号，客户端会校验所有目标并限制报告有效期。保留本包的旧式错误和回退行为，迁移时请明确选择 NNS 或固定地址。

## 快速使用

```go
import "github.com/tuxbuddy/manage-service/rpcx"

opts := []rpcx.Option{
    rpcx.WithFallbackAddr("manage-service:9090"),
    rpcx.WithAPIKey(os.Getenv("MANAGE_API_KEY")), // 服务账号密钥（msk_...，issue #19）
}
if sc := nnsClient; sc != nil {
    opts = append(opts, rpcx.WithNNS(sc))
}
cli, err := rpcx.NewClient(opts...)
```

## 导出面

| 符号 | 说明 |
|---|---|
| `DiscoveryName` | NNS 发现名（`manage-service-rpc`） |
| `DefaultFallbackAddr` | 静态回退地址（`manage-service:9090`） |
| `WithNNS` | 启用 NNS 服务发现（优先于静态回退） |
| `WithFallbackAddr` | 设置静态回退地址（发现空/错时兜底） |
| `WithRPCTimeout` | 覆盖 RPC 超时（缺省 60s） |
| `WithTraceMiddleware` | 显式表意 trace 透传（**缺省已开启**，见下） |
| `WithAPIKey` | 携带服务账号密钥（`msk_...`）调用，注入 `x-api-key` metadata（见下） |
| `APIKeyMetaKey` | 服务账号密钥的 metadata 键（`x-api-key`，与服务端单源） |
| `NewClient` | 构造客户端 |

## 发现梯子

自上而下逐级降级、命中即止：

1. **NNS 发现**（配了 `WithNNS` 时）：经 `oekit/kitex/nns/kitex` 的 resolver
   按发现名取实例，NNS 内部再走 **静态 → mock → 缓存 → discoverer(singleflight)
   → 降级缓存**；
2. **静态回退**（NNS 结果为空或报错、且配了 `WithFallbackAddr` 时）：
   `fallbackResolver` 兜底到配置地址直连；
3. **静态直连**（没配 NNS 时）：直接按 `WithFallbackAddr` 拨号（`WithHostPorts`）。

未配 NNS 也未配回退地址时 `NewOptions` 直接判错（构造期 fail-fast）。

连接复用：`NewClient` 返回的 kitex 客户端持有连接池，**每个进程每个依赖
只应构造一次并长期复用**——每请求新建会打爆对端连接数。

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
**透传缺省开启**（`NewOptions` 的 `Trace` 默认 true）——平台消费方的接线
只传 `WithFallbackAddr`/`WithNNS`，不传 trace 选项也要能带上 trace；
`WithTraceMiddleware` 保留仅为显式表意。服务端恢复中间件由
`internal/transport/rpcserver` 装配。

## 服务身份：x-api-key metadata

服务间调用纪律（issue #19 判据 4）：调用链必须携带服务身份，**不复用人类 JWT**。
`WithAPIKey` 把 #17 的服务账号密钥（`msk_...`，HTTP 控制面签发）逐调用写进
TTHeader 持久 metainfo（键 `x-api-key`，与 HTTP 面 `X-API-Key` 同口径）；
被调服务的 rpcserver 中间件按同一服务账号库校验（吊销/过期即时生效、scope
比对），缺凭据的业务方法一律拒绝（探活 `Ping` 豁免）。
密钥未设置时不注入 metadata——服务端按缺省拒绝，不会静默放行。

## 为什么不用平台共享库 fuxi_rpcx

该库在私有仓 `git.enjoye.top/enjoydream/fuxi_rpcx`，而本仓是**公开仓**：
引入私有依赖会让干净环境的 CI 拉不到（goproxy.cn 也供不出私有模块）。
故通用逻辑在此以公开 oekit 件自建，语义与平台对齐。
