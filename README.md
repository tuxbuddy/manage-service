# manage-service

旧系统 重构后的控制面服务。基于 **CloudWeGo Hertz + oekit 生产基线**（bootstrap 生命周期、middleware 标准栈、logx、core/config、metrics/tracing、gormx），API 由 IDL 生成。

> 这是 `tuxmanger` 三件套中的后端：`manage-service`（控制面）+ `manage-agent`（受管节点 agent）+ `manage-frontend`（管理台）。

## 当前进度

第一阶段已迁移 **受管节点资产域**（原 `tms/asset-manager` 的注册/心跳/准入状态语义）：

| 能力 | 说明 |
|---|---|
| 节点注册 | `POST /api/v1/agents/register`，按 `agent_uuid` 幂等；同一 MAC 属于其他 uuid 时返回 409 |
| 节点心跳 | `POST /api/v1/agents/:agent_id/heartbeat`，刷新 `last_seen_at`；blocked 节点返回 403 |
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
| 包同步 | `POST /api/v1/repositories/:repository_id/sync`：RPM 拉取 `repomd.xml` + `primary.xml.gz`；DEB 以源 URL 指向 `dists/<suite>`，解析 `Release` 后拉取各 component 的 `Packages.gz`。两者都解析包名/版本/架构/位置/校验和并整体替换包索引 |
| 包索引查询 | `GET /api/v1/repositories/:repository_id/packages`：分页 + 关键字（包名/摘要） |

权限：项目管理员（`admin`）或超级管理员可建仓、改名、加源、触发检查；项目成员只读。当前同步要求 RPM 的 primary 为 gzip、DEB 的 Packages 为 gzip（xz/zstd 与按压缩格式协商待迁移）；元数据生成、GPG 签名与节点分发尚未迁移。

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
| `agent.register_token` | `AGENT_REGISTER_TOKEN` | 空（放行 + 告警） | 非空时 agent 注册/心跳必须携带 `X-Agent-Token` |
| `auth.jwt_secret` | `AUTH_JWT_SECRET` | 空（开发密钥 + 告警） | JWT 签名密钥，生产必须设置 |
| `auth.token_ttl_hours` | `AUTH_TOKEN_TTL_HOURS` | `24` | 令牌有效期 |
| `auth.admin_initial_password` | `ADMIN_INITIAL_PASSWORD` | 空（admin123 + 告警） | 首次启动创建 admin 的密码 |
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

1. **agent 接入协议**：mTLS / 注册令牌 / 长连接，以及现有 agent 的 TCP 帧协议对接（当前为 HTTP 注册/心跳，便于先跑通资产域）。
2. **私有软件仓库的同步/发布/签名/节点分发**（含 rpm 与 deb 两套实现）、**命令助手 / sysdiagnose**；以及细粒度权限（审计、操作记录）。
3. **指标管道**：Kafka / ClickHouse 写入（旧 data-proxy / msg-etl）。
4. **多租户与审计**：旧 `module_id` 权限模型在服务端的落地。

## 开发约定

- Go 1.26+（`go.mod` 声明）；oekit 模块按需 `make oekit-get` 拉齐。
- 不要手改 `gen/http/router`、`gen/http/model` 与 `.hz`；改 IDL 后重新生成。
- 新增领域：`idl/http/<domain>.proto` → 生成 → `internal/app/<domain>` → `internal/repo/db/{model,dao}` → 在 `db.AutoMigrate` 注册模型。