# 部署与运维

## 1. 单机二进制（推荐）

单机（单副本）部署不需要 Redis，也不需要外部数据库：未配置 `REDIS_ADDR` /
`ENABLE_REDIS` 时，agent 鉴权快照与心跳落库节流自动使用进程内 map 缓存
（`oekit/pkg/cache` LocalCache）；存储默认 `DB_DRIVER=sqlite` 落单文件即可。
多副本部署请配置 Redis（跨副本即时失效）与 PostgreSQL/MySQL。

```bash
make build
install -m 0755 bin/manage-service /usr/local/bin/manage-service

useradd --system --home /var/lib/manage-service --shell /usr/sbin/nologin manage-service
install -d -o manage-service -g manage-service /var/lib/manage-service /var/log/manage-service /etc/manage-service
```

`/etc/manage-service/manage-service.env`：

```bash
SERVER_HOST=0.0.0.0
SERVER_PORT=18080
SERVER_MODE=release
DB_DRIVER=sqlite
DB_NAME=/var/lib/manage-service/app.db
AUTH_JWT_SECRET=<32+ 字符随机串>
ADMIN_INITIAL_PASSWORD=<初始密码，仅首次创建 admin 使用>
AGENT_REGISTER_TOKEN=<agent 共享注册令牌>

ARTIFACT_ROOT=/var/lib/manage-service/artifacts
REPOSITORY_PUBLISH_ROOT=/var/lib/manage-service/publish
AI_ATTACHMENT_DIR=/var/lib/manage-service/ai-attachments

# 可选：外部数据库与指标
# DB_DRIVER=mysql
# DB_HOST=127.0.0.1
# DB_PORT=3306
# DB_USER=manage
# DB_PASSWORD=...
# DB_NAME=manage
# CLICKHOUSE_URL=http://127.0.0.1:8123

# 发布版本保留数；0 关闭自动回收
REPOSITORY_REVISION_KEEP=10

# 旧 agent 插件数据（sysinfo_collector/os_monitor）保留与单次上限
PLUGIN_DATA_RETENTION_HOURS=168
PLUGIN_DATA_MAX_BYTES=20971520

# 默认只审计写操作；合规场景可开启控制台 GET 读审计
AUDIT_READ_ENABLED=false

# /metrics 抓取令牌（issue #66）：留空 = 端点关闭（未带凭据恒 401）；
# 配置后 Prometheus scrape_configs: authorization.credentials=<token> 抓取
# METRICS_TOKEN=

# 安全响应头（issue #73）：缺省开启；CSP 先 Report-Only 观察一周再切 enforce
# SECURITY_HEADERS_ENABLED=true
# SECURITY_CSP_MODE=report-only   # report-only | enforce | off
# SECURITY_HSTS_ENABLED=false     # 后端直连 TLS 时开启（网关终结则由网关下发）

# 远程 repository-node 使用 HTTPS/mTLS 时（自签证书）
# REPOSITORY_NODE_CA_FILE=/etc/manage-service/repo-node-ca.pem
# REPOSITORY_NODE_CLIENT_CERT_FILE=/etc/manage-service/repo-node-client.crt
# REPOSITORY_NODE_CLIENT_KEY_FILE=/etc/manage-service/repo-node-client.key
# REPOSITORY_NODE_INSECURE_SKIP_VERIFY=false
```

```bash
install -m 0644 deploy/systemd/manage-service.service /etc/systemd/system/
systemctl daemon-reload
systemctl enable --now manage-service
```

health：`GET /ping`；指标：`GET /metrics`（issue #66：需 `METRICS_TOKEN`）。

部署自检（issue #73 判据 5）：断言安全头存在——

```bash
curl -sI http://127.0.0.1:18080/ping \
  | grep -iE 'content-security-policy|x-content-type-options|referrer-policy|permissions-policy'
# 四行都要有；CSP 缺省为 Content-Security-Policy-Report-Only，
# SECURITY_CSP_MODE=enforce 后应出现 Content-Security-Policy。
```

## 2. 数据库

- **SQLite**：默认，零依赖；单实例部署（可同时在未配置 Redis 时使用进程内缓存）。
  已启用 WAL + `busy_timeout(5000)` + `_txlock=immediate`；高并发写入（如 1000+ 节点
  高频心跳/指标海量写入）仍建议 PostgreSQL/MySQL。备份直接复制 `DB_NAME`（先停服务或使用 `sqlite3 .backup`）。
- **MySQL/PostgreSQL**：多副本或已有 DBA 体系时使用。升级前先做数据库快照。
- **迁移**（issue #26）：dev（`SERVER_MODE` 非 release）启动期自动迁移；
  生产（`SERVER_MODE=release`）默认**不**跑启动期迁移，启动时只读校验 schema
  （缺表/缺列拒绝启动），由运维在变更窗口显式执行 `make migrate`
  （跨副本迁移锁保证单点执行；也可用 `MIGRATION_MODE=auto|skip` 覆盖默认）。
- **ClickHouse**：配置 `CLICKHOUSE_URL` 后指标走 ClickHouse；未配置时回落关系库。

## 3. 升级

1. 备份 `DB_NAME`、`REPOSITORY_PUBLISH_ROOT`、`ARTIFACT_ROOT`、`AI_ATTACHMENT_DIR`。
2. 替换 `/usr/local/bin/manage-service`。
3. 生产：执行 `make migrate`（或 `MIGRATION_MODE=auto` 临时打开启动期迁移）；
   然后 `systemctl restart manage-service`（迁移失败 / schema 校验不过会拒绝启动）。
4. 检查 `/ping`、`/api/v1/repositories`；`/metrics` 需带
   `Authorization: Bearer $METRICS_TOKEN`（issue #66：未配置令牌时任何
   请求都返回 401，属预期）。

发布不可变：`repos/<id>/current` 是软链；回滚二进制不会破坏已发布 revision。

## 4. Agent 能力矩阵

| 能力 | HTTP 模式（`control_plane.enabled`） | 旧 TCP 帧网关 |
|---|---|---|
| 注册/心跳 | ✅ | ✅ |
| 仓库配置下发/ack | ✅ | ✅ |
| 命令助手 | ✅ | 需 agent 自己拉取（旧实现不支持则不可用） |
| 运维任务（restart/config/upgrade/run_artifact/file_pull/package_install） | ✅ | ✅（plugin_action 除外） |
| 指标/清单上报 | ✅ 基础指标 + 插件数据 socket | DataSmall ✅；large-data（>64KB）✅；清单 ❌ |
| 旧插件数据（sysinfo_collector/os_monitor） | ✅（chan.sock → HTTP） | ✅（DATA_SMALL + large-data 0x10–0x17） |
| 插件管理（list/run/enable/disable/install/uninstall） | ✅ | ❌（返回 TypeError） |
| 大数据/文件分片 | 走 artifact 分片接口 | 旧 artfact 帧 ✅ |

插件安装/卸载会写入 `<plugins_conf_dir>` 与 `<data_dir>/plugins/bin`，并重启 agent 让插件管理器重新加载；需显式开启
`control_plane.enable_ops` 与 `control_plane.allow_plugin_management`。

HTTP 模式还会在 `control_plane.plugin_socket`（默认 `/opt/manage-agent/var/chan.sock`）监听插件 SDK 推送；
`sysinfo_collector` / `os_monitor` 的数据经 `POST /api/v1/agents/:id/plugin-data` 入库，实例详情“系统信息”页签可见。

## 4.1 远程仓库节点 TLS

repository-node 支持三种部署方式：

```bash
# 明文（仅内网/测试）
repository-node -listen :19090 -root /data/repositories -token "$REPOSITORY_NODE_TOKEN"

# HTTPS（服务端证书）
repository-node -listen :19090 -root /data/repositories -token "$TOKEN" \
  -tls-cert /etc/repo-node/server.crt -tls-key /etc/repo-node/server.key

# HTTPS + mTLS（校验控制面客户端证书）
repository-node -listen :19090 -root /data/repositories -token "$TOKEN" \
  -tls-cert /etc/repo-node/server.crt -tls-key /etc/repo-node/server.key \
  -client-ca /etc/repo-node/client-ca.pem -require-client-cert
```

任务队列模式（推荐）：节点主动轮询 manage-service，不再要求控制面能反向访问节点。

```bash
# 方式一：手工令牌
repository-node -root /data/repositories -token "$TOKEN" \
  -service-url https://manage.example.com:18080 -node-id 7 \
  -service-ca /etc/repo-node/manage-ca.pem

# 方式二：一次性注册令牌（控制台“注册令牌”按钮生成）
repository-node -root /data/repositories \
  -service-url https://manage.example.com:18080 \
  -enroll-token "$ENROLL_TOKEN" \
  -state-file /var/lib/repository-node/state.json \
  -service-ca /etc/repo-node/manage-ca.pem
# 启动后自动兑换 node_id/node_token 并落 state.json，后续重启无需再传 enroll-token
```

worker 每 5 秒 claim `sync/publish/distribute` 任务，执行后 commit 结果；每 30 秒上报心跳。
`REPOSITORY_NODE_SERVICE_URL` / `REPOSITORY_NODE_ID` 也可用环境变量。任务失败会被控制面
重新放回队列（租约 10 分钟），控制台可在仓库运维页查看进度并取消/重试。

控制面侧配置 `REPOSITORY_NODE_CA_FILE`，如启用 mTLS 再配置
`REPOSITORY_NODE_CLIENT_CERT_FILE` / `REPOSITORY_NODE_CLIENT_KEY_FILE`。
远程节点的 sync/publish/distribute/migrate 均以任务队列异步执行；migrate 任务会携带文件清单，由 worker 通过节点 token 拉取并校验 sha256。

## 5. 端到端与压测

```bash
make e2e-legacy-tcp      # 旧 TCP 帧协议
make e2e-real            # 真实 MySQL/ClickHouse/rpmkeys（Docker）
make loadtest ARGS='-mode metrics -duration 30s -concurrency 20'
```

浏览器 E2E 在前端仓库：`cd ../manage-frontend && npm run test:e2e`。

## 6. 数据迁移

```bash
go run ./cmd/migrate-legacy \
  -source 'user:pass@tcp(127.0.0.1:3306)/footstone?parseTime=true' \
  -mirror-root /var/lib/旧系统/repository-mirrors \
  -task-db /var/lib/task-manager/tasks.db \
  -dry-run
```

去掉 `-dry-run` 执行。迁移会覆盖用户/项目/集群/实例/IP 映射/仓库/包体/GPG/计划/存储节点/隔离/仓库任务/指标元数据/旧命令历史。
存储节点迁移后状态为 `legacy`，需要在新 worker 上重新注册；旧 install source 与 enrollment 是旧节点专属凭据，需重建。