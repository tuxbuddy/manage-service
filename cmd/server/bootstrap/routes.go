// routes.go 集中注册两个 HTTP 监听器的全部业务路由（issue #13）。
//
// 抽出的目的：路由清单（internal/transport/http/routeinv）必须与生产注册
// 完全一致——清单采集与 Run()/newAgentServer() 调用同一份注册函数，
// 任何新增/删除路由都会让清单漂移测试判红，不存在「注册了但清单没有」。
//
// 本文件只挂 handler，不装中间件（中间件仍留在 Run / newAgentServer，
// 中间件不产生路由条目）；注册期不触达数据库与网络。
package bootstrap

import (
	"database/sql"

	"github.com/cloudwego/hertz/pkg/app/server"
	"github.com/oekit/core/version"
	hzmetrics "github.com/oekit/hertz/metrics"

	agenthandler "github.com/tuxbuddy/manage-service/gen/http/handler/agent"
	commandhandler "github.com/tuxbuddy/manage-service/gen/http/handler/command"
	repohandler "github.com/tuxbuddy/manage-service/gen/http/handler/repository"
	hertzrouter "github.com/tuxbuddy/manage-service/gen/http/router"
	apprepo "github.com/tuxbuddy/manage-service/internal/app/repository"
	mirrorhttp "github.com/tuxbuddy/manage-service/internal/transport/http/mirror"
	"github.com/tuxbuddy/manage-service/internal/transport/http/ops"
	parityhttp "github.com/tuxbuddy/manage-service/internal/transport/http/parity"
)

// MainRouteDeps 主监听器路由注册所需的最小依赖（仅注册期闭包捕获，不执行）。
type MainRouteDeps struct {
	// PublishRoot / MaxPackageBytes：仓库文件镜像 /repo/* 的 Store 构造参数。
	PublishRoot     string
	MaxPackageBytes int64
	// HealthDB：健康检查探针的数据库句柄（注册期只存引用不 Ping）。
	HealthDB *sql.DB
}

// RegisterMainRoutes 注册主监听器（控制台 + agent 接入共用）的全部路由：
// IDL 生成（gen/http/router）→ parity 手写补充面 → 仓库文件镜像 →
// 健康检查 → Prometheus 抓取面。
//
// 注册顺序即 bootstrap 历史顺序，不要重排（分组路由的挂载顺序影响
// 冲突诊断时的注册日志可读性）。
func RegisterMainRoutes(h *server.Hertz, d MainRouteDeps) {
	// IDL 生成路由（agent / auth / command / health / project / repository / common）
	hertzrouter.GeneratedRegister(h)
	// 控制台会话补充面（issue #3 / manage-frontend#3）：POST /api/v1/auth/logout
	// 吊销服务端会话并下发过期 Cookie（登录/会话恢复走 IDL 的 login/me）。
	parityhttp.RegisterAuthSession(h)
	parityhttp.RegisterArkAccess(h)
	// 原生化补充路由（实例/集群/清单、运维任务、物料、指标、审计等）
	parityhttp.RegisterInstance(h)
	parityhttp.RegisterOps(h)
	parityhttp.RegisterArtifact(h)
	parityhttp.RegisterMetric(h)
	parityhttp.RegisterAudit(h)
	parityhttp.RegisterRepositoryExtras(h)
	parityhttp.RegisterAgentCA(h)
	// 节点运行时状态查询（manage-agent#42/#43）：心跳新鲜度 + 最近一次
	// 心跳上报的 persistence_stats / edge 观测块（控制台查询端点）。
	parityhttp.RegisterAgentRuntime(h)
	// 接入令牌吊销（issue #34）：超管踢掉节点 X-Agent-Token，节点重新注册轮换。
	parityhttp.RegisterAgentToken(h)
	parityhttp.RegisterAI(h)
	// 控制台 AI v2 BFF 代理：cookie 会话模式下把会话转成用户 JWT 再转发 ai-service。
	parityhttp.RegisterAIProxy(h)
	parityhttp.RegisterFavorite(h)
	parityhttp.RegisterOrg(h)
	parityhttp.RegisterPluginData(h)
	parityhttp.RegisterRepositoryNode(h)
	parityhttp.RegisterConfig(h)
	parityhttp.RegisterCommandExtras(h)
	// bpf 遥测查询面（issue #8）：直方图分位数/桶分布与内核事件列表。
	parityhttp.RegisterBPFTelemetry(h)
	// 统一任务查询/对账面（issue #3）：命令/运维/仓库三类任务同接口
	// 列出、检索与显式对账。
	parityhttp.RegisterTasks(h)
	// 远程内核诊断任务面（issue #9）：白名单模板/创建/取消/对账 +
	// 业务工具目录（ai-service 可发现）。
	parityhttp.RegisterDiagnosis(h)
	// agent 面诊断拉取/回报（manage-service#74）：agent 可能只连主监听器
	// （控制台 + agent 接入共用），agent 面路由必须与 command-tasks 同构、
	// 双监听器注册——只挂在 agent 专用监听器时，仅连主监听器的 agent 拉
	// 诊断任务恒 404，任务永远 pending。鉴权走既有 IsAgentEndpoint
	// （/diagnosis-tasks 已在列）→ RequireAgentAuth。
	h.GET("/api/v1/agents/:agent_id/diagnosis-tasks", parityhttp.PullAgentDiagnosisTasks)
	h.POST("/api/v1/agents/:agent_id/diagnosis-tasks/:task_id/result", parityhttp.ReportAgentDiagnosisTask)
	// K8s 元数据上报（manage-service#40，与 #74 同类缺口）：agent 可能只连
	// 主监听器（控制台 + agent 接入共用），只挂 agent 专用监听器时
	// k8s-resources 恒 404，节点侧 container.instance / k8s.node 快照永远
	// 进不了控制面（TuxBuddy#9 身份关联链断点）。鉴权走既有 IsAgentEndpoint
	// （/k8s-resources 已在列）→ RequireAgentAuth。
	h.POST("/api/v1/agents/:agent_id/k8s-resources", parityhttp.ReportAgentK8sResources)
	// 修复效果验证任务面（issue #31，闭环第 8 阶段）：创建/查询/取消/再次取证。
	parityhttp.RegisterVerification(h)
	// 统一资源解析面（issue #6）：稳定 resource_id → 资源对象。
	parityhttp.RegisterResources(h)
	// 内核异常告警面（issue #10）：规则 CRUD + 告警实例列表/确认/关闭。
	parityhttp.RegisterAlerts(h)
	// CVE 发现面（TuxBuddy#32 分期 1，issue #112）：列表/概览/扫描历史 +
	// 手动触发（vuln.scan_enabled 门控）。
	parityhttp.RegisterVuln(h)
	// 安全基线面（TuxBuddy#35 一期，#116）：列表/概览/扫描历史 + 手动触发
	// （baseline.scan_enabled 门控）。
	parityhttp.RegisterBaseline(h)
	// 作业中心：脚本库 / Playbook / 目标选择器 / 调度 / 执行 / 危险规则。
	parityhttp.RegisterJobs(h)
	// 补丁管理：补丁目录 / 基线 / 评估 / 治理计划 / 审批 / 调度 / 风险视图。
	parityhttp.RegisterPatch(h)
	// 处置（Remediation）：待修复清单 + 从证据创建补丁治理计划。
	parityhttp.RegisterRemediation(h)
	// 统一证据查询面：按资源 / kind / evidence_id 聚合评估、验证与诊断证据。
	parityhttp.RegisterEvidence(h)
	// 远程终端（会话式 shell）：浏览器会话接口 + 主监听器上的 agent 拉取/回传面。
	parityhttp.RegisterTerminal(h)
	parityhttp.RegisterTerminalAgentMain(h)
	// 自助升级控制面（manage-agent#38 M4）：清单发布 + 事件上报 + 状态查询。
	parityhttp.RegisterSelfUpdate(h)
	// agent 自助升级发布面（M5 发布脚本闭环）：清单发布 + 制品上传/直链。
	// 清单 GET 与事件上报由 RegisterSelfUpdate 注册，此处只补发布面。
	parityhttp.RegisterAgentRelease(h)
	// 副本间 /data 文件按需读取与删除传播（issue #180，HMAC 签名守门）。
	parityhttp.RegisterPeerStorage(h)
	// 机读 API 契约发布（issue #16）：OpenAPI JSON + 自包含文档页。
	parityhttp.RegisterOpenAPI(h)
	// 服务账号（API Key）管理面（issue #17）：签发/列表/吊销/轮换。
	parityhttp.RegisterServiceAccounts(h)
	// 出站变更事件面（issue #18）：订阅管理、投递记录与 SSE 流。
	parityhttp.RegisterEvents(h)
	// OIDC RP 单点登录（issue #23）：status/login/callback/back-channel 登出。
	parityhttp.RegisterOIDC(h)
	// 中继节点配置面（r31）：中继节点 CRUD + 插件清单下发/预览。
	parityhttp.RegisterRelay(h)
	// 公开仓库文件服务：节点按 /repo/<id>/current 或 /repo/<id>/revisions/<rev> 拉取
	mirrorhttp.NewHandler(apprepo.NewStore(d.PublishRoot, d.MaxPackageBytes)).Register(h)

	// 平台统一运维接口：/healthz、/readyz、/version、/status。
	ops.Register(h, ops.Deps{
		Service:   "manage-service",
		Version:   version.Version,
		Commit:    version.BuildCommit,
		BuildTime: version.BuildTime,
		StartTime: version.StartTime,
		DB:        d.HealthDB,
	})

	// Prometheus 抓取面
	h.GET("/metrics", hzmetrics.MetricsHandler())
}

// RegisterAgentRoutes 注册 agent 专用监听器（可选 TLS/mTLS，仅暴露 agent
// 接入端点）的全部路由。同一路径多数在主监听器也有注册（console 与 agent
// 双面），清单按 listeners 合并去重。
func RegisterAgentRoutes(ah *server.Hertz, healthDB *sql.DB) {
	ah.POST("/api/v1/agents/register", agenthandler.RegisterAgent)
	ah.POST("/api/v1/agents/:agent_id/heartbeat", agenthandler.Heartbeat)
	ah.GET("/api/v1/agents/:agent_id/repository-configs", repohandler.ListAgentRepositoryConfigs)
	ah.POST("/api/v1/agents/:agent_id/repository-configs/:distribution_id/ack", repohandler.AckRepositoryConfig)
	ah.GET("/api/v1/agents/:agent_id/command-tasks", commandhandler.PullAgentCommandTasks)
	ah.POST("/api/v1/agents/:agent_id/command-tasks/:action_id/result", commandhandler.ReportAgentCommandTask)
	ah.POST("/api/v1/agents/:agent_id/inventory", parityhttp.UploadInventory)
	// K8s 元数据上报（manage-service#40）：节点侧只读采集快照（替换语义），
	// 控面无凭据、行内无凭据字段。
	ah.POST("/api/v1/agents/:agent_id/k8s-resources", parityhttp.ReportAgentK8sResources)
	ah.GET("/api/v1/agents/:agent_id/relay-certificates/:cert_id", parityhttp.GetAgentRelayCertificate)
	ah.GET("/api/v1/agents/:agent_id/ops-tasks", parityhttp.PullAgentOpsTasks)
	ah.POST("/api/v1/agents/:agent_id/ops-tasks/:target_id/result", parityhttp.ReportAgentOpsTask)
	// 远程内核诊断任务（issue #9）：拉取（领取 + 卸载指令）与回传
	// （结果 / probe_unload 卸载确认），协议形态与 ops 域同构。
	ah.GET("/api/v1/agents/:agent_id/diagnosis-tasks", parityhttp.PullAgentDiagnosisTasks)
	ah.POST("/api/v1/agents/:agent_id/diagnosis-tasks/:task_id/result", parityhttp.ReportAgentDiagnosisTask)
	// 远程终端 agent 面：拉取活跃会话/输入 + 回传输出/退出。
	parityhttp.RegisterTerminalAgentRoutes(ah)
	ah.POST("/api/v1/agents/:agent_id/metrics", parityhttp.IngestMetrics)
	ah.POST("/api/v1/agents/:agent_id/plugin-data", parityhttp.IngestPluginData)
	ah.GET("/api/v1/agents/:agent_id/artifacts/:artifact_id/download", parityhttp.AgentDownloadArtifact)
	ah.POST("/api/v1/agents/:agent_id/artifacts", parityhttp.UploadAgentArtifact)
	ah.POST("/api/v1/agents/:agent_id/cert-renew", parityhttp.RenewAgentCertificate)
	// 自助升级（manage-agent#38 M4）：agent 拉清单 + 补报事件（控制台查询端点不上此监听器）。
	parityhttp.RegisterSelfUpdateAgent(ah)
	// 制品直链也要在 agent 专用监听器可用（agent 可只连 mTLS agent server 下载）。
	ah.GET("/api/v1/agent-releases/artifacts/:name", parityhttp.DownloadReleaseArtifact)
	ops.Register(ah, ops.Deps{
		Service:   "manage-service",
		Version:   version.Version,
		Commit:    version.BuildCommit,
		BuildTime: version.BuildTime,
		StartTime: version.StartTime,
		DB:        healthDB,
	})
}
