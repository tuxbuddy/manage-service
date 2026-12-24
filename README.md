# manage-service

旧系统 重构后的控制面服务。基于 **CloudWeGo Hertz + oekit 生产基线**（bootstrap 生命周期、middleware 标准栈、logx、core/config、metrics/tracing、gormx），API 由 IDL 生成。

> 这是 `tuxmanger` 三件套中的后端：`manage-service`（控制面）+ `manage-agent`（受管节点 agent）+ `manage-frontend`（管理台）。
>
> **产品定位**：**分布式系统观测与健康管理服务**（TuxBuddy Manage 产品线控制面）——Linux 系统观测/诊断/健康管理的统一控制面，Kubernetes 只读观测接入。组织定位见 [TuxBuddy#8](https://github.com/tuxbuddy/TuxBuddy/issues/8)。

Manage 维护账号、部门成员和角色。可选的 [Ark](https://github.com/tuxbuddy/ark) 通过内部接口实时核对台账访问权限。配置和退出流程见[会话说明](docs/AUTH_COOKIE_SESSION.md#ark-部门授权与统一退出)。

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

命令执行语义：agent 默认**不执行**命令，需显式配置 `control_plane.execute_commands: true`。输出按 `command.max_output_bytes` 截断；自定义命令内容上限 64 KiB，超时上限 `command.max_timeout_sec`。旧 TCP 帧协议已支持注册/心跳/续签/任务/物料/DataSmall/大数据帧；旧 sysdiagnose 的预编译制品与 ClickHouse 回传历史由命令库/指标元数据迁移承接。

状态语义与 TMS 保持一致：只有 `allowed` 的节点可以注册与心跳；`blocked` 节点在控制面恒为离线；在线状态由 `last_seen_at` 与离线阈值（默认 180 秒）推导，不落库。

第五阶段已交付 **告警中心**（规则/实例引擎在 issue #10/#37/#38 已有，本阶段补通知渠道与规则模板）：

| 能力 | 说明 |
|---|---|
| 通知渠道 | `GET/POST /api/v1/alert-channels`、`PUT/DELETE /api/v1/alert-channels/:id`、`POST .../test`（仅超管）：webhook / email(SMTP) / dingtalk / wecom / feishu；配置含密钥类字段落库 `alert_channels`，API 输出脱敏 `******`，更新时提交脱敏占位或空值表示保留原密钥 |
| 多渠道分发 | 告警触发/恢复/失败均向全部启用渠道发送（旧 `ALERT_WEBHOOK_URL` 仍作为额外 Webhook 通道兼容）；失败写回告警实例 `notify_error`，不吞告警 |
| 规则模板 | `GET /api/v1/alert-rule-presets`：CPU/内存/磁盘使用率与 1 分钟负载阈值模板（前端「从模板创建」） |

第六阶段已交付 **远程终端（会话式 shell）**：

| 能力 | 说明 |
|---|---|
| 浏览器面 | `POST /api/v1/terminal/sessions`（按节点所属项目鉴权）、`GET .../output?after_id=`（游标增量）、`POST .../input`（1–4 KiB 行输入）、`POST .../close`；全部落库可审计 |
| agent 面 | `GET /api/v1/agents/:id/terminal-work`（活跃会话 + 未投递输入，领取即标记）与 `POST .../terminal-output`（输出片段 / shell 退出），双监听器注册；节点侧门控 `execute_commands && enable_terminal`（默认关） |
| 会话治理 | 同一操作者 + 节点新会话顶替旧会话；30 分钟无活动自动关闭（防僵尸 shell）；输入/输出/会话记录保留 7 天（`terminal-retention` 后台清理）；会话式 shell 不支持 vim/top 等全屏交互程序 |

第七阶段已交付 **轻量分层指标存储（简易监控零额外组件）**：关系库路径默认原始样本 48h 短保留
（`METRIC_RAW_RETENTION_HOURS`），后台 rollup worker 生成 5m/1h 汇总（`metric_rollups`，游标
推进 + 幂等合并）并维护每节点×指标最新值缓存（`metric_latest`）；长窗口查询/聚合按窗口自动
选层（近期原始、远期汇总），原始样本清理改分批删除防长锁；`CLICKHOUSE_URL` 保留为大规模/
长保留的可选项（启用后 rollup worker 自动让位）。

## 架构

```
manage-service/
├── cmd/server/                 # 入口 + bootstrap（oekit 组合根：日志/指标/追踪/DB/优雅关停）
├── etc/                        # 本地配置（env 优先，etc/config-{env}.yaml / CONFIG_PATH 可覆盖）
├── idl/                        # API 定义（hz 注解）
│   ├── api/api.proto           # hz 的 HTTP 注解扩展
│   ├── http/                   # 业务 API（agent.proto / health.proto / common.proto）
│   └── manage_rpc.thrift       # 对内 RPC 契约（Kitex/Thrift）
├── gen/http/                   # hz 生成：router / handler / model（不要手改 router 与 model）
├── kitex_gen/                  # kitex 生成：对内 RPC 的 model / client / server（勿手改）
├── internal/
│   ├── app/agent/              # 应用层：注册、心跳、查询、状态（含在线判定）
│   ├── conf/                   # 配置加载与校验
│   ├── pkg/{errors,resp}/      # BizError 载体与统一响应信封
│   ├── repo/db/                # gormx + SQLite/MySQL/PG；model / dao / 迁移
│   └── transport/
│       ├── http/               # 对外 Hertz 面
│       ├── rpc/                # 对内 Kitex 面：handler（复用 HTTP 面同一批领域服务）
│       └── rpcserver/          # 对内 RPC 服务面装配 + NNS 注册发现
├── sdk/                        # 独立 Go 模块、Fuxi 主机预检与命令行工具
├── rpcx/                       # 对内 RPC 客户端适配（NNS 发现 / 静态回退 / trace 透传）
├── scripts/gen.sh              # hz 代码生成封装
└── Makefile                    # build / run / test / gen-http-update / tools-install
```

约定：

- **错误出口唯一**：业务错误一律 `internal/pkg/errors` 的 BizError，handler 用 `resp.Fail`（底层 `oekit/middleware.Fail`）输出；不要混用两套 errors。
- **响应信封自管**：响应体统一 `{code, message, data}`（`resp.Success` / `resp.PageData`），middleware 以 `DisableResponseWrap` 运行。
- **生成代码边界**：`gen/http/router` 与 `gen/http/model` 由 hz 维护；handler 由 hz 生成骨架后填业务逻辑（重跑 `gen-http-update` 不会覆盖已有 handler）。
- **健康探针**：`/ping`（存活）、`/health`（依赖检查，含 DB）、`/buildVersion` 由 oekit 注册；`/ready`、`/live`、`/version` 见 `idl/http/health.proto`；`/metrics` 为 Prometheus 抓取面。

### Fuxi 和其他服务接入

[独立 Go SDK 与流水线示例](sdk/README.md) 支持单项目批量主机预检、资产分页、仓库任务和已有命令的状态查询。SDK v0.1.0 对应服务端 v0.6.0。主机预检使用单独的 `agents:observe` 凭据。

```bash
go get github.com/tuxbuddy/manage-service/sdk/rpc@v0.1.0
go install github.com/tuxbuddy/manage-service/sdk/cmd/tuxbuddy-preflight@v0.1.0
```

已配置 `TUXBUDDY_URL`、`TUXBUDDY_API_KEY_FILE` 和 `FUXI_TARGET_ENV` 的外部流水线可以运行 `tuxbuddy-preflight -fuxi sdk/examples/fuxi.json -unit worker`。服务间调用复用 NNS 客户端，接入 `sdk/rpc` 和 `sdk/fuxi`。

### 对内 RPC 服务面（服务间调用）

服务间调用一律 Kitex（本仓 `internal/transport/rpc` 和 `sdk/rpc`），对外一律 Hertz
（`internal/transport/http`）。两套传输**共用同一批领域服务实例**
（`internal/app/services`），领域逻辑不重复实现。

| 项 | 口径 |
|---|---|
| 契约 | `idl/manage_rpc.thrift`（namespace `manageapi`） |
| 生成 | `make gen-manage-rpc` 同步生成服务端和独立 SDK 契约 |
| 端口 | RPC 9090（HTTP 另口，默认 18080） |
| 发现名 | `manage-service-rpc`（与 HTTP 发现名 `manage-service` 分离） |
| 开关 | `RPC_ENABLED=true`（默认关闭，本地开发无需暴露） |
| 服务发现 | oekit NNS 门面（`oekit/nns` + `oekit/nns/nacos`），注册延迟到就绪门之后，关停先反注册 |
| 鉴权 | 服务身份中间件（issue #19 判据 4）：metadata `x-api-key` 携带 #17 服务账号密钥（与 HTTP `X-API-Key` 同一 store/同一 scope 口径），**不复用人类 JWT**；缺凭据拒绝、探活 `Ping` 豁免；审计 operator 落合成主体 `svc:<name>` |

旧版 `rpcx/` 客户端保留供已有调用方继续使用。新接入见 [SDK 指南](sdk/README.md)。

```go
import "github.com/tuxbuddy/manage-service/rpcx"

opts := []rpcx.Option{
    rpcx.WithFallbackAddr("manage-service:9090"),
    rpcx.WithAPIKey(os.Getenv("MANAGE_API_KEY")), // 服务账号密钥（msk_...）
}
if sc := nnsClient; sc != nil {
    opts = append(opts, rpcx.WithNNS(sc))
}
cli, err := rpcx.NewClient(opts...)
```

NNS 开启后按发现名发现实例（降级链：静态 → mock → 缓存 → discoverer → 降级缓存）；
未开启时回退静态地址。客户端侧还做**零权重归一**（NNS 无权重字段，而 kitex WRR
会丢弃零权重实例）与 **trace_id 跨 Kitex 边界透传**（TTHeader 持久 metainfo）。

## 快速开始

```bash
cp etc/config.yaml.example etc/config.yaml   # 按需改端口/DB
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
| 旧 tRPC 二进制监听 | `LEGACY_TRPC_LISTEN_ADDR` | 空（不启用） | 旧 tRPC unary 帧监听地址，如 `:19090`；protobuf/json 序列化 |
| 旧 tRPC 默认令牌 | `LEGACY_TRPC_DEFAULT_TOKEN` | 空 | 旧客户端不携带鉴权 metadata 时注入的 JWT；建议仅监听内网 |
| 旧 tRPC TLS 证书 | `LEGACY_TRPC_TLS_CERT_FILE` | 空 | 二进制网关 TLS 证书；与 `LEGACY_TRPC_TLS_KEY_FILE` 同时设置启用 TLS |
| 旧 tRPC TLS 私钥 | `LEGACY_TRPC_TLS_KEY_FILE` | 空 | 二进制网关 TLS 私钥 |
| 旧 tRPC 客户端 CA | `LEGACY_TRPC_CLIENT_CA_FILE` | 空 | 配置后校验客户端证书 |
| 旧 tRPC 强制 mTLS | `LEGACY_TRPC_REQUIRE_CLIENT_CERT` | `false` | `true` 时强制客户端证书 |
| `database.driver` | `DB_DRIVER` | `sqlite` | `sqlite` / `mysql` / `postgres` |
| `database.db_name` | `DB_NAME` | `./data/app.db` | SQLite 文件路径 |
| `redis` | `REDIS_ADDR` | 空（不启用） | Redis 共享缓存地址（`host:port`）。多副本部署配置；单机未配置时 agent 鉴权快照与心跳节流自动使用进程内 map 缓存，无需 Redis 组件 |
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
| `relay.cert_issuance_enabled` | `RELAY_CA_ISSUE_ENABLED` | `false` | 中继节点控制面证书签发/续签/吊销总开关（复用 agent CA；关闭时接口不可用、页面仅手工路径模式） |
| `relay.cert_ttl_hours` | `RELAY_CERT_TTL_HOURS` | `168` | 控制面签发的中继节点证书有效期（小时，短有效期 + 到期前自动续签） |
| `relay.acl_enabled` | `RELAY_ACL_ENABLED` | `false` | 中继访问控制 ACL 总开关（开启后清单渲染 acl 段，默认拒绝/deny 优先；关闭时与 r32 一致） |
| `relay.audit_enabled` | `RELAY_AUDIT_ENABLED` | `false` | 中继 OPEN 审计总开关（入口节点采集并批量上报，关闭时零采集零存储） |
| `relay.audit_retention_days` | `RELAY_AUDIT_RETENTION_DAYS` | `7` | OPEN 审计保留天数（后台周期清理） |
| `relay.ingress_enabled` | `RELAY_INGRESS_ENABLED` | `false` | manage-service 进程内中继入口总开关（manage-service#83；关闭时零 goroutine/零监听/零连接，接口不可用）。开启后按项目配置 `relay_ingress_configs` 热启动入口节点，`GET/PUT /api/v1/projects/:project_id/relay/ingress`，代理 `ANY /api/v1/projects/:project_id/relay/ingress/proxy/*path?target=&service=`，ACL 复用 `relay_acl_rules`、OPEN 审计直写 `relay_open_events` |
| `agent_release.manifest_path` | `AGENT_RELEASE_MANIFEST_PATH` | 空 | 静态预签名清单文件（与 `AGENT_RELEASE_MANIFEST_URL` 二选一），`GET /api/v1/agent-releases/manifest` 校验结构后原样转发（manage-agent#38 M4） |
| `agent_release.manifest_url` | `AGENT_RELEASE_MANIFEST_URL` | 空 | 上游发布存储 URL；控制面只校验结构并转发，不重签、不改写 |
| `agent_release.cache_ttl_sec` | `AGENT_RELEASE_CACHE_TTL_SEC` | `60` | 清单源缓存秒数（0=每次回源）；上游断开时降级用陈旧缓存并标 `stale` |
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
| — | `CONFIG_ENV` | `local` | 未设 `CONFIG_PATH` 时读取 `etc/config-{env}.yaml`（`etc/config.yaml` 优先） |
| — | `CONFIG_PATH` | — | 显式指定 YAML 路径（默认读 `etc/config.yaml` / `etc/config-{env}.yaml`） |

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

仍然存在的边界（非阻塞）：

1. **旧 tRPC 契约**：新控制台与文档走原生 `/api/v1`；旧客户端可用 `/trpc.manage.*` JSON 入口或 `LEGACY_TRPC_LISTEN_ADDR` 二进制 unary 网关，167 个旧方法均映射到新 REST，不运行旧控制面。
2. **细粒度 RBAC**：旧版本身没有；当前保持超管 + 项目 admin/member 模型，用户级菜单/路径覆盖权限通过 `/permissions/allow` 维护。
3. **仓库 revision 回收**：由 `REPOSITORY_REVISION_KEEP` 控制，默认保留最近 10 个版本。
4. **旧版生态**：不再运行 footstone / sysdiagnose / msg-etl / Kafka / Redis 依赖链，数据迁移见下节。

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

旧 tRPC 接口不再通过代理复用：新控制台全部走 `/api/v1` 原生 REST，旧前端主入口/详情页已重定向到新控制台。旧客户端可走 `/trpc.manage.*` JSON 入口，或设置 `LEGACY_TRPC_LISTEN_ADDR=:19090` 使用旧 tRPC 二进制 unary 帧（protobuf/json 双序列化）；两种入口逐方法映射到新 REST，覆盖旧协议 167/167 个方法，不运行旧 footstone/sysdiagnose/msg-etl。二进制网关鉴权读取 metadata `X-Token`/`Authorization`，也支持 `LEGACY_TRPC_DEFAULT_TOKEN` 注入。repositorynode 旧 mTLS 内部 RPC 改由节点 token 认证，详见 `docs/PARITY.md`。

## 第二轮补齐（2026-12-06）

- **旧 TCP 协议兼容**：`AGENT_TCP_LISTEN_ADDR` 启动 mTLS 帧网关，支持旧 agent 注册/心跳/证书续签/任务/物料/DataSmall；当前已补齐 large-data（0x10–0x17）与真实 `SmallDataRequest` 解包。
- **CRL**：封禁即吊销证书；`GET /api/v1/agent-ca/crl` 提供 CRL，mTLS 握手校验；CA 需带 `crlSign` KeyUsage。
- **ClickHouse 指标**：`CLICKHOUSE_URL` 等变量启用，自动建表；未配置时仍用关系库。
- **原生 AI**：`AI_BASE_URL/AI_API_KEY/AI_MODEL`；`/api/v1/ai/*` SSE 对话与仓库分析；前端 `/manage/ai`。
- **仓库上传/导入/多 suite**：包分片上传、库存 preview/confirm、DEB 按 suite/component 发布。
- **远程仓库节点**：`cmd/repository-node` 在存储节点运行，接收逐文件导入，并提供 `/sync`、`/publish` 远程计算；manage-service 新增 `/repositories/:id/{sync-remote,publish-remote}`。
- **旧库迁移**：`go run ./cmd/migrate-legacy -source 'user:pass@tcp(...)/footstone?parseTime=true' -dry-run`；可选 `-clickhouse-source/-clickhouse-target` 迁移指标，`-mirror-root` 复制旧仓库包体并自动 publish，`-task-db` 迁移 task-manager 的 `ops_tasks/task_targets`。


## 第三轮补齐（2026-12-06）

- **Agent 插件管理（新契约）**：旧控制面没有完整暴露，属于 agent 侧能力。agent 清单上报插件 `enabled/cron/running/last_exit_code/last_message`；新增 `plugin_action` 运维任务（list/status/run/stop/enable/disable），启停会回写插件 YAML 并按需重排 cron；HTTP 控制面模式下插件管理器也会启动。控制台新增 `/manage/plugins` 与实例详情“插件”页签。
- **AI 附件**：`ai_attachments` 表 + 落盘存储，支持上传/列表/下载/删除；聊天时文本类附件按 64 KiB/个注入模型上下文，消息详情回显附件。配置：`AI_ATTACHMENT_DIR`、`AI_MAX_ATTACHMENT_BYTES`、`AI_MAX_ATTACHMENTS`、`AI_ATTACHMENT_TEXT_BYTES`。
- **前端深化**：新增实例详情页（`/manage/instances/:id`，概览/资产/软件清单/插件/监控/运维任务/命令记录）；监控页改为多指标小图 + 最新值统计卡 + 时间范围。
- **数据迁移长尾**：`cmd/migrate-legacy` 支持旧仓库包体（`-mirror-root`）、旧分发目标、旧 taskmanager 任务历史（`-task-db`）；包体迁移会生成可发布的 primary 元数据并自动 publish。
- **工程化**：Playwright 浏览器 E2E、旧 TCP agent 协议 E2E（`make e2e-legacy-tcp`）、真实 MySQL/ClickHouse/rpmkeys 集成（`make e2e-real`）、压测工具（`make loadtest`）。


## 第四轮补齐（2026-12-06）

- **仓库 AI 历史/反馈**：分析结果落库，支持历史列表、上下文复用与反馈评分；控制台仓库运维页可直接触发与查看。
- **指标增强**：服务端时间桶聚合（avg/min/max/sum/count）、tag 值查询、指标中文名/单位/描述与 tag 元数据；监控页使用聚合数据与中文标签。
- **实例统计**：集群内核分布与业务实例计数接口及实例页展示。
- **插件安装/卸载**：artifact 安装到 `<data_dir>/plugins/bin`，YAML 自动写入 `exec_path`/`enable`，安装/卸载后重启 agent 重载插件。
- **附件能力**：未发送附件 TTL 清理；docx/pdf 文本抽取注入 AI。
- **仓库长尾**：上传暂停/恢复、分发详情/导出、任务诊断下载、节点物料、命令预览。
- **迁移补齐**：用户 email、多 IP、GPG、同步计划、存储节点、allowlist、隔离状态、仓库任务、txsql 历史、指标元数据。
- **前端清理与补齐**：旧页面路由下线，`/result` 重定向；新增权限覆盖、上游模板、包上传、库存导入、预检/迁移、节点物料、AI、allowlist、安装源、注册令牌 UI。
- **工程化**：CI workflow、`test-race`/`test-cover`、5 条 Playwright E2E、真实 MySQL 控制面与旧 MySQL schema 迁移测试、metrics 写压测、systemd/部署文档（`deploy/README.md`）。

## 第五轮补齐（2026-12-06）

- **revision 自动回收**：`REPOSITORY_REVISION_KEEP`（默认 10，0 关闭）在每次发布后保留最近 N 个版本；`current` 与被节点分发引用的 revision 永不删除。
- **旧包体元数据增强**：迁移时用 Go RPM 解析器读取真实包头，生成包含 provides/requires/conflicts/obsoletes/license/vendor/sourcerpm/header-range 的 primary 元数据；解析失败才回退最小 XML。
- **旧 revision/分发历史**：旧 revision 以 `legacy` 状态保留元数据，旧分发以 `legacy` 状态记录且不会被 agent 拉取；旧 install source 迁为禁用占位，enrollment 迁为不可用历史。
- **旧节点 artifact**：第六轮时旧表是节点全局文件、控制面无法读取，仅保留说明；第十一轮已改为项目级元数据登记，下载返回元数据/`immutable_url`。
- **tRPC/特殊账号**：旧 tRPC 已在第十轮提供 `/trpc.manage.*` 兼容入口；`RegisterAccount` 旧版本身不支持，`QueryJWTSecret` 泄露签名密钥，新架构刻意不实现。

## 第七轮补齐（2026-12-06 深度对齐）

- **旧 TCP 真实数据面**：`DATA_SMALL` 支持 `SmallDataRequest → zlib PluginData → MetricsData` 与正确 `SmallDataAck`；新增 large-data 0x10–0x17 服务端（分片、续传、MD5、FINISH 重放），>64KB 上报不再丢。
- **插件数据链路**：HTTP 模式启动 `chan.sock` 接收插件 SDK 数据并上报 `/api/v1/agents/:id/plugin-data`；新表 `instance_plugin_data` 同时保留数值与字符串指标，实例详情新增“系统信息”页签，`modules`/`system_args` 合并进补丁与系统参数。
- **仓库深化**：repository-node TLS/mTLS；仓库 sync/publish/migrate 进程内互斥；新增任务日志正文、上传分片详情、隔离历史、校验报告（JSON/CSV）。
- **控制台**：指标收藏、多 IP 映射、Agent 踢下线、远程节点同步/发布、revision 回收、任务日志下载、AI Markdown/摘要/推荐问题。
- **审计/命令**：`AUDIT_READ_ENABLED` 可选读审计；内置命令恢复到 11 个（含 ethtool 丢包与 auditd 查询）。
- **验证**：`TestLegacyTCPPluginDataSmallAndLarge` 覆盖真实 SmallDataRequest + 多分片 large-data + 入库 + inventory 合并；全部 Go 测试与前端构建通过。

## 第八轮补齐（2026-12-06 远程节点任务队列）

- **异步节点任务**：新增 `repository_node_tasks` 与 `/api/v1/repository-node/{heartbeat,tasks/claim,tasks/:id/heartbeat,tasks/:id/commit,files}`；远程 sync/publish/distribute/migrate 不再同步阻塞 HTTP。
- **worker 轮询**：`repository-node -service-url ... -node-id ...` 每 5s 领取任务、30s 心跳；支持 `-enroll-token` 用控制台一次性令牌自动注册并持久化 node_id/token；执行后回传结果，控制面负责写包索引/revision/分发记录；migrate 由 worker 按文件清单拉取并校验 sha256。
- **可靠性**：10 分钟租约，过期自动 requeue；控制台取消会同步取消节点任务，失败任务可重试；进度可在仓库运维页查看。
- **签名密钥库存**：`GET /repositories/:id/signing-keys` 汇总 revision 使用过的密钥并标记当前密钥。
- **控制台**：远程节点任务表、签名密钥表、集群映射导入；`StorageNodeInput` 补齐 JSON tag，修复节点 `base_url/root_path` 绑定为空的问题。

## 第九轮补齐（旧控制台页面形态）

- 新增 `/manage/clusters`：集群 CRUD、搜索、实例数、内核分布、映射导入、跳转实例。
- 新增 `/manage/projects/:id`：项目信息/统计/成员/集群/仓库页签，支持 `en_name/organization`。
- 新增 `/manage/403`、`/manage/instances/by-ip/:ip`。
- 旧 `/repository/*` 子页统一收敛到 `/manage/repository-ops` 并保留 `project_id/repository_id`；`/permission/reset-password` → `/manage/users`；`/overview/dashboard` → `/manage/instances`（经 `/manage/dashboard` 兼容跳转）；`/monitor` → `/manage/monitoring`。
- 服务端补 `PATCH/GET /projects/:id/profile` 和实例列表 `cluster_id` 过滤。
- Playwright 扩到 7 条（集群页、项目详情页）。

## 第十轮补齐（旧 tRPC 契约入口）

- 新增 `internal/transport/legacytrpc`：`/trpc.manage.*` 旧方法入口，按映射表调用新 REST，不运行旧控制面。
- 认证兼容 `X-Token` / `Authorization: Bearer`；`IdentifyAccount` 返回旧 `{jwt_token,jwt_key,user}`。
- 列表响应补旧域字段与 `page_response`；覆盖 repository、项目/实例/集群、命令助手、指标/收藏、审计等。
- 复杂旧 UI 字段按新模型 + 常用别名返回，旧页面逐页回归需按实际客户端补充。
- 旧服务前缀与 167 个方法全部挂载（`common.NullService`、`dependence.Authenticator`、`footstone.Infrastructure`
  以及 repositorynode 内部/引导服务）；与旧 `*.trpc.go` 路由名比对覆盖率 167/167。
- repositorynode 内部 RPC 适配到 `/api/v1/repository-node/*`，旧 mTLS 改节点 token；新增 `adapter_test.go`
  覆盖引导、心跳、领取、提交与错误信封。

## 第十一轮补齐（旧契约请求形态与流程）

- **请求归一化**：自动展开旧 `spec`/`hierarchy`/`instance`/`user` 包装、`page_request` 分页、旧枚举
  `architecture`、`upstream_profile_id`/`instance_id`/`full_name`/`business_name` 等别名。
- **从属 ID 反查**：按 `upload_id`/`task_id`/`distribution_id`/`analysis_id`/`artifact_id` 反查仓库；
  实例按 `ip`/`sn`/`uuid`/`asset_id`/`hostname` 解析；包删除按 NEVRA 解析 package。
- **旧两阶段预览**：package delete/install 的 preview/confirm 用 HMAC 无状态令牌（JWT 密钥签名，10 分钟过期）。
- **仓库配置清单**：旧 inventory 的仓库定义导入导出做尽力映射；`system_product/product_version/type/
  gpg_policy/sync_mode/bandwidth_limit/max_parallel/metadata_signing_key_ref/allow_upload/
  primary_storage_node_id` 已落到 `repositories` 表，`allow_upload=false` 会拒绝直传。
- **项目级旧接口**：节点物料/安装源/注册白名单按项目聚合；白名单旧字段编码在 `note` JSON，支持往返。
- **响应别名**：`business_id`/`hierarchy`/`names`/`auth_paths`/`ok`/`login_name`/`full_name`/
  `cmd_template`/`task_log`/`install`/`storage_node`/`preview`/`page_response` 等。
- **缺陷修复**：`wrapDBError(nil)` 误报 database error（AbortUpload 500）；`agent.View`/`auth.View`
  缺 JSON tag 返回 PascalCase；新增 `GET /api/v1/users/:id`。
- **项目级节点物料**：`repository_node_artifacts` 支持 `project_id` 与 release/build/status/immutable_url；
  旧物料无需仓库即可登记，下载 legacy 记录返回元数据/URL 而非 409。
- **旧节点注册**：`CreateRepositoryNodeEnrollment` 生成真实项目级 enrollment 行与一次性 bootstrap token，
  `BootstrapNode` 正常消费令牌；旧 install task/target 行不生成。
- **结构性差异**：二进制 tRPC 入口只支持 unary 帧（旧服务均为 unary）；未配置证书时明文监听，
  配置 `LEGACY_TRPC_TLS_*` 后启用 TLS/mTLS；`primary_storage_node_id` 已落库但实际调度仍走节点任务队列；
  节点物料文件仍在节点本地，控制面只保存元数据。

## 第十二轮补齐（旧 tRPC 二进制帧与项目级任务）

- `LEGACY_TRPC_LISTEN_ADDR=:19090` 启动旧 tRPC unary 二进制网关：帧头/RequestProtocol 解析、
  protobuf 与 JSON 序列化、gzip/zlib 解压；不引入 trpc-go 运行时。
- 响应按旧 proto 描述符动态编码，自动把数字 ID 转 string、Unix 时间转 Timestamp、新 arch/type/status
  字符串转旧枚举；描述符内嵌，`scripts/gen-legacy-trpc-descriptors.sh` 可重新生成。
- 鉴权支持 metadata `X-Token`/`Authorization`，旧客户端无 token 时可用 `LEGACY_TRPC_DEFAULT_TOKEN`。
- 新增 `cmd/legacy-trpc-probe` 与 `make e2e-legacy-trpc`，真实服务走 protobuf 帧验证 Ping/建仓/列仓/节点注册。
- `CreateRepositoryNodeEnrollment` 现在创建真实项目级 enrollment、`repository_node_install` 任务与节点任务记录，
  旧响应补齐 `task`/`target`；项目级任务可通过 `DescribeRepositoryTask`/`ListRepositoryTasks` 查询。
- `ListInstances` 补齐旧 `InstanceInfo` 字段（projects/clusters/internal_ips/status/agent/is_oc 等），
  `DescribeInstance`/`ModifyInstance` 返回嵌套 `InstanceDetail`（base/network/hardware/asset/agent）。
- 收藏夹旧契约（`json_value_str`、DescribeFavorite、DeleteAllFavorite→`DELETE /favorites/all`）、
  `ListBrowseLog` 旧字段、`Overview` 旧统计（init_count/分机型安装数）、`ListClusters`
  （creator/describe/instance_count）、`ListProjects`/`ListProjectsAndClusters`/`ListQuickSearchInstance`
  旧实体字段、`ListOSNames`/`ListKernelReleases` 旧字段、仓库列表旧字段
  （packages 的 nevra/file_name、quarantine 的 detected_nevra、gpg_keys 的 key_id、
  preflight 的 storage_node_id）均已对齐；二进制 E2E 覆盖以上域。

## 许可证

本项目采用 **GNU General Public License v2.0 only**（SPDX: `GPL-2.0-only`，见 [`LICENSE`](./LICENSE)）。源自 OpenCloudOS OCManager（GPL-2.0）的重构/派生关系与第三方依赖说明见 [`NOTICE`](./NOTICE)。
