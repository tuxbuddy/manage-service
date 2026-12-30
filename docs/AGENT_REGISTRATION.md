# Agent 注册凭据：一次性令牌与共享令牌

> 对应 issue：security(agent) 收紧共享注册令牌边界，release 模式支持仅用一次性注册令牌注册节点。

manage-service 的节点注册（`POST /api/v1/agents/register`）支持两种凭据，二者的
安全属性和适用场景不同，注册端点按 `AGENT_ONETIME_TOKEN_ONLY` 决定接受哪一种。

## 两种凭据对比

| | 一次性注册令牌（`mrt_`） | 共享注册令牌（`AGENT_REGISTER_TOKEN`） |
| --- | --- | --- |
| 签发 | 控制台由超级管理员签发（`CreateRegisterToken`） | 部署时静态配置 |
| 有效期 | 有 TTL（默认 24h，最长 30 天） | 长期有效，无过期 |
| 消耗 | 一次性：注册成功即被占用并与节点绑定 | 可无限次复用 |
| 泄露影响 | 仅能用掉一次；过期后自然失效 | 可无限批量注册节点，且不能单独吊销 |
| 审计 | 注册审计记录凭据类型 `one_time` | 注册审计记录凭据类型 `shared`，并按来源 IP 限流 |
| 适用场景 | 生产环境、自动化装机流水线（每台机器发一枚） | 开发/演示环境；存量 agent 兼容路径（心跳等接入端点） |

两种凭据都用 SHA-256 哈希落库，不存明文。

## 注册端点行为（按模式）

| 模式 | 注册接受 | 注册拒绝 | 心跳等接入端点 |
| --- | --- | --- | --- |
| release（默认） | 仅一次性令牌 | 共享令牌（403，含放进 `X-Register-Token` 的兼容写法）、无令牌（401） | 共享令牌仍可用（存量 agent 兼容），per-agent 令牌不变 |
| release + `AGENT_ONETIME_TOKEN_ONLY=false` | 一次性令牌；共享令牌（按来源 IP 限流，超速 429） | 无令牌 | 同上 |
| debug（默认） | 一次性令牌；共享令牌（限流）；未配置共享令牌时开放 | - | 与旧版一致 |

无论哪种模式，注册成功/失败都会写入审计日志（`audit_logs`，path
`/api/v1/agents/register`，detail 含 `credential` / `agent_uuid` / `agent_id` /
`message` 与来源 IP）。注册端点不走通用审计中间件（agent 端点被显式跳过），
由注册 handler 单独落审计。

## 配置项

```bash
# 共享注册令牌（Deprecated，注册场景请迁移到一次性令牌）。
# 仅在 AGENT_ONETIME_TOKEN_ONLY=false 时用于注册；非空时仍可作为
# 存量 agent 心跳等接入端点的共享凭据。
AGENT_REGISTER_TOKEN=

# 仅一次性注册令牌注册节点（release 缺省 true，debug 缺省 false）。
# 显式关闭时 release 模式必须同时配置 AGENT_REGISTER_TOKEN，否则拒绝启动。
AGENT_ONETIME_TOKEN_ONLY=

# per-agent 接入令牌（mat_）有效期（小时）；0 = 不过期（缺省，存量行为）。
# >0 时新注册/轮换的令牌写入过期时间，到期后心跳等接入请求 401，
# 节点需带一次性注册令牌重新注册轮换——agent 侧自动轮换未上线前请保持 0。
AGENT_TOKEN_TTL_HOURS=0
```

YAML 等价写法见 `etc/config.yaml.example` 的 `agent:` 段。

## 接入令牌生命周期与限流（issue #34）

注册成功签发的 per-agent 令牌（`mat_`，明文只返回一次）除哈希外还记录
前缀与（可选的）过期时间，配套三个安全面：

| 能力 | 行为 |
| --- | --- |
| 有效期 | `AGENT_TOKEN_TTL_HOURS > 0` 时新签发/轮换的令牌带过期时间，到期接入请求 401（`agent token expired`）；缺省 0 不过期（`agents.auth_token_expires_at` 为 NULL） |
| 吊销 | `POST /api/v1/agents/:agent_id/revoke-token`（超管，幂等）清空令牌 → 下一次心跳等接入请求 401 → 节点带一次性注册令牌重新注册轮换新令牌（register 按 uuid 幂等）；详情接口 `token_revoked=true` 可查 |
| 限流 | 接入端点按 agent 维度限流（平均 10 次/秒、突发 20，按路径 `agent_id` 计量；无 agent_id 的端点按来源 IP），超出返回 429——心跳 30s / 指标 15s 的正常节奏远在其下 |
| 传输 | agent 专用监听器复用 `AGENT_TLS_CERT_FILE`/`AGENT_TLS_KEY_FILE`/`AGENT_CLIENT_CA_FILE`/`AGENT_REQUIRE_CLIENT_CERT`（release 模式未配 TLS 拒绝启动，debug 明文监听启动即告警）；未开专用监听器时 agent 端点走主监听器，release 下提示需网关 TLS 终结 |

## 客户端证书（mTLS）吊销与续签（issue #30）

配置 `AGENT_MTLS_CA_FILE`/`AGENT_MTLS_CA_KEY_FILE` 后，注册/续签为节点签发
CN=`agent_id` 的客户端证书，序列号落 `agent_certificates` 表，TLS 握手层由
CRL 校验准入。吊销动作的入口与语义：

| 能力 | 行为 |
| --- | --- |
| 状态可查 | `GET /api/v1/agents/:agent_id/certificate`（项目可见性同详情）：CA 配置态、最近证书序列号/有效期/吊销态/`active` |
| 吊销 API | `POST /api/v1/agents/:agent_id/revoke-certificate`（项目管理员，幂等）：未吊销证书写入 CRL 并返回吊销后状态；无活跃证书重复调用同样成功；动作经通用审计中间件落 `audit_logs`（path 即审计记录，含 jti） |
| TLS 即时生效 | 吊销/封禁使 `CRLVerifier` 的 30 秒缓存按代际失效——**下一次 TLS 握手即重建 CRL 并拒绝该证书**，不等缓存窗口 |
| blocked 语义 | `PATCH /agents/:id/status → blocked` **同时**自动吊销该节点全部未吊销证书（既有行为），叠加代际失效后 TLS 层即时拒绝；解除封禁不恢复已吊销证书，需重新注册或续签换发 |
| 续签 | agent 面 `POST /api/v1/agents/:agent_id/cert-renew`（接入令牌 + mTLS 准入）；控制台面 `POST /api/v1/agent-ca/agents/:agent_id/cert-renew`（按项目可见性收紧）。节点仍 `allowed` 时吊销后可续签换发（恢复路径）；`blocked` 节点续签 403 |
| 过期 | 证书 `NotAfter` 到期由 TLS 层自然拒绝（Go 校验证书有效期），不改写状态行——`active=false` 即此语义；CRL 只收录吊销、不收录过期 |
| 删除节点 | 证书行随节点一并清除（CRL 不再列出）——删除后节点已无接入令牌（心跳 401）；需要证书级阻断的场景用 `blocked`（自动吊销 + CRL） |

## 迁移步骤（共享令牌 → 仅一次性令牌）

1. **确认控制台可签发令牌**：超级管理员登录控制台，签发一枚一次性注册令牌
   （TTL 建议 ≤ 24h，装机流水线用完即弃）。
2. **灰度放量**：给装机脚本/流水线接入「先取令牌、后注册」的流程
   （控制台 API 签发 → 明文只出现一次 → 注册请求放进 `X-Register-Token`）。
3. **切换模式**：设置 `AGENT_ONETIME_TOKEN_ONLY=true`（或直接删掉该变量，
   release 模式默认开启）。存量 agent 不受影响——它们用的是 per-agent 令牌
   （`mat_`）或共享令牌的心跳路径，注册端点的收紧不影响已注册节点。
4. **清理共享凭据**：确认流水线不再依赖后，从配置与密钥管理中移除
   `AGENT_REGISTER_TOKEN`；只要它非空，就仍然能用于存量 agent 的心跳等
   接入端点（这是刻意的兼容路径，不会重新开放注册）。
5. **回滚预案**：如需临时回退共享注册路径，设置
   `AGENT_ONETIME_TOKEN_ONLY=false` + `AGENT_REGISTER_TOKEN=<值>` 并重启；
   该路径有按来源 IP 的限流（平均 5 次/分钟、突发 5）与注册审计兜底，
   建议只作为过渡措施。

## 心跳的写入确认与排查

心跳时间取自服务收到请求的时刻。旧心跳遇到已有的更晚记录时，接口返回那条较新的记录。节点已被删除或禁用时，即使鉴权缓存还没过期，服务也会重新检查节点。鉴权阶段就被拒绝的请求沿用原来的接口语义。

两次上报的持久化统计和边缘状态相同、终端能力未改变，并且库中记录和上次成功写入标记都还有效时，可以复用快照。有效期取离线阈值的一半。此时响应可回显刚收到的版本和时间，数据库仍保留上次写入值。旧版采集端省略观测块时会清空对应快照，省略终端开关则保留原值。

数据库没有更新任何行时，服务复查节点。若无法确认已有更新记录或 MySQL 同一毫秒的全部上报值相同，服务返回数据库错误并且不会给这次请求建立暂缓写入的标记。PostgreSQL 在没有 Redis 和本地标记时可直接更新并取回写入行，仍检查节点身份、状态和时间顺序。

### 查看当前副本

超级管理员可以在「告警 → 值班策略 → 采集与导出」查看心跳写入。对应接口为 `GET /api/v1/projects/:project_id/telemetry-status` 的可选字段 `heartbeat_storage`。普通成员或旧版服务没有这个字段。它汇总本进程启动以来**全部项目**进入心跳存储处理的请求，重启清零。鉴权失败、限流和入口排队超时等提前拒绝不计入。跨副本刷新时数值可能变化。

| 字段 | 计数口径 |
| --- | --- |
| `completed_total` | 以下六类互斥结果之和 |
| `written_total` | 数据库确认更新了一行 |
| `reused_total` | 复用有效期内的快照 |
| `superseded_total` | 发现更晚的心跳，保留新记录 |
| `equivalent_total` | MySQL 报告零行变更，复查确认时间和上报值相同 |
| `rejected_total` | 处理时节点已被禁用或不存在 |
| `unconfirmed_total` | 数据库出错或无法确认结果。包括提交状态未知的请求 |

`direct_total` 是 `written_total` 中省去读快照、由 PostgreSQL 直接返回写入行的次数。出现未确认记录时还会给出 `last_unconfirmed_at`，以 UTC 表示。

未确认次数增加时，请对照同一副本的数据库错误和队列超时、节点最近心跳、后续重试和采样时间。累计次数不能用于计算故障节点数，也不能单独证明节点已离线或恢复。

## 关联实现

- 配置与启动校验：`internal/conf/config.go`（`AgentConfig.OnetimeTokenOnly`、`AgentConfig.TokenTTLHours`、`validateProduction`）
- 注册鉴权中间件：`internal/transport/http/middleware/agent_token.go`（模式分支、注册按 IP 限流、接入端点按 agent 维度限流）
- 一次性令牌签发/消费、接入令牌过期与吊销：`internal/app/agent/token.go`
- 吊销 API：`internal/transport/http/parity/agent.go`（`POST /api/v1/agents/:agent_id/revoke-token`）
- 证书签发/CRL/代际失效、证书状态与吊销 API：`internal/app/agent/{cert,crl,service}.go`、
  `internal/transport/http/parity/agentca.go`（`GET .../certificate`、`POST .../revoke-certificate`）
- agent 监听器 TLS 装配：`cmd/server/bootstrap/bootstrap.go`（`buildAgentTLS` / 明文告警）
- 注册审计：`gen/http/handler/agent/agent_service.go`（`recordRegisterAudit`）
- 仓库侧节点准入（enrollment）：`internal/app/repository/node_tasks.go`
  （`ExchangeEnrollment`，仓库节点的一次性注册令牌，独立于本文的 agent 注册令牌）
