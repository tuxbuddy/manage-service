# 内核异常告警与 L1→L2 自动限时诊断联动（issue #10 / #37 / #38）

- 更新日期：2026-12-14
- 相关：本仓 #3（Task Domain）、#6（Resource Contract）、#8（bpf 遥测摄取）、
  #9（远程诊断任务 API）、manage-agent#1（节点侧探针）、ai-service#5（证据分析）
- 控制面实现：`internal/app/alert`（服务 + 评估引擎 + 联动端口）、
  `internal/transport/http/parity/alerts.go`（REST）、
  `internal/repo/db/model/alert.go`（`alert_rules` / `alert_instances` 表）

## 设计要点

1. **三类触发源，与 #8 遥测同源**：
   - **内核事件**（`source=event`）：窗口内按节点聚合 `bpf_kernel_events`，
     计数 ≥ `threshold`（缺省 1，出现即触发）即命中；`severity` 为最低
     级别过滤（info < warning < critical）。
   - **直方图分位数**（`source=histogram`）：把持续窗口切成 ~60s 时间片
     （≤10 片），每片做桶归并分位数；「持续成立」= 有数据的片全部超阈值
     且片数达到证据下限（≥ 一半有数据）。遥测断链时宁可漏报不臆造。

   | 典型规则 | source | kind | threshold | duration |
   |---|---|---|---|---|
   | OOM 出现即触发 | event | `memory.oom` | 1 | 300s 聚合窗 |
   | run queue P99 > 50ms 持续 5m | histogram | `sched.runqlat` | 50000（usec，与遥测同单位） | 300s |
   | 块 IO P99 > 100ms | histogram | `blockio.latency` | 100000 | 300s |
   | TCP 重传 5 分钟 ≥ 20 次 | event | `net.tcp_retrans` | 20 | 300s |
   - **指标序列阈值**（`source=metric`，issue #37）：窗口内对 `metric_samples`
     序列按 `comparator` 判定——`above`（窗口最大值 > 阈值，缺省）/
     `below`（窗口最小值 < 阈值）/ `growth`（末样本 − 首样本 > 阈值，
     至少 2 个不同时刻的样本）。`threshold` 必须显式为正；`severity` 为命中告警的
     静态严重级（缺省 warning）；`evidence_kind`（可选）挂接同窗口该 kind
     的内核证据事件（`event_id` + `artifact_ref`）写入告警实例 `evidence`
     字段，供控制台回溯取证。窗口内无样本不判定（指标断链宁可漏报）。

   | 典型规则 | source | kind | comparator | threshold |
   |---|---|---|---|---|
   | SMART 不可纠正扇区 ≥ 1 | metric | `disk_health.smart.offline_uncorrectable` | above | 1 |
   | Pending 扇区 5 分钟净增长 ≥ 8 | metric | `disk_health.smart.current_pending_sector` | growth | 8 |
   | kmsg 窗口 IO error 突增 | metric | `disk_health.kmsg.window_io_errors` | above | 5 |
   | 磁盘温度越界（上下限各一条） | metric | `disk_health.hwmon.temp_c` | above / below | 45 / 5 |


2. **防风暴（硬约束，验收第 3 条）**：
   - **去重**：同一规则条件、节点和资源目标在告警存续期（firing/diagnosing）只有一条
     开口记录，重复异常只刷新观测值；
   - **冷却**：终态告警关闭后，冷却窗口（规则 `cooldown_sec`，0 = 全局
     `ALERT_COOLDOWN_SEC` 缺省 1800s）内不重建告警、不下发诊断；
   - **单节点并发上限**（`ALERT_NODE_CONCURRENCY` 缺省 1）：节点已有在途
     诊断任务时新触发被抑制并记录原因；
   - **全局并发上限**（`ALERT_GLOBAL_CONCURRENCY` 缺省 10）：大面积故障时
     控制面不会向全节点同时下发高开销探针。

3. **L1→L2 联动双门控（安全缺省）**：自动创建限时诊断任务必须同时满足
   - 全局开关 `ALERT_AUTODIAG_ENABLED=true`（**缺省 false**——关闭时命中
     只产生告警记录与建议，绝不自动下发）；
   - 规则显式 `auto_diagnose=true`（缺省 false，联动逐规则显式授权）。

   通过后经 `diagnosis.CreateSystem`（诊断域自动化入口）创建任务：白名单
   模板、时长封顶、节点校验与人工入口完全一致，采样时长 = 规则
   `diagnosis_duration_sec`（缺省 60s，诊断域按模板/全局上限二次封顶）。

4. **异常类别 → 白名单模板缺省映射**（规则未指定 `template` 时生效）：

   | kind 前缀 | 模板 | 风险 | 自动联动 |
   |---|---|---|---|
   | `net.*`（skb_drop / tcp_retrans） | `net_path` | high | **拒绝**（抑制原因 `high_risk_requires_manual`，仅告警人工诊断） |
   | `blockio.*` | `blockio_slow` | medium | 允许（双门控下） |
   | `memory.*`（oom / direct_reclaim） | `sched_offcpu` | medium | 允许（双门控下；直接回收/分配停顿体现在阻塞栈） |
   | `sched.*`（runqlat） | `sched_offcpu` | medium | 允许（双门控下） |
   | `disk_health.*`（issue #37 坏盘指标族） | `blockio_slow` | medium | 允许（双门控下） |
   | 其余 | `sched_offcpu` | medium | 允许（风险最低的通用探针） |

   规则创建期即拒绝「auto_diagnose + 显式高危模板」的组合；高危模板
   （`net_path`）的自动下发在评估期二次拦截（纵深防御）。自动联动只允许
   白名单模板，禁止在规则中配置任意命令或 BPF 字节码。

5. **节点本地策略兜底（验收第 4 条）**：节点被禁用（blocked）或未安装
   agent 时，命中只产生告警记录，抑制原因 `agent_not_dispatchable`，不创建
   节点任务。manage-agent 节点侧「自动诊断禁用开关 / 业务高峰保护窗口」
   （tuxbuddy/manage-agent#1 范围）落地前，控制面以节点准入状态先行把关；
   节点侧开关上线后在本联动中补充查询点（`linkDiagnosis` 第 4 级门控）。

6. **诊断进度和告警状态**。联动时告警从 `firing` 进入 `diagnosing`。
   诊断成功、失败、取消或任务记录缺失时，告警回到 `firing`，结果记在
   `diagnosis_status`。等待卸载确认的 `unknown` 仍保持诊断中。
   人工关闭会请求取消在途诊断，记录 `closed_at`、关闭人和可选原因，
   状态为 `closed`，`resolution_reason=manual`，不填 `resolved_at`。
   历史 `resolved` 缺少恢复来源时，控制台标为恢复未核实。

7. **通知**。触发、恢复和人工关闭分别按 `state` 和 `resolution_reason`
   识别。通知包含资源标签和最近样本时间。诊断完成本身不产生恢复通知。
   控制台通过 `notified_at`、`notify_error` 展示通知结果。

8. **审计（验收第 5 条）**：规则 CRUD（`resource_type=alert_rule`）、告警
   命中与联动决策（`alert_instance`：fire / auto_diagnose_dispatched /
   auto_diagnose_suppressed / ack / close / resolve）、联动任务下发与取消
   （诊断域 `diagnosis_task`，操作者 `alert:rule-<id>`）全程留痕。

9. **保留期**：终态告警记录按 `ALERT_RETENTION_DAYS`（缺省 180，0 = 关闭）
   由评估引擎每小时清理一次；开口告警永不因保留期丢失。

## 恢复条件与规则覆盖

`ALERT_AUTO_RESOLVE` 默认关闭。开启后，同一规则条件、节点和资源目标在
`firing` 状态下连续两轮都有新的正常样本，才会进入 `resolved`，并标注
`resolution_reason=observed`。样本时间须晚于告警触发和已见样本。
两条样本都需落在最近两个评估周期内，过期补报不会触发恢复。
重复样本、窗口缺测、仅有心跳、证据不足、查询失败或未评估均中断计数。
服务重启后重新积累两轮证据。事件规则没有新事件时按缺测处理。
修改判定条件后，旧告警保留为未评估，由值班人员核对并关闭。

| `evaluation_status` | 含义 |
|---|---|
| `breached` / `healthy` | 本轮命中 / 本轮有新的正常样本 |
| `no_data` / `stale` | 窗口无数据 / 没有新的有效时刻 |
| `insufficient` | 证据不足，例如持续判定窗口内同时有正常和异常样本 |
| `error` / `not_evaluated` | 本轮查询失败 / 规则停用或原对象、条件已变更 |

每轮固定规则和告警 ID 上界，以主键游标扫描。500 条规则、500 条触发中告警和
100 条诊断中告警分别是单页大小。新增记录在下一轮纳入。
项目规则列表的 `coverage` 跨全部分页。`recent` 为近两个周期内尝试过的
启用规则数，其中 `failed`、`no_data` 和 `no_agents` 需分别检查。
`pending` 尚未评估，`overdue` 超过两个周期。单轮日志记录应评、已尝试、
失败、缺测、无节点、跳过和耗时。

## 对象范围与验证

容器指标 `container_*` 自动按 `container_id` 区分，主机计数器
`container_series_dropped` 除外。其他指标可用 `group_by` 指定 `device`、
`name`、`pod_uid` 或 `container_id`。按节点统计时规则留空。
按对象触发的告警只附该对象的指标证据。缺失或重复的身份字段不能用来证明恢复。
旧容器告警缺少 ID 时保留原记录，需等待带身份的新告警再做对象验证。

从告警创建验证时提交 `case_ref=alert:<id>`。服务端核对项目、节点、资源 UUID、
指标以及 `target_label` 和 `target_value`。例如容器 A 的平均限流值对应
`metric:container_cpu_throttled:container_id=A:avg`。阈值引用同一个键。
基线和验证各自使用左闭右开窗口。对象在每个窗口的前后半段都要有样本。
对象消失或基线始终不足时返回 `inconclusive`，保留可用的真实样本数。
详情的 `verification_task_id` 指向最新关联任务。

## 配置（env，YAML 走 `etc/config-{env}.yaml` / CONFIG_PATH 的 env 覆盖口径）

| 变量 | 缺省 | 说明 |
|---|---|---|
| `ALERT_EVAL_INTERVAL_SEC` | 60 | 评估周期（收敛到 [10, 3600]） |
| `ALERT_AUTODIAG_ENABLED` | false | 自动诊断联动总开关（缺省关，诚实安全缺省） |
| `ALERT_COOLDOWN_SEC` | 1800 | 规则未指定时的冷却窗口 |
| `ALERT_NODE_CONCURRENCY` | 1 | 单节点并发诊断上限 |
| `ALERT_GLOBAL_CONCURRENCY` | 10 | 全局并发诊断上限 |
| `ALERT_AUTO_RESOLVE` | false | 连续两轮新正常样本后自动恢复 |
| `ALERT_WEBHOOK_URL` | （空） | 项目默认组的附加 Webhook，需要指定所属项目 |
| `ALERT_WEBHOOK_PROJECT_ID` | （空） | 未设置、非正整数或与项目不符时不发送环境变量中的 Webhook |
| `ALERT_CONSOLE_ORIGIN` | （空） | 控制台 HTTP(S) 源地址。未配置时通知使用相对回链 |
| `ALERT_WEBHOOK_TIMEOUT_SEC` | 10 | 单次 Webhook 超时 |
| `ALERT_RETENTION_DAYS` | 180 | 终态告警保留天数（0 = 不清理） |
| `ALERT_INBOUND_TOKEN` | （空） | 外部告警入站共享令牌（issue #38）；空 = 入站端点禁用 |
| `ALERT_INBOUND_AUTODIAG` | false | 外部告警自动诊断第二道门（与全局开关联用） |
| `ALERT_INBOUND_PROJECT_ID` | 0 | 入站告警缺省归属项目（labels 无 project_id 时回落） |

## 项目值班与升级

新告警在同一个数据库事务中创建故障和首条时间线。历史告警保留原 ID，可按需建立故障。关闭事故记录、关闭告警、复测成功与指标恢复分别记录。无需启用 AI。详情以项目成员关系授权，失去权限后原链接也无法访问。

升级前备份控制库和密钥，记录旧镜像摘要。将 `alert_channels` 中每个渠道与业务项目核对。只导出 ID、渠道名和启用状态。请勿导出配置列。暂停写入后先执行 `cmd/migrate`，再以 `MIGRATION_MODE=skip` 启动新版本进行结构检查。旧渠道未绑定项目时暂停通知，超管确定归属后在控制台逐一保存。选择一个告警，分别核对默认组、后备组、维护静默和其他项目收件数。回滚须恢复升级前备份及配套旧服务，单独回退镜像无法恢复原路由或消除新表。

| 接口（前缀 `/api/v1`） | 用途 |
| --- | --- |
| `POST /alerts/:alert_id/incident` | 为升级前的历史告警建立共享故障记录。已关联时返回原记录，保留告警原编号和证据 |
| `GET /alerts/:alert_id/investigation?window=trigger` | 触发前后或 `recent` 最近 30 分钟。每分钟峰值保留实际时间和样本数。目标不明确、未绑定、缺测或读取失败时不填零 |
| `GET /alerts/:alert_id/verifications` | 分页查关联的全部任务与归档轮次。重试、取消携带 `attempt_id`，过期提交返回 409 |
| `GET /projects/:project_id/incidents` | 查看故障队列、待认领或个人处理项 |
| `GET /projects/:project_id/incidents/:incident_id` | 传 `alert_id` 选择参照告警，传 `before` 翻查时间线。候选限同项目、节点与资源，前后各十分钟 |
| `POST /projects/:project_id/incidents/:incident_id/actions` | 传 `version` 执行认领、指派、转组、交接、记录、合并、拆分、关闭、重开。合并同时核对另一条记录版本 |
| `GET / PUT /projects/:project_id/alert-duty` | 读取或由项目管理员更新默认组、认领时限、后备组与外部排班。旧版策略写入返回 409 |
| `POST /projects/:project_id/alert-silences` | 项目管理员创建维护期。全部告警静默须显式传 `confirm_all: true`。取消时在路径后加 `/:silence_id` 并调用 DELETE |
| `GET /projects/:project_id/alert-deliveries` | 查看本项目记录，可按 `incident_id` 或 `alert_id` 过滤。只返回回执，不返回通知正文或地址 |
| `GET /projects/:project_id/telemetry-status` | 读取实际存储、清理和本副本 OTel 状态。识别到 Linux 内存限额时，超级管理员还可读取本副本的 `ingest` 预算、最近拒收时间及累计拒收批次 |

列表中的 `preview` 包含全部成员数、仍在触发或诊断中的数量、最近收录的告警编号、级别、原目标和触发时间。原告警均已清理时为 `null`，故障记录仍可回访。未结束的故障按这一条告警查询同项目、同节点、同资源身份、触发时间前后 10 分钟内的其他未结束故障。候选跨分页和负责人筛选，每条最多显示三个不同故障，`more` 指示还有候选。点击候选按对应的原始告警重新查当前归属。请在合并前核对实际影响和因果证据。

### 创建维护期

先选择责任组、告警级别、节点或指标。以上条件都留空时，静默覆盖本项目全部告警。后台会先去掉责任组和指标名两端的空白，再判断请求范围。对全项目操作，`confirm_all` 必须是布尔值 `true`。指定任何条件时应省略此字段或传 `false`。不一致的请求返回 400，不创建维护期。项目成员无权创建维护期。

控制台在范围、时间、原因或项目变化后清除原确认。最长维护时间为 90 天。沿用早期预览版脚本调用全项目静默的团队，需要在核实影响范围后更新请求。当前端还没升级时，服务端会拒绝未确认的全项目静默。

### 路由顺序

仅考虑已绑定本项目且匹配环境和级别的启用渠道。Ark 按应用、主机、环境提供名称。与已配置组名精确匹配。同层出现多个有效组或缺少确定归属时回到项目默认组。人工认领保留负责人。认领超时转派一次。外部排班只同步状态和回链，关闭本地转派。普通通知受维护时段限制，状态同步仍可进行。

### 投递保证

待发数据和时间线在控制库留存，按事件与目标渠道去重。失败后重试前再次检查渠道与静默范围。送达对方后未写回执即退出的场景仍可能重复发送，接收端要做幂等处理。回执记录渠道响应，无法证明有人阅读。未匹配、被静默、发送失败可分别排查。

普通 Webhook 的单条通知携带 `delivery_id`。开启异步聚合时，同项目、渠道、组、环境、级别、规则的多条触发可以合发。`alert_ids`、`delivery_ids` 与 `links` 一一对应。失败重试有可能重新分组，接收方宜按投递编号逐条去重。整组 `link` 打开项目告警页，单个对象的值、负责人、指纹和诊断状态请按各自链接查看。状态同步单独发送。配置 `ALERT_CONSOLE_ORIGIN` 时请填写含协议的控制台根地址，留空生成相对链接。

### 平台事件巡检与 Webhook 回执

超级管理员在告警页的「值班策略」查看平台事件订阅。节点上下线与任务终态各自显示本副本启动后的巡检轮数、连续失败次数和最近一次失败阶段。一次巡检可能覆盖多条变化，也可能没有变化。切换副本或重启后，计数会不同。普通成员无法访问这些跨项目计数。

* `subscriptions` 表示读取订阅过滤条件失败，`enqueue` 表示生成或写入待发记录失败，`scan` 表示其他巡检步骤失败。下一轮将重试。连续失败清零说明巡检已恢复，接收端是否确认还需查看回执。
* 节点首见时建立基线。后续状态迁移和匹配订阅的待发记录在同一事务提交。若写入失败，状态序号保持原值。下一轮重新核对最新心跳与项目。巡检间已经恢复的瞬时离线可能无法观测。
* 任务首轮以当前时间为起点，不回放启动前的历史。四类终态按主键分页，每页最多 500 条。每页待发记录全部写入后才向本副本推送。进程存活期间，任何一页失败都保留上次完整巡检的时间，下一轮重新扫描。所有副本在入队前重启，或数据库事务在扫描结束后才提交旧时间戳时，可能漏掉任务。已入队的待发记录在重启后仍可继续投递。
* 超级管理员可用 `GET /api/v1/projects/:project_id/event-delivery-receipts` 查指定项目最近十条回执。可选 `status=pending|delivered|dead`。取返回的 `next_before` 作为下一次的 `before` 参数，缺少游标即到末页。此接口省略正文、错误原文、地址和密钥。项目告警渠道的回执另查 `alert-deliveries`。
* 发送前重新核对当前订阅的启用状态、项目和事件类型。接收端返回 2xx 表示 HTTP 确认。若接收成功后服务在更新回执前退出，同一事件可能重发。接收端按订阅与 `event_id` 去重。人员处置结果请在事件时间线核对。

### 断网回传

Agent v0.6.0 把离线计划放入事件队列，`edge-local-plan:` 版本 1 的 `collect_metric` 和 `diag_snapshot` 在恢复时分别使用类型 1 和 3。服务端校验计划名、类型、时间和输出长度，保留原采集时间和接收时间，按项目、节点、资源及载荷去重。原文存在关系库 `edge_plan_runs`，沿用插件数据保留时长，从收到时算起。即使指标主存储是 ClickHouse，补传也在控制库清理。保护控制库和备份的读取权限。告警页只返回窗口内最近六条摘要。原始快照不加入告警通知或 AI 上下文。普通实时采样不承诺离线补齐。

## 心跳排队与节点状态

MySQL、PostgreSQL 的心跳请求若在进入处理程序前因排队超时或队满被拒，本版返回 HTTP 503、业务码 `1007`、`X-Manage-Heartbeat: refused` 和 `Retry-After: 1`。响应只针对本次心跳。上报批次的 `X-Manage-Ingest` 与心跳标记分别处理。鉴权失败、任务拉取、处理程序内的失败及网关自身的 503 都不能触发这条心跳恢复路径。

配套 Agent 在正常周期留有时间时，等满指定秒数并加入少量随机延迟，最多额外发送一次当前心跳。旧版本仍按原有周期发送。拒收次数按请求记录，后续成功也不抵消这次拒收。排查时结合最后持久化的心跳、最近采样和各副本的等待情况，单个副本的计数不能用于推断某一节点已经停机。

## 断网恢复时的指标补传

v0.5.0 和 v0.6.0 Agent 会在内存中合并上报失败的指标和新样本，最多保留
最近 10,000 条。连接恢复后，服务端一批可接收 10,000 条，保留原采样时间。
单批超过 10,000 条返回 HTTP 400，请求体大小限制仍生效。服务端内存紧张
时可返回 HTTP 503 和 `Retry-After`，此时先观察内存和拒收计数，再确认
新样本和积压时段的样本都已入库。

超过队列容量的旧样本会被丢弃，重启 Agent 也会丢失待发队列。响应在
写入后丢失时，重试可能产生重复记录。排查期间请保留 Agent 进程，按节点、
指标和原采样时间核对缺口。此补传机制仅适用于指标。

## REST（控制台，JWT 鉴权）

| 方法 | 路径 | 说明 |
|---|---|---|
| GET | `/api/v1/alert-template-mappings` | 异常类别 → 模板缺省映射目录 |
| POST | `/api/v1/projects/:project_id/alert-rules` | 创建规则（项目管理员） |
| GET | `/api/v1/projects/:project_id/alert-rules` | 规则列表 |
| PUT | `/api/v1/alert-rules/:rule_id` | 更新（全量字段语义） |
| DELETE | `/api/v1/alert-rules/:rule_id` | 删除 |
| GET | `/api/v1/projects/:project_id/alerts` | 告警实例列表（`?state=&agent_id=`） |
| GET | `/api/v1/alerts/:alert_id` | 详情（含抑制原因 / 联动任务 ID / 通知结果） |
| POST | `/api/v1/alerts/:alert_id/ack` | 确认（项目成员，幂等） |
| POST | `/api/v1/alerts/:alert_id/resolve` | 人工关闭，可选 JSON 字段 `reason` 最多 256 字，兼容空请求体 |

规则创建请求体：

```json
{
  "name": "runqlat-p99",
  "source": "histogram",
  "kind": "sched.runqlat",
  "quantile": "p99",
  "threshold": 50000,
  "duration_sec": 300,
  "auto_diagnose": false,
  "template": "",
  "diagnosis_duration_sec": 60,
  "cooldown_sec": 1800,
  "enabled": true
}
```

`source=metric` 时额外可用 `comparator`（`above` 缺省 / `below` / `growth`）
与 `evidence_kind`（共享 bpf-event kind 表内的证据事件 kind，如 `disk.smart`）。

## 外部告警入站（issue #38）

Alertmanager webhook / Prometheus 推送经共享令牌鉴权进入闭环「发现」阶段，
映射为 `source=external` 的统一告警实例（`rule_id=0`，`fingerprint` 幂等）：

| 方法 | 路径 | 线格式 |
|---|---|---|
| POST | `/api/v1/integrations/alertmanager` | AM webhook（`status`/`alerts[]`/`labels`/`annotations`/`fingerprint`） |
| POST | `/api/v1/integrations/prometheus` | Prometheus 推送（`alerts[]`；`fingerprint` 由 labels 计算，缺省 `firing`） |

- **鉴权**：`X-Inbound-Token` 或 `Authorization: Bearer`，值 = `ALERT_INBOUND_TOKEN`；
  令牌未配置 = 端点禁用（404）；不匹配 = 401。跳过控制台 JWT（bootstrap
  RequireAuth skip 与 routeinv `inbound-token` 同一规则）。
- **幂等**：同一项目内同 `fingerprint` 开口告警只 `updated` 不重建；`resolved` 收敛开口
  告警（联动中的诊断任务同步取消）；重复和可识别的过期恢复幂等跳过。上游恢复记为 `resolution_reason=upstream`。未携带
  `fingerprint` 时由 labels 确定性计算（同 labels 必得同指纹）。
- **绑定**：`labels.project_id` → `ALERT_INBOUND_PROJECT_ID` 缺省回落，两者
  都缺则该条拒绝（原因回显）；节点绑定 `labels.agent_id` → `instance`/
  `hostname` 匹配项目内节点，未绑定的告警仍入库但不联动
  （抑制原因 `external_agent_unresolved`）。
- **L1→L2**：双门控 = 全局 `ALERT_AUTODIAG_ENABLED` + 入站显式授权
  `ALERT_INBOUND_AUTODIAG`（均缺省关）；模板取 `labels.template`（白名单
  二次校验）或按 alertname 走缺省映射；高危拒绝 / 节点准入 / 并发上限与
  内部规则同一套门控。
- **来源标注**：`source=external` 区别于内部规则自产，审计动作
  `ingest` / `resolve`（system 主体）。

## 与 ai-service 的衔接

诊断任务完成后证据（内联 JSON / artifact_ref + sha256 + TTL）随
`diagnosis_tasks` 行可见；告警实例携带 `diagnosis_task_id`，ai-service#5
按告警 → 任务的引用链取证据做归因（本仓不再自建 LLM 链路，见 #4）。

## 测试

`internal/app/alert` 服务层 + 引擎层单测（时钟 / 诊断联动端口 / 通知端口
全部注入 fake；遥测数据经真实 dao 写入内存库）：阈值/持续窗口/严重级、
去重、冷却、双门控、高危拦截、节点禁用、单节点并发上限、完成回写
（succeeded/failed/unknown）、Webhook 成败、规则 CRUD 校验与可见性；
metric 规则族（above/below/growth 判定、证据充分性、evidence_kind 回溯、
disk_health 样本经真实 plugindata 摄取链路 → metric_samples → 命中 →
evidence 可查的端到端）；入站契约（令牌鉴权缺省禁用、AM/Prometheus 推送
入库、fingerprint 幂等、resolved 收敛与联动门控）——
`internal/transport/http/parity/alert_inbound_test.go` 覆盖 handler 层。
