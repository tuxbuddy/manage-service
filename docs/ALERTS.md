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
     至少 2 个样本）。`threshold` 必须显式为正；`severity` 为命中告警的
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
   - **去重**：同一规则 + 同一节点在告警存续期（firing/diagnosing）只有一条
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

6. **状态机与完成回写**：`firing → diagnosing → resolved / failed`
   （`notified` 不是独立状态，通知结果在 `notified_at` / `notify_error`）。
   评估引擎每轮回写：联动任务 succeeded → 告警 resolved（摘要携带诊断
   快照）；failed / canceled → 告警 failed；unknown（探针可能仍在采样，
   等待卸载确认）不收敛，保持 diagnosing 由人工关闭或后续对账收口。
   人工关闭（resolve）diagnosing 中的告警会同步取消在途任务（诊断域取消
   语义保证探针卸载闭环）。

7. **通知**：控制台事件 = 告警实例本身（列表 / 详情 API）；Webhook 为可
   配置补充通道（`ALERT_WEBHOOK_URL`，POST JSON，头 `X-Manage-Event:
   alert.fired`），失败不吞告警（错误写回 `notify_error`，不重试）。

8. **审计（验收第 5 条）**：规则 CRUD（`resource_type=alert_rule`）、告警
   命中与联动决策（`alert_instance`：fire / auto_diagnose_dispatched /
   auto_diagnose_suppressed / ack / resolve）、联动任务下发与取消
   （诊断域 `diagnosis_task`，操作者 `alert:rule-<id>`）全程留痕。

9. **保留期**：终态告警记录按 `ALERT_RETENTION_DAYS`（缺省 180，0 = 关闭）
   由评估引擎每小时清理一次；开口告警永不因保留期丢失。

## 配置（env，YAML 走 `etc/config-{env}.yaml` / CONFIG_PATH 的 env 覆盖口径）

| 变量 | 缺省 | 说明 |
|---|---|---|
| `ALERT_EVAL_INTERVAL_SEC` | 60 | 评估周期（收敛到 [10, 3600]） |
| `ALERT_AUTODIAG_ENABLED` | false | 自动诊断联动总开关（缺省关，诚实安全缺省） |
| `ALERT_COOLDOWN_SEC` | 1800 | 规则未指定时的冷却窗口 |
| `ALERT_NODE_CONCURRENCY` | 1 | 单节点并发诊断上限 |
| `ALERT_GLOBAL_CONCURRENCY` | 10 | 全局并发诊断上限 |
| `ALERT_WEBHOOK_URL` | （空） | Webhook 通知地址；空 = 仅控制台 |
| `ALERT_WEBHOOK_TIMEOUT_SEC` | 10 | 单次 Webhook 超时 |
| `ALERT_RETENTION_DAYS` | 180 | 终态告警保留天数（0 = 不清理） |
| `ALERT_INBOUND_TOKEN` | （空） | 外部告警入站共享令牌（issue #38）；空 = 入站端点禁用 |
| `ALERT_INBOUND_AUTODIAG` | false | 外部告警自动诊断第二道门（与全局开关联用） |
| `ALERT_INBOUND_PROJECT_ID` | 0 | 入站告警缺省归属项目（labels 无 project_id 时回落） |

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
| POST | `/api/v1/alerts/:alert_id/resolve` | 人工关闭（联动中的任务同步取消） |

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
- **幂等**：同 `fingerprint` 开口告警只 `updated` 不重建；`resolved` 收敛开口
  告警（联动中的诊断任务同步取消）；重复 `resolved` 幂等跳过。未携带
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
