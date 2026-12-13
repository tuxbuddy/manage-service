# AI 能力收敛到 ai-service：边界、转发适配与会话/审计关联（issue #4）

- 更新日期：2026-12-13
- 相关：ai-service（独立部署，`POST /api/v2/ai/chat` SSE + sessions/attachments/
  tools 目录）、组织级评审 §2.1「三个项目正在重复建设 AI Harness」、
  本仓 #9（诊断业务工具）、#6（Resource Contract）
- 代码位置：`internal/app/aisvc`（上游客户端）、`internal/app/ai`（兼容存储 +
  仓库分析 + 转发方法）、`internal/transport/http/parity/ai.go`（旧入口适配器）、
  `internal/app/biztools`（业务工具目录）、`internal/transport/legacymetrics`
  （`legacy_adapter_ai_requests_total`）

## 收敛后的职责边界

| 能力 | 归属 | 说明 |
|---|---|---|
| LLM 会话/模型调用/流式编排/取消/限流/熔断 | ai-service | manage-service 的自建主链路已删除（`internal/app/ai/service.go` 重写，`callStream/callOnce/request/parseChunk/cancelReader/allowUser` 等符号不复存在） |
| 会话 id 签发与会话存储 | ai-service | 字符串形态 `session_id`；本地 `ai_sessions/ai_messages` 只保留迁移前只读存量（查询/删除兼容），不再新增写入 |
| 附件（新对话） | ai-service `/api/v2/ai/attachments` | 控制台 AI 页经 vite 代理 / Nginx 直连 ai-service |
| 附件（迁移前存量） | manage-service 本地兼容存储 | 读/删/过期清扫保留；已发送文件不删除（`do NOT delete user data files`） |
| 仓库 AI 分析（上下文组装/历史/反馈） | manage-service | 纯业务数据；LLM 调用转发 ai-service（`ChatCollect` 聚合 SSE 文本增量） |
| 业务工具（节点/任务/仓库/审计查询、诊断下发） | manage-service 提供、ai-service 编排 | 目录：`GET /api/v1/biztools`（issue #9 的诊断工具已入目录） |

## ai-service 侧如何调用 manage-service 业务工具

ai-service 已有 manage 工具组（其 `internal/app/tools/manager.go` 的
`ManagerClient`）：按 `MANAGER_BASE_URL`（其 env，非本仓改动）配置
manage-service 地址后，`manage_list_instances / manage_quick_search /
manage_get_agents_* / manage_list_metrics_meta / manage_list_projects` 等
工具直接调 manage-service `/api/v1` REST：

- 鉴权：`MANAGER_TOKEN`（服务级）优先；缺省透传对话用户的 JWT
  （两边共用同一 HS256 密钥，manage-service 正常走控制台鉴权）；
- manage-service 侧保障：被调端点存在且全部经过 `RequireAuth` +
  项目可见性校验（无任何「工具直通库」后门）；
- 工具发现：ai-service 亦可拉 `GET /api/v1/biztools` 动态目录
  （含每个工具的方法/路径/权限/风险标注），与静态工具组互补。

诊断类业务工具（issue #9）：`manage_list_diagnosis_templates` /
`manage_create_diagnosis_task`（高危，需 approved=true）/ `manage_get_diagnosis_task` /
`manage_cancel_diagnosis_task` —— ai-service 编排层按目录调用对应 REST，
控制面自身不做诊断推理。

## 会话与审计的关联方式（验收第 4 条）

1. **会话 id 单一来源 = ai-service**：字符串 `session_id` 由 ai-service 签发；
   manage-service 不再签发会话 id。前端把 `session_id` 直接带给 ai-service
   （`/api/v2/ai`），manage-service 不经手。
2. **manage-service 业务记录引用 ai-service 会话**：
   `repository_ai_analyses.external_session_id`（字符串，索引列）记录本次
   分析对应的上游会话；`session_id`（数字）保留迁移前本地会话的存量值，
   新记录恒为 0。
3. **审计关联**：控制面 `audit_logs` 对 AI 入口的每次调用按中间件记录
   （path/user/status）；涉及上游会话的业务行用 `external_session_id` 关联。
   如后续需要把「对话内工具调用」归因到 ai-service 会话，ai-service 在
   工具调用 manage-service 时把 `X-Ai-Session-Id` 作为附加头传入，本仓
   侧将其写入审计 detail（预留约定，端点已具备审计面）。
4. **迁移前数据**：本地 `ai_sessions/ai_messages/ai_attachments` 只读保留；
   旧数字 id 的会话查询/删除在兼容层直接命中本地存量，不转发。

## 旧接口兼容层（/api/v1/ai → ai-service）

全部旧端点保留（行为迁移期不变），并带三个响应头：

```
Deprecation: true
Sunset: Wed, 30 Jun 2027 00:00:00 GMT
X-Deprecated-Note: forwarded to ai-service /api/v2/ai; see docs/AI_CONVERGENCE.md
```

| 旧端点 | 收敛后行为 |
|---|---|
| `POST /chat` | 转发 `POST /api/v2/ai/chat`（SSE）；v2 事件翻译回旧契约：`data→session`、`text→data:{delta}`、`error→event:error`；本地迁移前会话的历史与附件文本以只读方式拼进 messages（多轮上下文不丢） |
| `GET /sessions`、`GET /sessions/search` | 转发 v2 sessions 列表/搜索并映射旧形态（`{id,title,project_id,...}`；字符串 id 无法数值化时 `id=0`、原文保留在 `session_id`） |
| `POST /sessions` | 占位视图（`id=0`）：ai-service 由首次 /chat 隐式建会话，旧客户端把 0 传给 /chat 即可 |
| `GET /sessions/:id`、`/summary` | 数字 id 先查本地只读存量（迁移前行为），未命中转发上游；非数字 id 直接转发 |
| `DELETE /sessions/:id` | 数字 id 且本地存在 → 本地删除（含附件文件，迁移前语义）；否则转发 v2 `/sessions/delete` |
| `POST /sessions/:id/cancel` | 转发 v2 `/chat/cancel`；未配置上游时幂等成功 |
| `GET /models`、`GET /suggestions` | 转发 v2 `/models`、`/suggested-questions` 并映射旧形态；未配置上游时回退旧静态内容 |
| attachments 四个端点 | 本地兼容存储原样保留（用户数据不动）；新对话附件应改用 ai-service |
| `POST /repositories/:id/ai-analysis`、`GET .../ai-context`、`GET .../ai-analyses[/:id]`、`POST /ai-analyses/:id/feedback` | **保留在 manage-service**（前端仓库页在用）：上下文组装与历史/反馈是本地业务数据，LLM 调用经 ai-service（`external_session_id` 关联） |

**可观测的下线依据**：`legacy_adapter_ai_requests_total{route,result}` ——
route 为静态路由标签（`ai_chat / ai_sessions_list / ai_attachment_upload /
...`），result ∈ `ok / error / upstream_error`。连续观察该指标归零（或仅剩
未迁移的仓库分析入口）即可执行 Sunset 下线。

## 配置迁移映射

| 迁移前（已删除） | 迁移后 | 说明 |
|---|---|---|
| `AI_BASE_URL`（OpenAI 兼容补全端点） | `AI_SERVICE_BASE_URL` | ai-service 根地址；空 = AI 能力未接入，旧入口按未配置语义拒绝（与迁移前一致） |
| `AI_API_KEY` / `AI_SYSTEM_PROMPT` / `AI_TIMEOUT_SEC` | —（ai-service 侧 LLM 配置） | 系统提示词等归 ai-service |
| `AI_MODEL` | `AI_SERVICE_MODEL` | 仅兼容视图展示用 |
| — | `AI_SERVICE_TOKEN` | 可选服务级令牌；缺省透传控制台用户 JWT |
| — | `AI_SERVICE_TIMEOUT_SEC` | 缺省 300（SSE 长流） |
| `AI_RATE_QPS` / `AI_RATE_BURST` | —（ai-service 侧治理） | 管控面不再对 LLM 限流 |
| `AI_ATTACHMENT_*`（保留） | 同名 | 附件兼容存储配置不变 |

## 前端实况（本次核实，READ-ONLY 参考 manage-frontend）

- **AI 会话页**（`src/service/ai.ts` + `src/pages/ai`）只走 `/api/v2/ai`
  （dev 由 vite 代理 `VITE_AI_TARGET` 直达 ai-service，prod 经 Nginx `/ai/`），
  manage-service 的 `/api/v1/ai` 无活跃消费方（`aiLegacyApi` 仅被
  api.surface 契约测试引用）→ 兼容层主要面向旧脚本/第三方。
- **仓库页**（`RepositoryDetail.vue` / `RepositoryOps.vue`）在用
  `/api/v1/repositories/:id/ai-analysis`、`.../ai-analyses`、
  `/ai-analyses/:id/feedback`、`.../ai-context` → 这组端点必须且已经在
  manage-service 内保留（LLM 部分转发）。
- 鉴权形态：storage 模式带 manage-service 登录 JWT（`Authorization: Bearer`，
  ai-service 同密钥校验）；cookie 模式由网关/BFF 转换为服务间凭据
  （前端 HttpOnly 会话改造属 manage-frontend#3，与本仓无耦合）。
