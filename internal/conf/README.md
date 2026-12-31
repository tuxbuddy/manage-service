# internal/conf/ - 配置代码

此目录存放配置相关的 Go 代码，包括配置结构体定义和加载逻辑。

## 文件说明

- `config.go` - 配置结构体定义和加载函数
- `nacos.go` - Nacos 配置面接入配置（issue #21）与接入面校验
- `hotreload.go` - Nacos 热更白名单 applier（issue #21）
- `nns_test.go` - NNS 静态实例兜底解析（issue #19/#35 注册发现面）

## 与 etc/ 的区别

| 目录 | 内容 | 说明 |
|------|------|------|
| `internal/conf/` | Go 代码 | 配置结构体、加载逻辑 |
| `etc/` | YAML | 配置文件 |

## 配置结构

```go
type AppConfig struct {
    Server   ServerConfig
    Database DatabaseConfig
    Redis    RedisConfig
    Log      LogConfig
    App      AppInfo
}

type ServerConfig struct {
    Host string
    Port int
}
// ...
```

## 使用方式

```go
// 初始化配置（显式路径；未传时按 etc/ 约定读取）
conf.Init("etc/config.yaml")

// 使用全局配置
cfg := conf.GlobalConfig
addr := fmt.Sprintf("%s:%d", cfg.Server.Host, cfg.Server.Port)
```

## 注意

- 配置文件放在 `etc/` 目录
- 默认（未设 `CONFIG_PATH`）由 oekit `config.LoadBootstrap` 按 `CONFIG_ENV`
  （缺省 `local`）读取 `etc/config.yaml` / `etc/config-{env}.yaml`，文件不存在时
  继续纯 env 启动；显式 `CONFIG_PATH` / `Init(path)` 走 `config.LoadFile`，
  **文件不存在或不可读时启动即报错**（issue #133：卷挂载失败 / 路径拼错必须
  fail-fast，不允许静默降级为默认配置）
- **未知键直接拒载**（issue #127，`config.WithStrict()`）：拼错的键启动即报错，
  不再静默失效
- **本地 YAML 的键面与 `Config` 的 yaml 标签逐键一致**：`alert` / `diagnosis` /
  `verify` / `terminal` / `event` / `tracing` / `security` / `otel_export` /
  `bpf_telemetry` / `ai` / `release` / `agent_release` 等全部段落都可走 YAML，
  env 仍优先。新增带 yaml 标签的 `Config` 字段时**必须同步补 `fileConfig` 并在
  `Load` 接线**，否则严格模式下该键一写就启动失败：
  - `TestFileConfigCoversConfigYAMLKeys`：缺键即红；
  - `TestParityEnvKeysStillReadFromEnv`：接线时不得把 `config.GetXxxWithDefault`
    整个换成裸的 YAML 取值（YAML 生效、env 反而失效）。
- **0 有独立语义的键**（不自动清理 / 关闭回收 / 禁用分层 / 每请求续期）在
  `fileConfig` 里用 `*int` 区分「未配置」与「显式 0」（issue #147）；**缺省为
  true 的开关**用 `*bool` 才能被 YAML 显式关闭。
- 敏感信息（密码等）应通过环境变量覆盖
- 支持默认配置 InitWithDefault()


## Nacos 配置面（issue #21）

平台环境的配置管理口径是 Nacos 远程配置；manage-service 经
`NACOS_CONFIG_ENABLED` 接入（**缺省关闭 = 零行为变化**）。客户端接线在
`internal/nacosconf`（首读 + Listen 热更），本包只负责 schema 与白名单。

### dataId 命名口径（平台统一）

| 环境 | dataId |
|------|--------|
| dev/debug | `manage-service.yaml` |
| prod（`SERVER_MODE=release` 或 `NACOS_ENV=prod`） | `manage-service-prod.yaml` |

- 缺省按 `APP_NAME` 推导：`<svc>.yaml` / `<svc>-prod.yaml`（`NACOS_CONFIG_DATA_ID` 显式覆盖）；
- **prod 环境 dataId 不以 `-prod` 结尾 → 启动 fail-fast**（对齐 fuxi
  `internal/config/config.go` 的强校验，防止 prod 误拉 dev 配置）；
- 模板入库：`etc/nacos-config.yaml.example`（照抄即得完整 schema，且不含任何敏感键）。

### 两层优先级

| 开启状态 | 优先级（高 → 低） |
|----------|------------------|
| `NACOS_CONFIG_ENABLED=true` | Nacos 远程非零值 > 环境变量 > 本地 YAML（`etc/` 约定或 `CONFIG_PATH`） |
| `NACOS_CONFIG_ENABLED=false`（缺省） | 环境变量 > 本地 YAML（`etc/` 约定或 `CONFIG_PATH`）（与接入前一致） |

- 本地 env / YAML 永远保留为开发回落；**首读/监听失败回落本地配置并
  warn，不阻断启动**（对齐 fuxi 行为）；
- 连接参数只走环境变量——远程配置不能改「从哪读配置」：
  `NACOS_CONFIG_ENABLED` / `NACOS_CONFIG_ADDR` / `NACOS_CONFIG_NAMESPACE` /
  `NACOS_CONFIG_GROUP` / `NACOS_CONFIG_DATA_ID` / `NACOS_CONFIG_USERNAME` /
  `NACOS_CONFIG_PASSWORD` / `NACOS_ENV` / `NACOS_FIRST_READ_ATTEMPTS`；
  其中 ADDR/NAMESPACE/GROUP 缺省复用注册面连接（`NNS_SERVER_ADDR` /
  `NNS_NAMESPACE` / `NNS_GROUP`），显式 `NACOS_CONFIG_*` 优先。

### 启动期首读 vs 运行期热更

- **启动期首读（`nacosconf.LoadRemote` → `conf.ApplyStartup`）**：远程合并
  快照里的**全部非敏感字段**整份生效。此时 DB/Redis 连接池、监听器、中间件、
  后台协程都还没构造，`server.port` / `database.*` / `redis.*` / TLS /
  `tracing.*` 等都可以由 Nacos 给出（不再局限热更白名单）。合并结果先过
  `conf.Validate`（与 `Load` 同口径）：远程把 release 模式必需项改坏时
  整份拒绝、回落本地配置，绝不半套用。
- **运行期 Listen 推送（`nacosconf.WatchRemote` → `conf.ApplyHotReload`）**：
  只应用下面的白名单字段；其余字段已启动固化，远程改了只 warn。

### 运行期热更（Listen 推送）白名单

只有下列字段运行期生效（消费方每次使用都从 `conf.GlobalConfig` 现读，或有显式钩子）：

- `log.level`（钩子：`logx.Default().SetLevel`）
- `audit.read_enabled`（审计中间件每请求现读）
- `alert.autodiag_enabled`、`alert.cooldown_sec`、`alert.node_concurrency`、
  `alert.global_concurrency`、`alert.webhook_url`、`alert.webhook_timeout_sec`、
  `alert.retention_days`（评估引擎/通知路径每轮现读）
- `diagnosis.default_duration_sec` / `max_duration_sec` / `max_evidence_bytes` /
  `result_ttl_hours` / `lease_grace_sec` / `pending_ttl_minutes`（每任务现读）

**运行期其余键远程写了会被解析但不应用，并打 warn（需重启生效）**：DB/Redis 连接、
server/rpc 端口与监听地址、TLS、tracing/clickhouse/ai_service 端点、
`alert.eval_interval_sec`（领导门租约/重试间隔启动期固化，只热更一半会半生效）、
auth 锁定与 agent 限流参数（构造期固化）、metric/audit/plugindata 保留期
（清扫协程启动时取值）等——完整清单见 `hotreload.go` 头注释。

### 敏感值（平台 `check-nacos-configs` 门禁判据）

密码/密钥在 Go schema 上一律 `yaml:"-"`（`auth.jwt_secret`、
`auth.admin_initial_password`、`auth.oidc.client_secret`、`agent.register_token`、
`database.password`、`redis.password`、`clickhouse.password`、`ai_service.token`、
`repository.signing_key_passphrase`、`nacos.*` / `nns.*` 连接参数），
**远程文档写了也不解析**；敏感值只走环境变量 / 本地 YAML。
