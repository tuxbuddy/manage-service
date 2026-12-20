# 与旧 旧系统 的能力对齐矩阵

- 更新日期：2026-12-07
- 对照基线：`旧系统` 的 `manager/backend` + `tms/*` 与 `旧版 agent`
- 状态标记：✅ 已原生化 / 🟡 部分或简化 / ⛔ 未实现 / 🔁 旧控制面兼容代理

> 说明：旧控制面共 167 个 tRPC 方法 + 18 个 tms/api HTTP 接口。本项目按域重写为 `/api/v1` 原生 REST，
> 不运行旧 footstone/sysdiagnose/msg-etl/AI，也不做 `/trpc.*` 反向代理；167 个旧方法均由
> `internal/transport/legacytrpc` 逐方法映射到新 REST（含 repositorynode 内部服务），并提供 JSON 与
> 旧 tRPC unary 二进制两种入口；旧前端主入口已重定向到新控制台。

## 总览

| 领域 | 旧实现 | 新实现 | 状态 |
|---|---|---|---|
| 旧 tRPC 契约 | 167 个方法 | `/trpc.manage.*` JSON 入口 + `LEGACY_TRPC_LISTEN_ADDR` 旧 tRPC unary 二进制网关（protobuf/json、gzip/zlib）；167 个路由名全部挂载并可执行 | ✅ |
| 登录鉴权 | IdentifyAccount / 本地账号 / JWT | `/api/v1/auth/login`、`/me`，bcrypt + HS256 JWT | ✅ |
| 用户管理 | user.proto 10 RPC | 建用户/列/搜索/改密/重置/删除；超管或本人 | ✅ |
| 项目/成员 | footstone project + role | 项目 CRUD、成员、项目角色 | ✅ |
| 菜单/权限 | ListMenus / HasPermission / allow | `/permissions/{menus,check,allow}`，覆盖式 UserPermission | ✅ |
| 操作/浏览日志 | AddBrowseLog / ListBrowseLog | `audit_logs` + 写操作中间件 + `/audit/{logs,browse}` | ✅ |
| 实例/资产 | instance.proto 31 RPC | 节点注册/心跳/封禁；手工导入/批量导入导出/删除/资产编辑；多 IP/集群映射/清单 | ✅ |
| 集群 | Create/Modify/Delete/ListClusters | `/projects/:id/clusters` CRUD | ✅ |
| 实例清单 | 包/补丁/插件/系统参数/内核 | agent 上报 + `/agents/:id/inventory|packages`；IP 映射/快速搜索/集群映射导入 | ✅ |
| 节点概览 | Overview / 业务统计 | `/projects/:id/overview`（实例/在线/物理/虚拟/集群/仓库） | ✅ |
| Agent 接入 | TCP+mTLS gateway | HTTP(S) 可选 mTLS、per-agent token、一次性注册令牌；旧 TCP 帧网关（注册/心跳/续签/DataSmall/large-data/CmdAck/artifact） | ✅ |
| Agent 运维 | 6 种 action + ops_task | `/projects/:id/ops-tasks`、agent 拉取/回传；upgrade/config_push/config_fetch/restart/run_artifact/package_install | ✅（agent 需 enable_ops） |
| 物料 | file-svc CAS + 分片 | `/artifacts` 上传/分片/下载/删除；agent 物料下载 | ✅ |
| 命令助手 | sysdiagnose 11 RPC + 预编译动作 | 命令库/参数/批量下发/执行记录；11 个内置命令；类型/内置命令查询 | ✅ |
| 指标 | os-monitor→Kafka→ClickHouse | HTTP agent 采集 + 旧 TCP DataSmall/large-data 解析 + 通用插件数据表（字符串/数值）+ 项目查询/最新值 + 可选 ClickHouse | ✅ |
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
| 旧 TCP 协议 | gateway 帧 + 存量 agent | 注册/心跳/证书续签；upgrade/run_artifact/restart/config_push/config_fetch/file_pull/package_install；DataSmall 指标解析入库；artifact 上传/下载帧 + CmdAck | ✅ |
| 数据迁移 | 旧 MySQL + task-manager SQLite | `cmd/migrate-legacy`：用户/项目/集群/实例/仓库/审计/收藏/业务层级/部门 + 包体与分发目标 + 旧任务历史 + ClickHouse 指标 | ✅ |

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
| 旧 TCP 帧协议 | `internal/transport/tcp`：mTLS + 帧编解码（protowire 实现旧 asset/heartbeat 消息，不引入 trpc-go），注册/心跳/证书续签/DataSmall ACK；任务与文件帧返回 TypeError 提示切 HTTP |
| 证书吊销 | `agent_certificates` 记录签发序列；封禁即吊销；`/api/v1/agent-ca/{cert,crl}`；mTLS `VerifyConnection` 校验 CRL |
| ClickHouse 指标 | `CLICKHOUSE_URL/DATABASE/TABLE/USER/PASSWORD`；自动建 MergeTree 表，写入 JSONEachRow，查询/最新值/名称/清理走 HTTP |
| 原生 AI | OpenAI 兼容 `/v1/chat/completions`；会话/消息库、SSE 流式对话、仓库分析；`AI_BASE_URL/API_KEY/MODEL`；前端 `/manage/ai` |
| 仓库包上传 | 分片上传 5 个端点 + 管理端上传包进入 CAS 池（`origin=upload`，sync 不覆盖）；自动生成 rpm primary / deb822 元数据 |
| 库存导入 | preview/confirm 对账；只更新已存在包，未知包在 preview 中报告 |
| DEB 多 suite/component | 同步按 suite/component 入库；发布按 `dists/<suite>/<component>/binary-<arch>/Packages` 生成，每个 suite 独立 Release/InRelease/Release.gpg |
| 旧库迁移 | `cmd/migrate-legacy`：用户（保留 SHA-512，首登升级 bcrypt）、项目/成员/超管、集群、实例、仓库与上游 URL；`-dry-run` |
| 旧前端入口 | `/instance/instance`、`/monitor/commandHelper`、`/repository/*`、`/permission/operation-log`、`/osportrait/overview`、`/overview/dashboard` 重定向到新控制台 |

## 第三轮补齐

- 存储节点：`/projects/:id/storage-nodes` CRUD + probe；预检 `/repositories/:id/preflight`；节点注册令牌 `/enrollments`；安装源 `/install-sources`；注册 allowlist `/registration-allowlist`；`/repositories/:id/migrate` 对本地节点做目录复制，远程节点返回明确失败。
- RPM 包签名校验：仓库登记 GPG 公钥且系统有 `rpmkeys` 时，同步会先 import 公钥再 `--checksig`；失败包不进入索引并在任务中记录。
- 旧 TCP 网关已支持注册/心跳/证书续签/DataSmall ACK。

远程节点补齐：新增 `cmd/repository-node` worker，manage-service 逐文件 PUT 到节点 `/api/v1/repository-node/import`；`/repositories/:id/migrate` 对 local/remote 节点都能完成迁移。



## 第四轮补齐（2026-12-06）

| 能力 | 实现 |
|---|---|
| Agent 插件管理 | agent 清单上报 `enabled/cron/running/last_exit_code/last_message`；`plugin_action` 运维任务支持 list/status/run/stop/enable/disable，启停回写插件 YAML；HTTP 模式下插件管理器随 agent 启动 |
| AI 附件 | `ai_attachments` + 落盘存储，上传/列表/下载/删除；单条消息最多 5 个、默认 20 MiB；文本类附件注入模型上下文（64 KiB/个），消息详情回显附件 |
| 实例详情页 | `/manage/instances/:id`：概览、资产、软件清单、插件、监控、运维任务、命令记录页签 |
| 整机监控 | 多指标小图网格、最新值统计卡、15m/1h/6h/24h；实例详情内嵌单节点监控 |
| 插件页 | `/manage/plugins` 项目级聚合，按节点/状态/关键字筛选，启停/运行/停止入口 |
| 数据迁移长尾 | `-mirror-root` 复制旧包体、生成可发布元数据并自动 publish；迁移旧分发目标；`-task-db` 迁移 task-manager 的 `ops_tasks/task_targets`（按节点归属推导项目） |
| 旧菜单/角色 | 旧版无细粒度 RBAC：`global` → 超管，`user_roles(module_id=项目)` → 项目 admin/member；旧菜单为硬编码，新控制台逐项有等价页面（见上表） |

## 工程化验证

| 项 | 入口 | 说明 |
|---|---|---|
| 浏览器 E2E | `manage-frontend: npm run test:e2e` | Playwright 拉起 SQLite 服务 + Vite，覆盖登录、实例详情页签、插件页；默认使用本机 Chrome |
| 旧 TCP agent E2E | `make e2e-legacy-tcp` | 生成 CA/服务端证书，启动兼容网关，`cmd/legacy-tcp-probe` 完成 REGISTER+HEARTBEAT 并校验落库 |
| 真实 MySQL/ClickHouse | `make e2e-real` | docker compose 启动 mysql:8.0 / clickhouse:24.8，跑 AutoMigrate、指标写入/查询/最新值 |
| 真实 rpmkeys | `make e2e-real` | 容器内构建签名 RPM 与公钥；本机无 rpmkeys 时把 Linux 测试二进制放进 Rocky 容器执行 |
| 压测 | `make loadtest` / `go run ./cmd/loadtest` | 读（实例列表）或写（指标上报）模式，输出 QPS 与 p50/p95/p99 |

仍然未完成：旧 `RegisterAccount` 原本就返回“不支持”，`QueryJWTSecret` 会把签名密钥暴露给 API，新架构刻意不提供（改用可轮换的环境变量）。旧 revision 自动回收已在第六轮实现；远程节点任务队列已在第八轮实现；旧 tRPC 方法已由 `/trpc.manage.*` 兼容入口承接。

## 第五轮补齐（2026-12-06）

| 能力 | 实现 |
|---|---|
| 仓库 AI 历史 | `repository_ai_analyses` + `GET /repositories/:id/ai-analyses`、`GET /repositories/:id/ai-context`、`POST /ai-analyses/:id/feedback`；控制台可查看历史、提交反馈 |
| 指标聚合/标签/元数据 | `/projects/:id/metrics/series`（avg/min/max/sum/count 分桶）、`/metrics/tags`、`/metrics/meta`、`/metrics/tag-meta`；旧 `metrics_description/metrics_tag_info` 已迁移；监控页改用服务端聚合与中文名，超管可维护中文名/单位/描述 |
| 实例统计 | `cluster-kernel-stats`、`business-instance-counts`；实例列表展示内核分布与业务实例数 |
| 插件安装/卸载 | artifact 下载 → `<data_dir>/plugins/bin`，YAML 覆盖 `name/exec_path/enable` 后重启 agent 重载；支持 `install`/`uninstall` 与卸载按钮 |
| 附件生命周期/解析 | 未发送附件默认 24h TTL 周期清理；支持 docx（zip+xml）与 PDF（pdftotext）文本注入，图像给出明确提示 |
| 仓库长尾接口 | 上传 pause/resume、distribution 详情/CSV 导出、任务诊断 JSON 下载、节点物料上传/列表/下载/删除、命令渲染预览 |
| 迁移补齐 | 用户 email、实例 internal_ip/多 IP 映射、业务描述、GPG 公钥、同步计划、存储节点、注册 allowlist、隔离标记、仓库任务历史、旧 revision/分发历史（legacy 状态）、txsql 旧命令历史、指标元数据；旧包体用 Go RPM 解析补全 provides/requires/license；install source 迁为禁用占位，enrollment 迁为不可用历史 |
| 前端清理 | 旧页面路由全部移除（`asyncRouterList=[]`，删除 ipDetail/login 旧入口），`/result` 重定向；新增用户权限覆盖、上游模板、包上传、库存导入、预检/迁移、节点物料、AI、allowlist、安装源、注册令牌 UI |
| 工程化 | 三个仓库新增 GitHub Actions CI；service/agent 增加 `test-race`/`test-cover`；E2E 扩到 5 条；旧 TCP E2E 覆盖 REGISTER/HEARTBEAT/DATA_SMALL/任务下发+CmdAck；真实依赖新增 MySQL 控制面链路与旧 MySQL schema 读取测试；压测支持 metrics 写路径；新增 systemd/部署运维文档 |

实现补充：发布后按 `REPOSITORY_REVISION_KEEP`（默认 10，0 关闭）自动回收旧 revision，current 与被节点分发引用的 revision 永不删除（`TestGCRevisionsKeepsReferencedAndCurrent`）；旧 revision 以 `legacy` 状态保留元数据，legacy 分发不参与 agent 拉取；旧包体使用 Go RPM 解析器补全 provides/requires/license 等元数据（`TestEnrichedRPMMetadata`）；旧 install source 迁为禁用占位、enrollment 迁为不可用历史；旧 node artifact 当时的节点全局文件控制面无法读取，第十一轮已改为项目级元数据登记并返回 `immutable_url`/`relative_path`。

仍然未完成：旧 `RegisterAccount` 原本就返回“不支持”，`QueryJWTSecret` 会把签名密钥暴露给 API，新架构刻意不提供（改用可轮换的环境变量）。远程仓库节点的 sync/publish/distribute/migrate 均已支持任务队列；旧 tRPC 契约由兼容入口承接。

## 第七轮补齐（2026-12-06 深度对齐）

| 能力 | 实现 |
|---|---|
| 旧 TCP DATA_SMALL 真实协议 | 解析 `SmallDataRequest{identity,payload,seq_id}` → zlib 解压 `PluginData` → `MetricsData`；回 `SmallDataAck`（回传完整 seq_id）。直接发送 `MetricsMessage` 的旧探针仍兼容 |
| 旧 TCP large-data（0x10–0x17） | `DATA_REQ_NEW` / `DATA_UPLOAD_FRAG` / `DATA_FINISH` / `DATA_RESTART` / `DATA_ERROR` 完整服务端；32 KiB 分片、20 MiB 上限、MD5 校验、会话续传/过期、FINISH 重放；>64KB 指标不再丢 |
| 插件数据存储 | 新表 `instance_plugin_data`：plugin/version/group/metric/num_value/str_value/tags/ts；数值同时写 `metric_samples`，字符串型保留原值；`GET /agents/:id/plugin-data`、`GET /agents/:id/plugin-groups` |
| HTTP 模式插件通道 | agent HTTP 模式启动 `chan.sock`（`control_plane.plugin_socket`，默认 `/opt/manage-agent/var/chan.sock`），通过 `POST /api/v1/agents/:id/plugin-data` 上报原始 PluginData；插件不再“只运行不上报” |
| 实例系统信息 | `InventoryView` 合并 sysinfo `modules`/`system_args`；实例详情新增“系统信息”页签，可查看 hardware/users/systemd/logs 等全部 group；补丁扩展 size/load_count/dependencies/offset |
| 仓库节点 TLS/mTLS | repository-node 支持 `-tls-cert/-tls-key/-client-ca/-require-client-cert`；控制面支持 `REPOSITORY_NODE_CA_FILE/CLIENT_CERT_FILE/CLIENT_KEY_FILE/INSECURE_SKIP_VERIFY` |
| 仓库并发/长尾 | 进程内 per-repo 互斥（sync/publish/migrate/remote 互斥）；`GET tasks/:id/logs`；`GET uploads/:id/chunks`；`GET quarantine/history`（隔离/解除历史）；`GET validation-report`（JSON/CSV） |
| 控制台补齐 | 指标收藏（`/favorites`）、实例多 IP 映射、Agent 踢下线、远程节点同步/发布、revision 回收、任务日志下载、校验报告链接、AI Markdown/摘要/推荐问题 |
| 审计与命令 | `AUDIT_READ_ENABLED` 可选记录控制台 GET 读操作；内置命令补到 11 个（ethtool 丢包、auditd 文件/时间/事件查询） |

验证：`TestLegacyTCPPluginDataSmallAndLarge` 覆盖真实 SmallDataRequest + 多分片 large-data + 插件数据落库 + inventory 合并；`TestEncodeDecodeLargeDataFrames`、`TestDecodePluginDataCompressedAndStringMetrics`、agent `TestPluginReporterUploadsRawPayload` 覆盖编解码与 HTTP 上报；全部 service/agent 测试与前端 build 通过。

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
| `/overview/dashboard`、`/monitor` | 分别重定向到 `/manage/dashboard`、`/manage/monitoring` |

服务端补充：`PATCH/GET /projects/:id/profile`（en_name/organization）、项目实例列表支持 `cluster_id` 过滤、`View.MemberView` JSON tag。Playwright 扩到 7 条（集群页、项目详情页）。

## 第十轮补齐（旧 tRPC 契约入口）

- 新增 `internal/transport/legacytrpc`：`/trpc.manage.repository.RepositoryService/<Method>`、
  `/trpc.manage.footstone.*`、`/trpc.manage.sysdiagnose.Project/*`、`/trpc.manage.msg_etl.Metrics/*`
  统一入口。
- 不运行旧 footstone/sysdiagnose/msg-etl，也不反向代理：每个方法按映射表调用新 REST。
- 兼容认证：`X-Token`、`Authorization: Bearer`；登录 `IdentifyAccount` 返回旧 `{jwt_token,jwt_key,user}` 形态。
- 列表响应自动补旧域字段名与 `page_response`（repositories/tasks/packages/clusters/instances/cmds/actions...）。
- 仓库域覆盖 CRUD/源/模板/存储节点/预检/注册令牌/物料/安装源/allowlist/同步/发布/任务/分片上传/包索引/隔离/GPG/分发/库存/校验/AI。
- 项目/实例/集群域覆盖项目、成员、集群映射、实例列表/详情/包/补丁/系统参数/IP、导入导出。
- 命令域覆盖全局/自定义命令、类型、详情、预览、批量执行、执行记录；指标域覆盖 meta/series/tags/favorites。
- 复杂旧字段（如旧 `InstanceInfo.projects/clusters`、`metadata_signing_keys`）以新模型字段为主并补常用旧别名，逐页 UI 回归仍建议按实际客户端做。
- 第十轮收尾：补齐旧服务前缀 `common.NullService`、`dependence.Authenticator`、`footstone.Infrastructure` 与
  repositorynode 两个服务；按旧 `*.trpc.go` 的 167 个路由名逐一比对，路由覆盖率 167/167。
- repositorynode 旧内部 RPC 映射到 `/api/v1/repository-node/*`：`BootstrapNode` → enroll，
  `HeartbeatNode`/`ClaimTask`/`HeartbeatTask` → 心跳与任务领取，`PrepareTaskCommit` → commit（返回合成
  `commit_token`），`ConfirmTaskCommit` 幂等空响应，`ReportTaskFailure` → 失败提交，`ExecuteDistributionTask`
  返回已由提交阶段触发的成功状态，`RenewNodeCertificate` 保留空证书响应。旧 mTLS 由节点 token 取代，
  调用方需传 `X-Repository-Node-Token` 或 body `node_token`（bootstrap 用 `bootstrap_token`）。
- `adapter_test.go` 覆盖节点心跳/领取/提交/引导与未知方法错误信封。

## 第十一轮补齐（旧请求形态与状态化流程）

- **旧请求归一化**：`normalizeLegacyBody` 统一展开 `spec`/`hierarchy`/`instance`/`user`/`request` 包装，
  `page_request` 转 `page/page_size`，并映射旧字段别名（`upstream_profile_id→profile_id`、
  `instance_id→agent_id`、`full_name→display_name`、`business_name→name`、
  `responsible_person→responser`、`default_include/exclude_packages`、`supported_versions/architectures`、
  `architecture→arch` 含旧枚举值、`asset_ids/target_agent_ids→agent_ids` 等）。
- **从属 ID 反查**：旧 tRPC 大量方法只带 `upload_id`/`task_id`/`distribution_id`/`analysis_id`/`artifact_id`，
  兼容层先按这些 ID 反查 `repository_id`；实例方法支持按 `ip`/`sn`/`uuid`/`asset_id`/`hostname` 解析 agent；
  包删除支持按 NEVRA 解析 `package_id`。
- **两阶段预览**：旧 package delete/install 的 preview/confirm 改为无状态 HMAC 令牌（使用 JWT 密钥签名，
  10 分钟过期），confirm 解码后执行；不再依赖进程内状态，多副本/重启均可用。
- **仓库配置清单**：旧 inventory 是“仓库定义”的导入导出，新系统 inventory 是包清单；兼容层按旧 JSON
  schema 做尽力映射：导出生成 `旧系统.repository.inventory/v1`，导入创建仓库并回填 upstream source/
  包过滤。`system_product/product_version/type/gpg_policy/sync_mode/bandwidth_limit/max_parallel/
  metadata_signing_key_ref` 已落到新 `repositories` 表并随 CRUD 返回。
- **项目级旧接口**：节点物料清单/注册、安装源列表、注册白名单按项目聚合；旧白名单字段编码在
  new allowlist 的 `note` JSON 中，保证 upsert/list 往返；安装源以 `legacy-arch:<arch>` 命名映射。
  节点物料新增 `project_id/release/build_commit/source_kind/status/immutable_url` 列，项目级物料可独立登记。
- **旧响应别名**：补 `business_id`、`hierarchy`、`names`、`auth_paths/permission_paths`、`ok`、
  `users.login_name/full_name`、`cmd_template/cmd`、`task_log`、`install`、`storage_node`、
  `preview`、`page_response` 等旧字段。
- **分片上传**：旧 JSON `{upload_id,offset,data(base64)}` 转为 raw chunk PUT；旧 `offset` 按 upload
  `chunk_size` 换算 index。
- **实例列表过滤**：旧 `sn/ip/asset_id/os_name/os_kernel/status` 过滤在新列表上做服务端/内存过滤，
  `status=1/2/3`（init/online/offline）映射到 agent_installed/online。
- **本轮修复的新系统缺陷**：`wrapDBError(nil)` 曾把成功路径误报为 `database error`（导致 AbortUpload
  500）；`agent.View`/`auth.View` 缺 JSON tag 导致接口返回 PascalCase；新增 `GET /api/v1/users/:id`。
- **仓库元数据列**：`repositories` 新增 `system_product/product_version/repo_type/gpg_policy/sync_mode/
  bandwidth_limit_bytes/max_parallel_downloads/metadata_signing_key_ref/allow_upload/primary_storage_node_id`，
  IDL、REST 创建/更新与旧适配器全部贯通；`allow_upload=false` 时 `BeginPackageUpload` 拒绝直传。
- **项目级节点物料**：`repository_node_artifacts` 新增项目级列；旧注册不再要求 `source_repository_id`，
  列表按项目聚合，下载对 legacy 记录返回元数据/`immutable_url` 而不是 409。
- **旧节点注册**：`CreateRepositoryNodeEnrollment` 生成真实 `repository_node_enrollments` 行（RepositoryID=0，
  项目级）和一次性 `bootstrap_token`；`BootstrapNode` 走正常 ExchangeEnrollment 消费令牌并返回节点 token，
  重复使用会失败。旧 install task/target 行仍不生成。
- **测试**：`adapter_test.go` 增加请求归一化、旧用户字段、preview 签名/篡改/过期测试；本地用真实
  service 跑了 20 条仓库/项目流程 + 45 条扩展流程（项目/集群/实例/命令/权限/用户/指标/物料/库存）。

### 仍存在的结构性差异

- 旧 tRPC 二进制入口只支持 unary 帧（旧控制面服务本身均为 unary）；流式帧返回框架错误。
  二进制入口未配置证书时明文监听，配置 `LEGACY_TRPC_TLS_*` 后启用 TLS/mTLS。
- `CreateRepositoryNodeEnrollment` 生成项目级 enrollment 与 bootstrap token，但不生成旧 install task/target
  行；节点后续任务走新 repository-node 队列。
- 旧节点物料文件仍在节点本地，控制面只保存元数据；legacy 记录下载返回元数据/`immutable_url`，不代理
  节点文件。
- `allow_upload` 已落库并在 `BeginPackageUpload` 强制；`primary_storage_node_id` 已落库并随 REST/旧契约
  返回，但新调度仍以项目存储节点 + repository-node 任务队列为准。

## 第十二轮补齐（旧 tRPC 二进制帧与项目级任务）

- **旧 tRPC unary 二进制网关**：`LEGACY_TRPC_LISTEN_ADDR` 启用（如 `:19090`），实现 16 字节帧头、
  `RequestProtocol`/`ResponseProtocol`、protobuf 与 JSON 序列化、gzip/zlib 请求解压；不引入 trpc-go
  运行时，解码后调用同进程 JSON 适配器。
- **响应回编码**：按旧 proto 输出描述符动态构造响应，自动做 JSON 兼容归一化：
  - 数字 ID → 旧 string 字段；
  - Unix 秒 → `google.protobuf.Timestamp`；
  - 新 arch/type/status 字符串 → 旧枚举值；
  - 未知字段丢弃、缺失字段补零。
- **描述符**：内嵌 `internal/transport/legacytrpc/trpcwire/descriptors.pb`（145 KiB）；
  `scripts/gen-legacy-trpc-descriptors.sh` 可从旧协议目录重新生成。
- **鉴权与传输**：读取 tRPC metadata 的 `X-Token`/`Authorization`/`token`；旧客户端不带 token 时可配置
  `LEGACY_TRPC_DEFAULT_TOKEN` 注入。TLS 由 `LEGACY_TRPC_TLS_CERT_FILE`/`_KEY_FILE` 启用，配
  `LEGACY_TRPC_CLIENT_CA_FILE` 校验客户端证书，`LEGACY_TRPC_REQUIRE_CLIENT_CERT=true` 强制 mTLS。
- **探测工具**：`cmd/legacy-trpc-probe` 可发真实 protobuf 帧；`make e2e-legacy-trpc` 启动真实服务，
  校验 Ping、CreateRepository、ListRepositories、CreateRepositoryNodeEnrollment。
- **TLS/mTLS**：二进制网关支持 `LEGACY_TRPC_TLS_CERT_FILE`/`_KEY_FILE`，可选
  `LEGACY_TRPC_CLIENT_CA_FILE` + `LEGACY_TRPC_REQUIRE_CLIENT_CERT=true` 强制客户端证书。
- **项目级 install task/target**：`repository_tasks` 新增 `project_id/storage_node_id`；旧
  `CreateRepositoryNodeEnrollment` 现在同时创建：
  - 项目级 `repository_node_enrollments` 行（一次性 `nre_` bootstrap token）；
  - `repository_tasks` 的 `repository_node_install` 成功任务；
  - `repository_node_tasks` 的节点安装成功记录（防队列重复领取）；
  - 响应补齐旧 `task`/`target` 字段。
- **项目级任务查询**：`DescribeRepositoryTask`/`ListRepositoryTasks` 支持 `repository_id=0` 的项目级任务，
  用 `project_id` 做可见性校验。
- **实例旧形状**：`ListInstances` 输出补齐旧 `InstanceInfo` 字段（instance_id/status/agent/is_oc/
  internal_ips/outer_ips/management_ip/projects/clusters/business/maintainer/server_type 等）；
  `DescribeInstance`/`ModifyInstance` 输出嵌套 `InstanceDetail`（base/network/hardware/system/asset/agent）。
- **仓库列表旧形状**：`ListRepositoryPackages`（nevra/file_name/architecture/size_bytes/sha256/source）、
  `ListRepositoryQuarantine`（original_name/detected_nevra/reason_*）、`ListRepositoryGPGKeys`（key_id）、
  `ListRepositoryPreflightRecords`（storage_node_id）、`ListRepositoryDistributions` 输出旧字段名；
  `repo_list` 兼容入口统一处理并校验仓库可见性。
- **项目/搜索旧形状**：`ListProjects` 输出旧 `ProjectInfo`（id/name/creator/en_name/organization +
  page_response）；`ListProjectsAndClusters` 输出旧 `Projects`（creator + `cluster_info` 含
  creator/describe/instance_count）；`ListQuickSearchInstance` 输出旧实体（instance_id/project_id/
  project_name/agent_version/agent/os_name/uuid/ip）；`ListOSNames`/`ListKernelReleases` 输出旧 `names`/
  `KernelReleases` 字段。
- **收藏/浏览/总览/集群旧形状**：收藏夹支持 `json_value_str` 读写、`DescribeFavorite` 单条返回与
  `DeleteAllFavorite`（新 `DELETE /favorites/all`）；`ListBrowseLog` 输出旧 `BrowseLog` 字段（staff_name/
  permission_name/request_path 等）；`Overview` 输出旧统计字段（init_count、physical/virtual agent
  installed count，服务端新增分机型安装计数）；`ListClusters` 输出 `creator/describe/instance_count`。
- 测试：`trpcwire` 单测覆盖帧编解码、动态响应类型归一化、业务错误码、未知方法；真实服务二进制 E2E 通过。
  对 167 个方法做空参数二进制扫描：41 个成功、126 个预期业务参数错误、0 个协议/编码错误。

## Legacy Adapter 弃用节奏与入口调用量指标（issue #5）

所有旧协议入口都收敛在 Legacy Adapter 隔离层内（`internal/transport/tcp` +
`internal/transport/legacytrpc` + `internal/transport/http/parity`），业务层不含旧帧解析。
每个旧入口的调用量注册在 `internal/transport/legacymetrics`，随 `/metrics` 抓取面暴露，
作为下线评估取数依据：

| 指标 | 标签 | 覆盖入口 |
|---|---|---|
| `legacy_adapter_tcp_frames_total` | `frame_type`、`result`（ok/unsupported/decode_error） | 旧 TCP 帧网关（注册/心跳/续签/DataSmall/large-data/物料帧） |
| `legacy_adapter_trpc_requests_total` | `service`、`method`、`transport`（json_http/binary） | 旧 tRPC JSON HTTP（`/trpc.*`）与 tRPC unary 二进制网关 |
| `legacy_adapter_parity_http_requests_total` | `route`（路由模板）、`code` | agent 监听器上的 parity HTTP 路由（主监听器另有全量 `app_http_*`） |

### 鉴权与审计对齐

- 旧 tRPC JSON/二进制入口沿用与新 REST 相同的 HS256 JWT：token 从 `X-Token` /
  `Authorization`（含 tRPC metadata 透传）取出后由适配层转发到新 REST 校验，不引入
  独立凭据体系。
- 旧入口写操作的审计与新协议同规则：`Audit` 中间件对 `/trpc.*` 路径按同一取法解析
  token 并记录操作者身份；无有效 token（节点内部 RPC、未登录）不产生审计记录，与
  新协议「只记录已认证请求」的边界一致。回归测试见
  `internal/transport/http/middleware/audit_test.go`。
- 旧 TCP 帧网关是 agent 接入面（注册/心跳/上报），对齐新协议 agent 端点语义：不做
  控制台审计；节点身份靠 mTLS 客户端证书（CN=agent_id）或一次性注册令牌。

### 弃用节奏（建议）

1. 现状：旧入口全量可用，响应已携带 `Deprecation: true` 与 `Warning: 299` 头
   （tRPC JSON/二进制入口），客户端可据此监控自身迁移。
2. 阶段一：观察 `legacy_adapter_*_total` 指标，按 service/method 排出迁移清单
   （连续 30 天零调用的方法先标记下线候选）。
3. 阶段二：调用方迁移到 `/api/v1` REST 后，按域关闭对应 tRPC 服务前缀与 TCP 帧
   类型（未桥接帧已回 `TypeError` 引导切 HTTP 模式）。
4. 阶段三：旧 TCP 监听器（`AGENT_TCP_LISTEN_ADDR`）与二进制网关
   （`LEGACY_TRPC_LISTEN_ADDR`）在调用量归零后从 bootstrap 移除。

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
  dropped_over_limit）+ 未知 data_type 计数。
- resource_id 已作为可选身份字段透传入库（对齐 #6 Resource Contract 的渐进迁移）。

## 全量路由清单统计（issue #13）

<!-- route-inventory:begin 以下内容由 go test ./internal/transport/http/routeinv -update 生成，勿手改 -->
清单文件：[`routes.json`](routes.json)（机器可读，共 438 条；每条含 method/path/domain/source/contract/auth/risk/listeners/handler）。
采集方式：构造不监听端口的 Hertz 实例，调用与生产相同的 `cmd/server/bootstrap.RegisterMainRoutes/RegisterAgentRoutes` 遍历路由树；
校验：`go test ./internal/transport/http/routeinv -run TestRoutesInventory`（CI 全量 `go test ./...` 覆盖），清单与实际注册不一致即判红；重新生成加 `-update`。

| 来源 source | 路由数 | 契约 contract | 说明 |
|---|---:|---|---|
| idl | 52 | idl | `idl/*.proto` 定义 + hz 生成（gen/http） |
| parity | 334 | manual | parity 层手写，契约只在代码里——IDL 迁移缺口 |
| legacy-mirror | 4 | legacy-mirror | `/repo/*` 仓库文件镜像（mirror 包） |
| legacy-trpc | 42 | legacy-mirror | `/trpc.*` 旧契约兼容入口（legacytrpc 包） |
| infra | 6 | infra | 探活 / 构建版本 / Prometheus 指标 |
| **合计** | **438** | | |

按域（domain = handler 所在源文件/包，未命中规则即判红）：

| 域 domain | 路由数 | 契约分布 |
|---|---:|---|
| agent | 11 | idl=9 manual=2 |
| agentca | 6 | manual=6 |
| ai | 20 | manual=20 |
| ai_proxy | 9 | manual=9 |
| alert_channels | 6 | manual=6 |
| alert_inbound | 2 | manual=2 |
| alerts | 9 | manual=9 |
| artifact | 12 | manual=12 |
| audit | 16 | legacy-mirror=2 manual=14 |
| auth | 7 | idl=4 legacy-mirror=2 manual=1 |
| bpf_telemetry | 3 | manual=3 |
| cluster | 2 | legacy-mirror=2 |
| command | 10 | idl=10 |
| command_extras | 3 | manual=3 |
| common | 8 | idl=2 legacy-mirror=6 |
| config | 1 | manual=1 |
| connection | 3 | manual=3 |
| diagnosis | 12 | legacy-mirror=2 manual=10 |
| events | 7 | manual=7 |
| favorite | 6 | legacy-mirror=2 manual=4 |
| health | 3 | idl=3 |
| infra | 8 | infra=6 legacy-mirror=2 |
| ingress | 11 | manual=11 |
| instance | 32 | legacy-mirror=2 manual=30 |
| k8s | 1 | manual=1 |
| metric | 15 | legacy-mirror=4 manual=11 |
| oidc | 6 | manual=6 |
| openapi | 2 | manual=2 |
| ops | 8 | manual=8 |
| org | 10 | manual=10 |
| permission | 2 | legacy-mirror=2 |
| plugin_data | 3 | manual=3 |
| project | 11 | idl=7 legacy-mirror=4 |
| relay | 12 | manual=12 |
| relay_acl | 5 | manual=5 |
| release | 3 | manual=3 |
| repository | 100 | idl=17 legacy-mirror=6 manual=77 |
| repository_node | 14 | legacy-mirror=8 manual=6 |
| resources | 3 | manual=3 |
| selfupdate | 4 | manual=4 |
| serviceaccount | 5 | manual=5 |
| storage_node_access | 3 | manual=3 |
| task_query | 3 | manual=3 |
| terminal | 7 | manual=7 |
| user | 2 | legacy-mirror=2 |
| verification | 5 | manual=5 |
| vuln | 7 | manual=7 |

鉴权分布：agent-token=23 inbound-token=2 metrics-token=1 node-token=6 public=24 trpc-token=42 user=340

风险分布：admin=32 read=189 write=217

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
