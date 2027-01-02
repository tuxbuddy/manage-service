# 与旧版控制面的能力对齐矩阵

- 更新日期：2026-12-25
- 对照基线：`旧系统` 的 `manager/backend` + `tms/*` 与 `旧版 agent`
- 状态标记：✅ 已原生化 / 🟡 部分或简化 / ⛔ 未实现 / 🔁 旧控制面兼容代理

> 说明：旧控制面共 167 个 tRPC 方法 + 18 个 tms/api HTTP 接口，本项目按域重写为 `/api/v1` 原生 REST。
> 历史兼容面（旧 tRPC JSON/二进制网关、旧 TCP agent 帧网关与旧库迁移工具）已于 2026-12-20 整体下线删除，
> 相关探针、描述符生成脚本一并移除；旧前端主入口早已重定向到新控制台。

## 总览

| 领域 | 旧实现 | 新实现 | 状态 |
|---|---|---|---|
| HTTP REST 契约 | 167 个旧 tRPC 方法 | `/api/v1` 原生 REST（旧 tRPC 兼容入口已于 2026-12-20 下线移除） | ✅ |
| 登录鉴权 | IdentifyAccount / 本地账号 / JWT | `/api/v1/auth/login`、`/me`，bcrypt + HS256 JWT | ✅ |
| 用户管理 | user.proto 10 RPC | 建用户/列/搜索/改密/重置/删除；超管或本人 | ✅ |
| 项目/成员 | 旧项目与角色模型 | 项目 CRUD、成员、项目角色 | ✅ |
| 菜单/权限 | ListMenus / HasPermission / allow | `/permissions/{menus,check,allow}`，覆盖式 UserPermission | ✅ |
| 操作/浏览日志 | AddBrowseLog / ListBrowseLog | `audit_logs` + 写操作中间件 + `/audit/{logs,browse}` | ✅ |
| 实例/资产 | instance.proto 31 RPC | 节点注册/心跳/封禁；手工导入/批量导入导出/删除/资产编辑；多 IP/集群映射/清单 | ✅ |
| 集群 | Create/Modify/Delete/ListClusters | `/projects/:id/clusters` CRUD | ✅ |
| 实例清单 | 包/补丁/插件/系统参数/内核 | agent 上报 + `/agents/:id/inventory|packages`；IP 映射/快速搜索/集群映射导入 | ✅ |
| 节点概览 | Overview / 业务统计 | `/projects/:id/overview`（实例/在线/物理/虚拟/集群/仓库） | ✅ |
| Agent 接入 | TCP+mTLS gateway | HTTP(S) 可选 mTLS、per-agent token、一次性注册令牌 | ✅ |
| Agent 运维 | 6 种 action + ops_task | `/projects/:id/ops-tasks`、agent 拉取/回传；upgrade/config_push/config_fetch/restart/run_artifact/package_install | ✅（agent 需 enable_ops） |
| 物料 | file-svc CAS + 分片 | `/artifacts` 上传/分片/下载/删除；agent 物料下载 | ✅ |
| 命令助手 | sysdiagnose 11 RPC + 预编译动作 | 命令库/参数/批量下发/执行记录；11 个内置命令；类型/内置命令查询 | ✅ |
| 指标 | os-monitor→Kafka→ClickHouse | HTTP agent 采集 + 通用插件数据表（字符串/数值）+ 项目查询/最新值 + 可选 ClickHouse | ✅ |
| 整机监控/项目总览 | osportrait / msg-etl | 新控制台整机多指标小图、统计卡、实例详情监控页签 | ✅ |
| 私有仓库基础 | repository.proto 73 RPC | 仓库/源 CRUD、检查、sync（gz/xz/zstd）、publish、revision、包索引、分发 | ✅ |
| 仓库调度 | sync schedules | `/sync-schedule` upsert/pause/resume + 后台调度器；`sync-async/publish-async` 非阻塞入口 | ✅ |
| 仓库任务 | 任务/目标/日志/取消/重试 | 任务日志、详情、取消、重试；同步取消上下文 | ✅ |
| 仓库 GPG | 公钥库存/策略/包签名校验 | 公钥登记/列表/删除；有 `rpmkeys` 时同步前 import 公钥并 `--checksig`，失败包隔离 | ✅ |
| 仓库上传 | 分片上传 10 RPC | 仓库包分片上传 + 元数据生成 + 发布 | ✅ |
| 仓库隔离/删除 | quarantine / delete preview/confirm | 手工隔离/解除/包删除；签名失败自动隔离 | ✅ |
| 仓库库存 | export/import/validation report | 导出 CSV/JSON + preview/confirm 对账 + validation report | ✅ |
| 仓库节点 | storage node/preflight/enrollment/allowlist/migrate | CRUD/probe/预检/注册令牌/安装源/allowlist/本地+远程迁移/远程 sync+publish/版本分发/TLS、mTLS；远程任务队列（claim/commit/心跳/租约/取消/重试） | ✅ |
| 仓库 AI | 失败分析/反馈 | `/repositories/:id/ai-analysis` 原生分析会话 | ✅ |
| AI 聊天 | /api/v2/ai SSE | 原生 SSE + 会话/搜索/摘要/取消/模型/推荐问题/仓库分析；附件上传/下载/文本注入 | ✅ |
| Agent 插件管理 | 旧控制面未暴露 | `GET /agents/:id/plugins`、`GET /projects/:id/plugins`、`POST /agents/:id/plugins/actions`（plugin_action 运维任务） | ✅ |

## 安全默认值

- `SERVER_MODE=release` 时强制要求 `AUTH_JWT_SECRET`、`ADMIN_INITIAL_PASSWORD`（非 admin123）；
  agent 监听器必须配置 TLS。注册默认只接受一次性注册令牌（`AGENT_ONETIME_TOKEN_ONLY`，
  issue #2）：显式回退共享令牌路径时才要求配置 `AGENT_REGISTER_TOKEN`，且共享路径按
  来源 IP 限流并记录注册审计（凭据类型 / 来源 IP / 节点 UUID）。
  凭据适用场景与迁移步骤见 `docs/AGENT_REGISTRATION.md`。
- 节点属于项目：普通用户只能查看/操作自己项目内的节点；未分配节点仅超管。
- 命令执行：项目成员只能操作本项目节点；配置了主备负责人时仅负责人/项目管理员可执行。
- blocked 节点不能心跳、拉取仓库配置/命令任务/运维任务、上报指标/清单。

## 2026-12-06 第二轮补齐

| 能力 | 实现 |
|---|---|
| 证书吊销 | `agent_certificates` 记录签发序列；封禁即吊销；`/api/v1/agent-ca/{cert,crl}`；mTLS `VerifyConnection` 校验 CRL |
| ClickHouse 指标 | `CLICKHOUSE_URL/DATABASE/TABLE/USER/PASSWORD`；自动建 MergeTree 表，写入 JSONEachRow，查询/最新值/名称/清理走 HTTP |
| 原生 AI | OpenAI 兼容 `/v1/chat/completions`；会话/消息库、SSE 流式对话、仓库分析；`AI_BASE_URL/API_KEY/MODEL`；前端 `/manage/ai` |
| 仓库包上传 | 分片上传 5 个端点 + 管理端上传包进入 CAS 池（`origin=upload`，sync 不覆盖）；自动生成 rpm primary / deb822 元数据 |
| 库存导入 | preview/confirm 对账；只更新已存在包，未知包在 preview 中报告 |
| DEB 多 suite/component | 同步按 suite/component 入库；发布按 `dists/<suite>/<component>/binary-<arch>/Packages` 生成，每个 suite 独立 Release/InRelease/Release.gpg |
| 旧前端入口 | `/instance/instance`、`/monitor/commandHelper`、`/repository/*`、`/permission/operation-log`、`/osportrait/overview`、`/overview/dashboard` 重定向到新控制台 |

## 第三轮补齐

- 存储节点：`/projects/:id/storage-nodes` CRUD + probe；预检 `/repositories/:id/preflight`；节点注册令牌 `/enrollments`；安装源 `/install-sources`；注册 allowlist `/registration-allowlist`；`/repositories/:id/migrate` 对本地节点做目录复制，远程节点返回明确失败。
- RPM 包签名校验：仓库登记 GPG 公钥且系统有 `rpmkeys` 时，同步会先 import 公钥再 `--checksig`；失败包不进入索引并在任务中记录。

远程节点补齐：新增 `cmd/repository-node` worker，manage-service 逐文件 PUT 到节点 `/api/v1/repository-node/import`；`/repositories/:id/migrate` 对 local/remote 节点都能完成迁移。



## 第四轮补齐（2026-12-06）

| 能力 | 实现 |
|---|---|
| Agent 插件管理 | agent 清单上报 `enabled/cron/running/last_exit_code/last_message`；`plugin_action` 运维任务支持 list/status/run/stop/enable/disable，启停回写插件 YAML；HTTP 模式下插件管理器随 agent 启动 |
| AI 附件 | `ai_attachments` + 落盘存储，上传/列表/下载/删除；单条消息最多 5 个、默认 20 MiB；文本类附件注入模型上下文（64 KiB/个），消息详情回显附件 |
| 实例详情页 | `/manage/instances/:id`：概览、资产、软件清单、插件、监控、运维任务、命令记录页签 |
| 整机监控 | 多指标小图网格、最新值统计卡、15m/1h/6h/24h；实例详情内嵌单节点监控 |
| 插件页 | `/manage/plugins` 项目级聚合，按节点/状态/关键字筛选，启停/运行/停止入口 |
| 旧菜单/角色 | 旧版无细粒度 RBAC：`global` → 超管，`user_roles(module_id=项目)` → 项目 admin/member；旧菜单为硬编码，新控制台逐项有等价页面（见上表） |

## 工程化验证

| 项 | 入口 | 说明 |
|---|---|---|
| 浏览器 E2E | `manage-frontend: npm run test:e2e` | Playwright 拉起 SQLite 服务 + Vite，覆盖登录、实例详情页签、插件页；默认使用本机 Chrome |
| 真实 MySQL/ClickHouse | `make e2e-real` | docker compose 启动 mysql:8.4 / clickhouse:26.8，跑 AutoMigrate、指标写入/查询/最新值 |
| 真实 rpmkeys | `make e2e-real` | 容器内构建签名 RPM 与公钥；本机无 rpmkeys 时把 Linux 测试二进制放进 Rocky 容器执行 |
| 压测 | `make loadtest` / `go run ./cmd/loadtest` | 读（实例列表）或写（指标上报）模式，输出 QPS 与 p50/p95/p99 |

说明：旧 `RegisterAccount` 原本就返回“不支持”，`QueryJWTSecret` 会把签名密钥暴露给 API，新架构刻意不提供（改用可轮换的环境变量）。旧 revision 自动回收已在第六轮实现；远程节点任务队列已在第八轮实现；旧 tRPC / TCP 兼容入口已于 2026-12-20 下线（详见 README「兼容面下线说明」）。

## 第五轮补齐（2026-12-06）

| 能力 | 实现 |
|---|---|
| 仓库 AI 历史 | `repository_ai_analyses` + `GET /repositories/:id/ai-analyses`、`GET /repositories/:id/ai-context`、`POST /ai-analyses/:id/feedback`；控制台可查看历史、提交反馈 |
| 指标聚合/标签/元数据 | `/projects/:id/metrics/series`（avg/min/max/sum/count 分桶）、`/metrics/tags`、`/metrics/meta`、`/metrics/tag-meta`；旧 `metrics_description/metrics_tag_info` 已迁移；监控页改用服务端聚合与中文名，超管可维护中文名/单位/描述 |
| 实例统计 | `cluster-kernel-stats`、`business-instance-counts`；实例列表展示内核分布与业务实例数 |
| 插件安装/卸载 | artifact 下载 → `<data_dir>/plugins/bin`，YAML 覆盖 `name/exec_path/enable` 后重启 agent 重载；支持 `install`/`uninstall` 与卸载按钮 |
| 附件生命周期/解析 | 未发送附件默认 24h TTL 周期清理；支持 docx（zip+xml）与 PDF（pdftotext）文本注入，图像给出明确提示 |
| 仓库长尾接口 | 上传 pause/resume、distribution 详情/CSV 导出、任务诊断 JSON 下载、节点物料上传/列表/下载/删除、命令渲染预览 |
| 前端清理 | 旧页面路由全部移除（`asyncRouterList=[]`，删除 ipDetail/login 旧入口），`/result` 重定向；新增用户权限覆盖、上游模板、包上传、库存导入、预检/迁移、节点物料、AI、allowlist、安装源、注册令牌 UI |
| 工程化 | 三个仓库新增 GitHub Actions CI；service/agent 增加 `test-race`/`test-cover`；E2E 扩到 5 条；真实依赖新增 MySQL 控制面链路；压测支持 metrics 写路径；新增 systemd/部署运维文档 |

实现补充：发布后按 `REPOSITORY_REVISION_KEEP`（默认 10，0 关闭）自动回收历史 revision，current 与被节点分发引用的 revision 永不删除（`TestGCRevisionsKeepsReferencedAndCurrent`）。

说明：旧 `RegisterAccount` 原本就返回“不支持”，`QueryJWTSecret` 会把签名密钥暴露给 API，新架构刻意不提供（改用可轮换的环境变量）。远程仓库节点的 sync/publish/distribute/migrate 均已支持任务队列；旧 tRPC / TCP 兼容入口已于 2026-12-20 下线。

## 第七轮补齐（2026-12-06 深度对齐）

| 能力 | 实现 |
|---|---|
| 插件数据存储 | 新表 `instance_plugin_data`：plugin/version/group/metric/num_value/str_value/tags/ts；数值同时写 `metric_samples`，字符串型保留原值；`GET /agents/:id/plugin-data`、`GET /agents/:id/plugin-groups` |
| HTTP 模式插件通道 | agent HTTP 模式启动 `chan.sock`（`control_plane.plugin_socket`，默认 `/opt/manage-agent/var/chan.sock`），通过 `POST /api/v1/agents/:id/plugin-data` 上报原始 PluginData；插件不再“只运行不上报” |
| 实例系统信息 | `InventoryView` 合并 sysinfo `modules`/`system_args`；实例详情新增“系统信息”页签，可查看 hardware/users/systemd/logs 等全部 group；补丁扩展 size/load_count/dependencies/offset |
| 仓库节点 TLS/mTLS | repository-node 支持 `-tls-cert/-tls-key/-client-ca/-require-client-cert`；控制面支持 `REPOSITORY_NODE_CA_FILE/CLIENT_CERT_FILE/CLIENT_KEY_FILE/INSECURE_SKIP_VERIFY` |
| 仓库并发/长尾 | 进程内 per-repo 互斥（sync/publish/migrate/remote 互斥）；`GET tasks/:id/logs`；`GET uploads/:id/chunks`；`GET quarantine/history`（隔离/解除历史）；`GET validation-report`（JSON/CSV） |
| 控制台补齐 | 指标收藏（`/favorites`）、实例多 IP 映射、Agent 踢下线、远程节点同步/发布、revision 回收、任务日志下载、校验报告链接、AI Markdown/摘要/推荐问题 |
| 审计与命令 | `AUDIT_READ_ENABLED` 可选记录控制台 GET 读操作；内置命令补到 11 个（ethtool 丢包、auditd 文件/时间/事件查询） |

普通插件指标的回执、升级顺序和跨库限制见[插件上报说明](plugin-upload.md)。

验证：`TestDecodePluginDataCompressedAndStringMetrics` 与 agent 侧插件上报测试覆盖插件数据解码与 HTTP 上报；全部 service/agent 测试与前端 build 通过。

## 第八轮补齐（2026-12-06 远程节点任务队列）

| 能力 | 实现 |
|---|---|
| 远程任务队列 | 新表 `repository_node_tasks`（node/repo/task/payload/status/progress/lease/result）；`POST /api/v1/repository-node/{heartbeat,tasks/claim,tasks/:id/heartbeat,tasks/:id/commit}`，节点 token 校验 |
| worker 轮询 | `cmd/repository-node -service-url -node-id` 每 5s claim、30s 心跳；执行 sync/publish/distribute/migrate 后 commit；无任务时继续提供被动 HTTP 接口；支持 `-enroll-token` 一次性自动注册并持久化 state |
| 异步 sync/publish/distribute/migrate | 远程节点操作改为入队并返回 pending 任务；commit 时控制面落包索引/revision/分发记录；migrate 携带文件清单由 worker 拉取并校验 sha256；租约 10 分钟，过期自动 requeue |
| 取消/重试/进度 | 控制台取消会同步取消节点任务；失败任务可重新入队；节点任务列表/进度可在仓库运维页查看；心跳超时 5 分钟标记 offline |
| 签名密钥库存 | `GET /repositories/:id/signing-keys` 汇总 revision 实际使用过的 Key ID/名称/次数/最近使用，并标记当前配置密钥 |
| 只读详情 | `GET /storage-nodes/:id`、`GET /repositories/:id/ai-analyses/:id` 补齐旧 Describe 接口 |
| 旧查询别名 | `GET /commands/builtin`、`GET /projects/:id/command-types`、`GET/POST /projects/:id/cluster-instance-mappings`、`GET /repositories/:id/distribution-nodes` |
| 控制台 | 新增远程节点任务表、签名密钥表、集群映射导入对话框 |

验证：`TestRemoteNodeTaskQueue` 覆盖入队→claim→commit（sync/publish/distribute）→包索引/revision/分发落库→取消→失败重试；HTTP smoke 覆盖节点 token 心跳、claim、commit。

## 第九轮补齐（旧控制台页面形态）

| 旧页面/入口 | 新控制台 |
|---|---|
| `/instance/cluster` | 新增 `/manage/clusters`：集群 CRUD、搜索、实例数、内核分布、映射导入、跳转实例 |
| `/setting/project` | 新增 `/manage/projects/:id`：项目信息/统计/成员/集群/仓库页签，支持 en_name/organization 修改 |
| `/result/403` | 新增 `/manage/403` |
| `/ipDetail`、`/ipDetailLog`、`/ipDetailCommandLog` | 新增 `/manage/instances/by-ip/:ip`，按 IP 查询并跳转实例详情 |
| `/repository/*` 子页 | 统一收敛到 `/manage/repository-ops`，保留 `project_id/repository_id` 查询参数 |
| `/permission/reset-password` | 重定向到 `/manage/users` |
| `/overview/dashboard`、`/monitor` | 分别重定向到 `/manage/instances`（经 `/manage/dashboard` 兼容跳转）、`/manage/monitoring` |

服务端补充：`PATCH/GET /projects/:id/profile`（en_name/organization）、项目实例列表支持 `cluster_id` 过滤、`View.MemberView` JSON tag。Playwright 扩到 7 条（集群页、项目详情页）。

## 历史兼容面（已下线）

旧 tRPC JSON / 二进制兼容入口与旧 TCP agent 帧网关已于 2026-12-20 随服务端兼容面整体下线删除，
相关适配器、探测工具、描述符生成脚本与 E2E 一并移除；当前节点接入统一走 `/api/v1/agents/*`
（per-agent token / mTLS），外部客户端统一走 `/api/v1` REST。

## Legacy Adapter 弃用节奏与入口调用量指标（issue #5）

旧 TCP 帧网关与 legacytRPC 兼容层已于 2026-12-20 兼容面整体下线删除；
`internal/transport/legacymetrics` 仅保留仍在使用的计数：

| 指标 | 标签 | 覆盖入口 |
|---|---|---|
| `legacy_adapter_parity_http_requests_total` | `route`（路由模板）、`code` | agent 监听器上的 parity HTTP 路由（主监听器另有全量 `app_http_*`） |
| `legacy_adapter_ai_requests_total` | `route`、`result` | 旧 `/api/v1/ai` 兼容入口 |

### 鉴权与审计对齐

- 旧 tRPC `/trpc.*` 兼容入口及其鉴权/审计旁路（`X-Token` 解析、`AuthTokenTRPC`）已随兼容面下线删除；
  `Audit` 中间件只记录已认证请求（agent 端点、健康检查、登录不进入审计）。
- 旧 TCP 帧网关也已下线；节点接入统一走 `/api/v1/agents/*`（agent 令牌 / mTLS）。

### 弃用节奏（历史记录）

1. 阶段一/二/三均已完成：2026-12-20 旧 TCP 网关、legacytRPC JSON/二进制入口、旧库迁移工具、探针与描述符生成脚本
   整体下线删除；`internal/transport/http` 的 `/trpc.*` 鉴权/审计/路由分类残留分支已于 2026-12-24 清理。

### 下线状态

旧 TCP 监听器（`AGENT_TCP_LISTEN_ADDR`）、tRPC 兼容入口（`LEGACY_TRPC_LISTEN_ADDR`）与旧库迁移工具
已于 2026-12-20 随兼容面整体下线并从 bootstrap 移除；`legacy_adapter_*_total` 仅保留仍在用的
parity HTTP 与旧 `/api/v1/ai` 兼容入口计数（见上表）。

## eBPF 直方图与内核事件摄取（issue #8，bpf-event/v1）

对齐 tuxbuddy/manage-agent#1/#8 与 system-monitor Evidence Contract 的类型化遥测：

- **data_type 白名单分流**（`internal/app/plugindata/typed.go`）：`0/1` 旧 MetricsData 原路径不变；
  `41` bpf 直方图批次；`42` bpf 内核事件（data = JSON 对象 / 对象数组，可 zlib 压缩）。
  其余类型（OTLP 21/23、TMByte 5 等）明确拒绝：4xx + `plugin_data_unknown_data_type_total` 计数，
  不做猜测性解析、不落脏数据。契约校验在 `internal/app/bpfevent`（自 manage-agent
  `internal/bpfevent` 摄取侧移植，字段规则 / kind 表 / 错误码逐字一致），黄金向量
  `internal/app/bpfevent/testdata/bpf-event-vectors.json` 全量回归。
- **时间语义**：`observed_at`（内核/节点发生时间）补发时原样保留，`ingested_at` 单独记录；
  `maxFutureSkew(10min)` 只约束未来（越界按 `quality=stale` + `future_skew_exceeded` 落库，
  不改时间不拒收）；历史补发按 `BPF_HISTORY_WINDOW_HOURS`（缺省 24h）窗口接收，早于窗口
  按 `stale/history_window_exceeded` 保留取证。
- **存储**（`bpf_histogram_samples` + `bpf_histogram_buckets` + `bpf_kernel_events`，AutoMigrate）：
  直方图存摘要（count/sum/min/max + p50/p99 桶上界近似）与逐桶展开行；内核事件按
  `event_id`（内容指纹 sha256）唯一索引幂等去重，agent 重试 / spool 补发不产生重复告警；
  payload_json 透传、quality/reason 透传（valid/stale + 原因）。
- **ClickHouse 可选镜像**（`internal/app/bpftelemetry/clickhouse.go`）：URL 配置时逐桶 / 事件
  镜像（ReplacingMergeTree 按 event_id 幂等），镜像失败仅记日志不影响主链路；未启用时
  关系库摘要即降级查询面，行为完全一致。
- **查询 API**（`/api/v1`，`parity.RegisterBPFTelemetry`）：
  `GET /projects/:id/bpf/histograms`（时间范围 + kind + resource_id + `label=k=v` 过滤 →
  合并桶分布 + p50/p95/p99 + quality 计数）、`GET /projects/:id/bpf/kernel-events`
  （kind/severity/quality/时间范围过滤）、`GET /projects/:id/bpf/kinds`。
- **指标**：`bpf_telemetry_items_total{type,result}`（accepted/duplicate/stale/rejected_invalid/
  rejected_oversize/write_failed）+ 未知 data_type 计数。
- 单次上报超过 `BPF_MAX_ITEMS_PER_PAYLOAD`（默认 1000）时，整批拒收并返回 HTTP 413。请同步调整采集端分片。每个直方图的摘要、原始分桶及启用的分层汇总在同一事务提交。多条上报中途失败可重试整批，已写入的完整事件只确认一次。
- 去重会核对分桶。升级前遗留的缺桶记录不会自动覆盖或累加汇总。界面标注原始分布排除的批次数 `incomplete_samples`，告警在该窗口暂缓判定。长窗口汇总为近似值。核查告警时使用相同节点、时间和原始批次，带标签的查询只查留存的原始记录。
- resource_id 已作为可选身份字段透传入库（对齐 #6 Resource Contract 的渐进迁移）。

## 全量路由清单统计（issue #13）

<!-- route-inventory:begin 以下内容由 go test ./internal/transport/http/routeinv -update 生成，勿手改 -->
清单文件：[`routes.json`](routes.json)（机器可读，共 483 条；每条含 method/path/domain/source/contract/auth/risk/listeners/handler）。
采集方式：构造不监听端口的 Hertz 实例，调用与生产相同的 `cmd/server/bootstrap.RegisterMainRoutes/RegisterAgentRoutes` 遍历路由树；
校验：`go test ./internal/transport/http/routeinv -run TestRoutesInventory`（CI 全量 `go test ./...` 覆盖），清单与实际注册不一致即判红；重新生成加 `-update`。

| 来源 source | 路由数 | 契约 contract | 说明 |
|---|---:|---|---|
| idl | 49 | idl | `idl/*.proto` 定义 + hz 生成（gen/http） |
| parity | 425 | manual | parity 层手写，契约只在代码里——IDL 迁移缺口 |
| legacy-mirror | 4 | legacy-mirror | `/repo/*` 仓库文件镜像（mirror 包） |
| infra | 5 | infra | 探活 / 构建版本 / Prometheus 指标 |
| **合计** | **483** | | |

按域（domain = handler 所在源文件/包，未命中规则即判红）：

| 域 domain | 路由数 | 契约分布 |
|---|---:|---|
| agent | 12 | idl=9 manual=3 |
| agentca | 6 | manual=6 |
| ai | 20 | manual=20 |
| ai_proxy | 9 | manual=9 |
| alert_channels | 6 | manual=6 |
| alert_inbound | 2 | manual=2 |
| alerts | 9 | manual=9 |
| ark | 1 | manual=1 |
| artifact | 12 | manual=12 |
| asset_context | 2 | manual=2 |
| audit | 14 | manual=14 |
| auth | 5 | idl=4 manual=1 |
| baseline | 5 | manual=5 |
| bpf_telemetry | 3 | manual=3 |
| command | 10 | idl=10 |
| command_extras | 3 | manual=3 |
| common | 2 | idl=2 |
| config | 1 | manual=1 |
| diagnosis | 10 | manual=10 |
| duty_week | 2 | manual=2 |
| events | 7 | manual=7 |
| evidence | 2 | manual=2 |
| favorite | 4 | manual=4 |
| incidents | 12 | manual=12 |
| infra | 5 | infra=5 |
| ingress | 11 | manual=11 |
| instance | 30 | manual=30 |
| jobs | 31 | manual=31 |
| k8s | 2 | manual=2 |
| metric | 11 | manual=11 |
| oidc | 9 | manual=9 |
| openapi | 2 | manual=2 |
| ops | 8 | manual=8 |
| org | 10 | manual=10 |
| patch | 25 | manual=25 |
| peer_storage | 3 | manual=3 |
| plugin_data | 3 | manual=3 |
| project | 7 | idl=7 |
| relay | 12 | manual=12 |
| relay_acl | 5 | manual=5 |
| release | 3 | manual=3 |
| remediation | 4 | manual=4 |
| repository | 98 | idl=17 legacy-mirror=4 manual=77 |
| repository_node | 6 | manual=6 |
| resources | 3 | manual=3 |
| selfupdate | 4 | manual=4 |
| serviceaccount | 5 | manual=5 |
| storage_node_access | 3 | manual=3 |
| task_query | 3 | manual=3 |
| terminal | 7 | manual=7 |
| verification | 7 | manual=7 |
| vuln | 7 | manual=7 |

鉴权分布：agent-token=23 ark-token=1 inbound-token=2 metrics-token=1 node-token=6 peer-hmac=3 public=20 service-account=1 user=426

风险分布：admin=79 read=226 write=178

<!-- route-inventory:end -->

### IDL 迁移路径（issue #13，缺口逐域收敛）

清单里 `contract=manual` 即 IDL 迁移缺口（当前 234 条）。三个优先域的现状与步骤：

| 域 | 路由数 | 文件 | 迁移步骤 |
|---|---:|---|---|
| ai | 20 | `parity/ai.go` | 多数是转发 ai-service 的旧契约适配器：先按 `docs/AI_CONVERGENCE.md` 下线旧入口，存活路由再补 `idl/http/ai.proto`；hz 生成后把 `RegisterAI` 挂载点切到生成路由并删除手写实现 |
| ops | 8 | `parity/ops.go` | 控制台任务 CRUD + agent 拉取/回传；agent 面与 `idl/http/command.proto` 同构，可复用其 service 定义扩展出 `ops.proto` |
| metric | 13 | `parity/metric.go` | 摄取（agent `POST /agents/:id/metrics`，字段固定 samples[]）与查询（控制台 series/meta/tags）分两个 service，摄取面适合先行 |

通用步骤：写 proto → `hz` 生成 → 手写实现替换为生成 handler → 路由 source 由
`parity` 变 `idl`、contract 由 `manual` 变 `idl` → `-update` 重新生成清单
（`by_contract.manual` 下降即缺口收敛）。其余 manual 域按
`legacy_adapter_parity_http_requests_total` / `app_http_*` 指标的调用量排期。

清单永远由扫描生成、不手改：`go test ./internal/transport/http/routeinv`（CI 全量
`go test ./...` 覆盖）对「实际注册路由 vs `docs/routes.json`」逐字节比对，
另检 parity 包存在但未接线的 `Register*`（死代码/漏注册）。

## CVE 发现与修复面（TuxBuddy#32 分期 1/2，2026-12-19）

`parity/vuln.go`（domain=vuln，7 条路由）：项目维度发现列表/概览/扫描历史、
手动触发扫描、节点维度发现列表、修复计划预览、修复下发。

- **匹配模型**：节点包清单（`instance_packages`）在控制面集中匹配 OSV
  `querybatch`，漏洞库不下发节点；按节点对账（新增/续在/解决），
  无清单节点跳过对账（防上报失败误报 resolved）。
- **开关（全部缺省关）**：`VULN_SCAN_ENABLED`（关 = 零外呼零 goroutine）、
  `VULN_SCAN_INTERVAL_HOURS`（定时周期，领导门多副本安全）、
  `VULN_REMEDIATION_ENABLED`（修复下发总开关，开启后仍需控制台显式确认）。
- **修复通道**：复用 ops `package_install`（`vuln.Service.Remediate` 只做
  门控/聚合/校验，项目管理员权限由 ops 域再校验一次）。
- **OCSA 源（issue #113）**：`vuln.ocsa_enabled`（缺省 false）开启后，扫描前
  增量拉取 OpenCloudOS 安全中心 CSAF v2 公告（列表翻页 + 单条详情，无鉴权）
  到 `vuln_advisories`（同 sa_id 先删后插幂等），opencloudos 节点本地匹配
  （包名/架构/主版本一致 + rpmvercmp 比较 installed<fixed）；关闭时节点显式
  unsupported。匹配阶段不外呼。
- **已知口径**：rpm 版本匹配 epoch 丢弃；严重度取 OSV database_specific
  / OCSA CVSS baseSeverity，缺失落 UNKNOWN 不本地算分；centos/kylin/rhel
  显式 unsupported（centos 借 Rocky 流 = TuxBuddy#32 D1）。用户指南见
  manage 仓 `website/docs/user-guide/vulns.md`。
