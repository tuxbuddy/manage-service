# 远程内核诊断任务：控制面契约与节点侧协议（issue #9）

- 更新日期：2026-12-14
- 相关：tuxbuddy/manage-agent#1（L2/L3 采集，节点侧实现方）、manage-agent#6
  （节点能力上报）、本仓 #3（Task Domain）、#4（AI 收敛边界）、#6（Resource Contract）
- 控制面实现：`internal/app/diagnosis`（服务）、`internal/transport/http/parity/diagnosis.go`
  （REST）、`internal/repo/db/model/diagnosis.go`（`diagnosis_tasks` 表）

## 设计要点

1. **白名单模板，禁止任意 BPF/shell**：控制面只接受四个预置模板，节点侧
   按模板名挂载预置探针；`params` 只承载过滤条件与采样参数（数值/字符串），
   不承载任何可执行内容。

   | 模板 | 用途 | 风险 | 所需节点能力 | 典型制品 |
   |---|---|---|---|---|
   | `cpu_profile` | On-CPU 采样（火焰图） | medium | `ebpf.oncpu` | 火焰图（必需） |
   | `sched_offcpu` | Off-CPU/调度延迟阻塞栈 | medium | `ebpf.offcpu` | — |
   | `blockio_slow` | 慢 IO / 块设备延迟追踪 | medium | `ebpf.blockio` | — |
   | `net_path` | 网络路径丢包/重传追踪 | high（需超管审批） | `ebpf.net` | — |

2. **限时运行**：`duration_sec` 缺省 60，上限可配
   （`DIAGNOSIS_MAX_DURATION_SEC`，缺省 600）。节点侧到点必须停止采样并
   卸载探针；状态回执携带 `actual_runtime_ms`（实际运行时长）。
3. **纳入统一 Task Domain（#3）**：`diagnosis_tasks` 状态即统一状态
   （`pending/leased/running/succeeded/failed/canceled/unknown`），统一查询
   `GET /api/v1/tasks?domain=diagnosis` 与显式对账
   `POST /api/v1/tasks/diagnosis/:id/reconcile` 直接可用。
4. **取消/超时 ⇒ 探针必须卸载**：见下方「探针卸载闭环」。
5. **证据分级回传**：小型结构化证据（延迟分布摘要、Top 阻塞栈、异常事件
   列表）内联回传，字节上限 `DIAGNOSIS_MAX_EVIDENCE_BYTES`（缺省 256 KiB）；
   大型制品（火焰图/profile）走既有 agent artifact 通道
   （`POST /api/v1/agents/:agent_id/artifacts`，分片上传同一入口），结果只
   登记 `artifact_id + sha256 + bytes + ttl_hours`，不受命令 stdout 截断上限
   约束。制品下载保障窗口 `DIAGNOSIS_RESULT_TTL_HOURS`（缺省 72h），
   控制台走 `GET /api/v1/artifacts/:artifact_id/download`。
6. **审计**：创建（含每一次拒绝）、审批凭证签发与取消都写 `audit_logs`
   （`resource_type=diagnosis_task`，detail 含操作者/目标/模板/参数/时长/
   审批载体 `approval=credential|boolean|none`/结果）。
   非白名单模板、越权目标（节点不属于该项目）、缺失审批（medium/low 缺
   `approved=true`）、高危缺一次性凭证、高危模板非超管审批，全部拒绝并留痕。

## REST（控制台，JWT 鉴权）

| 方法 | 路径 | 说明 |
|---|---|---|
| GET | `/api/v1/diagnosis-templates` | 白名单模板目录（风险/能力/时长约束） |
| POST | `/api/v1/projects/:project_id/diagnosis-tasks/approvals` | 签发一次性审批凭证（绑定执行参数哈希，10 分钟过期；高危需超管） |
| POST | `/api/v1/projects/:project_id/diagnosis-tasks` | 创建（项目管理员；高危需超管 + `approval_token`；medium/low 需 `approved=true`） |
| GET | `/api/v1/projects/:project_id/diagnosis-tasks` | 项目维度列表 |
| GET | `/api/v1/diagnosis-tasks/:task_id` | 详情（实时状态 + 内联证据 + 制品引用） |
| POST | `/api/v1/diagnosis-tasks/:task_id/cancel` | 取消（项目管理员） |
| POST | `/api/v1/diagnosis-tasks/:task_id/reconcile` | 显式对账 |
| GET | `/api/v1/biztools` | 业务工具目录（ai-service 发现用，见 #4） |

创建请求体：

```json
{
  "agent_id": 1,
  "template": "cpu_profile",
  "duration_sec": 60,
  "params": {"pid": 1234, "container": "web-7f9", "sample_rate_hz": 99},
  "approved": true
}
```

`params` 为可选过滤条件：`pid` / `cgroup` / `container` / `iface` /
`sample_rate_hz` 等，键集随模板能力扩展；控制面不校验业务语义，节点侧对
不认识的键应忽略而不是失败。目标节点还可以用稳定 `resource_id`
（agent uuid，#6）引用——当前创建入参仍以数字 `agent_id` 为准，
`resource_id` 在任务视图与审计中随行落库，IP 变更不影响历史引用。

### 审批凭证（manage-service#48）

审批载体从布尔位升级为**一次性凭证**（capability-contract「一次性凭证
绑定 params 哈希」）：

1. **签发** `POST /api/v1/projects/:project_id/diagnosis-tasks/approvals`
   （入参与创建同构：`agent_id` / `template` / `duration_sec` / `params`），
   校验链与创建完全一致（白名单 → 时长 → 目标 → 高危超管），通过后返回：

   ```json
   {"approval": {"token": "…", "action": "diagnosis.create",
     "params_hash": "…", "expires_at": "…", "risk_level": "high"}}
   ```

   库内只存 token 的 SHA-256；绑定 `(action, 项目/节点/模板, 执行参数哈希
   = canonical({duration_sec, params}), 过期)`。

2. **消费**：创建请求携带 `approval_token`（取代 `approved` 布尔位）。
   消费是单行 UPDATE 原子占位（`consumed_at IS NULL`），并发至多一个赢家：

   | 拒绝 reason | 语义 |
   |---|---|
   | `params_mismatch` | 凭证被用于不同参数/时长（判据 1：换参数拒绝执行） |
   | `consumed` | 同一凭证二次使用（判据 2：重放拒绝） |
   | `expired` / `not_found` / `target_mismatch` / `action_mismatch` | 过期 / 未知 / 换目标 / 换动作 |
   | `missing` | 高危模板未携带凭证（布尔位对高危无效） |

   消费先于任务创建、任务创建失败则补偿退款（失败则凭证保持已消费，
   fail closed——宁可重签也不放任重复执行）；审批人（`approved_by`）回链
   到凭证签发人而非执行人。

3. **覆盖率度量**（判据 3，Prometheus `/metrics` 抓取面，门槛 100%）：

   | 指标 | 类型 | 标签 |
   |---|---|---|
   | `approval_credential_granted_total` | counter | `action` |
   | `approval_credential_consumed_total` | counter | `action` |
   | `approval_credential_rejected_total` | counter | `action`, `reason` |
   | `approval_credential_expired_total` | counter | `action` |
   | `approval_coverage_ratio` | gauge | `action`, `risk` —— 高危执行中经凭证授权的占比 |

   高危动作的签发/执行审计带 `semantic_action=diagnosis.approve`（已登记
   高危语义集，`high_risk=1` 过滤可枚举）。

## 节点契约（manage-agent 接入）

与 ops 域 pull/report 协议同构，agent 鉴权（`X-Agent-Token`）一致：

### 拉取

```
GET /api/v1/agents/:agent_id/diagnosis-tasks?limit=5
```

响应：

```json
{
  "list": [{
    "task_id": 12, "attempt_id": 1,
    "template": "cpu_profile",
    "params": {"pid": 1234},
    "duration_sec": 60,
    "risk_level": "medium",
    "required_capability": "ebpf.oncpu"
  }],
  "unload_directives": [{
    "task_id": 9, "template": "sched_offcpu", "reason": "lease_expired"
  }]
}
```

语义：

- `list` 是本次领取的任务（pending → leased 原子领取）。节点在挂载任何
  探针**之前**按 `required_capability` 前置校验（能力声明 / 探针租约占用 /
  本地策略，manage-service#41）：不具备时直接以 `failed` 回传，message 为
  结构化原因（`unsupported capability=<name>: …` 或 `DENIED_BY_LOCAL_POLICY: …`），
  `unload_confirmed=true`（节点从未挂载探针），不得半执行；控制面原样落库，
  `GET /api/v1/diagnosis-tasks/:id` 可查。
- `unload_directives` 是**必须先于新任务执行**的清理动作：`canceled` /
  `unknown`（租约超时）的任务，其探针可能仍在节点上。节点必须停止采样、
  卸载对应探针，并对每条指令回传 `probe_unload`。指令按任务幂等派发
  （已确认卸载的任务不再出现）。

### 回传

```
POST /api/v1/agents/:agent_id/diagnosis-tasks/:task_id/result
```

```json
{
  "status": "succeeded",
  "message": "采样完成",
  "actual_runtime_ms": 60112,
  "unload_confirmed": true,
  "evidence": {"top_stacks": [{"stack": "a;b;c", "count": 42}], "events": []},
  "artifact": {"artifact_id": 7, "sha256": "…", "bytes": 123456}
}
```

- `status` ∈ `succeeded` / `failed` / `canceled` / `probe_unload`；
- 大制品先上传（`POST /api/v1/agents/:agent_id/artifacts`，multipart，
  支持 `GET /api/v1/agents/:agent_id/artifacts/:artifact_id/download` 校验），
  再在 `artifact` 里登记引用；控制面校验存在性与 sha256 一致性；
- `cpu_profile` 模板的结果**必须**带 `artifact`（火焰图）；
- 内联 `evidence` 超过上限会被拒绝（HTTP 4xx）——这正是「走制品通道，
  不受 stdout 截断约束」的强制路径；
- `probe_unload` 是卸载确认：可重复（幂等）；对 `unknown` 任务收到卸载
  确认后控制面收敛为 `failed`（探针已停、证据丢失——不臆造成功），
  迟到的真实结果（succeeded/failed + evidence）优先于卸载确认收敛。

### 探针卸载闭环（验收第 2 条）

```
取消/租约超时
   │ 控制面置 canceled / unknown（canceled 直接结案等待确认；unknown 等对账）
   ▼
节点下次 Pull → unload_directives（reason=canceled/lease_expired）
   ▼
节点停止采样 + 卸载探针 → 回传 status=probe_unload
   ▼
控制面落 unload_confirmed=true + unloaded_at
   （unknown + probe_unload ⇒ failed 结案，message 记录「探针已确认卸载」）
```

后台 reaper（`diagnosis-reaper`）按 `leased_at + duration_sec +
DIAGNOSIS_LEASE_GRACE_SEC`（缺省 120s）把无回传的在途任务收割为
`unknown`；创建后 `DIAGNOSIS_PENDING_TTL_MINUTES`（缺省 60）无人领取的
pending 直接 `failed`（探针从未挂载，无副作用争议）。

## 对 AI 暴露（#4 边界）

manage-service 只做业务工具提供者：`GET /api/v1/biztools` 输出工具目录
（含 `manage_create_diagnosis_task` 等，标注风险级别与所需角色）；ai-service
按目录发现工具、以用户 JWT 透传调用对应 REST 端点（端点内部做完整权限
校验）。控制面自身不做任何诊断推理。
