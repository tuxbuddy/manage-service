# 指标与事件的 OpenTelemetry 语义导出（OTel Export）

> 状态：Implemented（issue [manage-service#39](https://github.com/tuxbuddy/manage-service/issues/39)，Epic#19 验收项②）
> 日期：2026-12-14 · 实现：`internal/app/otelexport` · 映射表真相源见下（判据 2 由用例对账）
> 适用：manage-service 控制面导出面；与 Prometheus 抓取面（`/metrics`，服务自身指标）互不相干

本页定义控制面把**节点指标**（`metric_samples`）与**内核事件**（`bpf_kernel_events`）
按 OTel 语义模型导出的口径：signal → resource/attribute 映射、指标名一致性、
Evidence Contract kind 对齐、开关与背压。

## 0. 开关与配置（缺省 OFF，零行为变化）

| env | 缺省 | 说明 |
|---|---|---|
| `OTEL_EXPORT_ENABLED` | **false** | 总开关。缺省关闭：bootstrap 不拉起任何导出协程（`otelexport.New` 返回 nil，用例 `TestNewDefaultOff` / `TestLoadOTelExportConfig` 背书）。**与 ClickHouse 主存储互斥**：配置 `CLICKHOUSE_URL` 时关系库游标表不再有新行，导出器明确禁用并告警（用例 `TestNewDisabledWhenClickHousePrimary`），待实现 CH 增量游标后再开放 |
| `OTEL_EXPORT_ENDPOINT` | `http://127.0.0.1:4318` | OTLP/HTTP 端点基址（不带 `/v1/metrics`、`/v1/logs`）；非法（非 http/https）记日志并保持关闭 |
| `OTEL_EXPORT_INTERVAL_SEC` | 30 | 导出周期（秒） |
| `OTEL_EXPORT_BATCH_SIZE` | 500 | 单个 OTLP 请求的最大行数（指标点 / 日志记录）；单轮每信号最多拉取 4 批 |
| `OTEL_EXPORT_QUEUE_SIZE` | 8 | 有界发送队列深度（以批为单位）；**满即丢批并计数**（背压） |
| `OTEL_EXPORT_TIMEOUT_SEC` | 10 | 单次 OTLP HTTP 请求超时（秒） |

传输协议：**OTLP/HTTP + protobuf**（`application/x-protobuf`，路径 `/v1/metrics`、`/v1/logs`）。
导出是 **best-effort**：发送失败只计数不重试、不阻断摄取/查询主链路（与
ClickHouse 镜像面同纪律）；启动时先初始化游标（`MAX(id)`），**只增量导出
启动后新写入的行，不回填历史**（用例 `TestCursorSkipsHistoricalRows`）。

计数器（共享 Registry，标签取值有界）：

| 指标 | 标签 | 含义 |
|---|---|---|
| `otel_export_batches_total` | `signal` ∈ metrics/logs × `result` ∈ exported/failed/dropped | 批次结果（dropped = 队列满丢弃） |
| `otel_export_rows_total` | 同上 + `result` ∈ unmapped | 行结果；`unmapped` = 指标名未登记 / kind 不在共享命名表（不进导出面） |

### 在告警详情核对实际运行状态

登录后查询 `GET /api/v1/projects/:project_id/telemetry-status`。接口先校验项目成员身份。只返回处理本次请求的控制面进程状态，多个副本的启动时间、游标和统计可能不同。只向超级管理员展示跨项目计数、排队数和最近一次清理结果。响应不含端点、认证信息、样本或底层错误文本。

| 指标主存储 | 查询及过期处理 | 控制面 OTLP |
| --- | --- | --- |
| SQLite、MySQL、PostgreSQL | SQL 原始行和分层聚合。清理受聚合游标保护 | 可选增量推送，核对最近接收与最近失败时间 |
| ClickHouse | 走 ClickHouse 查询和表 TTL，合并后释放空间 | 此版本未实现 ClickHouse 增量游标。启用请求被拒绝时显示 `unsupported_storage` |
| SQL 主存储另接 ClickHouse 镜像 | 主存储仍按 SQL 配置清理 | 镜像写入结果不能代表 OTLP 成功，以接口返回的实际运行状态为准 |

`disabled` 表示未打开。`not_started`、`starting` 和 `ready` 均未证明投递成功。`exporting` 表示至少最近一次发送收到了接收确认，须核对时间是否新鲜。队列溢出、发送失败、接收方部分拒绝等情况可导致 `degraded`。检查最近失败阶段和拒收、丢弃计数。修复后用新观测确认恢复。`invalid_config` 表示配置无效，`stopped` 表示该实例已停止导出。Prometheus 的 `/metrics` 独立于上述导出链路。

### 存量升级与保留期

建议先在备份副本验证。对 SQL 主存储，可以从 `METRIC_RAW_RETENTION_HOURS=48`、`METRIC_RETENTION_HOURS=720` 起步。5 分钟聚合保留 168 小时，1 小时聚合按总保留期。按最长原始复测窗口、每日写量、节点数与实际磁盘余量调整。总保留时长不大于零会停用定时原始数据清理。

1. 备份并还原到隔离库，核对升级前最早与最新样本、总行数、每日新增量、索引和备份空间。
2. 先做显式迁移，再检查聚合游标。进程启动先错峰 5 分钟，随后每小时清理一次。第一轮通常在启动后约 65 分钟，积压时只删已聚合范围内的过期行。
3. 对比 `last.cutoff`、`last.held_back`、`last.duration_ms`、`last.purged` 和 `last.failed`。游标追上前请保留未聚合数据。SQLite 删除后空闲页可复用，文件大小可能保持不变。将备份、WAL 和索引另计入容量预算。
4. 在控制面源码目录运行 `RETENTION_PROFILE=1 go test -v -run '^TestRetentionUpgradeProfile$' -count=1 ./internal/app/metric`。用例只创建临时 SQLite 库，输出机器可读的清理耗时、游标、页数和复核结果。正式环境仍需单独测量。

## 1. 资源属性映射（signal → resource）

资源属性描述**被观测的节点**（`service.name` 描述导出方），来源为 `agents`
资产行；内核事件行的 `resource_id`（节点侧通常为主机名）优先作为 `host.name`。

| 来源 | OTel 资源属性 | 说明 |
|---|---|---|
| `agents.hostname`（事件行 `resource_id` 优先） | `host.name` | 节点主机名 |
| `agents.ip` | `host.ip` | 节点 IP |
| 固定值 | `service.name` = `manage-service` | 导出方身份 |
| `agents.id` | `tuxbuddy.agent.id` | 控制面节点主键 |
| `agents.agent_uuid` | `tuxbuddy.resource.id` | Resource Contract 的 `linux.host` 稳定 id |

事件行 labels 中 CRI 富化的容器维度按 OTel 语义键改名后作为记录属性
（条数 ≤ 32、键 ≤ 64B、值 ≤ 256B，超限截断）：

| 节点侧标签 | OTel 属性 |
|---|---|
| `pod_name` | `k8s.pod.name` |
| `pod_uid` | `k8s.pod.uid` |
| `namespace` | `k8s.namespace.name` |
| `container_id` | `container.id` |

> 如实说明：cgroup 维度当前节点侧标签未携带，导出面无 `cgroup.*` 属性——
> 标签出现即按上表透传，不虚构。

## 2. 指标映射表（判据 2：与 Prometheus 导出面同名）

容器表单独对齐 `os_monitor` 原始指标名。`container_cpu_throttled` 与 `container_cpu_usage` 保留百分数。`container_mem_used`、`container_mem_limit` 及 `container_rx_bytes`、`container_tx_bytes` 使用字节。`container_rx_dropped` 和 `container_tx_dropped` 使用包数。网络差值按窗口 Gauge 导出。以上八项需要唯一 `container_id`，网络项还需要接口 `name`。`container_series_dropped` 是节点级计数。身份缺失或无法唯一识别时计入 `unmapped`，不合并到其他容器。

下表的主机指标名与 manage-agent 的 Prometheus 导出面（`internal/metrics`
`hostMetricDescs` / `desc*`，`manage_agent_*`）**逐字一致**——同一条指标只允许
一个口径。样本名 → OTel 名的映射由 `internal/app/otelexport/mapping.go`
的 `promFace` 承载，黄金清单由用例 `TestMetricNamesIdenticalToPrometheusFace`
双向对账（映射表多一条 / 少一条 / 改一个字母都判红）。

| 样本名（metric_samples.metric） | OTel / Prometheus 指标名 | 单位 | 类型 | 换算 |
|---|---|---|---|---|
| `cpu_usage` | `manage_agent_host_cpu_usage_percent` | % | gauge | — |
| `load1` / `load5` / `load15` | `manage_agent_host_load1` / `_load5` / `_load15` | — | gauge | — |
| `mem_total_kb` | `manage_agent_host_mem_total_bytes` | By | gauge | ×1024（KB→bytes） |
| `mem_used_kb` | `manage_agent_host_mem_used_bytes` | By | gauge | ×1024 |
| `mem_usage` | `manage_agent_host_mem_usage_percent` | % | gauge | — |
| `disk_total_kb` | `manage_agent_host_disk_total_bytes` | By | gauge | ×1024 |
| `disk_used_kb` | `manage_agent_host_disk_used_bytes` | By | gauge | ×1024 |
| `disk_usage` | `manage_agent_host_disk_usage_percent` | % | gauge | — |
| `net_rx_bytes` | `manage_agent_host_net_rx_bytes_total` | By | **sum（单调）** | — |
| `net_tx_bytes` | `manage_agent_host_net_tx_bytes_total` | By | **sum（单调）** | — |
| `cpu_count` | `manage_agent_host_cpu_count` | — | gauge | — |
| `agent_goroutines` | `manage_agent_agent_goroutines` | — | gauge | — |
| `agent_uptime_seconds` | `manage_agent_agent_uptime_seconds` | s | gauge | — |
| `agent_mem_used_bytes` | `manage_agent_agent_mem_used_bytes` | By | gauge | — |
| `agent_cpu_percent` | `manage_agent_agent_cpu_percent` | % | gauge | — |
| `agent_telemetry_dropped_total` | `manage_agent_telemetry_dropped_total` | — | sum（单调） | — |
| `agent_telemetry_spool_items` | `manage_agent_telemetry_spool_items` | — | gauge | — |
| `agent_telemetry_spool_bytes` | `manage_agent_telemetry_spool_bytes` | By | gauge | — |
| `agent_outbox_pending` | `manage_agent_outbox_entries`（属性 `state=pending`） | — | gauge | — |
| `agent_command_queue_depth` | `manage_agent_command_queue_depth` | — | gauge | — |

- **未登记的样本名不进导出面**（含 `topk.*` 进程序列与第三方插件指标）——
  与 Prometheus 面「未登记的样本名不进入指标面」同一口径，丢弃并计入
  `otel_export_rows_total{result=unmapped}`；
- datapoint 属性 = 样本 `tags`（`k=v` 解析，受条数/长度上限约束）+ 指标固定属性；
- counter 语义：OTLP `Sum`，`is_monotonic=true`、temporality=CUMULATIVE——
  与 Prometheus 抓取累计值点一致；gauge 导出 OTLP `Gauge`；
- 导出时间 = 样本 `ts`（指标面时间语义不变）。

## 3. 内核事件映射（判据 1：kind 与 Evidence Contract 1:1）

内核事件导出为 **OTLP Logs**（日志记录），**不引入第二套事件语义**：

| 来源（bpf_kernel_events） | OTLP Logs 字段 / 属性 | 说明 |
|---|---|---|
| `kind` | 属性 `event.name` **= body** | **逐字 = Evidence Contract / bpf-event/v1 共享命名表的 kind**（用例 `TestEventKindAlignment`：命名表每个 kind 都导出、无表外事件名、`event.name` 与 body 同名） |
| `severity`（info/warning/critical…） | `severity_number` + `severity_text` | 映射表：`info`→INFO(9)、`warning`→WARN(13)、`error`→ERROR(17)、`critical`→FATAL(21)；未知值按 info 处理、`severity_text` 保留原串 |
| `observed_at` | `time_unix_nano` | 节点侧观测时间原样导出（spool 补发不改写，§6 时间对齐） |
| `value` / `unit` | 属性 `event.value`（double）/ `event.unit`（string） | 计数值与单位 |
| `quality` | 属性 `quality` | Evidence Contract 四态（valid/stale/unsupported/error） |
| `labels_json` | 记录属性（按 §1 改名表 + 条数/长度上限） | 含 pid/comm 等进程维度与 CRI 富化标签 |

`kind` 不在共享命名表（`bpfevent.EventKinds`）的行不导出并计数 `unmapped`
（摄取侧已拒绝 unknown_kind，此处为导出面兜底）。

## 4. 批量与背压

- **分批**：单轮每信号拉取 `BatchSize × 4` 行，按 `BatchSize` 切成多个请求
  （用例 `TestBatchingSplitsByBatchSize` 断言 5 行/批 2 → 3 批 2+2+1）；
- **有界队列**：发送队列深度 `QueueSize`（批），单 worker 串行发送（顺序 =
  入队顺序，天然限速）；**队列满立即丢弃整批并计数**，`enqueue` 永不阻塞
  （用例 `TestQueueFullDropsWithCounter`）——导出面慢不反压摄取/查询路径，
  与事件投递的丢弃计数同纪律；
- **失败**：非 2xx / 网络错误计 `failed`，不重试（best-effort，缺口经计数可见）。

## 5. 用例索引

| 判据 | 用例 |
|---|---|
| 判据 2：指标名与 Prometheus 面一致 | `internal/app/otelexport/mapping_test.go` `TestMetricNamesIdenticalToPrometheusFace`（双向黄金清单） |
| 判据 1：resource 属性映射 | `TestResourceAttributesFromFixture`、`TestMetricRequestShape` |
| 判据 1：kind 1:1 对齐 | `TestEventKindAlignment`（共享命名表逐个对账 + severity） |
| 缺省 OFF | `TestNewDefaultOff`、`internal/conf` `TestLoadOTelExportConfig` |
| 端到端（名字/换算/属性/时间） | `TestExportEndToEnd` |
| 分批 / 背压 / 失败计数 | `TestBatchingSplitsByBatchSize`、`TestQueueFullDropsWithCounter`、`TestWorkerCountsFailedBatch` |
| 不回填历史 | `TestCursorSkipsHistoricalRows` |

## 6. 边界（不做什么）

- 不做 OTLP **trace** 导出——tracing 链路已由 `TracingConfig`（bootstrap）
  承载，本单只补指标与事件两个 signal；
- 不重试、不落盘补发导出批——缺口由计数暴露，权威数据仍在关系库/镜像面；
- 不导出未登记指标名与表外事件 kind（双口径比缺数据更危险）。
