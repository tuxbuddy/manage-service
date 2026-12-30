# OpenAPI 机读契约（issue #16）

对外发布的 OpenAPI 3.0.3 契约，供平台消费方（fuxi CI/CD、发布治理等）做
**契约对账**：路由或请求/响应结构变更而契约未重新生成 ⇒ CI 判红。

## 文件与端点

| 产物 / 端点 | 说明 |
|---|---|
| [`openapi.json`](openapi.json) | 入库契约（单一发布产物，随仓库 tag 版本化） |
| `GET /api/v1/openapi.json` | 契约原文直出（公开，无需凭据；与入库文件逐字节一致） |
| `GET /api/v1/openapi/docs` | 自包含文档页（无 CDN、离线可开，按 tag 过滤端点） |

契约带版本：`info.version` 为契约版本（当前 1.0.0）；服务运行时版本见
`GET /version`（构建期注入）。消费方按**仓库 tag** 拉取 `docs/openapi.json`
pin 契约版本。

OpenAPI 3.0 的标准方法列表没有 `CONNECT`。代理路由用 `x-connect`
保留对应操作的完整信息。需要与 [路由清单](routes.json) 对账时，把这个扩展
映射回 `CONNECT`。生成标准客户端时可忽略该扩展。契约中的错误响应引用
`components.schemas.Error`，必含整数 `code` 和字符串 `message`。
`data` 可以省略、为 null 或包含业务数据，`trace_id` 为可选字符串。

## 主机批次回执

只有 `replay_protected=true` 的常规主机上报才经过回执核对。以同一 Agent、同一存储目标和同一批次顺序重试时，检查 `accepted = inserted + deduplicated`。近期 16 批还支持追加新样本，更早的回执只匹配完整批次。首次提交后最多有效 24 小时，容量不足时可能提前淘汰。

超级管理员读取采集状态的 `host_replay` 时，`archive_hits_total` 是本副本匹配早期整批回执的批数，包含在 `replayed_batches_total` 中。`archive_buckets` 和 `archive_per_bucket` 表示每个节点的分组数和每组容量。`archive_evictions_total` 为本副本提前淘汰的回执数。旧副本缺少这些字段时只按其声明的近期窗口处理。

重放不会补建过去缺失的回执。SQL 样本与两类回执一起提交。ClickHouse 与关系库分开提交，结果不明时需要独立核对两边的记录。

## 诊断时按 IP 定位实例

普通查询 `GET /api/v1/instances/quick-search?keyword=192.0.2.7` 沿用模糊检索和 20 行上限。按 IP 取证或创建任务时请带 `exact_ip=true`，传一个 IPv4 或 IPv6 地址。系统先限定账号可见的项目，再按地址匹配，IPv4 映射和等价 IPv6 写法视为同址。

| `data` 中的字段 | 客户端操作 |
|---|---|
| `exact_ip=true`、`ambiguous=false` 且有 `match` | 核对 `match.id`、`project_id` 和 `ip` 后使用。项目和实例编号必须大于零。另有 `hostname` 供显示 |
| `exact_ip=true`、`ambiguous=false` 且无 `match` | 未找到可见目标，停止 |
| `exact_ip=true`、`ambiguous=true` | 存在多个目标，停止并核对实例编号。响应不包含候选实例 |
| 仅 `list` | 普通搜索或尚不支持此选项的版本。不能直接选取首项 |

`exact_ip` 仅接受 `true` 或 `false`，指定时两个查询参数各传一次。保持原有用户认证和项目权限。检查地址与派发之间可能发生归属变更，实际取数与任务仍需校验项目。

## 核对复测时保存的样本

`GET /api/v1/projects/{project_id}/verification-tasks/{task_id}/sample-comparison` 只读。先从告警的复测历史或任务详情取得 `attempt_id` 和 `evidence_id`，两个查询参数均须传入且只能出现一次。请求使用当前登录身份，返回 `Cache-Control: private, no-store`。

例如，任务 35 的第一轮已有证据时，可以请求 `GET /api/v1/projects/2/verification-tasks/35/sample-comparison?attempt_id=1&evidence_id=ev-35-1798584644440395000`。实际值以当前项目中该轮的记录为准。

| `data.comparison` 字段 | 含义 |
|---|---|
| `task_id`、`project_id`、`attempt_id`、`evidence_id`、`archived` | 本次核对对应的记录与归档状态 |
| `checked_at`、`baseline_window`、`verify_window` | 核对完成时间及原来的两个时间窗，均含起点、不含终点 |
| `metrics[].selector`、`metrics[].before`、`metrics[].after` | 按原判据顺序列出选择器和前后窗。每个窗口有 `saved`、`current` 两份摘要，以及 `changed` 和变化字段名 `fields` |
| `changed` | 任一统计摘要发生变化。统计量相同无法保证每个原始点都相同 |

只按服务端保存的选择器、节点和时间窗读取，当前轮和已归档轮次都可核对。原始证据必须包含完整的两个时间窗。若任一侧没有样本，变化列表仅比较数量，不能把空窗里的数值占位当作实测零值。摘要不提供逐样本写入时间，也不计算新判定。原记录中的缺测或旧口径提示继续有效。

缺参数、参数重复或轮次格式无效返回 400。无权限、项目不匹配、节点变化、证据编号过时或查询失败都不会返回部分结果。收到 409 时刷新原记录，核对轮次与证据编号。旧版缺少此端点时仍可查看保存的证据。该接口不新增表或字段。

## 外部主机预检

`GET /api/v1/agent-observations?project_id=7&agent_ids=41,42` 使用 `serviceAccountAuth`（请求头 `X-API-Key`）。`agents:observe` 账号只能查询签发时绑定的一个项目。一次查询 1 至 100 个不重复的正整数 ID。缺失与项目外记录不会出现在 `data.items` 中，调用方必须逐一核对请求的 ID 和快照时效。返回 `Cache-Control: private, no-store`。

[SDK 接入指南](../sdk/README.md) 包含服务账号、心跳和快照有效期、Fuxi 清单和命令行说明。服务间使用 [Kitex 契约](../idl/manage_rpc.thrift) 的 `ObserveAgents`。OpenAPI 的 `x-project-scope` 由鉴权中间件的操作表生成。每个项目服务账号绑定一个已存在的项目和一种权限。普通用户沿用用户身份和项目成员校验。

| 权限 | GET 路径 | 范围 |
|---|---|---|
| `agents:observe` | `/api/v1/agent-observations` | 指定项目和主机 ID 的快照 |
| `agents:read` | `/api/v1/agents`、`/api/v1/agents/{agent_id}`、`/api/v1/projects`、`/api/v1/projects/{project_id}/clusters` | 单个项目的资产与最小目录。列表的 `project_id` 和 `cluster_id` 在计数和分页前生效，响应回显已应用的 `cluster_id` |
| `repositories:read` | `/api/v1/repositories/{repository_id}` 及 `/tasks` 子路径 | 仓库发布元数据和任务状态，省略内部路径与任务摘要 |
| `commands:status` | `/api/v1/command-actions/{action_id}?metadata_only=true` | 仅状态元数据，缺少该选项时拒绝访问 |

项目权限不能组合，无法调用变更接口。旧 `read`、`write`、`admin` 仍为通用服务权限，迁移时要重新签发项目密钥。

服务账号与人的成员记录分开判定。通用 `read`、`write` 凭据不具备项目成员身份，项目目录返回空页，无法以个人身份查看值班记录、复测与投递回执。需要读取项目主机清单时使用绑定该项目的 `agents:read`。通用 `admin` 可查看管理信息，仍不能替代个人认领故障。

## 生成方式（无第二份手抄件）

- **路径/方法/鉴权/风险/tag**：与 [`routes.json`](routes.json) 同源——
  `routeinv.Collect()` 从真实 Hertz 路由树采集（覆盖 IDL 生成、parity 手写、
  仓库文件镜像与框架探针的全部路由）；
- **请求/响应结构**：`golang.org/x/tools/go/packages` 加载
  `internal/transport/http/parity` 与 `gen/http/handler/...` 的类型信息，
  自动展开 handler 里 `Bind` 的请求类型与 `resp.Success` / `resp.Page`
  的载荷类型（`map[string]any` 字面量按键逐个展开），named struct 沉淀为
  `components.schemas` 的 `$ref`；
- **展不开的载荷**（动态 map 等）：降级为
  `additionalProperties: true` 的通用对象，并在 `info.description` 与
  `info.x-coverage` 给出**如实的覆盖率统计**（请求体 / GET query / 响应
  data 三组计数）；每条操作带 `x-handler` 指向实现函数，便于人工查证。

## 重新生成（CI 判红时执行）

```bash
# 生成/覆盖 docs/openapi.json
go test ./internal/transport/http/openapi -run TestOpenAPISpec -update

# 等价 make 目标
make gen-openapi
```

CI 门禁 = `go test ./...`（`.github/workflows/ci.yml`），其中：

- `TestOpenAPISpec` — 重新生成并与入库文件**逐字节比对**（漂移判红）；
- `TestPublishedOpenAPI` 在 SDK 打包前检查入库契约的方法名、模型引用和错误结构。
- `TestSpecStructure` — 结构自检：清单里每条路由都必须出现在 `paths`、
  鉴权映射与 `docs/routes.json` 一致、覆盖率统计自洽；
- `TestSpecDeterministic` — 两次生成字节一致（杜绝非确定性 diff）。

注意：**先**跑 `go test ./internal/transport/http/routeinv -run TestRoutesInventory
-update` 刷新路由清单，**再**生成契约（契约依赖清单口径）。路由清单与契约
两个 `-update` 在发布前应一并执行。

## 覆盖率口径（诚实说明）

| 维度 | 含义 | 当前量级 |
|---|---|---|
| `request_body_typed` | 非 GET 操作中声明了 JSON body schema 的比例 | ~45% |
| `get_query_typed` | GET 操作中从绑定类型推导出 query 参数的比例 | ~15% |
| `response_data_typed` | 200 响应 `data` 逐字段声明（含 map 字面量按键展开）的比例 | ~75% |

未达 100% 的部分**不是错误**：这些载荷在运行期就是动态构造的（或属旧协议
兼容面），契约用通用对象 + `x-handler` 如实标注，消费方需要精确结构时按
`x-handler` 查源码/IDL。提升路径：把动态 `map[string]any` 响应收敛为具名
struct，或迁到 IDL（见 [`PARITY.md`](PARITY.md) 的 IDL 迁移缺口口径）。

## 错误信封与探针路径（issue #77）

业务接口与「路由层错误」共用同一套 JSON 信封 `{code, message, data, trace_id}`
（`trace_id` 与响应头 `X-Request-Id` 同源）：

| 场景 | HTTP | 业务码 | message |
|---|---|---|---|
| 未知路由（带凭据） | 404 | 1004 | `route not found` |
| 方法不匹配（路由存在） | 405 + `Allow` 头 | 1010 | `method not allowed` |
| 无凭据访问任意路径 | 401 | 1002 | `unauthorized`（鉴权先于路由） |

探针路径全部免凭据公开：`/ping`、`/health`（就绪，含依赖检查）、`/healthz`
（存活，同 `/ping`）、`/ready`、`/readyz`（同 `/health`）、`/live`、`/version`、
`/buildVersion`、`/metrics`。
