# Resource Contract：稳定 resource_id 资源标识层（issue #6）

- 2026-12-14 核对现有契约，2026-12-21 补充 Ark 归属摘要接口。
- 相关：Task Contract（#3/#9，任务挂 resource_id）、Evidence Contract
  （#8 bpf 遥测）、组织级评审 §4「四套统一契约」
- 代码位置：`internal/app/resource`（解析层）、
  `internal/transport/http/parity/resources.go`（REST 入口）

## 核心约定

1. **稳定 ID 优先**：`linux.host` 类资源的稳定 id 直接复用
   `agents.agent_uuid`（来自 /etc/machine-id 或 DMI uuid，重复注册幂等），
   不新造 ID 体系；IP / MAC / hostname 全部降级为属性，不再承担主标识。
2. **Ref 形态**：`{kind, id}`（如 `{"kind":"linux.host","id":"uuid-res-1"}`），
   可嵌入任务、事件、审计。诊断任务行已落 `resource_id` 列（#9），
   bpf 直方图/内核事件行沿用节点上报的 `resource_id`（#8 表结构）。
3. **kind 渐进扩展**：`linux.host` / `k8s.node` / `container.instance`
   三 kind 已全量落地（#40：K8s 元数据由 agent 节点侧只读采集，见
   docs/RESOURCE_PROVIDERS.md）——`GET /api/v1/resources/:id` 同时接受
   agent uuid、`agent-<id>` 桥接、Node uid、`k8snode-<agent_uuid>` 与
   `container-<agent_uuid>-<container_id>` 形态，调用方（任务/事件/审计）
   不感知。

## 解析入口

```
GET /api/v1/resources/:resource_id
```

- 返回 `{resource: {kind, id, agent_id, project_id, cluster_id, hostname,
  ip, mac, arch, os, status, labels}}`；IP 只是属性之一；
- **项目可见性内解析**：非本项目资源按 404 处理（存在性不泄露）；
- **迁移期桥接**：同时接受数字 agent id 与 `agent-<id>` 前缀形态（legacy
  调用方逐步切换）；解析结果恒返回 uuid 形态 id；
- uuid 缺失的脏数据由 `resource.AgentRef` 降级为 `agent-<id>` 桥接形态，
  保证引用恒非空。

## Ark 资产关联的身份边界

组织内独立资产服务 `tuxbuddy/ark` v0.2.0 通过 `GET /api/v1/agents` 拉取主机。`manage_host_id` 对应 Agent 数字编号，`manage_cluster_id` 对应 Manage 环境。两者都不能用作 Ark 的 CI 主键。

组织仓 `TuxBuddy/docs/RFCs/RFC-0002-manage-ark.md` 定义可选归属摘要。现有主机查询保持独立。

- 登录用户可用 `GET /api/v1/projects/:project_id/instances/:agent_id/asset-context` 或 `POST /api/v1/projects/:project_id/asset-context/batch`（正文 `{"agent_ids":[42]}`，最多 100 条）。
- 配置 `ARK_CONTEXT_URL`、`ARK_CONTEXT_SOURCE` 和专用 Secret `ARK_CONTEXT_TOKEN`。来源与 Ark 的 `ARK_MANAGE_SOURCE` 一致。未配置 URL 时返回 disabled。单次查询超时 1 秒，异常降级为 unavailable。

- 控制面先按当前用户校验项目与实例，再解析 `linux.host` 的 UUID。请求中自报的项目、来源或 UUID 不能替代授权。跨项目资源沿用 404 行为，批量路径逐条过滤。
- 来源实例、资源类型和稳定 ID 一起用于外部匹配。`agent-<id>` 回退值只作过渡查询，UUID 缺失或冲突时不自动绑定。移动主机后重新校验关联对象与历史的可见范围。
- 采集密钥只供 Ark 读 Manage，反向查询须使用独立只读身份。超时或未配置时保留原有主机查询。告警和 AI 提问前的摘要读取复用同一授权路径。

## 桥接点（本次落地面）

| 位置 | 形态 | 说明 |
|---|---|---|
| `diagnosis_tasks.resource_id`（#9） | 列 | 创建时快照 agent uuid；任务视图/统一投影随行输出 |
| bpf 直方图/内核事件 `resource_id`（#8 表结构） | 摄取回填 | 节点未携带时按 agent uuid 回填（`bpftelemetry.resolveAgentResourceID`），回填发生在幂等指纹计算前；显式携带以节点为准 |
| `ops_task_targets` → `TargetView.resource_id` | 视图 | 详情页由 agent 行带出 uuid（历史行随 agent 存在恒可解析） |
| `command_actions.agent_resource_id` | 列 | 下发时快照 agent uuid（与 hostname/ip 同为下发快照）；`ActionView.AgentResourceID` 随视图输出 |
| 统一任务投影 `TaskItem.resource_id` | 视图 | 已落列的域（diagnosis）直接带出；其余域经 `agent_id` 桥接（`GET /api/v1/resources/:id` 或 `resource.ResolveAgentByRef`） |
| 仓库任务 | 未落列 | 桥接入口已具备；按需在下发链路加快照列 |

## 迁移路径（不做一次性大迁移）

1. **已拔掉的歧义源**：重复 IP 场景下，uuid 精确匹配保证多节点可无歧义
   区分；IP 变更后历史任务/证据仍按 uuid 命中同一资源。
2. **后续按域渐进**：
   - 任务创建链路在写行时快照 `resource_id`（参照 diagnosis/command 的做法），
     一次一个域；
   - 查询面逐步暴露 `resource_id` 过滤（bpf 查询已支持 `resource_id` 条件）；
   - ai-service 工具（`manage_get_*`）优先返回 `resource_id`，旧 `ip` 参数
     走 [quick-search 精确桥接](OPENAPI.md#诊断时按-ip-定位实例)。未找到唯一可见地址时停止，禁止使用模糊列表第一项。
3. **淘汰 IP 主标识**：当全部下发/查询链路都接受 `resource_id` 后，
   `ip` 字段仅保留展示与过滤用途；届时统一视图的 `agent_id` 桥接可标记
   deprecated。

## 测试覆盖

- `internal/app/resource/service_test.go`：uuid 解析 / 数字桥接 /
  项目可见性（成员越界 404、超管全量）/ 脏数据降级；
- `internal/app/bpftelemetry/service_test.go`
  `TestIngestTypedBackfillsAgentResourceID`：无 resource_id 回填 uuid、
  显式值保留；
- `internal/app/command/service_test.go`：下发快照 `AgentResourceID`；
- `internal/app/integration/parity_test.go`：ops target 视图输出
  `resource_id`；诊断域（`internal/app/diagnosis/service_test.go`）：
  创建即落 `resource_id = agent_uuid`。
