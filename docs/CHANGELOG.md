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

## 升级注意：配置文件严格解码——存量 YAML 里的历史死键会让新版拒绝启动

自 #147 起 `CONFIG_PATH` 指向的文件与 `etc/config*.yaml` 以严格模式解码：
出现未知键即启动失败，并列出该层的合法键，例如

```text
config: 未知配置键 "agent_tcp"；该层合法键：agent, agent_release, ai, ai_service, alert, …
```

旧版对这类键静默忽略，所以存量部署里长期不生效的键段一直没暴露。2026-12-25
升级 20 环境前实测：现网 ConfigMap 仍带 `agent_tcp:` 段，新版起不来；删掉该段后
正常。**升级跨越这一版之前，先对实际挂载的 YAML 做一次自检**（不需要集群，
默认跳过、显式开启）：

```bash
kubectl -n manage get cm manage-service-config \
  -o jsonpath='{.data.config\.yaml}' > live.yaml
LIVE_YAML_PATH="$PWD/live.yaml" GOWORK=off go test ./internal/conf -run TestLiveYAMLStrict
```

报「未知配置键」就按提示删掉对应键段（旧版本本来就不读它们），再滚动镜像；
只改 ConfigMap 不需要先重启旧 Pod。ai-service 同理（`internal/conf` 同名测试，
其历史死键如 `auth.token_ttl_hours`）。仓内随附的部署配置已不含这些键段，
需要处理的是各环境里早先落盘的副本。

## 升级注意：原始样本短保留此前并未生效——升级后首轮清理会删除超窗存量（#152）

文档与配置注释一直写的是「原始样本只保留 `metric.raw_retention_hours`（缺省
48 小时），更早的数据读 rollup」，上面 #147 一节也据此写了「早于 48 小时的原始
指标样本开始被清理」。但周期清理（`metric.RunRetention`）实际只按
`metric.retention_hours` 截止，`raw_retention_hours` 仅参与查询选层：关系库里的
原始样本一直保留到 `retention_hours`（缺省 720 小时），比设计多出数倍——原始层
撑大库文件，也拖慢落在同一块盘上的全部写入。

2026-12-26 在 20 环境实测（`METRIC_RETENTION_HOURS=168`、
`METRIC_RAW_RETENTION_HOURS=48`）：最老原始样本已 71.8 小时，`metric_samples`
约 1480 万行，库文件 9.3 GiB 且每天增长约 2 GB；同库的 `instance_plugin_data`
（48 小时保留）清理正常。

原始清理以较短的保留窗口为目标。现在同时核对 5 分钟与 1 小时汇总进度。
任何一档缺少进度时只按 `retention_hours` 清理。首次汇总会回看各自保留期内
仍存在的旧样本。旧库即使已有进度，也会在缩短原始窗口之前分段补齐漏掉的桶。
汇总写入失败时本轮停止删除，下轮再试。多副本重放不会把已完整的桶改为较少的
样本数。已丢失原始记录和汇总的时间段需要从备份恢复。

**升级影响**：升级后「启动 1 小时 5 分钟」的首次清理开始分批删除早于原始窗口的
存量样本，之后每小时一轮。清理会给在线写入让出写锁：

- 批量从 250 行起步，单批低于 100ms 翻倍（上限 5000），超过 400ms 减半（下限 250）；
  被判定过慢的批量本轮不再长回去（否则会在两个批量间来回振荡、反复刷告警）；
- 批间至少让出与上一批等长的时间（占空比不超过一半）；
- 撞锁（`SQLITE_BUSY`）退避后重试同一批并减半批量，连续 5 次才放弃本轮，下个周期接着清；
- 首次触发错开「启动满一小时」的那一秒——其余几套小时级清理都集中在那一秒，
  SQLite 单写者下会互相撞锁。

v0.8.0 / v0.8.1 里批间只让 20ms、撞锁即放弃本轮：慢速存储 + 大存量下每轮只清
约 30 秒，还把同一时刻的其它清理和 agent 上报挤到 `SQLITE_BUSY`（500）。

20 环境（SD 卡）实测（超窗存量约 1110 万行）：一轮清理 47 分钟清完，平均约
4,000 行/秒，批量稳定在 1000–2000 行；清理期间 4,330 个请求最大 648ms，没有一个
超过 1 秒，无 `SQLITE_BUSY`。存量越多这段后台 IO 持续越久，库落在慢速存储上的
环境建议避开高峰升级；库文件不会因此变小（空闲页由后续写入复用）。
一轮结束后日志有 `metric retention purged samples`（带 `rows` / `cutoff`）；
`metric retention purge batch shrunk` 说明这块盘扛不住当前批量；
`metric retention purge failed` 表示本轮撞锁放弃（下个周期重试）；
`metric retention purge held back by rollup cursor` 说明 rollup 没有推进，应先
排查 rollup，而不是调大保留期。需要保持旧行为（原始样本保留到
`retention_hours`）的环境显式配置 `metric.raw_retention_hours: 0`。

## 行为变更：自动恢复不再把「数据缺失」当作恢复（#150）

`alert.auto_resolve`（`ALERT_AUTO_RESOLVE`，缺省关）此前只看「本轮是否命中」：
节点停止上报、采集中断、聚合查询失败时窗口里没有样本，同样被计为「未命中」，
连续两轮后告警被标记 resolved，摘要写「连续 2 轮评估未再命中，自动恢复」并发
恢复通知——与真正恢复一字不差，而节点可能只是失联（2026-12-25/26 在 20 环境
用 deploy#33 演示的 C 组两次复现，含「节点在线、仅停报」的情形）。

现在指标规则在评估时同时记录「窗口内有样本的节点」。没有样本的节点：

- 不累计未命中轮次，已累计的清零（「连续未命中」被打断）；
- 告警保持 firing，摘要末尾带固定标记
  「；数据缺失：评估窗口内无该指标样本，不计为恢复」；
- 不发恢复通知。

数据回来后：仍命中则由命中刷新路径摘掉标记；低于阈值则摘掉标记并从头数
未命中，两轮后才恢复，恢复摘要基于原始摘要、不带缺失标记。事件 / 直方图
规则不变（窗口内没有事件本身就是正常态，无法与缺测分辨）；节点被移出项目后
其存量告警仍按原逻辑收敛。

**升级影响**：仅影响开启了自动恢复的环境。此前会被「自动恢复」掉的一类告警
（节点停报 / 离线）此后保持 firing 并带标记，需要人工确认或处置——这是有意的：
告警恢复必须由数据证明。

## 修复：关系库 rollup 聚合在 SQLite / Postgres 上每轮全索引扫描（#156）

rollup worker 从原始样本汇总 5m / 1h 桶的查询只按 `ts_unix` 过滤，而 `ts_unix`
位于覆盖索引 `idx_metric_epoch_cover` 的第三列（前缀是 `agent_id, metric`），
全主机汇总带不上这两个前缀——范围条件用不上索引，每轮把整个覆盖索引扫一遍
（这个 `ts` 范围条件此前只有 MySQL 分支有）。2026-12-27 在 20 环境实测：
1480 万行的库上每个 5 分钟桶 16–17 秒，磁盘争用时一次 94 秒；长读期间 WAL
无法回收，随后的一次 checkpoint 持写锁 7.6 秒，两笔 agent 上报等满
`busy_timeout` 后 500（`SQLITE_BUSY`）。

现在所有方言都先用 `ts` 范围把扫描量限制在本段（`ts` 有独立索引），再由
`ts_unix` 整数秒精确过滤；同一桶实测 17.4 秒 → 0.6 秒。`ts_unix` 只由写入钩子
/ 迁移回填按 `ts` 派生，结果不变。无配置变化、无 schema 迁移。

## 升级注意：rollup 过期清理按索引定位——首次启动会在 metric_rollups 建索引（#157）

rollup 巡检每分钟按粒度清理过期汇总行（`DELETE FROM metric_rollups WHERE
step_sec = ? AND bucket < ?`），而唯一索引的前缀是 `agent_id, metric`，清理条件
用不上——每轮都是全表扫描，并且 DELETE 一进入就取写锁。2026-12-27 在 20 环境
实测：152 万行的表上多数轮次删 0 行仍耗时约 1 秒，每分钟两次；撞上 checkpoint
时 3–5 秒，同一分钟的后台语句各等 1.8–4.3 秒，agent 轮询延迟 3–4 秒，并出现
一次 `health check failed`。

`metric_rollups` 新增索引 `idx_metric_rollup_step_bucket(step_sec, bucket)`，
清理按范围定位：没有过期行时立刻返回。

**升级影响**：首次启动会建这个索引（在服务开始监听之前完成；实测耗时见
issue #157 的验证记录）。MySQL / PostgreSQL 上建索引是在线操作；汇总行达到
千万行级的 SQLite 库，升级前确认 `startupProbe` 的窗口够用。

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
