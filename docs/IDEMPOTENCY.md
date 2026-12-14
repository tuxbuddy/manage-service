# 业务写接口幂等键（issue #29）

平台侧按批次下发命令/任务时会因网络重试重复调用；本机制让**带幂等键的重复请求
返回首次结果、不产生新副作用**，无键请求保持旧行为（零破坏）。

## 适用端点

由 `internal/transport/http/middleware/idempotency.go` 的 `idempotentEndpoints`
登记表控制（method + 路由模板），当前覆盖 issue 点名的三类副作用面：

| 端点 | 说明 |
|---|---|
| `POST /api/v1/projects/:project_id/commands/:command_id/run` | 命令下发 |
| `POST /api/v1/projects/:project_id/ops-tasks` | 运维任务创建 |
| `POST /api/v1/ops-tasks/:task_id/retry` | 运维任务重试 |
| `POST /api/v1/repositories/:repository_id/tasks/:task_id/retry` | 仓库任务重试 |
| `POST /api/v1/repositories/:repository_id/tasks/:task_id/cancel` | 仓库任务取消 |

新增保护端点只需在表中追加一行。

## 客户端用法

请求头 `Idempotency-Key: <key>`（≤128 字符）；或请求体 JSON 字段
`"idempotency_key"`（头缺省时的兜底）。

```http
POST /api/v1/projects/3/commands/9/run
Idempotency-Key: batch-2026-12-13-0001
Content-Type: application/json

{"agent_ids":[1,2]}
```

**键的粒度建议**：一次「逻辑操作」一个键（如同一批次的同一条命令下发）。
换请求体/换资源请换键——同键不同请求会被判 409。

## 语义矩阵

| 场景 | 行为 |
|---|---|
| 无键 | 旧行为，每次执行（legacy 路径，判据 no-key） |
| 同键 + 同请求指纹 + 首次已完成 | **逐字节回放首次响应**，附 `Idempotency-Replayed: true` 头，不产生新副作用 |
| 同键 + 不同请求指纹 | `409 conflict`——键被复用于另一个请求，调用方错误，不静默执行 |
| 同键 + 首次在途（并发） | 轮询等待（≤2s）首次完成后回放；超时 `409`，提示稍后重试——**并发同键只执行一次** |
| 首次进程崩溃（in-progress 租约 5min 过期） | 下一次同键请求 CAS 接管，重新执行（crash-recovery） |
| 首次响应 5xx | 释放占位（不固化快照），同键可立即重试——瞬时故障不烧掉键 |
| 首次响应 2xx/4xx | 快照入库，按保留期回放（4xx 也是确定性结果，回放保证形态一致） |
| 保留期过期（缺省 24h，`IDEMPOTENCY_RETENTION_HOURS`） | 同键视为新请求（TTL 过期语义），过期行由后台清理删除 |

## 作用域与存储

作用域 = **项目 + 操作者 + 端点（路由模板）+ 键**，唯一索引
`uk_idem_scope (project_id, operator_id, endpoint, idem_key)` 落在
`idempotency_records` 表（`internal/repo/db/model/idempotency.go`）：

- 并发去重靠**唯一索引原子插入**（`dao.Begin`），不是查后写——只有一个请求
  拿到 `claimed=true` 执行权；
- `request_hash` = sha256(method + 具体路径 + 请求体)，同键不同请求判冲突；
- `status`：`in-progress`（占位，带租约）→ `completed`（响应快照：状态码 +
  Content-Type + 原始字节）。

## 时序（命中回放）

```text
client                middleware                     storage
  |--Idempotency-Key-->|                                |
  |                    |--Begin(atomic insert)--------->|  claimed=true
  |                    |--handler 执行----------------->|  (副作用)
  |                    |--Complete(响应快照)----------->|  status=completed
  |<--首次响应----------|                                |
  |                    |                                |
  |--同键重试---------->|                                |
  |                    |--Begin(duplicate → completed)->|  claimed=false
  |<--逐字节回放+Replayed 头--|                          |  (无副作用)
```

## 配置

| 环境变量 | 缺省 | 说明 |
|---|---|---|
| `IDEMPOTENCY_RETENTION_HOURS` | 24 | 完成记录保留小时数，过期后同键视为新请求 |

## 测试

`internal/transport/http/middleware/idempotency_test.go` 覆盖：回放逐字节一致、
不同请求体 409、无键 legacy、请求体键兜底、崩溃接管、TTL 清理、并发同键只执行
一次（8 goroutine）、未登记端点旁路、指纹覆盖路径。
