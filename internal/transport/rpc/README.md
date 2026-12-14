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

RPC 面为**内网信任模型**（k8s cluster 网络 + NetworkPolicy 边界），不做 HTTP 头鉴权；
调用方即视为服务主体。审计 operator 由请求字段显式携带 —— `RunCommand` 的 operator 字段**必填**。
