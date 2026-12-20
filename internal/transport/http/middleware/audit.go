package middleware

import (
	"context"
	"encoding/json"
	"net"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cloudwego/hertz/pkg/app"

	"github.com/oekit/concurrency/async"
	"github.com/oekit/logx"
	ekitmetrics "github.com/oekit/metrics"
	"github.com/oekit/middleware/hmw"
	"github.com/oekit/tracing/traceid"
	"github.com/prometheus/client_golang/prometheus"

	auditsvc "github.com/tuxbuddy/manage-service/internal/app/audit"
	authsvc "github.com/tuxbuddy/manage-service/internal/app/auth"
	"github.com/tuxbuddy/manage-service/internal/conf"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// 审计写入队列：固定 worker 消费有界 channel。此前 go svc.Record(...) 每请求
// 一个 goroutine 且无超时——DB 变慢（如 SQLite 写锁）时 goroutine 与挂起插入
// 会无界堆积。队列满时丢弃并计数（审计尽力而为，不反压业务请求）。
const (
	// auditQueueDepth 放大到 8192：1000 节点快速供给（<3s 内 ~3000 条审计）
	// 不再丢弃；队列满仍按原语义丢弃并计数，不反压业务请求。
	auditQueueDepth  = 8192
	auditWorkers     = 2
	auditBatchSize   = 64
	auditBatchFlush  = 100 * time.Millisecond
	auditWriteBudget = 5 * time.Second
)

var (
	auditQueue     chan auditsvc.Entry
	auditQueueOnce sync.Once
	auditDropped   atomic.Int64
	// auditQueueMetricsOnce 保证 Prometheus 水位指标每进程只注册一次。
	auditQueueMetricsOnce sync.Once
	// auditService 是 worker 落库用的服务句柄。Audit 可能被多次调用
	// （测试多开 Hertz 实例；生产只调一次），worker 从这里取当前实例，
	// 而不是闭包里绑死第一次的 svc。
	auditService atomic.Pointer[auditsvc.Service]
)

func startAuditWorkers(svc *auditsvc.Service) {
	auditService.Store(svc)
	auditQueueOnce.Do(func() {
		auditQueue = make(chan auditsvc.Entry, auditQueueDepth)
		registerAuditQueueMetrics()
		for i := 0; i < auditWorkers; i++ {
			async.GoSafeLabeled("audit-writer", func() {
				for entry := range auditQueue {
					batch := drainAuditBatch(entry)
					ctx, cancel := context.WithTimeout(context.Background(), auditWriteBudget)
					if current := auditService.Load(); current != nil {
						current.RecordBatch(ctx, batch)
					}
					cancel()
				}
			})
		}
	})
}

// drainAuditBatch 从队列取出首批后继续攒批：达到 auditBatchSize 或等待
// auditBatchFlush 后返回，用一次批量 INSERT 落库。
func drainAuditBatch(first auditsvc.Entry) []auditsvc.Entry {
	batch := make([]auditsvc.Entry, 0, auditBatchSize)
	batch = append(batch, first)
	if len(batch) >= auditBatchSize {
		return batch
	}
	timer := time.NewTimer(auditBatchFlush)
	defer timer.Stop()
	for len(batch) < auditBatchSize {
		select {
		case next := <-auditQueue:
			batch = append(batch, next)
		case <-timer.C:
			return batch
		}
	}
	return batch
}

// registerAuditQueueMetrics 暴露审计异步队列水位（manage-service#15：
// 积压可观测）。scrape 时实时读 channel 深度与累计丢弃数，平时零开销；
// 深度持续顶到 1024 即写入侧积压、dropped 增长即已开始丢审计。
func registerAuditQueueMetrics() {
	auditQueueMetricsOnce.Do(func() {
		ekitmetrics.Registry.MustRegister(prometheus.NewGaugeFunc(prometheus.GaugeOpts{
			Name: "app_audit_queue_depth",
			Help: "Current depth of the bounded async audit write queue.",
		}, func() float64 {
			if auditQueue == nil {
				return 0
			}
			return float64(len(auditQueue))
		}))
		ekitmetrics.Registry.MustRegister(prometheus.NewGaugeFunc(prometheus.GaugeOpts{
			Name: "app_audit_queue_dropped_total",
			Help: "Audit entries dropped since process start because the queue was full.",
		}, func() float64 {
			return float64(auditDropped.Load())
		}))
	})
}

// Audit 记录控制台写操作；AUDIT_READ_ENABLED=true 时也记录 GET 读操作。
// 只记录已认证请求；agent 端点、健康检查、登录不进入审计。
//
// 旧 tRPC 兼容路径（/trpc.*）由 Legacy Adapter 自行校验 token（RequireAuth
// 跳过），ctx 中默认没有用户身份；为让旧入口的写操作与新 REST 一样可追溯
// （issue #5 验收第 3 条），这里在放行前用同样的规则从 X-Token / Authorization
// 解析用户并写入 ctx——解析失败（如登录、节点内部 RPC 无控制台 token）则
// 与新协议一样不产生审计记录。
//
// issue #33：放行前解析 request_id（X-Request-Id > trace_id > 新生成）并
// 注入 ctx——下游服务层审计（诊断/告警/自助升级）沿同一 ctx 取值，保证
// 一次业务操作的审计行与平台侧 trace 用同一 request_id 关联。
func Audit(svc *auditsvc.Service, auth *authsvc.Service) app.HandlerFunc {
	startAuditWorkers(svc)
	return func(ctx context.Context, c *app.RequestContext) {
		path := string(c.Path())
		method := string(c.Method())
		isRead := method == "GET"
		if method == "HEAD" || method == "OPTIONS" ||
			IsAgentEndpoint(method, path) || path == "/api/v1/auth/login" {
			c.Next(ctx)
			return
		}
		if isRead {
			enabled := conf.GlobalConfig != nil && conf.GlobalConfig.Audit.ReadEnabled
			if !enabled || strings.HasPrefix(path, "/health") || strings.HasPrefix(path, "/ping") ||
				strings.HasPrefix(path, "/metrics") || strings.HasPrefix(path, "/repo/") ||
				strings.HasPrefix(path, "/api/v1/audit/") {
				c.Next(ctx)
				return
			}
		}
		if strings.HasPrefix(path, "/trpc.") && auth != nil {
			if user, meta, err := auth.AuthenticateWithMeta(ctx, legacyToken(c)); err == nil {
				ctx = authsvc.WithTokenInfo(authsvc.WithUser(ctx, user), meta)
			}
		}
		// issue #33：request_id 先解析再放行，业务 handler 与服务层审计
		// 都从 ctx 取同一个值（判据 1：与平台 trace 打通）。
		requestID := resolveRequestID(c)
		ctx = auditsvc.WithRequestID(ctx, requestID)
		c.Next(ctx)
		user, ok := authsvc.UserFrom(ctx)
		if !ok {
			return
		}
		action := model.AuditActionWrite
		if isRead {
			action = model.AuditActionRead
		}
		semanticAction, resourceType, resourceParam := semanticActionFor(method, c.FullPath())
		resourceID := ""
		if resourceParam != "" {
			resourceID = c.Param(resourceParam)
		}
		entry := auditsvc.Entry{
			UserID: user.ID, Username: user.Username, Action: action,
			Method: method, Path: path, Status: c.Response.StatusCode(),
			IP: c.ClientIP(),
			// TCP 对端地址原样留档（#64 期望 2）：直连时与 IP 相同；经可信
			// 代理时 IP 是转发链解析值、RemoteAddr 是最后一跳代理地址，
			// 来源可回溯到代理链。
			RemoteAddr: RemoteAddrHost(c),
			// 转发链头原样留档（#64）：IP 列是可信解析结果，伪造的
			// X-Forwarded-For 与之并排，事后可比对发现。
			ForwardedFor: strings.TrimSpace(string(c.GetHeader("X-Forwarded-For"))),
			UserAgent:    string(c.UserAgent()),
			// 令牌审计（issue #32 判据 5）：记录 jti 与签发来源，区分
			// 「用哪一枚令牌 / 用户登录还是 cookie 现签」发起的操作。
			Detail: tokenAuditDetail(ctx),
			// issue #33：HTTP 控制台请求的主体是登录用户（人机身份由
			// 服务层调用点按 agent:/system 前缀另行标注）。
			RequestID: requestID,
			ActorType: model.ActorTypeUser,
			ActorID:   strconv.FormatUint(user.ID, 10),
			// 业务语义动作 + 变更对象：按路由模板归一（command.run /
			// repository.publish…），未登记的路径留空不伪造。
			SemanticAction: semanticAction,
			ResourceType:   resourceType,
			ResourceID:     resourceID,
		}
		// 异步落库（固定 worker + 有界队列），避免审计写放大拖慢主请求；
		// 失败不影响业务。每 1024 条丢弃打一次告警。
		select {
		case auditQueue <- entry:
		default:
			if d := auditDropped.Add(1); d%1024 == 1 {
				logx.Warn("audit queue overflow; entries dropped", "dropped_total", d)
			}
		}
	}
}

// RemoteAddrHost 取 TCP 对端地址的 host 部分（#64 期望 2）：IP 列存的是
// 经可信代理裁决后的来源，RemoteAddr 恒为链路对端——直连两者相同，经可信
// 代理时可回溯最后一跳。ut 无连接时为零值地址（0.0.0.0）。审计中间件与
// parity 的 browse 留痕共用同一实现（单一取法，不留两份漂移副本）。
func RemoteAddrHost(c *app.RequestContext) string {
	addr := c.RemoteAddr()
	if addr == nil {
		return ""
	}
	if host, _, err := net.SplitHostPort(addr.String()); err == nil {
		return host
	}
	return addr.String()
}

// tokenAuditDetail 拼装审计 Detail 的令牌字段（issue #33 判据 4：结构化
// JSON + 保留 human 可读字段）。无 jti 的存量令牌或未认证路径返回空
// （Detail 留空 = 与既有行为一致）。
func tokenAuditDetail(ctx context.Context) string {
	meta, ok := authsvc.TokenInfoFrom(ctx)
	if !ok || meta.JTI == "" {
		return ""
	}
	human := "jti=" + meta.JTI
	if meta.Src != "" {
		human += " src=" + meta.Src
	}
	payload := map[string]any{"human": human, "jti": meta.JTI}
	if meta.Src != "" {
		payload["src"] = meta.Src
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return human
	}
	return string(raw)
}

// validRequestID 沿用 hmw 的客户端 trace 白名单：非空、≤64、[0-9a-zA-Z-]。
// 越界值不透传（防日志注入 / ID 伪造关联），由调用方重新生成。
func validRequestID(id string) bool {
	if id == "" || len(id) > 64 {
		return false
	}
	for _, r := range id {
		switch {
		case r >= '0' && r <= '9', r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r == '-':
		default:
			return false
		}
	}
	return true
}

// resolveRequestID 解析本次请求的 request_id（issue #33 判据 1）：
//   - 客户端 X-Request-Id（白名单校验后回写响应头，与平台 trace 打通）；
//   - 否则 hmw TraceID 中间件生成的 trace_id（X-Trace-Id）；
//   - 都没有则新生成一个（保证审计行行可用）。
func resolveRequestID(c *app.RequestContext) string {
	requestID := ""
	if raw := strings.TrimSpace(string(c.GetHeader("X-Request-Id"))); validRequestID(raw) {
		requestID = raw
	} else if traceID := hmw.FromRequestContext(c); validRequestID(traceID) {
		requestID = traceID
	} else {
		requestID = traceid.NewID()
	}
	// 回写响应头：平台侧用响应的 X-Request-Id 关联本次审计与 trace。
	c.Header("X-Request-Id", requestID)
	return requestID
}

// auditSemanticRoute 一条受审计语义映射的路由：业务动作 + 变更对象
// （判据 3：resource_type / resource_id 必填并与实际动作一致——从路径
// 参数取值，创建类端点无 id 时留空由服务层补）。
type auditSemanticRoute struct {
	action       string
	resourceType string
	// resourceParam 取值用的路径参数名（如 task_id）；空 = 无对象 id。
	resourceParam string
}

// semanticActionFor 按 method + 路由模板（FullPath，含 :param 占位）映射
// 业务语义动作与变更对象。未登记的端点返回空——不伪造语义（Record 侧
// 保留空值），服务层审计（诊断/告警/自助升级）在各自调用点显式标注。
func semanticActionFor(method, fullPath string) (string, string, string) {
	route, ok := semanticActionRoutes[method+" "+fullPath]
	if !ok {
		return "", "", ""
	}
	return route.action, route.resourceType, route.resourceParam
}

// semanticActionRoutes 受审计语义映射的路由（method + FullPath 模板）。
// 覆盖 issue #33 点名的高危动作面 + 常用副作用写端点；新增映射在此登记。
var semanticActionRoutes = map[string]auditSemanticRoute{
	"POST /api/v1/projects/:project_id/commands/:command_id/run": {
		model.SemanticCommandRun, "command", "command_id"},
	"POST /api/v1/projects/:project_id/ops-tasks": {
		model.SemanticOpsCreate, "ops_task", ""},
	"POST /api/v1/ops-tasks/:task_id/retry": {
		model.SemanticOpsRetry, "ops_task", "task_id"},
	"POST /api/v1/ops-tasks/:task_id/cancel": {
		model.SemanticOpsCancel, "ops_task", "task_id"},
	"POST /api/v1/repositories/:repository_id/sync": {
		model.SemanticRepositorySync, "repository", "repository_id"},
	"POST /api/v1/repositories/:repository_id/publish": {
		model.SemanticRepositoryPublish, "repository", "repository_id"},
	"POST /api/v1/repositories/:repository_id/tasks/:task_id/retry": {
		model.SemanticRepositoryRetry, "repository_task", "task_id"},
	"POST /api/v1/repositories/:repository_id/tasks/:task_id/cancel": {
		model.SemanticRepositoryCancel, "repository_task", "task_id"},
	"POST /api/v1/repositories/:repository_id/storage-distributions": {
		model.SemanticDistributionCreate, "repository", "repository_id"},
	"POST /api/v1/agents/:agent_id/revoke-certificate": {
		model.SemanticCertificateRevoke, "agent", "agent_id"},
	"POST /api/v1/agents/:agent_id/cert-renew": {
		model.SemanticCertificateRenew, "agent", "agent_id"},
	"POST /api/v1/relay/nodes/:id/certificate/issue": {
		model.SemanticCertificateIssue, "relay_certificate", "id"},
	"POST /api/v1/relay/nodes/:id/certificate/renew": {
		model.SemanticCertificateRenew, "relay_certificate", "id"},
	"POST /api/v1/relay/nodes/:id/certificate/revoke": {
		model.SemanticCertificateRevoke, "relay_certificate", "id"},
	"POST /api/v1/projects/:project_id/relay/acl": {
		model.SemanticRelayACLCreate, "relay_acl_rule", ""},
	"PUT /api/v1/relay/acl/:id": {
		model.SemanticRelayACLUpdate, "relay_acl_rule", "id"},
	"DELETE /api/v1/relay/acl/:id": {
		model.SemanticRelayACLDelete, "relay_acl_rule", "id"},
	"PUT /api/v1/projects/:project_id/relay/ingress": {
		model.SemanticRelayIngressUpdate, "relay_ingress", "project_id"},
	"POST /api/v1/agents/:agent_id/revoke-token": {
		model.SemanticAgentRevokeToken, "agent", "agent_id"},
	"POST /api/v1/users/:user_id/revoke-tokens": {
		model.SemanticUserRevokeTokens, "user", "user_id"},
	"DELETE /api/v1/users/:user_id": {
		model.SemanticUserDelete, "user", "user_id"},
	"POST /api/v1/users/:user_id/password": {
		model.SemanticUserResetPassword, "user", "user_id"},
	"POST /api/v1/auth/password": {
		model.SemanticAuthPasswordChange, "user", ""},
	"POST /api/v1/artifacts": {
		model.SemanticArtifactUpload, "artifact", ""},
	"POST /api/v1/projects/:project_id/diagnosis-tasks": {
		model.SemanticDiagnosisCreate, "diagnosis_task", ""},
	"POST /api/v1/projects/:project_id/diagnosis-tasks/approvals": {
		model.SemanticDiagnosisApprove, "approval_credential", ""},
	"POST /api/v1/diagnosis-tasks/:task_id/cancel": {
		model.SemanticDiagnosisCancel, "diagnosis_task", "task_id"},
	"POST /api/v1/diagnosis-tasks/:task_id/reconcile": {
		model.SemanticDiagnosisApprove, "diagnosis_task", "task_id"},
	"POST /api/v1/projects/:project_id/alert-rules": {
		model.SemanticAlertRuleCreate, "alert_rule", ""},
	"DELETE /api/v1/alert-rules/:rule_id": {
		model.SemanticAlertRuleDelete, "alert_rule", "rule_id"},
	"POST /api/v1/alerts/:alert_id/ack": {
		model.SemanticAlertAck, "alert_instance", "alert_id"},
	"POST /api/v1/alerts/:alert_id/resolve": {
		model.SemanticAlertResolve, "alert_instance", "alert_id"},
	"POST /api/v1/projects/:project_id/verification-tasks": {
		model.SemanticVerificationCreate, "verification_task", ""},
	"POST /api/v1/verification-tasks/:task_id/cancel": {
		model.SemanticVerificationCancel, "verification_task", "task_id"},
	"POST /api/v1/verification-tasks/:task_id/retry": {
		model.SemanticVerificationRetry, "verification_task", "task_id"},
	"POST /api/v1/projects/:project_id/baselines/scan": {
		model.SemanticBaselineScanTrigger, "baseline_scan", ""},
}

// legacyToken 按旧 tRPC 兼容层的取法提取控制台 token：优先 X-Token，
// 其次 Authorization: Bearer（与
// legacyToken 保持同一套规则，保证旧入口的审计身份与新 REST 一致）。
func legacyToken(c *app.RequestContext) string {
	for _, header := range []string{"X-Token", "Authorization"} {
		value := strings.TrimSpace(string(c.GetHeader(header)))
		if value == "" {
			continue
		}
		if strings.HasPrefix(value, "Bearer ") {
			return strings.TrimSpace(strings.TrimPrefix(value, "Bearer "))
		}
		return value
	}
	return ""
}
