# 多副本周期入口协调台账（issue #22）

平台按多副本部署服务并有「周期入口必须登记协调机制」的纪律门禁。本文是
manage-service 全部周期入口（ticker）的协调台账：逐入口登记协调机制、
幂等证据与 failover 语义。协调原语见 `internal/pkg/coord`（LeaderGate +
Supervise），开关 `COORDINATION_ENABLED`（缺省 true，见 conf.Coordination）。

## 协调机制

| 模式 | 含义 | 适用 |
|---|---|---|
| **leader** | `coord.Supervise` + `leader_leases` 租约：只有 leader 副本执行，续约失败或租约过期后让位。接管与重试间隔见下文 | 产生告警、任务、同步或并发重算相同汇总桶的入口 |
| **run-everywhere** | 全副本各自执行，靠 WHERE/CAS 守卫保证幂等 | 保留期清扫、超时收割（幂等证据见下表） |
| **connection-local** | 只作用于本进程持有的连接/租约，天然无跨副本竞争 | 连接推送、租约续约 |

## 台账

| # | 入口 | 位置 | 周期 | 模式 | 幂等证据 / 理由 |
|---|---|---|---|---|---|
| 1 | 告警评估引擎 | `internal/app/alert/engine.go` RunEvaluator | 60s（`ALERT_EVAL_INTERVAL_SEC`） | **leader** | 评估会产生告警实例与自动诊断任务（创建副作用）；双副本并发会重复 fire/重复下发 L1→L2。含其内部每小时终态告警保留期清理 |
| 2 | 仓库定时同步调度 | `internal/app/repository/tasks.go` RunScheduler | 30s | **leader** | `ListDue → MarkRun → triggerSync` 非原子（MarkRun 无条件更新），双副本会重复提交 sync 任务 |
| 3 | 节点任务 requeue | `internal/app/repository/node_tasks.go` RunNodeTaskReaper | 60s | **leader** | `RequeueExpired` 是「读-改」两段（先 Find 过期行再按 id 更新），双副本并发可能把刚被重新领取的任务打回 pending；`MarkStaleOffline` 幂等但随同一 ticker |
| 4 | TCP bridge 任务推送 | `internal/transport/tcp/bridge.go` runPusher | 5s | connection-local | 只推送给**本进程**已连接的旧 agent（`Active.IDs()` 连接注册表是进程内的）；Pull 走 `LeaseTargets` 原子租约，跨副本不会重复下发同一 target |
| 5 | 仓库控制面租约续约 | `internal/app/repository/locks.go` acquireRepoLease 内 | TTL/3（100s） | connection-local | 只有持有租约的进程才跑续约 goroutine；按 holder+fencing_token 条件续约，非持有者续约返回 false 即放弃 |
| 6 | 命令超时收割 | `internal/app/command/service.go` RunReaper | 60s | run-everywhere | `ReapExpired` 全程 WHERE 守卫（`status=pending AND created_at<cutoff` / `status=running AND id=?`），重复执行零副作用；另有进程内 `lastCommandReap` 节流 |
| 7 | ops 收割 | `internal/app/ops/service.go` RunReaper | 60s | run-everywhere | `ReapLeased` 按 `status IN AND leased_at<cutoff` 条件更新；`ReapUnclaimed` 逐条 CAS（`WHERE id=? AND status=pending`），与 agent 并发领取安全 |
| 8 | 诊断任务收割 | `internal/app/diagnosis/service.go` RunReaper | 60s | run-everywhere | `ReapLeasedByID` / `ReapUnclaimed` 均为条件更新（status+时间双守卫），重复执行命中 0 行 |
| 9 | 审计保留期清理 | `internal/app/audit/service.go` RunRetention | 1h | run-everywhere | 分批 `DELETE … id IN (SELECT … created_at < cutoff LIMIT)`，删除天然幂等（并发测试见 coord_test） |
| 10 | AI 附件清理 | `internal/app/ai/attachments.go` RunAttachmentSweeper | 1h | run-everywhere | 按 TTL 删行 + `os.Remove`（已删文件报错被忽略），重复清扫无副作用 |
| 11 | 插件数据保留期 | `internal/app/plugindata/service.go` RunRetention | 1h | run-everywhere | `DeleteBefore(cutoff)` 按时间删行，幂等 |
| 12 | 指标保留期 | `internal/app/metric/service.go` RunRetention | 1h | run-everywhere | `PurgeBefore(cutoff)` 按时间删行，幂等（ClickHouse 分支同理） |
| 13 | bpf 遥测保留期 | `internal/app/bpftelemetry/query.go` RunRetention | 1h | run-everywhere | 直方图/事件按 cutoff 删行 + 孤儿桶清理，幂等 |
| 14 | 幂等键记录 TTL 清理 | `cmd/server/bootstrap/bootstrap.go` runIdempotencyRetention | 1h | run-everywhere | `DELETE … expires_at < now`，幂等（issue #29） |
| 15 | 仓库控制面租约清理 | `internal/app/repository/locks.go` RunLeaseReaper | 60s | run-everywhere | `DeleteExpired` 删过期行，幂等 |
| 16 | 旧 TCP 网关连接推送 | `internal/transport/tcp/gateway.go` → bridge.runPusher | 5s | connection-local | 同 #4（同一 bridge，agent 连接是进程本地的） |
| 17 | 指标 rollup 汇总 | `internal/app/metric/rollup.go` RunRollup | 30–600s（缺省 60s） | **leader** | 关系库使用 `metric-rollup` 租约。整批按同一键序写入，较小的样本数不能替换完整桶，游标只向前推进。ClickHouse 跳过此入口 |
| 18 | 远程终端空闲关闭 + 保留期清理 | `internal/app/terminal/service.go` RunRetention | 30s 空闲巡检 / 1h 保留期 | run-everywhere | 空闲关闭按活跃状态与轮询时间条件更新；输入/输出/会话按时间删除，重复执行同结果 |
| 19 | 制品保留期清理 | `internal/app/artifact/service.go` RunRetention | 1h + 启动一次 | run-everywhere | 过期行按 `expires_at` 删除、CAS 文件按引用计数仅在最后引用时删除；停滞上传（含崩溃在 `completing` 的合并中会话）与临时文件按时间清理，删除幂等 |
| 20 | 漏洞定时扫描调度 | `internal/app/vuln/service.go` RunScheduler | `vuln.scan_interval_hours`（缺省关） | **leader** | 扫描会外呼 OSV 并写 findings/对账，领导门保证单副本触发 |
| 21 | 基线定时扫描调度 | `internal/app/baseline/service.go` RunScheduler | `baseline.scan_interval_hours`（缺省关） | **leader** | 触发会创建 ops 任务并写 findings，领导门保证单副本触发 |
| 22 | 修复效果验证 worker | `internal/app/verify/service.go` RunWorker | 15s（`VERIFY_WORKER_INTERVAL_SEC`） | run-everywhere | 状态推进全 CAS（MarkRunning/Finish 带状态/attempt 守卫），并发 worker 只有一个推进成功；单任务错误已隔离不拖死整批 |
| 23 | 出站事件投递 worker | `internal/app/event/dispatcher.go` Run | 5s（`EVENT_DISPATCH_INTERVAL_SEC`） | run-everywhere | 投递行原子抢占租约（`ClaimDelivery` 条件更新）；`(event_id, subscription_id)` 唯一索引幂等；订阅读取瞬时 DB 错误保留 pending 等租约到期重试，订阅缺失、停用、范围不再匹配或重试耗尽时置 dead |
| 24 | 事件巡检 watcher | `internal/app/event/watcher.go` RunWatchers | 节点 30s / 任务 15s±10% | run-everywhere | 节点在线迁移与投递同事务提交。任务终态按页处理、回查延迟提交，投递表唯一键去重 |
| 25 | 中继证书自动续签 | `internal/app/relay/certificate.go` RunCertificateRenewer | 5m（`relay.cert_issuance_enabled` 开启时） | **leader** | 扫描并签发证书有创建副作用；领导门保证多副本只由 leader 续签 |
| 26 | 中继 OPEN 审计保留期 | `internal/app/relay/acl.go` RunAuditRetention | 1h（`relay.audit_enabled` 开启时） | run-everywhere | 按 `observed_at < cutoff` 删除行，删除幂等 |
| 27 | 中继入口节点管理（非 ticker，常驻后台入口） | `internal/app/relay/ingress.go` RunIngressManager | 随进程生命周期 | connection-local | 只管理本进程持有的入口监听与连接；配置热更新经该进程生效 |
| 28 | OTel 语义导出（可选） | `internal/app/otelexport/otelexport.go` Run | `OTEL_EXPORT_INTERVAL_SEC`（缺省关闭） | run-everywhere（需单副本启用） | 进程内游标增量导出；多副本同时开启会重复导出新行，生产多副本请只在一个副本开启 |

### 怎样核对审计写入

HTTP 操作和业务动作可能共用一个请求编号。每条新记录在进程内生成独立写入标识。数据库返回错误后，重试仍使用同一标识和原始时间。若前一次已经提交，首条记录保留。旧行的 `audit_logs.write_key` 允许为 NULL，API 不返回此字段。请先备份并在还原副本上演练显式迁移，给唯一索引 `uidx_audit_logs_write_key` 的创建留出空间和锁等待时间。缺列或缺少有效的单列唯一索引时，`MIGRATION_MODE=skip` 拒绝启动。不要直接删除同名异常索引，先检查现有数据和索引定义。

每进程两个 HTTP 写入协程，队列上限 8192 条，每批最多 40 条，最长攒批 100 毫秒。业务侧直接记录会同步尝试一次。单次写入预算 5 秒。失败批次最多再试三次，分别延迟 250 毫秒、1 秒、5 秒。两个独立重试协程共享 256 个批次名额，包含退避、排队和执行中的记录。最后一次重试遇到已识别的数据约束错误时会逐行隔离，共享一个 5 秒预算。连接故障不拆批。资源释放时在关闭数据库之前为审计预留 25 秒。繁忙时总等待可能超过这个窗口。

超级管理员可以在项目值班页查看本副本全部项目的计数。每次快照满足下列关系。

- 提交条数 = 已确认 + 待确认 + HTTP 队列满丢弃 + 已结束仍未确认。
- 首次失败条数 = 已补回 + 重试中 + 已结束仍未确认。
- 已补回计入已确认。重试名额不足计入已结束仍未确认。写入失败次数按尝试单独计数。

各副本分别抓取 `app_audit_write_*` 和 `app_audit_queue_*`。重试只在本进程内进行。强制关停会中断队列和计数，其他副本不会接手内存任务。没有收到确认时，先按时间、请求编号和操作者核对实际记录，避免重复执行原操作。

### 怎样核对平台事件投递

节点上下线以持久化的在线状态和序号为准。巡检在一个事务内修改状态并写入匹配的 Webhook 投递记录。订阅读取或入队失败时，下一轮重新核对。发送前会核对订阅是否启用、项目和事件类型是否仍然匹配。接收方按事件编号去重。响应丢失时，服务端可能再次发出同一个请求。

命令、运维、诊断、仓库四类任务按主键分页读取。同一完成时间可以跨越多页。成功处理所有页后才推进本轮终点。事务可能在写入完成时间后很久才提交，因此每轮还检查过去 120 秒。更早的记录从该巡检器启动时刻起循环检查，每次最多额外处理一页 500 条，四类任务查完后至少间隔 30 秒再开始下一轮。补查失败会保留这一页的位置。晚于事件时间新建或修改的订阅不参与这项补查。已有待投递、成功或停止重试记录时，补查不会改变其状态。

超级管理员可从 `telemetry-status` 的 `event_watch.task_recovery` 查看本副本观察到的缺失匹配数、较早记录的补查页数和上一轮查询截止时间。同一个缺口可能被多个副本观察到。按项目查询 `event-delivery-receipts` 核对实际 HTTP 状态和尝试次数。

补查以当前副本启动后的任务为界。数据库中需要保留相应任务和投递记录。所有副本同时停机后，重启不会重放停机期间已结束的任务。已入队的 Webhook 仍按投递状态处理。更早任务的补查只写入持久队列，控制台实时事件不会补播。滚动升级时保留正常巡检的副本，重连后按任务列表与回执核对遗漏。

### 如何核对指标汇总

关系库的 `RunRollup` 每 10 秒续租，租约有效期为 30 秒。待命副本每隔约 10 秒（±15%）重试。首次启动先等一个巡检周期，已等满的待命副本接手后可立即巡检。时钟偏差、数据库停顿和进程调度会影响接管时间。巡检结束后才开始下一轮，同一执行段内不会重入。

原始样本保留期清理 `RunRetention` 仍由各副本执行。清理前的整小时修复、滚动升级中的旧副本都可能与当前巡检重叠。新代码在分页写入前按节点、指标、步长、桶起点排序，减少相反锁序产生的死锁。混合版本期间旧副本不会遵守新租约和顺序，应继续查看数据库死锁计数和后续的桶覆盖情况。协调关闭时，每个副本各自执行。

超管在值班策略的遥测状态页可查看 `rollup_worker`。这是响应请求的进程自启动以来的计数和最近一次结果。切到其他副本或重启，读数会变化。未执行可能是正常待命，巡检完成也可能没有需要写入的新桶。核实接管时，对照 `leader_leases` 中的 `metric-rollup` 持有者、代次及有效期，再检查游标、样本数和历史查询的覆盖情况。普通项目成员不会收到此字段。

**不在本台账范围**：`cmd/repository-node`（节点侧独立二进制，单节点进程
自身的 heartbeat/poll ticker，不参与控制面多副本）；`cmd/perf1000`、
`cmd/loadtest`（压测工具）。

## 领导门语义（internal/pkg/coord）

```text
副本A (leader)                 副本B (follower)              leader_leases
   |--Supervise 启动------------->|--ShouldRun false 轮询-------->|
   |--每 TTL/3 续约--------------->|                              |
   |      进程崩溃 / 失联          |                              |
   |        租约过期               |<--CAS 接管(token+1)----------|
   |                              |--Supervise 启动 run---------->|
```

- **租约时长**为续期间隔的三倍。租约到期后，其他副本下次轮询才会尝试接管。通常按任务周期续期。
- **MySQL 和 PostgreSQL 的告警评估**单独按 `min(评估周期 / 5, 5s)` 续期和轮询。10 秒评估时租约为 6 秒，60 秒评估时为 15 秒。SQLite 仍按评估周期续期。此设置只影响告警评估和同进程的值班投递恢复，验证任务有独立状态和并发控制。
- 接手副本读取启用规则中最早的上次评估时间。到期或存在未评估规则时立即扫描，否则仅等待剩余时间。忽略迟到的旧评估回执，停顿期间不补造健康票。数据库延迟、时钟偏差、进程暂停等都可能延长间隔。无法保证覆盖在两轮之间发生又消失的短暂异常。
- 验证时核对 `alert_rules.last_evaluated_at` 的实际间隔、租约代次、触发与恢复次数、投递回执、复测证据和审计。HTTP 访问与业务变更各留一条审计，按 `request_id` 对齐。业务复测审计以 `module_id=verify` 和任务编号为准。
- **抖动**：`coord.Jitter` 是全仓唯一抖动口径（±15%），用于 follower
  接管轮询的退避，打散多副本同拍冲击。
- **coordination.enabled=false**（`COORDINATION_ENABLED=false`）：领导门
  恒放行，回退单副本语义——所有副本各自执行（升级/回滚窗口可用）。
- **优雅下线**：Supervise 随 ctx 退出时释放租约，下一副本立即接管
  （不必等过期）。

## 双副本并发证据

`internal/pkg/coord/coord_test.go`：

- `TestGateConcurrentOnlyOneLeads`：20 轮双 goroutine 并发抢占，每轮恰好
  一个 leader；
- `TestGateFailoverOnRelease` / `TestGateFailoverOnExpiry`：释放与过期两条
  failover 路径；
- `TestSuperviseRealTickerWithFakeClock`：真实 ticker + 假时钟——他者持有时
  run 不启动，租约过期接管后启动，被劫持后续约失败即取消 run，ctx 退出
  释放租约；
- `TestConcurrentSweepMatchesSingleRun`（判据 3）：双副本并发跑同一轮审计
  清理，终态（剩 3 行、总删除 3 行）与单副本一致；
- `TestJitterBounds`：抖动口径 ±15% 边界。

## 新增周期入口的登记清单

1. 创建副作用（产生任务/告警/记录）→ `coord.Supervise` + 领导门，本表加一行；
2. 幂等清扫（WHERE 守卫删行/状态收敛）→ run-everywhere，本表加一行并写明幂等证据；
3. 只作用于本进程状态（连接/持有租约）→ connection-local，本表加一行；
4. 续租间隔改动同步更新 `LeaderTTL` 推导（租约 = 3×续租间隔）。
