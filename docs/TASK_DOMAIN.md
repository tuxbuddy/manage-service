# Task Domain：命令/运维/仓库/诊断任务统一状态机与对账语义（issue #3 / #9）

- 更新日期：2026-12-13
- 覆盖域：命令助手 `command_actions`、运维任务 `ops_tasks/ops_task_targets`、
  仓库任务 `repository_tasks`（节点任务队列 `repository_node_tasks` 语义见末节）、
  远程内核诊断任务 `diagnosis_tasks`（issue #9，节点契约见 docs/DIAGNOSIS.md）
- 核心原则：**控制面超时 ≠ 实际执行失败**。节点可能已完成并产生副作用，
  盲目重试/重放是重复变更的来源。

## 统一状态集

`internal/pkg/taskstate`（只读投影）+ `internal/app/task`（查询/对账框架）。

| 统一状态 | 语义 | 域内原始值 |
|---|---|---|
| `pending` | 已入队，等待节点领取 | ops target `pending`；command `pending`；repository `pending` |
| `leased` | 已被节点领取（租约期内） | ops target `sent`；diagnosis `leased` |
| `running` | 节点执行中 | ops target/command `running`；repository `running`；diagnosis `running` |
| `succeeded` | 已完成（含部分成功的聚合形态） | `success` / `partial_success` / repository `partial` / diagnosis `succeeded` |
| `failed` | 确认失败（无副作用争议） | `failed`；**未领取型超时** `timeout`（节点从未拿到任务，不可能有副作用）；diagnosis `failed`（含「探针已卸载但证据丢失」） |
| `canceled` | 取消 | `canceled` / `cancelled` / `cancel_requested` / diagnosis `canceled` |
| `unknown` | **结果未知**：节点已领取但控制面丢失回执；节点可能已执行成功 | ops target/task `unknown`；command `unknown`；diagnosis `unknown`（探针可能仍在采样） |

`unknown` 是「待对账终态」：参与待处理统计。命令和运维任务的清理会保留它，显式要求清理 unknown 会被拒绝。
命令回执迟到时先核实结果，运维重试跳过所有在途及结果未知的目标。
统一状态只是只读投影（`NormalizeState`），域内原始值保留在 `raw_status`，审计不丢信息。

## 状态转移表

```
                      ┌─ 无副作用（从未被领取）──────────────▶ timeout(=failed)   终态
pending ──超时────────┤
                      └─ 节点领取（leased/sent/running）─▶ …租约/回执超时…▶ unknown      待对账终态
pending ──领取──────────────────────────────────────────▶ running
running ──节点回传成功──────────────────────────────────▶ success       终态
running ──节点回传失败/退出码≠0─────────────────────────▶ failed        终态
pending/leased/running ──取消───────────────────────────▶ canceled      终态
unknown ──迟到回传（真实结果）──────────────────────────▶ success/failed 终态（回执不丢）
unknown ──Reconcile 对账「节点已完成」──────────────────▶ success       终态（收敛 Succeeded）
unknown ──Reconcile 对账「仍在执行」────────────────────▶ running       回到在途
unknown ──Reconcile 对账「无法确认」────────────────────▶ unknown       维持，等待下次对账
unknown ──Reconcile 对账「节点失败」────────────────────▶ failed        终态
```

关键收敛规则：

1. **对账先行（强制）**：`ops.Service.Retry` 对 failed/unknown 目标先执行
   `reconcileTarget`——节点侧查询（`NodeStateQuerier` 钩子，`manage-agent#3`
   Outbox 落地后接真实查询；缺省读控制面库的迟到回执）返回「已完成」时，
   目标就地收敛 `success`。节点仍在执行时恢复 `running` 并续租。两种情形均禁止重放。
2. **迟到回传不丢**：`MarkResult`（command）与 ops `Report` 接受 unknown
   记录的真实结果，节点晚到的成功不会因为控制面先超时而被丢弃。
3. **timeout 语义收窄**：只有「从未被领取」的 pending 超时才落 timeout
   （`ReapUnclaimed` / command pending TTL）——它断言「没有副作用」是安全的；
   已领取后的失联落 unknown（`ReapLeased` / command running 超时收割）。
4. **对账无法确认时不臆造**：缺少节点查询时保留库里的真实状态。对账后仍为 unknown 的目标继续等待回执；统一入口 `POST /api/v1/tasks/:domain/:id/reconcile`。
5. **诊断域的 unknown 收敛（issue #9）**：诊断任务的副作用是「探针仍在
   节点上采样」，对账必须先确认卸载——节点重连 Pull 时收到
   `unload_directives`，回传 `probe_unload` 后落 `unload_confirmed`；
   `unknown + probe_unload`（无证据回传）收敛 failed（探针已停、证据丢失，
   不臆造成功），迟到的真实结果优先收敛。取消（canceled）同样由卸载
   确认闭环，见 docs/DIAGNOSIS.md。

## 统一查询/审计入口

- `GET /api/v1/tasks?project_id=&domain=&state=&keyword=&limit=&offset=`：
  四域（command/ops/repository/diagnosis）合并列表（状态归一、时间倒序）；
  `GET /api/v1/tasks/:domain/:id`：单条详情。
- 可见性与各域原生接口同规则：超管全量，普通用户限自己参与的项目。
- `attempt_id`：任务重试代次（首次=1，ops Retry 复制任务时 +1），随
  `AgentTask` 下发；节点侧幂等去重键 = `(task_id, attempt_id)`
  （配套 tuxbuddy/manage-agent#3 Outbox）。
- `fencing_token`：仓库域沿用 DB 租约 fencing token（#1/#2）；ops/command
  域当前无控制面租约，节点侧幂等以 `(task_id, attempt_id)` 为键。

## 仓库节点任务队列的特殊性

`repository_node_tasks` 的超时语义是**重投递**（`RequeueExpired`：running →
pending 重新入队），天然是「对账后重试」的形态；提交侧以 `PrepareTaskCommit`
幂等落库 + 控制面租约 fencing token 保证旧持有者的迟到提交不重复生效。
统一查询面把该域任务按原始状态映射呈现（pending/running/succeeded/…）。

## 旧协议兼容

旧 tRPC / TCP 客户端行为不变（issue #3 验收第 4 条）：ops/command/repository
的域内状态值未改名（`unknown` 是新增值，旧前端按字符串透传展示）；
`attempt_id` 为新增可选字段，旧 agent 忽略未知字段。
