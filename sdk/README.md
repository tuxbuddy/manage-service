# TuxBuddy Manage SDK

用于发布前检查主机，以及查询资产、仓库和已有命令的执行状态。SDK v0.1.0 对应 Manage Service v0.6.0 和主机快照 schema 1。Go 1.26 起可用。

| 调用场景 | 入口 | 需要的服务账号 |
|---|---|---|
| Fuxi Engine 读取交付清单 | `rpc.NewClient` 配合 `fuxi.NewGate` | 按项目签发 `agents:observe` |
| 其他 Go 服务检查指定主机 | `tuxbuddy.Preflight` | `agents:observe` |
| 外部流水线、Python、Shell | `tuxbuddy-preflight` 或 HTTPS | `agents:observe` |
| 资产分页、软件仓库和命令状态查询 | `GetAgent`、`ListAgents`、`GetRepository`、`ListRepositoryTasks`、`GetCommandAction` | 单独的通用 `read` 账号 |

**预检通过表示主机在取样时符合准入和心跳条件。** 镜像摘要、主机部署回执、应用探针和 Kubernetes 就绪状态仍由交付系统分别核验。SDK 没有命令下发、重跑、部署或签发密钥的接口。

## 1. 配置服务与凭据

先升级服务端。服务间调用走 Kitex，服务端设置 `RPC_ENABLED=true` 和 `RPC_PORT=9090`。使用注册中心时启用 `NNS_ENABLED=true`，核对 `NNS_SERVER_ADDR`、`NNS_NAMESPACE` 和 `NNS_GROUP`，等待 `manage-service-rpc` 完成注册。HTTP 服务名是 `manage-service`，两者端口和注册名各自独立。TTHeader 本身不加密，只在受信任的内网、加密服务网格或安全隧道中传输服务凭据。

由人类超级管理员通过 `POST /api/v1/service-accounts` 为每个调用方、环境和项目创建独立账号。例如给开发环境的项目 7 签发一周的主机预检权限。

```json
{
  "name": "fuxi-dev-hosts-7",
  "project_id": 7,
  "scopes": ["agents:observe"],
  "ttl_hours": 168
}
```

把响应中的 `data.key` 直接存入密钥管理系统。明文仅在创建和轮换时返回。服务凭据通过 HTTP 的 `X-API-Key` 或 RPC 的单跳 `x-api-key` 发送。不要给 SDK 传用户 JWT、浏览器 Cookie 或 Agent 注册令牌。

- `agents:observe` 只能单独签发，必须绑定已有项目。仅支持 `ObserveAgents` 及其 HTTPS 对应接口。项目不匹配返回拒绝，项目外的主机与不存在的主机都显示为 `missing`。
- 旧版 `read` 具备更广的查询范围。旧接口的服务账号 `project_id` 不提供通用的项目隔离。SDK 校验返回记录的归属，无法替代服务端授权。只需主机预检的系统应使用上面的专用凭据。
- 推荐以文件挂载密钥，直接挂载 Secret 卷，避免 `subPath` 固定旧内容。`APIKeyFile` 每次请求重读，读取错误时停止调用。`POST /api/v1/service-accounts/{id}/rotate` 会立即使旧密钥失效。需要平滑切换时先创建同权限的新账号，更新挂载并验证，再用 `POST /api/v1/service-accounts/{id}/revoke` 吊销旧账号。

## 2. Fuxi Engine 通过 Kitex 接入

```bash
go get github.com/tuxbuddy/manage-service/sdk/rpc@v0.1.0
```

在启动阶段复用服务已有的 NNS 客户端。给 `NewHostGate` 传 `common.NNSClient().ServiceClient()`，并在调用前检查 NNS 已初始化。环境名、项目和密钥路径来自受信任的运行配置。

```go
package delivery

import (
    "context"
    "io"
    "time"

    nns "github.com/oekit/nns/client"
    tuxbuddy "github.com/tuxbuddy/manage-service/sdk"
    "github.com/tuxbuddy/manage-service/sdk/fuxi"
    "github.com/tuxbuddy/manage-service/sdk/rpc"
)

func NewHostGate(sc *nns.ServiceClient, env string, projectID int64, keyFile string) (*fuxi.Gate, error) {
    c, err := rpc.NewClient(
        rpc.WithNNS(sc),
        rpc.WithAPIKeySource(tuxbuddy.APIKeyFile(keyFile)),
        rpc.WithRPCTimeout(4*time.Second),
    )
    if err != nil {
        return nil, err
    }
    return fuxi.NewGate(c, env, projectID)
}

func CheckWorker(ctx context.Context, gate *fuxi.Gate, spec io.Reader) (tuxbuddy.Report, error) {
    ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
    defer cancel()
    return gate.Check(ctx, spec, "worker")
}
```

`spec` 是 [Fuxi v1 清单](examples/fuxi.json)。传空单元名时合并同一项目所有 `vm` 和 `baremetal` 目标，同一台主机上的多个服务只取样一次。多项目清单按单元选择并使用对应项目的 Gate。只选中 Kubernetes 单元、未知单元、环境不符或项目不符时，在读取凭据和请求服务前停止。Fuxi 自己的计划校验、依赖排序和部署验证仍需照常执行。

客户端可并发复用，NNS 生命周期由宿主管理。无注册中心的受信环境可把 `WithNNS` 换为 `rpc.WithAddress("127.0.0.1:9090")`，只接受明确的数字 IP 和端口。两种选项互斥。SDK 不在发现失败时切换 HTTP，也不会回退到全量资产查询。NNS 自身的静态地址和缓存策略由调用方配置。

## 3. 其他服务检查主机

Go 服务可以直接传入 `*rpc.Client`。外部工具可用 `tuxbuddy.NewClient("https://manage.example.org", tuxbuddy.WithAPIKeySource(tuxbuddy.APIKeyFile(keyFile)))`，HTTPS 和命令行的编译依赖仅含标准库。

```go
package delivery

import (
    "context"
    "time"

    tuxbuddy "github.com/tuxbuddy/manage-service/sdk"
)

func CheckTargets(ctx context.Context, c tuxbuddy.Observer) (tuxbuddy.Report, error) {
    ctx = tuxbuddy.WithRequestID(ctx, "release-42")
    report, err := tuxbuddy.Preflight(ctx, c, tuxbuddy.Plan{
        ProjectID: 7,
        Targets: []tuxbuddy.Target{
            {AgentID: 41, ClusterID: 2, AgentUUID: "node-a", Arch: "amd64"},
            {AgentID: 42, ClusterID: 2, AgentUUID: "node-b", Arch: "arm64"},
        },
    })
    if err != nil {
        return report, err
    }
    if !report.ReadyAt(time.Now()) {
        return report, tuxbuddy.ErrNotReady
    }
    return report, nil
}
```

每次检查一个项目中的 1 至 100 个不同的正整数 ID。需要时绑定集群、Agent UUID 和架构。支持 `amd64/x86_64`、`arm64/aarch64` 等价写法。结果按输入顺序返回。

- 只有 `err == nil` 且 `report.ReadyAt(time.Now())` 才能继续。默认心跳最长 180 秒，快照最长 15 秒，`ValidUntil` 取所有约束中最早到期的 Unix 秒。排队后须再次检查时间，过期就重新取样。保持服务端和调用端时钟同步。
- `errors.Is(err, tuxbuddy.ErrNotReady)` 时查看 `report.Results`。原因可为 `missing`、`cluster_mismatch`、`identity_mismatch`、`arch_mismatch`、`blocked`、`not_installed`、`missing_heartbeat`、`future_heartbeat`、`stale_heartbeat` 或 `offline`。
- 传输错误、未来或过期快照、重复行、额外行、项目不符和未知 schema 一律不返回可放行的部分结果。不要把缓存中的成功报告当作服务不可用时的替代依据。

## 4. 流水线和其他语言

从 [SDK Release](https://github.com/tuxbuddy/manage-service/releases/tag/sdk%2Fv0.1.0) 下载对应平台的程序并核对 `checksums.txt`，也可用 Go 安装。示例路径相对本目录。

```bash
go install github.com/tuxbuddy/manage-service/sdk/cmd/tuxbuddy-preflight@v0.1.0
export TUXBUDDY_URL=https://manage.example.org
export TUXBUDDY_API_KEY_FILE=/run/secrets/manage/key
tuxbuddy-preflight -project 7 -agents 41,42
tuxbuddy-preflight -plan examples/hosts.json
export FUXI_TARGET_ENV=dev
tuxbuddy-preflight -fuxi examples/fuxi.json -unit worker
```

`-plan -` 和 `-fuxi -` 可从标准输入读取一份 JSON。文件限制为 1 MiB，拒绝重复字段、未知字段和多份文档。服务地址和凭据只能从运行环境配置。密钥文件、`TUXBUDDY_API_KEY`、兼容变量 `TUXBUDDY_TOKEN` 三选一。后两项仅接受 `msk_` 服务密钥。默认使用系统信任库。使用私有 CA 时，设置 `TUXBUDDY_CA_FILE=/run/secrets/manage/ca.pem`（Go 客户端用 `tuxbuddy.WithCAFile(path)`）。该客户端只信任文件中的证书，仍校验服务端主机名和有效期。PEM 文件最多 1 MiB，变更后重建客户端。该选项和 `WithHTTPClient` 互斥。仅本机端口转发可显式加 `-loopback-http` 并使用数字回环地址。

| 退出码 | 含义 | 调用方处理 |
|---|---|---|
| 0 | 选中的主机全部通过 | 检查 `kind=host_preflight`、`ready=true` 和 `valid_until` 后继续 |
| 2 | 至少一台主机未通过 | 读取 `results[].reason`，停止发布 |
| 1 | 清单、鉴权、网络或协议错误 | 读取 `error` 和可选的 `trace_id`，停止发布 |

标准输出是单个 JSON 对象，`-help`、`-version` 除外。Fuxi 模式包含 `host_units`，混合清单还会列出 `skipped_kubernetes` 数量。退出码 0 仅覆盖所选主机。下面是 Python 调用方式。

```python
import json
import subprocess
import time

def hosts_ready(spec_path, unit):
    run = subprocess.run(
        ["tuxbuddy-preflight", "-fuxi", str(spec_path), "-unit", unit],
        capture_output=True, timeout=10, check=False,
    )
    data = json.loads(run.stdout)
    return (
        run.returncode == 0
        and data.get("schema_version") == 1
        and data.get("kind") == "host_preflight"
        and data.get("ready") is True
        and data["checked_at"] <= int(time.time()) <= data["valid_until"]
    )
```

命令执行失败、超时或 JSON 解析异常应让流水线失败。需要直接对接 HTTPS 的客户端可用 `GET /api/v1/agent-observations?project_id=7&agent_ids=41,42`，检查 HTTP 200、业务码 0、`data.schema_version`、`project_id`、`observed_at` 和完整的 `items`。缺失 ID 必须判阻断。发布附件还包含 OpenAPI 和 Thrift 契约。

## 5. 通用只读接口和失败处理

| 能力 | Go 调用 | 约束 |
|---|---|---|
| 节点详情 | `c.GetAgent(ctx, projectID, agentID)` | 校验项目和主机 |
| 资产分页 | `c.ListAgents(ctx, tuxbuddy.AgentQuery{ProjectID: 7, OnlineOnly: true})` | 默认每页 20 条，最多 100 条 |
| 遍历资产 | `tuxbuddy.WalkAgents(ctx, c, query, visit)` | 按 ID 降序，发现总数变化或跨页重复时停止，回调可能已处理前几页 |
| 仓库 | `c.GetRepository(ctx, projectID, repositoryID)` | 返回包数、发布版本和最近成功任务时间 |
| 仓库任务 | `c.ListRepositoryTasks(ctx, tuxbuddy.TaskQuery{ProjectID: 7, RepositoryID: 3, TaskType: "repository_sync"})` | 分页前按任务类型过滤 |
| 命令记录 | `c.GetCommandAction(ctx, projectID, actionID)` | 只取元数据，省去参数、命令行和输出 |
| 等待已有执行 | `tuxbuddy.WaitCommandAction(ctx, c, ref, time.Second)` | `ActionRef` 要求项目、执行、主机、命令四个 ID，可另绑批次 |

轮询默认间隔 1 秒，最小 100 毫秒。调用方未设截止时间时，等待上限为 2 分钟。`failed` 和 `timeout` 返回 `ErrActionFailed`，`unknown` 立即返回 `ErrOutcomeUnknown`，可能已产生副作用，必须人工或通过独立回执确认。旧下发接口的 `idempotency_key` 当前不保证去重。

用 `errors.Is` 区分 `ErrCredential`、`ErrUnauthorized`、`ErrForbidden`、`ErrInvalidArgument`、`ErrNotFound`、`ErrRateLimited`、`ErrUnavailable`、`ErrInvalidResponse`、`ErrListChanged` 和上下文取消或超时。用 `errors.As` 提取 `*tuxbuddy.Error` 中的操作名、HTTP 状态、业务码、关联 ID 和重试提示。日志只记录必要的元数据。

单次调用默认总预算 6 秒。HTTPS 不跟随重定向，响应最多 2 MiB，默认只发一次。`WithMaxAttempts(2)` 或 `WithMaxAttempts(3)` 仅对 429、502、503、504 生效并尊重 `Retry-After`。CLI 总计最多两次。RPC 不自动重试。`WithRequestID` 支持 1 至 64 位 ASCII 字母、数字和连字符。

## 6. 升级与验证

模块路径固定为 `github.com/tuxbuddy/manage-service/sdk`。仓库标签是 `sdk/v0.1.0`，Go 版本选择器是 `@v0.1.0`。保留旧 `rpcx` 客户端供现有使用方迁移。先升级服务端，再切换调用方。回滚到 v0.5.0 时需要一并停用新预检入口，旧服务缺少快照方法。

在 SDK 目录运行 `go test -race ./...`。在完整服务仓库根目录运行 `make test-sdk`，另行验证生成代码一致性、真实 Hertz 与 Kitex 调用、独立进程、权限、换钥和吊销。
