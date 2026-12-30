# 遥测存储设计（System Telemetry Storage Design）

> 状态：生效中（[ADR-0002](https://github.com/TuxBuddy/TuxBuddy/blob/main/docs/ADRs/ADR-0002-unified-system-telemetry-storage.md) 已于 2026-12-14 通过组织级 L3 评审 → **Accepted**，评审记录 [TuxBuddy#27](https://github.com/tuxbuddy/TuxBuddy/issues/27)；本仓实现已按本文口径运行，缺口项见 §9）
> 日期：2026-12-14 · 关联：[TuxBuddy/TuxBuddy#12](https://github.com/tuxbuddy/TuxBuddy/issues/12)（Epic：统一遥测存储）、[manage-service#42](https://github.com/tuxbuddy/manage-service/issues/42)、[manage-service#53](https://github.com/tuxbuddy/manage-service/issues/53)（§9 G5 制品侧）、[manage-service#54](https://github.com/tuxbuddy/manage-service/issues/54)（§9 G5 Top-K 侧）、[ADR-0002](https://github.com/TuxBuddy/TuxBuddy/blob/main/docs/ADRs/ADR-0002-unified-system-telemetry-storage.md)
> 适用：manage-service（控制面遥测面）· manage-agent（采集与补发面）

本文定义 TuxBuddy 集中式系统观测平台的**遥测数据存储设计**：分层归属、schema、保留周期（TTL）、降采样、桶合并与分位口径、时间对齐、高基数控制与资源关联。

**首要约束**：系统观测平台的难点不只是写探针，更是数据管道的容量控制。容量按 1000 节点 ≈ 11.52 亿样本/日估算，任何「先存下来再说」的策略都会在生产环境失控。

## 1. 分层归属

| 数据类型 | 存储 | 保留周期（默认） | 现状 |
|---|---|---|---|
| 主机与节点资产 | 关系库（PG / SQLite / MySQL） | 资产生命周期 | 已落地 |
| 系统基础指标 | 关系库 `metric_samples`（缺省）/ ClickHouse（配置启用时**选层**，二选一不双写） | 30–90 天 | 已落地（OTLP 导出可选、缺省关闭；**外部 Prometheus 写入未实现**——设计中的可选项） |
| eBPF 延迟直方图 | 关系库（近期）+ ClickHouse（长期） | 7–30 天 | 已落地 |
| 进程级 Top-K | 指标面同层（选层）：关系库 `metric_samples`（`topk.` 前缀，CH 未配置时）/ ClickHouse（配置启用时） | 7–30 天（随指标保留期，缺省 720 小时 = 30 天） | 已落地（上报契约 / 高基数上限 / Top-K 查询 / **CH 选层接线**，见 §2.7、§9 G7） |
| 内核异常事件 | 关系库（近期）+ ClickHouse（长期） | 30–180 天 | 已落地 |
| Profiling 制品（火焰图/栈） | 文件（本地 CAS，根目录 `ARTIFACT_ROOT`） | **168 小时（7 天）** | 已落地（CAS 落盘 + 元数据表 + 保留期清理，见 §2.5 / §3） |
| 诊断结论与故障案例 | 关系库 | ≥180 天 | 部分落地 |
| 审计记录 | 关系库（`audit` 包无任何 ClickHouse 路径） | 按合规要求 | 已落地（audit 独立清理） |

分层原则：

1. **资产、配置、用户、任务归关系库**——它们低频、可变、需要事务与外键；
2. **高频内核事件、指标、直方图归 ClickHouse**——只增不改、不需要跨行事务；
3. **火焰图、调用栈、大型诊断包归文件或对象存储**——关系库与 ClickHouse 都不适合大二进制体；
4. 分层按数据类分两型（2026-12-14 L3 评审后写死，见 §9 G7）：
   - **bpf 面（直方图 / 内核事件）双写**——关系库始终写、ClickHouse 镜像同步写：关系库保近期可查（ClickHouse 未启用或离线时主链路不受影响），ClickHouse 保长期分析；
   - **指标面（系统基础指标 / 进程级 Top-K）选层**——配置了 ClickHouse 就只写镜像面、查询也只读镜像面，未配置才落关系库；**两者不同时写**（否则两库分叉、容量翻倍，且清理要管两处）。

> **Profiling 制品的落法**（§2.5 / §3 展开）：制品本体是**大二进制**，关系库与 ClickHouse 都不适合 ⇒ 落**本地文件的内容寻址存储**（CAS，路径 `objects/<sha[:2]>/<sha>`），元数据（文件名 / sha256 / 字节数 / 归属 / 过期时刻）落关系库 `artifacts` 表；同内容天然去重，文件按**引用计数**回收（最后一条元数据删除时才删文件）。节点侧制品（诊断 profiling 制品、file_pull 物料）建行即写过期时刻（默认 7 天）；人工上传的运维物料不自动过期。

## 2. Schema

### 2.1 关系库：直方图摘要行 `bpf_histogram_samples`

| 字段 | 类型 | 说明 |
|---|---|---|
| `id` | uint64 PK | |
| `event_id` | string(64) unique | 幂等键（`uq_bpf_hist_event`）：agent 重试 / spool 补发产生同一指纹 |
| `agent_id` | uint64 | 索引 `idx_bpf_hist_query` priority 1 |
| `resource_id` | string(128) | 索引 priority 2；空表示主机级 |
| `kind` | string(64) | 索引 priority 3；与 bpf-event/v1 kind 对齐 |
| `unit` | string(32) | |
| `bucket_count` / `total_count` / `sum` / `min` / `max` | int / uint64 / float64 | 摘要统计 |
| `p50` / `p99` | float64 | 节点侧计算的摘要分位（**跨节点聚合不可用**，见 §5） |
| `labels_json` | text | 标签集（JSON） |
| `artifact_ref` | string(255) | 关联制品引用（火焰图/栈） |
| `source` / `plugin` / `agent_version` | string | 采集来源与版本 |
| `quality` | string(16) | `valid` / `stale` / `unsupported` / `error`（Evidence Contract 四态）。**本表的产出方是控制面**——按 `observed_at` 与当前时间的偏差派生，**只产生 `valid` / `stale`** |
| `reason` | string(255) | quality 非 valid 时的原因（**不支持不得伪装为正常值**） |
| `observed_at` | time | 索引 priority 4：**内核/节点侧发生时间**，spool 补发时保持不变 |
| `ingested_at` | time | **服务端入库时间** |

> `observed_at` 与 `ingested_at` 严格分离，永不互相覆盖——补发数据的时间语义必须可还原。

> **质量四态的作用面（2026-12-14 L3 评审澄清）**：`bpf-event/v1` 契约**没有 quality 字段**，节点侧不上报质量态 ⇒ 本表 quality 只由控制面派生，取值只会是 `valid` / `stale`（未来偏差、超出补发窗口）。**`unsupported` / `error` 是 Evidence Contract 的采集面产出**（system-monitor / 插件证据面：能力读不到时产出 `unsupported` + `reason`，见 [evidence-contract.md §3](https://github.com/tuxbuddy/TuxBuddy/blob/main/docs/specs/evidence-contract.md)），本表不接收；能力缺失在本面的表现是**不产出该条**，而不是落一个 0 冒充正常值。

### 2.2 关系库：逐桶展开行 `bpf_histogram_buckets`

| 字段 | 类型 | 说明 |
|---|---|---|
| `sample_id` | uint64 | 索引 `idx_bpf_hist_bucket_sample` priority 1 |
| `agent_id` / `resource_id` / `kind` | | 索引 `idx_bpf_hist_bucket_query` priority 1/2/3 |
| `le` | float64 | **桶上界**（节点侧 `BucketLE = 1 << slot`，全组织统一） |
| `count` | uint64 | 该桶累计计数 |
| `observed_at` / `ingested_at` | time | 索引 priority 4 / — |

### 2.3 关系库：存储层 rollup 行 `bpf_histogram_rollups`

| 字段 | 类型 | 说明 |
|---|---|---|
| `granularity` | string(8) | 层标识：`1m` / `5m` / `1h`；唯一键 priority 1 |
| `bucket_start` | time | 时间桶起点（UTC，观测时间向下取整）；唯一键 priority 2 |
| `agent_id` | uint64 | 唯一键 priority 3 |
| `resource_id` | string(128) | 唯一键 priority 4；空表示主机级 |
| `kind` | string(64) | 唯一键 priority 5 |
| `le` | float64 | 桶上界；`le = -1` 为**总量行**哨兵；唯一键 priority 6 |
| `count` | uint64 | 该桶累计计数（总量行 = 该时间桶总样本数） |
| `terminated_total` | uint64 | 「在 le 处终止」的批次总量之和（#46）：更大 le 上这些批次的累计计数等于其总量，合并时补回 |
| `observed_at` | time | = `bucket_start`；索引 `idx_bpf_rollup_query` priority 3 |
| `ingested_at` | time | 服务端入库时间 |

唯一键 `uq_bpf_rollup (granularity, bucket_start, agent_id, resource_id, kind, le)`：同一时间桶的重复上报按 `count` **累加**（`ON CONFLICT … DO UPDATE SET count = count + excluded.count`；MySQL 用 `VALUES(count)`）。批次级幂等由上游 `event_id` 唯一索引保证——只有新插入的批次才写 rollup。

### 2.4 关系库：内核事件 `bpf_kernel_events`

| 字段 | 类型 | 说明 |
|---|---|---|
| `event_id` | string(64) unique | 幂等键（`uq_bpf_event_id`）：服务端按事件内容指纹计算 |
| `agent_id` / `resource_id` / `kind` / `severity` | | 索引 `idx_bpf_event_query` priority 1/2/3/4 |
| `value` / `unit` | float64 / string | |
| `labels_json` / `payload_json` | text | |
| `artifact_ref` | string(255) | |
| `source` / `plugin` / `agent_version` | string | |
| `quality` / `reason` | string | 同上四态 + 原因 |
| `observed_at` / `ingested_at` | time | 索引 priority 5 / — |

### 2.5 关系库：Profiling 制品表 `artifacts` / `artifact_uploads` / `artifact_chunks`

制品本体落文件（CAS），关系库存**元数据 + 会话**，不存二进制本体。

| 表 | 字段 | 说明 |
|---|---|---|
| `artifacts` | `id` PK | |
| | `name` / `filename` / `content_type` | 展示用元信息 |
| | `sha256`（index）/ `md5` | 内容寻址键；磁盘路径 `objects/<sha[:2]>/<sha>`，同内容天然去重 |
| | `size` | 字节数 |
| | `storage_path` | 磁盘路径（不外泄给客户端） |
| | `source` | **归属**：`operator`（人工上传的运维物料，**不自动过期**）/ `agent`（节点侧制品：诊断 profiling 制品、file_pull 物料，**带过期时刻**）。同一 sha 被两种来源共享时 `operator` 优先（不夺走永久属性） |
| | `expires_at`（index） | 过期时刻；`NULL` = 永不过期（人工物料）。节点侧制品建行即写 `now + ARTIFACT_RETENTION_HOURS` |
| | `created_by` / `created_name` / `created_at` | 上传者与时刻 |
| `artifact_uploads` | `id` / `name` / `filename` / `size` / `chunk_size` / `total_chunks` | 分片上传会话 |
| | `status` | `open` / `completed` |
| | `created_at` / `updated_at` | `updated_at` **每次收分片推进** ⇒ 停滞判定的依据（否则长上传会被误判为孤儿） |
| `artifact_chunks` | `upload_id` + `index`（联合唯一）/ `size` / `path` | 已收分片 |

**制品与遥测行的关联**：直方图 / 事件行的 `artifact_ref` 字段（`bpf_histogram_samples.artifact_ref`）指向制品；诊断任务的 `artifact_id` / `artifact_sha256` / `artifact_bytes` / `artifact_ttl_hours` 指向诊断结果所用的制品，控制面在回传时校验制品存在性与 sha 一致（不一致直接拒绝，见 `internal/app/diagnosis/service.go`）。

**回收口径**：过期制品删「行 + CAS 文件」；同 sha 仍有其它行在用时**保留文件**（引用计数），只有最后一条元数据删除时才删；仍在诊断下载保障窗口内的制品**跳过本轮**（行与文件都不删）。

### 2.6 ClickHouse 镜像表

```sql
-- 直方图逐桶（长期分析面）
CREATE TABLE IF NOT EXISTS <db>.bpf_histogram_buckets (
    agent_id     UInt64,
    resource_id  String,
    kind         String,
    le           Float64,
    count        UInt64,
    observed_at  DateTime64(3),
    ingested_at  DateTime64(3)
) ENGINE = MergeTree ORDER BY (agent_id, kind, observed_at)
TTL toDateTime(observed_at) + INTERVAL 720 HOUR;   -- 保留周期随配置调整（ALTER … MODIFY TTL）

-- 内核事件（ClickHouse 主存储；未配置 CLICKHOUSE_URL 时回退关系库 bpf_kernel_events）
CREATE TABLE IF NOT EXISTS <db>.manage_bpf_kernel_events (
    event_id      String,
    agent_id      UInt64,
    resource_id   String,
    kind          String,
    severity      String,
    value         Float64,
    unit          String,
    labels_json   String,
    payload_json  String,
    artifact_ref  String,
    source        String,
    quality       String,
    reason        String,
    plugin        String,
    agent_version String,
    observed_at   DateTime64(3),
    ingested_at   DateTime64(3)
) ENGINE = ReplacingMergeTree ORDER BY (agent_id, kind, observed_at, event_id)
TTL toDateTime(observed_at) + INTERVAL 720 HOUR;   -- 同上
```

历史分层：

- **直方图**：关系库仍是主链路与降级查询面，`bpf_histogram_buckets` 是 best-effort 逐桶镜像；
- **内核事件**：配置 `CLICKHOUSE_URL` 后以 `manage_bpf_kernel_events` 为主存储（写入批量、按节点+时间窗口查 `event_id` 做幂等判定，查询用 `FINAL` 去重），关系库不再写入新事件；未配置/初始化失败时完整回退 SQLite（`bpf_kernel_events`）。事件量级（如 `cpu.throttling` 每秒数条）放进 SQLite 会让控制面库持续膨胀。
- 排序键 `(agent_id, kind, observed_at, event_id)` 同时服务告警/看板的「节点 + 类型 + 时间窗口」范围查询与 ReplacingMergeTree 去重。
- **插件数据 latest 表**：`manage_plugin_data` 的每次写入由物化视图 `manage_plugin_data_latest_mv` 同步到 `manage_plugin_data_latest`（`ReplacingMergeTree(ts)`，`ORDER BY (agent_id, plugin, group_name, metric_name, str_value)`，同保留期 TTL）。`plugin-data?latest=1` 与 `LatestGroup` 直接查该表并 `FINAL` 合并，耗时与序列数而非历史行数成正比（原 `ORDER BY ts DESC LIMIT 1 BY` 需对全部历史排序，实测 170 万行约 0.5s）；启用前已有存量需一次性回填该表。

**保留周期（TTL）**：两张表建表即带表级 TTL，表达式 `toDateTime(observed_at) + INTERVAL <retention_hours> HOUR`——按 `observed_at` 过期，与关系库删除列（`observed_at < cutoff`）**同列同语义**；保留周期与关系库同源同参（`bpf_telemetry.retention_hours`，缺省 720 小时 = 30 天），`<= 0` 时与关系库同语义禁用（`REMOVE TTL`）。

★ **必须显式 `toDateTime`**：ClickHouse 不接受结果为 `DateTime64` 的 TTL 表达式（`BAD_TTL_EXPRESSION`），直接写 `observed_at + INTERVAL …` 会让建表与 `MODIFY TTL` 双双失败。

两点如实说明：

1. `CREATE TABLE IF NOT EXISTS` 不会修改已存在表的 TTL，因此启动时额外执行 `ALTER TABLE … MODIFY TTL`——**配置变更对老表同样生效**；ALTER 失败只记日志（不因 TTL 应用失败而整体不可用）；
2. 表级 TTL 在后台 merge 时增量生效；周期清理（`RunRetention`）**不再**对 ClickHouse 表主动发 `ALTER TABLE … DELETE`，避免每小时对百万行表反复创建整表 mutation（`purgeBefore` 仅保留给运维手工/测试）。

### 2.7 进程级 Top-K 序列（指标面，issue #54）

Top-K 序列**不新建表**：落指标面 `metric_samples`，以保留前缀 `topk.` 与主机级指标分流，维度标签白名单仅 `pid` / `comm` / `container` 三类（§7 上限）。同表直接继承三个既有面：ClickHouse 指标镜像（§2.6 同款 best-effort，配置启用时生效）、保留期（§3 指标行，缺省 720 小时 = 30 天）、选层口径（配置了 ClickHouse 走镜像面，否则关系库——与指标面完全同口径，不另立分层）。

> **实现状态（2026-12-14）**：Top-K 原先直插关系库 `dao.MetricRepository`，**绕过了选层**——CH 启用时既不进镜像面、又与普通指标分处两库（L3 评审发现，§9 G7）。现已改走指标面存储层（`metric.Service` 的 `InsertSamples` / `QuerySamples` / `PurgeBefore`，与 `Ingest`/`Query` 同一个存储分支），并由真实 ClickHouse 24.8 用例 `TestTopKIngestAndQueryThroughClickHouse` 背书：CH 启用时关系库 0 行、镜像面可查、TopK 查询结果一致。

| 字段 | 来源 | 说明 |
|---|---|---|
| `agent_id` / `metric` / `value` / `ts` | 指标面同列 | `metric` 必带 `topk.` 前缀（契约强制，否则 400）；`ts` = 快照观测时刻（未来时钟漂移按指标面同口径回落） |
| `tags` | 摄取面组装 | `pid=<正整数>,comm=<≤32B>[,container=<≤128B>]`；白名单外的标签键丢弃并计数 |

- **上报契约（采集面）**：`POST /api/v1/agents/:agent_id/topk`，body `{metric, ts?, entries: [{pid, comm, container?, value}]}`。控制面按 `value` 降序截断到 **K = 10**（`toptelemetry.DefaultTopK`），单快照条目上限 200，超出截断并计数。ebpf-sensor 既有的 top 产出（sched 唤醒/迁移、blockio 慢 IO、offcpu 阻塞、reclaim 站点）按此契约推送即成序列；manage-agent 的 **/proc 进程级 Top-K**（`topk.process.cpu_pct` / `topk.process.rss_kb`，`control_plane.enable_process_top_k` 开启时按周期推送，实现与口径见 manage-agent `docs/metrics.md`）也按此契约上报——两仓指标名、条目字段、上限常量同源（manage-agent b4a2ba6）。
- **索引顺序**：沿用 `idx_metric_agent_name_ts (agent_id, metric, ts)`——与 §8 的 agent → 指标 → 时间查询模式一致。
- **查询（消费面）**：`GET /api/v1/projects/:project_id/metrics/topk?metric=topk.*&from&to&k`，按窗口**合计降序**返回 rank / 进程聚合（sum/avg/samples）/ 时间桶点（步长 = 窗口跨度/100、下限 60s）；普通指标查询 / 聚合 / 标签端点对 `topk.*` 同样可用（同表同面，不另立查询协议）。
- **资源关联**：经 `agent_id` → `linux.host`（§8）；Top-K 行不带独立 `resource_id` 列（与指标面一致）。


## 3. 保留周期（TTL）

| 存储 | 配置项 | 默认 | 清理机制 |
|---|---|---|---|
| 关系库 BPF 遥测（原始层） | `BPF_RETENTION_HOURS`（env） | **720 小时（30 天）** | `bpftelemetry.RunRetention` 每小时分批清理（`DeleteHistogramsBefore` / `DeleteEventsBefore`）；`<= 0` 表示不自动清理 |
| 关系库 BPF rollup（1m/5m/1h 三层） | `BPF_ROLLUP_1M_RETENTION_HOURS` / `BPF_ROLLUP_5M_RETENTION_HOURS` / `BPF_ROLLUP_1H_RETENTION_HOURS`（env） | 720 / 2160 / 4320 小时（30 / 90 / 180 天） | 同一 `RunRetention` 周期内**按层独立**清理（`DeleteRollupsBefore`）；`<= 0` 该层不自动清理 |
| 关系库插件数据 | `plugin_data.retention_hours` | **168 小时（7 天）** | `plugindata.RunRetention` 周期清理（`<= 0` 禁用） |
| 关系库指标采样点（含进程级 Top-K 序列，§2.7） | `METRIC_RAW_RETENTION_HOURS`（env，原始窗口）与 `METRIC_RETENTION_HOURS`（env，硬保留） | 原始窗口 **48 小时** / 硬保留 720 小时（30 天） | `metric.RunRetention` 每小时分批清理。分层开启时以较短窗口为目标，同时检查 5 分钟与 1 小时的汇总进度。任一进度缺失、未按桶对齐或指向尚未结束的桶时，仅按硬保留期清理。设置 `METRIC_PURGE_ROLLED_UP_RAW=false` 可单独关闭提前清理，保留分层读取和汇总。未设置或设为 `true` 时沿用原始窗口配置。此项不影响 ClickHouse TTL。缩短窗口前分段复核已有历史，修补失败时保留原始数据。`raw_retention_hours = 0` 禁用分层，`retention_hours <= 0` 不自动清理。Top-K 行同表处理 |
| 关系库 Profiling 制品（节点侧） | `ARTIFACT_RETENTION_HOURS`（env） | **168 小时（7 天）** | `artifact.RunRetention` 周期清理：过期行 + CAS 文件（同 sha 仍有其它行时保留文件）；`0` 表示不自动清理 |
| 关系库分片上传会话（孤儿） | `ARTIFACT_UPLOAD_GRACE_HOURS`（env） | **24 小时** | 同一清理器：停滞会话（`updated_at` 超期）→ 删临时分片目录 + 会话行；`0` 表示不清理 |
| 关系库审计 | `audit.retention_days` | 按合规配置 | `audit.RunRetention` 每小时分批清理 |
| 关系库告警实例 | `alert.retention_days` | 按配置 | 告警引擎评估周期内每小时清理一次 |
| ClickHouse（bpf 直方图镜像/事件主存储、指标面、插件数据） | 分别同源同参：`BPF_RETENTION_HOURS` / `METRIC_RETENTION_HOURS` / `plugin_data.retention_hours` | 720 / 168 / 168 小时 | 表级 TTL（按 `ts`/`observed_at`）在后台 merge 增量清理；配置变更经 `ALTER TABLE … MODIFY TTL` 生效；周期任务不再发整表 mutation |

制品的两个 TTL 不是同一口径，不混用：

- **存储侧保留期** `ARTIFACT_RETENTION_HOURS`（缺省 168 小时）：节点侧制品建行即写 `expires_at = now + 保留期`，到期由 `artifact.RunRetention` 删除「行 + CAS 文件」；
- **下载保障窗口** `DIAGNOSIS_RESULT_TTL_HOURS`（缺省 72 小时）：诊断结果侧的承诺——「用户在这个窗口内还能下载该制品」，记在诊断任务的 `artifact_ttl_hours` 上。

两者不一致时（窗口 > 保留期）以**更晚者**为准：清理器删制品前先查诊断引用，仍在窗口内的制品**跳过本轮**（行与文件都不删），窗口过后下一轮才回收。查库异常时保守保留文件（宁可多占磁盘，不可删掉在用制品）。人工上传的运维物料**不带过期时刻**，不在自动清理范围。

补发窗口（与 TTL 独立）：`bpf_telemetry.history_window_hours` 缺省 **24 小时**——`observed_at` 早于 `now - 窗口` 的补发批次按 `stale` 质量落库（**保留原始时间供审计取证**），不丢弃、不伪装为实时。

单批条数上限：`bpf_telemetry.max_items_per_payload` 缺省 **1000**（与节点侧批量分片对齐），超出部分截断并计数。

## 4. 降采样

**存储层 rollup 已落地**（manage-service#44，commit 8d90da5）：原始层之外并行写入 1m / 5m / 1h 三层汇总行，长窗口查询自动选层并在响应中标注数据粒度。查询期降采样（`internal/app/metric/service.go`）仍然保留——两者口径一致，rollup 层不替代查询期聚合。

### 4.1 分层与保留期

| 层 | 粒度 | 配置项（env） | 默认保留 |
|---|---|---|---|
| raw | 原始桶 | `BPF_RETENTION_HOURS` | 720 小时（30 天） |
| rollup_1m | 1 分钟 | `BPF_ROLLUP_1M_RETENTION_HOURS` | 720 小时（30 天） |
| rollup_5m | 5 分钟 | `BPF_ROLLUP_5M_RETENTION_HOURS` | 2160 小时（90 天） |
| rollup_1h | 1 小时 | `BPF_ROLLUP_1H_RETENTION_HOURS` | 4320 小时（180 天） |

`BPF_ROLLUP_ENABLED` 控制开关（缺省开）。关闭后只写原始层，长窗口查询回落原始层（不退化为空结果）。

### 4.2 如何合并稀疏分桶

- **先求差，再汇总**。同一批次中，相邻累计计数相减得到每个区间的频次。新写入把频次按 `le` 存在 `bucket_delta`。查询按边界排序，合并各批频次，再逐项累加一次。这样即使某一批次省略了中间的空桶，也能保留它在其他边界的贡献。
- **分母**来自 `le = -1` 的总量行。`count` 等于所有观测数，`bucket_delta` 等于由新版写入、能够精确合并的观测数。查询分别核对分母、频次之和以及分布末端。总量对不上时返回 409。
- **升级**前先备份。使用仓库的 `migrate` 工具为 `bpf_histogram_rollups` 增加默认值为 0 的非空列 `bucket_delta`。旧行保留原值。禁止把旧累计值直接复制到增量列。旧副本可继续使用 `count` 和 `terminated_total`，混写期间以较低的精度标记为准。
- **旧数据**。总量行显示存在旧版观测时，该节点沿用旧算法，根据 `terminated_total` 结转并维持累计计数单调。接口返回 `legacy_rollup=true`，中间分桶的计数可能偏低，分位数可能偏高。等旧数据退出查询窗口后，标记自动消失。
- **回归样例**。两批累计数据分别为 `(10,95) (100,100)` 和 `(5,5) (50,10)`，共 110 次观测。在 `le=50` 处应有 105 次，P95 为 50。`TestHistogramSparseRollupsPreserveEveryQuantile` 同时覆盖三个粒度。`TestHistogramLegacyMixedRollupAndCorruption` 验证混写、缺桶和原始数据查询。

### 4.3 写入与选层

- **写入**。每个直方图的摘要、全部原始分桶及开启的 1m、5m、1h 汇总一起提交。写入失败整条回滚。重传确认原始桶完整后才会返回重复回执。ClickHouse 镜像仍在事务外。
- **选层**（`selectRollupGranularity`）：窗口落在原始层保留期内 → 走原始层（粒度最细、含 summary 统计）；否则取**保留期能覆盖整个窗口的最细层**；没有任何一层覆盖窗口 → 取保留期最长的层（此时结果只覆盖该层保留期内的数据，仍优于回落到保留期更短的原始层）；
- **粒度标注**：响应 `HistogramDistribution.granularity` 取值 `raw` / `1m` / `5m` / `1h`，避免用户把 1h 粒度的 P99 当作实时值；
- **窗口对齐**。查询会包含与起止时间相交的整个时间桶，边缘可能含窗口外样本。带标签的查询只使用留存的原始数据。确认告警时按同一节点、相同时间和有效样本核对，告警本身只使用原始分布。
- **分层清理**：各层按自己的保留期独立清理（`RunRetention` → `DeleteRollupsBefore`），与原始层保留期互不干扰（原始层缩短后由 rollup 层承担长期留存）。

汇总查询先按节点、类型和分桶边界合并，再检查 20,000 行上限。超限返回 409，请缩小查询范围。原始查询标注 `truncated` 及排除的缺桶批次数 `incomplete_samples`。如有缺桶，告警本轮证据不足，不判恢复。

### 4.4 容量收益（可量化）

**前提：容量收益来自「原始层缩短 + rollup 承担长期」，不是「加 rollup」本身。** 行数模型（假设：1000 节点、上报周期 15s、每批 32 个 le 槽位 ⇒ 576 万批/日 ⇒ 原始层 1.84 亿桶行/日）：

| 方案 | raw | 1m | 5m | 1h | 合计行数 | 相对现状 |
|---|---|---|---|---|---|---|
| 现状（仅原始层，30 天） | 55.3 亿 | — | — | — | **55.3 亿** | 基准 |
| 加三层 rollup，原始层仍 30 天 | 55.3 亿 | 13.8 亿 | 8.3 亿 | 1.4 亿 | 78.8 亿 | **+43%（反而变大）** |
| 原始层缩到 7 天 + 三层 rollup | 12.9 亿 | 13.8 亿 | 8.3 亿 | 1.4 亿 | 36.4 亿 | **−34%，且历史覆盖从 30 天扩到 180 天** |

（总量行与摘要行量级小一个数量级，未计入上表；单行字节数随索引与行宽变化，上表只给行数口径，**不作采购规格**。）

**真实环境实测**（issue #52，真实 MySQL 8.0：2 小时 × 15s 节奏 × 32 个 le 槽位 = 480 批，覆盖完整 1m / 5m / 1h 桶）：

| 层 | 实测行数 | 实测速率（行 / 节点·小时） | §4.4 模型 | 偏差 |
|---|---|---|---|---|
| raw | 15,360 | 7,680 | 7,680 | 0% |
| rollup_1m | 3,960 | 1,980 | 1,980 | 0% |
| rollup_5m | 792 | 396 | 396 | 0% |
| rollup_1h | 66 | 33 | 33 | 0% |

三档组合按**实测速率**投影：**加三层（原始层仍 720h）= +42%**（模型 +43%）；**原始层缩到 168h + 三层 = −32.8%**（模型 −34%）——差异来自 rollup 层每个时间桶多一行**总量哨兵**（`le = -1`，占 rollup 行数 1/33，上表模型未计）。⇒ 上表的 −34% 是未计哨兵行的口径，实测口径为 −32.8%，相差 1.2 个百分点。

字节口径在 InnoDB 上按扩展（extent）分配，小样本下两张表都落在 ~4 MiB 量级，**不可直接互比** ⇒ 容量对比以**行数口径**为准。原始层与 rollup 层在桶边界对齐窗口上的 P50 / P95 / P99 实测**完全一致**（真实环境同批断言）。

★ **推荐生产组合**：`BPF_RETENTION_HOURS=168`（原始层 7 天）+ 三层 rollup 默认值 —— 近期查询走原始层，长期查询走 rollup 层。**默认配置未改**（原始层仍 720h），切换属运维显式决策。

节点侧不做降采样（`manage-agent/docs/metrics.md`）：降采样决策集中在控制面，避免多节点口径分裂。

## 5. 桶合并与分位口径

### 5.1 唯一口径：先合桶，再算分位

```
集群/跨节点 P99  =  quantiles( Σ_样本(样本在 le 处的累计计数), Σ total_count )
```

其中「样本在 le 处的累计计数」= 该样本在**不大于 le 的最大已发桶**上的计数（结转，carry-forward）——节点侧只发非空桶，未发的大 le 上该批次的累计计数等于它的总量。

**禁止**对各节点 P99 直接取平均——那是两个不同分布的序值平均，结果无物理意义且系统性低估长尾（判别性用例 `TestMergedQuantileNotAverageOfNodeQuantiles` 专门锁这条：合并 P99 = 100，而节点 P99 平均 = 55）。

### 5.2 实现落点

- 合并：`internal/app/bpftelemetry/merge.go` —— **逐样本向前结转后合并**：
  `merged[kind][le] = Σ(样本在 le 处的累计计数)`；
- 结转（carry-forward）：节点侧只发「累计计数 > 0」的桶（manage-agent `histolog.HistogramMap`：slot 自身计数为 0 就跳过），所以**不同批次的 `le` 集合天然不同**——某批次最大样本只到 le=4 时它不会发 le=8/16/…。累计直方图的语义是 `count(le) = ≤ le 的样本数`，故某批次在它未发出的更大 le 上，累计计数等于它的**总量**；按精确 `le` 求和会丢掉这部分贡献，合并曲线**非单调**（le=4 计数 14 > le=8 计数 6），分位随之失真；
- 分位：`internal/app/bpftelemetry/query.go` 的 `quantiles()` —— 在**升序累计桶**上取，目标序 = `ceil(total × q)`，累计计数达到目标的**第一个桶上界**；与节点侧 `HistogramSummaryOf` 同口径；
- 分母 `total` 取自摘要行的 `TotalCount` 之和，且与分布**同源**：摘要按「最新 N 个批次」取，桶按这 N 个摘要的 `sample_id` 取（原先两条查询各自截断——摘要 limit=500 倒序、桶 limit=20000 正序——会落到不同样本集合上）；
- 合并一致性校验：样本在自身最大 `le` 处的累计计数必须等于它上报的总量，不等说明桶集合没覆盖声明的样本数 → **显式拒绝合并**（HTTP 409 Conflict，错误信息带 agent/kind/sample 与缺失 le），不静默产出错误分位；
- 无桶样本排除：摄取时摘要行与桶行是两次写入，中途失败会留下「有总量、无桶」的摘要。此类样本**既不进分母也不进分布**，保持「分母 = 分布实际覆盖的样本数」。

### 5.3 合并的前置条件与已知风险

| 风险 | 现状 | 对应缺口 |
|---|---|---|
| 各节点桶边界（`le` 集合）不一致 | **已闭合**：稀疏尾桶按样本结转后合并（曲线单调、高位贡献补齐）；桶集合与上报总量不自洽时显式拒绝合并 | G3 ✅ |
| 桶行与摘要行截断口径不一致 | **已闭合**：分布与分母同源（桶按被纳入摘要的 `sample_id` 取），两个上限成对约束（摘要上限 500、桶行上限 20000，桶装不下时按「最新优先」收缩摘要集） | G4 ✅ |
| 分母被低估 | **已闭合**：分母 = 被纳入样本的 `TotalCount` 之和，与分布覆盖同一批样本；响应新增 `truncated` 标注「纳入样本数 < 窗口内该 kind 的样本数」 | G4 ✅ |
| 缺判别性用例 | **已闭合**：`TestMergedQuantileNotAverageOfNodeQuantiles` 断言合并 P99 ≠ 节点 P99 平均（红绿验证：退化为平均或退回精确 le 求和，用例均失败） | G4 ✅ |
| 升级前的汇总记录 | 保留旧计数，通过 `legacy_rollup` 提示旧算法可能高估分位数。新版写入记录每个区间的频次 | 旧数据无法无损回填 |

## 6. 时间对齐

1. **两个时间戳**：`observed_at`（内核/节点发生时刻，权威语义）与 `ingested_at`（服务端入库时刻）；补发不覆盖 `observed_at`；
2. **补发窗口**：`history_window_hours`（缺省 24h）内正常落库并按质量标注；超窗批次以 `stale` 落库保留原始时间；
3. **查询时间窗**统一作用于 `observed_at`（语义正确：查的是「当时发生了什么」）；
4. 节点与控制面时钟偏差**不做自动校正**——偏差在证据侧暴露为可疑时间戳，由人工判断；未经校正的对齐比不对齐更危险。

## 7. 高基数控制

| 层面 | 机制 |
|---|---|
| 单批条数 | `max_items_per_payload`（缺省 1000），超出截断并计数 |
| 标签维度 | 标签集存 `labels_json`，按 `kind` + 标签组合限流；查询期过滤 `filterByLabels` 在内存完成，结果集有界 |
| 事件去重 | `event_id` 内容指纹 + 唯一索引，agent 重试与 spool 补发不产生重复行（亦避免重复告警） |
| 节点侧关联基数 | CRI 解析器 `MaxEntries` 上限（8192），负缓存短 TTL，防止容器爆炸导致内存无界 |
| 桶维度 | `le` 取值来自固定槽位（`1 << slot`），取值集合有界 |
| 进程级 Top-K | **已落地（issue #54，实现 + 用例背书）**：① Top-N 条数上限 **K = 10**（`toptelemetry.DefaultTopK`，单快照条目上限 200），超出按值降序截断并计数（`topk_ingest_entries_total{result=over_k/snapshot_truncated}`，用例 `TestIngestTruncatesToK`）；② 维度基数上限：`pid` 必须为正整数、`comm ≤ 32B`、`container ≤ 128B`，标签键白名单仅 `pid`/`comm`/`container`（非法维度丢弃并计数，用例 `TestIngestDimensionBounds`）；③ 序列基数上限：单 agent 活跃序列 ≤ 1000（超限**拒绝**并计数 `series_dropped`）、全局 ≤ 20000（超限按最近使用**淘汰**最旧并计数 `topk_series_evicted_total`），序列 = (agent, metric, pid, comm, container)（用例 `TestSeriesCapRejectsNewSeries` / `TestGlobalSeriesCapEvicts`）；④ 节点侧已有的 Top-N 截断实现：offcpu 阻塞栈 `stackTopK = 16`（manage-agent `plugins/ebpf-sensor/internal/probes/offcpu/offcpu.go`，用例 `TestTopStacks`） |
| 制品存储 | 内容寻址（sha256）去重：同内容只占一份磁盘；CAS 文件按**引用计数**回收（最后一条元数据删除时才删文件），不留孤儿文件 |

## 8. 资源关联

1. **统一 `resource_id`**：遥测行的资源身份取自 Resource Contract（`linux.host` / `k8s.node` / 容器实例等），与任务、证据贯通；`resource_id` 为空表示主机级；
2. **索引顺序**：`agent_id → resource_id → kind → observed_at`（事件额外含 `severity`），与查询模式一致；
3. **集群级查询**：`agent_ids` 多值 + `kind` + 时间窗，跨节点合并走 §5.1 口径；
4. **容器维度**由节点侧 CRI 富化写入标签（container_id / namespace / pod_name / pod_uid），控制面不反查容器运行时。

## 9. 已知缺口（对应跟踪单）

| 编号 | 缺口 | 跟踪单 |
|---|---|---|
| G1 | ~~ClickHouse 镜像表无 TTL / purge，长期只增不减~~ → **已解决**（表级 TTL + 周期 purge，commit 52bb88d） | [manage-service#43](https://github.com/tuxbuddy/manage-service/issues/43) ✅ |
| G2 | ~~无存储层 rollup，仅查询期分桶；原始桶长期全量留存~~ → **已解决**（1m/5m/1h 三层 + 保留期驱动选层 + 粒度标注 + 分层清理，commit 8d90da5；容量收益前提与推荐组合见 §4.4，真实环境行数与分位一致性实测见 §4.4 实测表） | [manage-service#44](https://github.com/tuxbuddy/manage-service/issues/44) ✅ |
| G3 | ~~合并前未校验各节点桶边界一致性，可静默错并~~ → **已解决**（稀疏尾桶按样本结转后合并，曲线单调；桶集合与总量不自洽时显式拒绝合并） | [manage-service#46](https://github.com/tuxbuddy/manage-service/issues/46) ✅ |
| G4 | ~~缺判别性用例；摘要行/桶行截断口径不一致，分母可能被低估~~ → **已解决**（分布与分母同源 + 截断语义统一 + `truncated` 标注 + 判别性用例带红绿验证） | [manage-service#45](https://github.com/tuxbuddy/manage-service/issues/45) ✅ |
| G5 | ~~进程级 Top-K 与 Profiling 制品的存储归属未落地~~ → **两侧均已落地**：制品侧（CAS 落盘 + 归属/过期口径 + 保留期清理 + 孤儿上传会话清理，schema 见 §2.5、TTL 见 #53）；Top-K 侧（上报契约 `POST /agents/:id/topk` + 指标面存储 §2.7 + 保留期 §3 + 高基数上限 §7（K=10 / 维度上限 / 序列上限 + 丢弃淘汰计数）+ 查询 `GET /projects/:id/metrics/topk`，用例见 `internal/app/toptelemetry` 与 `internal/transport/http/parity/topk_test.go`） | [manage-service#53](https://github.com/tuxbuddy/manage-service/issues/53) ✅ / [manage-service#54](https://github.com/tuxbuddy/manage-service/issues/54) ✅ |
| G6 | ~~诊断结论与故障案例的 180 天保留未全量落实~~ → **已解决**（ai-service 侧：保留期下限 180 天 + 清理器已接线；⚠️ 本行原指针 #8 / #9 指向的是「诊断结论结构化 / 故障集评测」主题，与 180 天保留无关，本次更正为真正跟踪该保留期的单） | [ai-service#7](https://github.com/tuxbuddy/ai-service/issues/7) ✅ |
| G7 | ~~CH 归属与 [ADR-0002](https://github.com/tuxbuddy/TuxBuddy/blob/main/docs/ADRs/ADR-0002-unified-system-telemetry-storage.md) §决策 1 不一致~~ → **已解决（路径 A，2026-12-14）**：① Top-K 写入/查询/清理改走指标面选层存储（`metric.Service.InsertSamples` / `QuerySamples` / `PurgeBefore`，与 `Ingest`/`Query` 同一存储分支），CH 启用时随镜像面读写、未配置时落关系库，真实 ClickHouse 24.8 用例 `TestTopKIngestAndQueryThroughClickHouse` 背书（关系库 0 行 + 镜像面可查 + TopK 结果一致）；② 「双写 vs 选层」按数据类写进 §1 分层原则 4（bpf 面双写、指标面选层）；③ `audit` 无 CH 路径保持事实标注（§1 已更正，未纳入本项范围） | [manage-service#78](https://github.com/tuxbuddy/manage-service/issues/78) ✅ |

## 10. 不做什么（边界）

- 不自建通用告警平台——规则引擎有界可审计（`internal/app/alert`），外部告警走入站契约（见 [manage-service#38](https://github.com/tuxbuddy/manage-service/issues/38)）；
- 不自建全链路 APM——对接外部平台；
- 不把全部遥测塞进关系库——高频内核数据归 ClickHouse；
- 不在节点侧做降采样与分位计算决策——口径集中在控制面，避免分裂；
- 不把进程级明细全量落库——Top-K 序列是**硬截断面**（K = 10 + 序列基数上限，§2.7 / §7），全量进程明细属 APM 范畴（上一条边界），诊断用一次性制品内栈见 §2.5。

## 11. 相关文档

- [DATABASE.md](./DATABASE.md) — 关系库驱动与部署形态；
- [ALERTS.md](./ALERTS.md) — 告警规则与通知通道；
- [DIAGNOSIS.md](./DIAGNOSIS.md) — 诊断任务与证据；
- [PERF_1000.md](./PERF_1000.md) — 1000 节点压测；
- [TuxBuddy/docs/specs/evidence-contract.md](https://github.com/TuxBuddy/TuxBuddy/blob/main/docs/specs/evidence-contract.md) — Evidence Contract（quality 四态）；
- [TuxBuddy/docs/specs/resource-contract.md](https://github.com/TuxBuddy/TuxBuddy/blob/main/docs/specs/resource-contract.md) — Resource Contract（resource_id 语义）。