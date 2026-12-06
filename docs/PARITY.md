# 与旧 旧系统 的能力对齐矩阵

- 更新日期：2026-12-06
- 对照基线：`旧系统` 的 `manager/backend` + `tms/*` 与 `ocm-agent`
- 状态标记：✅ 已原生化 / 🟡 部分或简化 / ⛔ 未实现 / 🔁 旧控制面兼容代理

> 说明：旧控制面共约 165 个 tRPC 方法 + 18 个 tms/api HTTP 接口。本项目按域重写为 `/api/v1` 原生 REST，
> 不运行旧 footstone/sysdiagnose/msg-etl/AI，也不做 `/trpc.*` 反向代理；旧前端主入口已重定向到新控制台。

## 总览

| 领域 | 旧实现 | 新实现 | 状态 |
|---|---|---|---|
| 登录鉴权 | IdentifyAccount / 本地账号 / JWT | `/api/v1/auth/login`、`/me`，bcrypt + HS256 JWT | ✅ |
| 用户管理 | user.proto 10 RPC | 建用户/列用户（超管）；改密/搜索未迁移 | 🟡 |
| 项目/成员 | footstone project + role | 项目 CRUD、成员、项目角色 | ✅ |
| 菜单/权限 | ListMenus / HasPermission / allow | `/permissions/{menus,check,allow}`，覆盖式 UserPermission | 🟡 |
| 操作/浏览日志 | AddBrowseLog / ListBrowseLog | `audit_logs` + 写操作中间件 + `/audit/{logs,browse}` | ✅ |
| 实例/资产 | instance.proto 31 RPC | 节点注册/心跳/封禁；手工导入/批量导入导出/删除/资产编辑；项目/集群归属 | 🟡 |
| 集群 | Create/Modify/Delete/ListClusters | `/projects/:id/clusters` CRUD | ✅ |
| 实例清单 | 包/补丁/插件/系统参数/内核 | agent 上报 + `/agents/:id/inventory|packages`；IP 映射/快速搜索/集群映射导入 | ✅ |
| 节点概览 | Overview / 业务统计 | `/projects/:id/overview`（实例/在线/物理/虚拟/集群/仓库） | 🟡 |
| Agent 接入 | TCP+mTLS gateway | HTTP(S) 可选 mTLS、per-agent token、一次性注册令牌 | 🟡 |
| Agent 运维 | 6 种 action + ops_task | `/projects/:id/ops-tasks`、agent 拉取/回传；upgrade/config_push/config_fetch/restart/run_artifact/package_install | ✅（agent 需 enable_ops） |
| 物料 | file-svc CAS + 分片 | `/artifacts` 上传/分片/下载/删除；agent 物料下载 | ✅ |
| 命令助手 | sysdiagnose 11 RPC + 预编译动作 | 命令库/参数/批量下发/执行记录；7 个内置命令 | 🟡 |
| 指标 | os-monitor→Kafka→ClickHouse | HTTP agent 采集 + 旧 TCP DataSmall 解析 + `/agents/:id/metrics` + 项目查询/最新值 + 可选 ClickHouse | 🟡 |
| 整机监控/项目总览 | osportrait / msg-etl | 新控制台监控页（原始采样 + SVG 曲线） | 🟡 |
| 私有仓库基础 | repository.proto 73 RPC | 仓库/源 CRUD、检查、sync（gz/xz/zstd）、publish、revision、包索引、分发 | 🟡 |
| 仓库调度 | sync schedules | `/sync-schedule` upsert/pause/resume + 后台调度器；`sync-async/publish-async` 非阻塞入口 | ✅ |
| 仓库任务 | 任务/目标/日志/取消/重试 | 任务日志、详情、取消、重试；同步取消上下文 | ✅ |
| 仓库 GPG | 公钥库存/策略/包签名校验 | 公钥登记/列表/删除；包签名校验未实现 | 🟡 |
| 仓库上传 | 分片上传 10 RPC | 仓库包分片上传 + 元数据生成 + 发布 | ✅ |
| 仓库隔离/删除 | quarantine / delete preview/confirm | 手工隔离/解除/包删除 | 🟡 |
| 仓库库存 | export/import/validation report | 导出 CSV/JSON + preview/confirm 对账 | 🟡 |
| 仓库节点 | storage node/preflight/enrollment/allowlist/migrate | CRUD/probe/预检/注册令牌/安装源/allowlist/本地+远程迁移/远程 sync+publish/版本分发 | ✅ |
| 仓库 AI | 失败分析/反馈 | 未实现 | ⛔ |
| AI 聊天 | /api/v2/ai SSE | 原生 SSE + 会话/搜索/摘要/取消/模型/推荐问题/仓库分析 | ✅ |
| 旧 TCP 协议 | gateway 帧 + 存量 agent | 注册/心跳/证书续签；upgrade/run_artifact/restart/config_push/config_fetch/file_pull/package_install；DataSmall 指标解析入库；artifact 上传/下载帧 + CmdAck | ✅ |
| 数据迁移 | 旧 MySQL schema | `cmd/migrate-legacy`：用户/项目/集群/实例/仓库/审计/收藏/业务层级/部门 + ClickHouse 指标 | 🟡 |

## 安全默认值

- `SERVER_MODE=release` 时强制要求 `AUTH_JWT_SECRET`、`ADMIN_INITIAL_PASSWORD`（非 admin123）、
  `AGENT_REGISTER_TOKEN`；agent 监听器必须配置 TLS。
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

仍然未完成：仓库包体历史文件迁移（建议重新 sync）、旧 tRPC 契约的逐方法适配层（新控制台与外部调用方均走 `/api/v1`；只有确有旧 tRPC 客户端时才需要）。
