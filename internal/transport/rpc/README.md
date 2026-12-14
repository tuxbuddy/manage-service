# internal/transport/rpc/ - 对内 RPC 协议适配

本目录存放 Kitex RPC 服务端的实现代码（契约 `idl/manage_rpc.thrift`）。

服务间调用纪律：**服务间一律 Kitex（本目录），对外一律 Hertz**（`internal/transport/http`）。
两套传输**共用同一批领域服务实例**（`internal/app/services`），领域逻辑不重复实现。

## 目录结构

```
rpc/
├── handler.go        # Handler：实现 manageapi.ManageService 接口
├── convert.go        # 领域视图 → RPC 视图的转换
├── meta.go           # 服务名 / 版本（探活回显用）
├── handler_test.go   # 入参校验与错误码
└── convert_test.go   # 转换语义（零值不伪造等）
```

## 与生成代码的关系

| 目录 | 内容 | 修改 |
|------|------|------|
| `kitex_gen/manageapi/` | Kitex 生成的 model / client / server | **禁止修改** |
| `internal/transport/rpc/` | 服务实现代码（本目录） | 手写 |

## 职责

- 实现 Kitex 生成的服务接口（`manageapi.ManageService`）；
- 调用 `internal/app/services` 里的既有领域服务（与 HTTP 面同实例）；
- 领域视图 → RPC 视图的转换；
- 业务错误统一走 `internal/pkg/errors` 的 BizError（与 HTTP 面同一套错误出口）。

## 依赖规则

- **可以依赖**：`internal/app/`、`internal/pkg/`、`internal/conf/`、`kitex_gen/`；
- **不应直接依赖**：`internal/repo/db/dao`（数据访问经领域服务，不在传输层直查）。

## 服务面装配

端口监听、生命周期与 NNS 注册见 `internal/transport/rpcserver/`；
客户端适配见仓根 `rpcx/`。

## 鉴权模型

服务身份由 `internal/transport/rpcserver/auth.go` 的服务中间件校验（issue #19 判据 4）：

- **凭据**：RPC metadata 键 `x-api-key` 携带 #17 服务账号密钥（`msk_...`），
  与 HTTP 面 `X-API-Key` 同一 store、同一常量时间比对、同一拒绝文案
  （invalid / revoked / expired）；
- **人类 JWT 不收**：metadata 带 `authorization`（Bearer JWT）而无服务账号
  密钥时返回指明「RPC 面不收人类 JWT」的 401——不复用人类 JWT；
- **缺省拒绝**：未携带密钥的业务方法一律 401（文案指路 metadata 键）；
  探活 `Ping` 豁免（探针不带凭据，与 HTTP 面健康检查 skip 同口径）。
  与 agent 接入面「共享令牌未配置 = 开放模式」不同：服务账号面在 HTTP 上
  本就没有开放模式，RPC 沿用同一约定——先经 HTTP 控制面签发，再带密钥调 RPC；
- **scope**：`RunCommand` = write、其余业务方法 = read，比对走
  `authsvc.ScopeAllows`（与 HTTP 端点风险同口径）；
- **审计主体**：校验通过后装载合成主体 `svc:<name>`（+ TokenMeta
  `src=api-key` / `jti=密钥前缀`）入 ctx；handler 从 ctx 取主体作审计
  operator（与 HTTP 面 `UserFrom` 同口径），无主体的直接调用路径才回落
  请求的 operator 字段（为空记 `rpc-service`）。

对账测试见 `internal/transport/rpcserver/parity_test.go`（同一密钥两面都收、
吊销两面同拒、节点查询结果逐字段等价）。
