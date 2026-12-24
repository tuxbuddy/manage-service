# v1.4 更新说明（oekit / oagentkit 演进）

## 升级注意：YAML 缺省层「0 值二义」修复（#147）

本地 YAML 缺省层此前用零值比较判断「键是否已写」，对 **0 本身是合法值** 的
保留/回收键两个方向都会错。自 #147 起改为三态（缺失 = 保留硬缺省，显式 0
= 照常生效），env 仍优先于 YAML。

**升级后的行为变化**：此前只要部署带了任意一份 YAML 且没写
`metric.raw_retention_hours`（仓内全部部署配置都是这种情况），该值就被
静默当成 `0`——指标分层（原始样本 48h + 5m/1h rollup）实际处于**禁用态**。
修复后按文档缺省 **48 小时生效**：

- 早于 48 小时的原始指标样本开始被清理（更早的数据由 rollup 汇总承载）；
- 3d/7d 长窗口查询改走 5m/1h rollup 层。

要保持升级前的全量保留行为，显式配置 `metric.raw_retention_hours: 0` 或
环境变量 `METRIC_RAW_RETENTION_HOURS=0`。

同批修复：`metric.retention_hours` / `audit.retention_days` /
`plugin_data.retention_hours` 的显式 0（不自动清理）此前被当成没写；
`repository.revision_keep` 缺失时被当成 0（关闭自动回收）；
`auth.login_lockout_*` 此前仅在同文件写了 `token_ttl_hours` 时才生效。

## 主要变更

### 1. 接入 oekit 生产基线

生命周期、中间件、日志、配置、错误、指标、健康检查对齐生产项目
（VersionReleaseManagementService / argus-service）：

| 维度 | v1.3 | v1.4 |
|------|------|------|
| 生命周期 | 手写 signal + Shutdown | `oekit/bootstrap` Run + Ready + AddResourceTimeout |
| 中间件 | 手写 Recovery/Logger/CORS | `oekit/middleware.DefaultMiddleware` + Prometheus + hertz-contrib/cors |
| 日志 | zap | `oekit/logx` + hlog 桥接 |
| 配置 | 仅 viper YAML | env 优先（`oekit/core/config`）+ YAML 底 |
| 错误 | 自研 AppError | `oekit/pkg/errors.BizError` + `mw.Fail` |
| 指标 | 无 | `oekit/metrics` + `/metrics` |
| 健康 | 手写 | `oekit/hertz/health`（/ping /health /buildVersion + DB checker） |
| 追踪 | 无 | `oekit/tracing.Init`（TRACING_ENDPOINT 空=本地）+ hertzotel |
| Go | 1.21 | **1.26.0**（oekit 框架生态地板） |

**接入文档**：[OEKIT_OAGENTKIT.md](OEKIT_OAGENTKIT.md)

### 2. oagentkit 可选能力面（文档 + Makefile）

- Agent 能力按模块叠加：`llm` / `rag` / `mcpkit` / `guardx` / `skillkit` / `textx` / `runtime` / `queue` / `obs` …
- ⚠️ **禁止** `require github.com/oagentkit/agentkit`（v1.9.0 门面已退役）
- `make oagentkit-get MODULES="..."` 一键拉取

### 3. 配置模型

```bash
# 生产（12-factor）
APP_NAME=my-service SERVER_PORT=8888 DB_DRIVER=sqlite ./server

# 本地 YAML 底（可选）
CONFIG_PATH=etc/config.yaml ./server
# 或默认读取 etc/config.yaml / etc/config-{env}.yaml 中未被 env 覆盖的键
```

新增 env：`SERVER_*` / `DB_*` / `REDIS_*` / `LOG_LEVEL` / `APP_NAME` /
`SHUTDOWN_TIMEOUT` / `CORS_ALLOW_ORIGINS` / `TRACING_*` / `ENABLE_REDIS`。

### 4. 破坏性变更（迁移到 v1.4）

1. **Go ≥ 1.26**
2. 错误类型：`*errors.AppError` → `*ektErrors.BizError`（`internal/pkg/errors` 工厂同名保留）
3. 日志：`logger.Info(msg, zap.Field)` → `logger.Info(msg, "key", val)` 或 `logx`
4. 中间件目录：手写 Recovery/Logger 删除；业务中间件放 `internal/transport/http/`
5. `go.mod` 移除 zap/viper 直接依赖（配置走 core/config）

### 5. 构建注入

Dockerfile / make build 可向 `github.com/oekit/core/version` 注入
`Version` / `BuildCommit`，供 `/buildVersion` 与 `app_build_info` 展示。

---

## 历史

- v1.3：SQLite 默认、Redis 默认关闭、模板变量完善
- v1.2 / v1.1 / v1.0：hz/kitex 脚手架与文档
