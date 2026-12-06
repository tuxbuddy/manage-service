# manage-service

旧系统 重构后的控制面服务。基于 **CloudWeGo Hertz + oekit 生产基线**（bootstrap 生命周期、middleware 标准栈、logx、core/config、metrics/tracing、gormx），API 由 IDL 生成。

> 这是 `tuxmanger` 三件套中的后端：`manage-service`（控制面）+ `manage-agent`（受管节点 agent）+ `manage-frontend`（管理台）。

## 当前进度

第一阶段已迁移 **受管节点资产域**（原 `tms/asset-manager` 的注册/心跳/准入状态语义）：

| 能力 | 说明 |
|---|---|
| 节点注册 | `POST /api/v1/agents/register`，按 `agent_uuid` 幂等；同一 MAC 属于其他 uuid 时返回 409 |
| 节点心跳 | `POST /api/v1/agents/:agent_id/heartbeat`，刷新 `last_seen_at`；blocked 节点返回 403 |
| 注册令牌 | `POST/GET /api/v1/agent-register-tokens`（仅超管）：签发一次性注册令牌（24h 缺省、可配 TTL），只存哈希、使用后绑定 agent |
| per-agent 令牌 | 注册响应签发 `agent_token`（只返回一次），心跳/仓库配置接口用 `X-Agent-Token` 校验；共享令牌仍兼容 |
| agent 专用监听 | `AGENT_HTTP_LISTEN_ADDR` 可额外开一个只暴露 agent 端点的端口，支持 TLS / mTLS（`AGENT_TLS_*` / `AGENT_CLIENT_CA_FILE` / `AGENT_REQUIRE_CLIENT_CERT`） |
| 客户端证书签发 | 配置 `AGENT_MTLS_CA_FILE`/`AGENT_MTLS_CA_KEY_FILE` 后，注册响应下发 CN=`agent_id` 的客户端证书；agent 后续 mTLS 请求按证书 CN 绑定路径 `agent_id` |
| 节点查询 | `GET /api/v1/agents/:agent_id`、`GET /api/v1/agents`（分页、状态过滤、关键字） |
| 准入状态 | `PATCH /api/v1/agents/:agent_id/status`（`allowed` / `blocked`） |

第二阶段已迁移 **登录鉴权 + 用户 + 项目与成员**（原 footstone 的 user / project / role 语义）：

| 能力 | 说明 |
|---|---|
| 登录 | `POST /api/v1/auth/login`，bcrypt 校验后签发 JWT（HS256，默认 24 小时） |
| 当前用户 | `GET /api/v1/auth/me` |
| 用户管理 | `POST /api/v1/users`、`GET /api/v1/users`（仅超级管理员） |
| 项目管理 | `POST/GET /api/v1/projects`、`GET/PATCH /api/v1/projects/:project_id` |
| 项目成员 | `POST/GET /api/v1/projects/:project_id/members`（项目管理员可加成员/改名，member 只读） |

权限模型：超级管理员（`is_super_admin`）可见全部项目、项目视图里 `my_role=global`；普通用户只能访问自己是成员的项目；项目内角色为 `admin` / `member`。除登录、健康检查与 agent 接入端点外，所有接口都要求 `Authorization: Bearer <token>`。

第三阶段已迁移 **私有软件仓库的仓库与上游源管理**，并从第一天带上包格式抽象：

| 能力 | 说明 |
|---|---|
| 建仓 | `POST /api/v1/projects/:project_id/repositories`，`package_format` 取 `rpm` / `deb`，`mirror_path` 项目内唯一 |
| 仓库查询 | `GET /api/v1/projects/:project_id/repositories`（分页、按 `package_format` 过滤、关键字） |
| 仓库详情/修改 | `GET/PATCH /api/v1/repositories/:repository_id`（改名、描述、启停） |
| 上游源 | `POST/GET /api/v1/repositories/:repository_id/sources`，URL 必须是 http(s) |
| 上游源检查 | `POST /api/v1/repositories/:repository_id/checks`：同步探测每个启用源（10s 超时、只读前 2KB），结果落任务记录（`success` / `partial` / `failed`，detail 含每源状态与耗时） |
| 仓库任务 | `GET /api/v1/repositories/:repository_id/tasks`：任务记录分页查询（`repository_tasks` 表，检查/同步共用） |
| 包同步 | `POST /api/v1/repositories/:repository_id/sync`：RPM 拉取 `repomd.xml` + `primary.xml.gz`；DEB 以源 URL 指向 `dists/<suite>`，解析 `Release` 后拉取各 component 的 `Packages.gz`。两者都解析包名/版本/架构/位置/校验和，**下载并校验包体到镜像目录**，最后整体替换包索引 |
| 包索引查询 | `GET /api/v1/repositories/:repository_id/packages`：分页 + 关键字（包名/摘要） |
| 元数据发布 | `POST /api/v1/repositories/:repository_id/publish`：RPM 生成 `repodata/primary.xml.gz` + `repomd.xml`；DEB 生成 `dists/stable/*/Packages(.gz)` + `Release`。版本目录不可变，`current` 软链原子切换；包体以硬链接进入版本目录 |
| GPG 签名 | 配置私钥后 RPM 生成 `repomd.xml.asc`，DEB 生成 `InRelease` / `Release.gpg`，公钥发布到版本内 `keys/`；签名使用 Go 原生 OpenPGP（不依赖系统 gpg） |
| 发布版本 | `GET /api/v1/repositories/:repository_id/revisions`：版本、包数、签名状态与摘要 |
| 节点配置 | `GET /api/v1/repositories/:repository_id/node-config`：按格式渲染 rpm（`/etc/yum.repos.d/*.repo` + `gpgcheck=1`）或 deb（`sources.list.d` + `signed-by`），返回文件与后续命令 |
| 节点分发 | `POST /api/v1/repositories/:repository_id/distributions`：把版本下发给指定节点（校验 OS 家族与架构）；`GET .../distributions` 查看状态 |
| agent 拉取/回报 | `GET /api/v1/agents/:agent_id/repository-configs` 与 `POST .../repository-configs/:distribution_id/ack`：agent 走 HTTP 拉取期望配置并回报 `applied` / `failed` |

对外仓库文件面（无 JWT，节点直接访问）：

```
GET /repo/<repository_id>/current/<path>                    # 跟随发布切换
GET /repo/<repository_id>/revisions/<revision_key>/<path>   # 不可变版本
```

权限：项目管理员（`admin`）或超级管理员可建仓、改名、加源、触发检查/同步/发布/分发；项目成员只读。当前上游同步要求 RPM 的 primary 为 gzip、DEB 的 Packages 为 gzip（xz/zstd 与按压缩格式协商待迁移）。DEB 发布统一为 `stable` suite / `main` component，上游多 component 会合并进 `main`；旧版本目录暂不做自动回收。

第四阶段已迁移 **命令助手（旧 sysdiagnose 的第一切片）**，用新 HTTP agent 通道替代旧 TMS 数据面，不依赖 Kafka / ClickHouse：

| 能力 | 说明 |
|---|---|
| 命令库 | `GET/POST /api/v1/projects/:project_id/commands`：项目自定义命令 + 平台内置命令（`project_id=0`、`builtin=true`，全局只读） |
| 命令详情/修改/删除 | `GET/PATCH/DELETE /api/v1/commands/:command_id`；自定义命令仅创建者或项目管理员可改 |
| 参数模板 | `params` 支持 `input` / `list`，模板用 `{name}` 占位；创建时校验占位符都有定义，下发时按 shell 单引号转义后渲染 |
| 内置命令 | 启动时补齐：Ping、查看文件尾部、磁盘使用率、系统概览、主机信息、CPU TOP、监听端口（代码即种子，版本升级自动刷新） |
| 批量下发 | `POST /api/v1/projects/:project_id/commands/:command_id/run`：一次请求生成多条 `command_actions`，共享 `batch_id` |
| 执行记录 | `GET /api/v1/projects/:project_id/command-actions`（状态/命令/节点/批次/关键字分页）；`GET /api/v1/command-actions/:action_id` 返回输出正文 |
| agent 拉取/回传 | `GET /api/v1/agents/:agent_id/command-tasks` 原子租约 pending → running；`POST .../command-tasks/:action_id/result` 回传 `success` / `failed` / `timeout`、exit_code 与输出 |
| 超时与幂等 | 等待下发超过 `command.pending_ttl_minutes` 或执行超过命令超时 + 60s 自动置 `timeout`；重复回传不覆盖终态 |

命令执行语义：agent 默认**不执行**命令，需显式配置 `control_plane.execute_commands: true`。输出按 `command.max_output_bytes` 截断；自定义命令内容上限 64 KiB，超时上限 `command.max_timeout_sec`。旧 sysdiagnose 的预编译制品、ClickHouse 回传历史、旧 TCP 帧兼容仍待后续切片。

状态语义与 TMS 保持一致：只有 `allowed` 的节点可以注册与心跳；`blocked` 节点在控制面恒为离线；在线状态由 `last_seen_at` 与离线阈值（默认 180 秒）推导，不落库。

## 架构

```
manage-service/
├── cmd/server/                 # 入口 + bootstrap（oekit 组合根：日志/指标/追踪/DB/优雅关停）
├── configs/                    # 本地配置（env 优先，CONFIG_PATH 可覆盖）
├── idl/                        # API 定义（hz 注解）
│   ├── api/api.proto           # hz 的 HTTP 注解扩展
│   └── http/                   # 业务 API（agent.proto / health.proto / common.proto）
├── gen/http/                   # hz 生成：router / handler / model（不要手改 router 与 model）
├── internal/
│   ├── app/agent/              # 应用层：注册、心跳、查询、状态（含在线判定）
│   ├── conf/                   # 配置加载与校验
│   ├── pkg/{errors,resp}/      # BizError 载体与统一响应信封
│   └── repo/db/                # gormx + SQLite/MySQL/PG；model / dao / 迁移
├── scripts/gen.sh              # hz 代码生成封装
└── Makefile                    # build / run / test / gen-http-update / tools-install
```

约定：

- **错误出口唯一**：业务错误一律 `internal/pkg/errors` 的 BizError，handler 用 `resp.Fail`（底层 `oekit/middleware.Fail`）输出；不要混用两套 errors。
- **响应信封自管**：响应体统一 `{code, message, data}`（`resp.Success` / `resp.PageData`），middleware 以 `DisableResponseWrap` 运行。
- **生成代码边界**：`gen/http/router` 与 `gen/http/model` 由 hz 维护；handler 由 hz 生成骨架后填业务逻辑（重跑 `gen-http-update` 不会覆盖已有 handler）。
- **健康探针**：`/ping`（存活）、`/health`（依赖检查，含 DB）、`/buildVersion` 由 oekit 注册；`/ready`、`/live`、`/version` 见 `idl/http/health.proto`；`/metrics` 为 Prometheus 抓取面。

## 快速开始

```bash
cp configs/config.yaml.example configs/config.yaml   # 按需改端口/DB
make build          # => bin/manage-service
make run            # 默认 0.0.0.0:18080，SQLite ./data/app.db
```

生成发布签名私钥（任选其一；服务只读取 ASCII-armored 私钥）：

```bash
# 已有 GPG 密钥
gpg --armor --export-secret-keys <KEY_ID> > ./data/repo-signing-key.asc
export REPOSITORY_SIGNING_KEY_FILE=$PWD/data/repo-signing-key.asc
export REPOSITORY_SIGNING_KEY_NAME=manage-service

# 同步 → 发布 → 查看节点配置
curl -s -X POST http://127.0.0.1:18080/api/v1/repositories/1/sync    -H "Authorization: Bearer $TOKEN"
curl -s -X POST http://127.0.0.1:18080/api/v1/repositories/1/publish -H "Authorization: Bearer $TOKEN"
curl -s http://127.0.0.1:18080/api/v1/repositories/1/node-config     -H "Authorization: Bearer $TOKEN"
```

冒烟：

```bash
# 登录（首次启动自动创建 admin，初始密码见配置 admin_initial_password，缺省 admin123）
TOKEN=$(curl -s -X POST http://127.0.0.1:18080/api/v1/auth/login \
  -H 'Content-Type: application/json' -d '{"username":"admin","password":"admin123"}' \
  | python3 -c 'import json,sys;print(json.load(sys.stdin)["data"]["token"])')

# 带令牌访问受保护接口
curl -s http://127.0.0.1:18080/api/v1/projects -H "Authorization: Bearer $TOKEN"

curl -s -X POST http://127.0.0.1:18080/api/v1/agents/register \
  -H 'Content-Type: application/json' \
  -d '{"agent_uuid":"uuid-1","hostname":"node-a","ip":"10.0.0.11","mac":"aa:bb:cc:dd:ee:01","os_family":"debian","os_version_id":"24.04"}'

curl -s -X POST http://127.0.0.1:18080/api/v1/agents/1/heartbeat -H 'Content-Type: application/json' -d '{}'
curl -s 'http://127.0.0.1:18080/api/v1/agents?page=1&page_size=20'
curl -s -X PATCH http://127.0.0.1:18080/api/v1/agents/1/status -H 'Content-Type: application/json' -d '{"status":"blocked"}'
```

## 配置

| 配置项 | 环境变量 | 默认值 | 说明 |
|---|---|---|---|
| `server.port` | `SERVER_PORT` | `18080` | 监听端口 |
| `database.driver` | `DB_DRIVER` | `sqlite` | `sqlite` / `mysql` / `postgres` |
| `database.db_name` | `DB_NAME` | `./data/app.db` | SQLite 文件路径 |
| `agent.offline_threshold_sec` | `AGENT_OFFLINE_THRESHOLD_SEC` | `180` | 超过该秒数无心跳判定离线 |
| `agent.register_token` | `AGENT_REGISTER_TOKEN` | 空（放行 + 告警） | 共享 agent 令牌；非空时注册/心跳必须携带 `X-Agent-Token` 或一次性 `X-Register-Token` |
| `agent.http_listen_addr` | `AGENT_HTTP_LISTEN_ADDR` | 空（不启用） | agent 专用监听地址，如 `:18081`；只暴露注册/心跳/仓库配置端点 |
| `agent.tls_cert_file` | `AGENT_TLS_CERT_FILE` | 空 | agent 监听器 TLS 证书 |
| `agent.tls_key_file` | `AGENT_TLS_KEY_FILE` | 空 | agent 监听器 TLS 私钥 |
| `agent.client_ca_file` | `AGENT_CLIENT_CA_FILE` | 空 | 客户端证书 CA（提供即校验，mTLS） |
| `agent.require_client_cert` | `AGENT_REQUIRE_CLIENT_CERT` | `false` | 非注册端点强制要求客户端证书，并校验 CN=`agent_id` |
| `agent.mtls_ca_file` | `AGENT_MTLS_CA_FILE` | 空 | 签发 agent 客户端证书的 CA 证书 |
| `agent.mtls_ca_key_file` | `AGENT_MTLS_CA_KEY_FILE` | 空 | 签发 CA 私钥 |
| `agent.mtls_cert_ttl_hours` | `AGENT_MTLS_CERT_TTL_HOURS` | `8760` | 签发客户端证书有效期 |
| `auth.jwt_secret` | `AUTH_JWT_SECRET` | 空（开发密钥 + 告警） | JWT 签名密钥，生产必须设置 |
| `auth.token_ttl_hours` | `AUTH_TOKEN_TTL_HOURS` | `24` | 令牌有效期 |
| `auth.admin_initial_password` | `ADMIN_INITIAL_PASSWORD` | 空（admin123 + 告警） | 首次启动创建 admin 的密码 |
| `repository.publish_root` | `REPOSITORY_PUBLISH_ROOT` | `./data/publish` | 包体、元数据与发布版本的落盘根目录 |
| `repository.public_base_url` | `REPOSITORY_PUBLIC_BASE_URL` | 空（按请求推导） | 节点访问仓库的基地址，如 `http://10.0.0.5:18080` |
| `repository.signing_key_file` | `REPOSITORY_SIGNING_KEY_FILE` | 空（不签名 + 告警） | ASCII-armored OpenPGP 私钥路径 |
| `repository.signing_key_passphrase` | `REPOSITORY_SIGNING_KEY_PASSPHRASE` | 空 | 私钥口令（明文私钥留空） |
| `repository.signing_key_name` | `REPOSITORY_SIGNING_KEY_NAME` | `manage-service` | 公钥名，用于 `RPM-GPG-KEY-<name>` 与 apt keyring |
| `repository.max_package_bytes` | `REPOSITORY_MAX_PACKAGE_BYTES` | `2147483648` | 单个包体上限 |
| `repository.download_workers` | `REPOSITORY_DOWNLOAD_WORKERS` | `4` | 同步时并发下载数 |
| `command.default_timeout_sec` | `COMMAND_DEFAULT_TIMEOUT_SEC` | `120` | 自定义命令默认超时 |
| `command.max_timeout_sec` | `COMMAND_MAX_TIMEOUT_SEC` | `900` | 单条命令最大超时 |
| `command.max_output_bytes` | `COMMAND_MAX_OUTPUT_BYTES` | `262144` | 单节点回传输出上限（超出截断） |
| `command.pending_ttl_minutes` | `COMMAND_PENDING_TTL_MINUTES` | `60` | pending 等待 agent 拉取的最长时间 |
| `log.level` | `LOG_LEVEL` | `info` | 日志级别 |
| — | `CONFIG_PATH` | — | 指定 YAML 路径（默认读 `configs/config.yaml`） |

## 代码生成与测试

```bash
make tools-install                      # go install hz / kitex
make gen-http-update IDL=http/agent.proto   # 改 IDL 后重新生成
make gen-http-update-all

make test                               # go test ./... -count=1
make vet
```

单测覆盖：注册幂等与校验、同 MAC 冲突、封禁节点拒绝注册/心跳、心跳刷新与离线判定、分页/过滤/关键字、路径参数解析；登录成功/失败/禁用、非法与跨密钥令牌、用户创建与列表权限；项目创建/可见性/成员角色/越权拒绝/分页过滤。

## 从旧项目迁移的映射

| 旧实现 | 新位置 | 说明 |
|---|---|---|
| `tms/asset-manager`（资产白名单、注册、状态） | `internal/app/agent` + `model.Agent` | 保留 `allowed` / `blocked` 语义 |
| `manager/backend` footstone（用户 / 项目 / 角色） | `internal/app/auth` + `internal/app/project` | JWT 登录、超级管理员、项目 admin/member |
| `manager/backend` 私有软件仓库（仅 RPM/dnf） | `internal/app/repository` | 仓库与上游源管理，`package_format` 显式区分 rpm / deb |
| `tms/heartbeat`（心跳与在线状态） | `internal/app/agent` 的在线判定 | 合并资产状态：blocked 恒离线 |
| `manager/backend` 的响应信封与错误码 | `internal/pkg/{resp,errors}` | BizError + `mw.Fail` |
| 手写路由 | `idl/http/agent.proto` + hz 生成 | IDL 驱动 |

尚未迁移（后续阶段）：

1. **agent 接入协议**：HTTP 注册/心跳/仓库配置、一次性注册令牌、per-agent 令牌与 mTLS 已落地；仍待旧 agent 的 TCP 帧协议兼容层与指标/任务上报通道。
2. **命令助手 / sysdiagnose**；以及细粒度权限（审计、操作记录）。
3. **指标管道**：Kafka / ClickHouse 写入（旧 data-proxy / msg-etl）。
4. **多租户与审计**：旧 `module_id` 权限模型在服务端的落地。
5. **仓库增强**：上游 xz/zstd 索引、按 suite/component 保留 deb 结构、旧发布版本回收。

## 开发约定

- Go 1.26+（`go.mod` 声明）；oekit 模块按需 `make oekit-get` 拉齐。
- 不要手改 `gen/http/router`、`gen/http/model` 与 `.hz`；改 IDL 后重新生成。
- 新增领域：`idl/http/<domain>.proto` → 生成 → `internal/app/<domain>` → `internal/repo/db/{model,dao}` → 在 `db.AutoMigrate` 注册模型。
## 第五阶段起：实例/运维/物料/指标/审计/仓库对齐

2026-12-06 在原四个切片之上补齐了以下原生化能力（详见 [docs/PARITY.md](docs/PARITY.md)）：

| 能力 | 接口 | 说明 |
|---|---|---|
| 集群 | `GET/POST /projects/:id/clusters`、`PATCH/DELETE /clusters/:id` | 项目内集群 CRUD，删除前校验是否仍有节点 |
| 项目概览 | `GET /projects/:id/overview` | 实例/物理/虚拟/在线/离线/未装 Agent/封禁/集群/仓库统计 |
| 资产导入导出 | `POST /projects/:id/agents/import`、`GET .../agents/export?format=csv`、`POST .../batch-delete` | 手工导入未装 agent 的资产；agent 注册后按 MAC 认领 |
| 资产编辑/删除 | `PATCH /agents/:id/asset`、`DELETE /agents/:id` | 固资/SN/负责人/业务线/部门等字段 |
| 节点清单 | `POST /agents/:id/inventory`、`GET /agents/:id/inventory|packages` | agent 上报软件包/系统参数，服务端事务替换 |
| 运维任务 | `POST/GET /projects/:id/ops-tasks`、`GET /ops-tasks/:id`、`.../cancel|retry`、agent `GET .../ops-tasks` + 结果回传 | upgrade / config_push / config_fetch / restart / run_artifact / package_install |
| 物料 | `/api/v1/artifacts` 上传/分片/下载/删除、agent 下载 | sha256 CAS，同内容去重 |
| 指标 | agent `POST /agents/:id/metrics`、`GET /projects/:id/metrics|metrics/names`、`GET /agents/:id/metrics/latest` | 内置 CPU/内存/磁盘/网络采集，原始采样查询 |
| 审计/权限 | `GET /audit/logs`、`POST /audit/browse`、`/permissions/{menus,check,allow}`、用户覆盖权限 | 写操作中间件自动记录 |
| 仓库运维 | 删除仓库、源更新/删除、任务日志/取消/重试、定时同步、GPG 公钥、隔离/包删除、库存导出、包安装 | 调度器随进程启动 |

同步元数据现支持 **gzip / xz / zstd**；仓库同步任务支持取消与日志。

### 旧控制面接口策略

旧 tRPC 接口不再通过代理复用：新控制台全部走 `/api/v1` 原生 REST；旧前端主入口/详情页已重定向到新控制台。需要逐方法对齐旧 tRPC 契约时，按 `docs/PARITY.md` 的域清单补齐适配层，而不是运行旧 footstone/sysdiagnose。

## 第二轮补齐（2026-12-06）

- **旧 TCP 协议兼容**：`AGENT_TCP_LISTEN_ADDR` 启动 mTLS 帧网关，支持旧 agent 注册/心跳/证书续签/DataSmall ACK；任务与文件帧返回明确错误，存量 agent 建议切 `control_plane`。
- **CRL**：封禁即吊销证书；`GET /api/v1/agent-ca/crl` 提供 CRL，mTLS 握手校验；CA 需带 `crlSign` KeyUsage。
- **ClickHouse 指标**：`CLICKHOUSE_URL` 等变量启用，自动建表；未配置时仍用关系库。
- **原生 AI**：`AI_BASE_URL/AI_API_KEY/AI_MODEL`；`/api/v1/ai/*` SSE 对话与仓库分析；前端 `/manage/ai`。
- **仓库上传/导入/多 suite**：包分片上传、库存 preview/confirm、DEB 按 suite/component 发布。
- **远程仓库节点**：`cmd/repository-node` 在存储节点运行，接收逐文件导入，并提供 `/sync`、`/publish` 远程计算；manage-service 新增 `/repositories/:id/{sync-remote,publish-remote}`。
- **旧库迁移**：`go run ./cmd/migrate-legacy -source 'user:pass@tcp(...)/footstone?parseTime=true' -dry-run`；可选 `-clickhouse-source/-clickhouse-target` 迁移 `msg_etl.os_monitor` 指标。
