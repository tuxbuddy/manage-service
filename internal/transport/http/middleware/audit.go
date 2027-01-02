package middleware

import (
	"context"
	"encoding/json"
	"net"
	"strconv"
	"strings"
	"sync"

	"github.com/cloudwego/hertz/pkg/app"

	ekitmetrics "github.com/oekit/metrics"
	"github.com/oekit/middleware/hmw"
	"github.com/oekit/tracing/traceid"
	"github.com/prometheus/client_golang/prometheus"

	auditsvc "github.com/tuxbuddy/manage-service/internal/app/audit"
	authsvc "github.com/tuxbuddy/manage-service/internal/app/auth"
	"github.com/tuxbuddy/manage-service/internal/conf"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

var auditQueueMetricsOnce sync.Once

const createdIDKey = "audit.created_id"

// AuditCreatedID links a successful create or retry to its persisted object.
// Only store the database ID supplied by a handler. Never inspect response bodies.
func AuditCreatedID(c *app.RequestContext, id uint64) {
	c.Set(createdIDKey, id)
}

type auditMetric struct {
	desc  *prometheus.Desc
	kind  prometheus.ValueType
	value func(auditsvc.WriteStatus) uint64
}

func auditCounter(name, help string, read func(auditsvc.WriteStatus) uint64) auditMetric {
	return auditMetric{prometheus.NewDesc("app_audit_"+name, help, nil, nil), prometheus.CounterValue, read}
}
func auditGauge(name, help string, read func(auditsvc.WriteStatus) uint64) auditMetric {
	return auditMetric{prometheus.NewDesc("app_audit_"+name, help, nil, nil), prometheus.GaugeValue, read}
}

type auditCollector []auditMetric

func (c auditCollector) Describe(ch chan<- *prometheus.Desc) {
	for _, m := range c {
		ch <- m.desc
	}
}
func (c auditCollector) Collect(ch chan<- prometheus.Metric) {
	// One consistent snapshot per scrape, including HTTP and service actions.
	view := auditsvc.WriteSnapshot()
	for _, m := range c {
		ch <- prometheus.MustNewConstMetric(m.desc, m.kind, float64(m.value(view)))
	}
}

func auditMetrics() auditCollector {
	return auditCollector{
		auditGauge("queue_depth", "Current depth of the bounded async audit write queue.", func(s auditsvc.WriteStatus) uint64 { return uint64(s.QueueDepth) }),
		auditCounter("queue_dropped_total", "HTTP audit entries dropped on a full queue.", func(s auditsvc.WriteStatus) uint64 { return s.HTTPDroppedTotal }),
		auditCounter("write_submitted_total", "Audit entries submitted for local persistence.", func(s auditsvc.WriteStatus) uint64 { return s.SubmittedTotal }),
		auditCounter("write_confirmed_total", "Audit entries confirmed, including recoveries.", func(s auditsvc.WriteStatus) uint64 { return s.ConfirmedTotal }),
		auditGauge("write_pending", "Audit entries queued or in flight, including retries.", func(s auditsvc.WriteStatus) uint64 { return s.Pending }),
		auditCounter("write_errors_total", "Failed audit write attempts, counted per call.", func(s auditsvc.WriteStatus) uint64 { return s.WriteErrorsTotal }),
		auditCounter("write_deferred_total", "Audit entries whose initial write failed.", func(s auditsvc.WriteStatus) uint64 { return s.DeferredTotal }),
		auditGauge("write_retry_pending", "Audit entries waiting for or making a retry.", func(s auditsvc.WriteStatus) uint64 { return s.RetryPending }),
		auditCounter("write_recovered_total", "Audit entries confirmed after an initial failure.", func(s auditsvc.WriteStatus) uint64 { return s.RecoveredTotal }),
		auditCounter("write_unconfirmed_total", "Audit entries without confirmation after retries or overflow.", func(s auditsvc.WriteStatus) uint64 { return s.UnconfirmedTotal }),
		auditCounter("write_retry_overflow_total", "Unconfirmed audit entries refused a retry slot.", func(s auditsvc.WriteStatus) uint64 { return s.RetryOverflowTotal }),
	}
}

// Audit 记录控制台写操作；AUDIT_READ_ENABLED=true 时也记录 GET 读操作。
// 只记录已认证请求；agent 端点、健康检查、登录不进入审计。
//
// issue #33：放行前解析 request_id（X-Request-Id > trace_id > 新生成）并
// 注入 ctx——下游服务层审计（诊断/告警/自助升级）沿同一 ctx 取值，保证
// 一次业务操作的审计行与平台侧 trace 用同一 request_id 关联。
func Audit(svc *auditsvc.Service) app.HandlerFunc {
	auditQueueMetricsOnce.Do(func() { ekitmetrics.Registry.MustRegister(auditMetrics()) })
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
			if !enabled || strings.HasPrefix(path, "/health") || strings.HasPrefix(path, "/ready") ||
				strings.HasPrefix(path, "/metrics") || strings.HasPrefix(path, "/repo/") ||
				strings.HasPrefix(path, "/api/v1/audit/") {
				c.Next(ctx)
				return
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
		if id := c.GetUint64(createdIDKey); id != 0 && resourceType != "" && c.Response.StatusCode() >= 200 && c.Response.StatusCode() < 300 {
			resourceID = strconv.FormatUint(id, 10)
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
		svc.Enqueue(ctx, entry)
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
	"POST /api/v1/projects/:project_id/job-executions/approvals":               {model.SemanticJobApprove, "approval_credential", ""},
	"POST /api/v1/projects/:project_id/job-executions":                         {model.SemanticJobExecute, "job_execution", ""},
	"POST /api/v1/projects/:project_id/job-executions/:execution_id/retry":     {model.SemanticJobRetry, "job_execution", "execution_id"},
	"POST /api/v1/projects/:project_id/job-executions/:execution_id/cancel":    {model.SemanticJobCancel, "job_execution", "execution_id"},
	"POST /api/v1/projects/:project_id/job-executions/:execution_id/reconcile": {model.SemanticJobReconcile, "job_execution", "execution_id"},
	"POST /api/v1/projects/:project_id/job-scripts/:script_id/versions":        {model.SemanticJobScriptPublish, "job_script", "script_id"},
	"POST /api/v1/projects/:project_id/job-playbooks/:playbook_id/versions":    {model.SemanticJobPlaybookPublish, "job_playbook", "playbook_id"},
	"POST /api/v1/projects/:project_id/job-schedules":                          {model.SemanticJobSchedule, "job_schedule", ""},
	"POST /api/v1/projects/:project_id/patch-plans":                            {model.SemanticPatchPlan, "patch_plan", ""},
	"POST /api/v1/projects/:project_id/patch-plans/:plan_id/approval":          {model.SemanticPatchApprove, "patch_plan", "plan_id"},
	"POST /api/v1/projects/:project_id/patch-plans/:plan_id/execute":           {model.SemanticPatchApply, "patch_plan", "plan_id"},
	"POST /api/v1/projects/:project_id/patch-plans/:plan_id/reboot-approval":   {model.SemanticPatchRebootApprove, "patch_plan", "plan_id"},
	"POST /api/v1/projects/:project_id/patch-plans/:plan_id/reboot":            {model.SemanticPatchReboot, "patch_plan", "plan_id"},
	"POST /api/v1/projects/:project_id/patch-plans/:plan_id/cancel":            {model.SemanticPatchCancel, "patch_plan", "plan_id"},
	"POST /api/v1/projects/:project_id/patch-plans/:plan_id/retry":             {model.SemanticPatchPlan, "patch_plan", "plan_id"},
	"POST /api/v1/projects/:project_id/patch-plans/:plan_id/reconcile":         {model.SemanticPatchReconcile, "patch_plan", "plan_id"},
	"POST /api/v1/projects/:project_id/remediation/plans":                      {model.SemanticRemediationPlan, "patch_plan", ""},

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
	"POST /api/v1/alerts/:alert_id/incident":                           {model.SemanticAlertDuty, "alert_instance", "alert_id"},
	"POST /api/v1/projects/:project_id/incidents/:incident_id/actions": {model.SemanticAlertDuty, "incident", "incident_id"},
	"PUT /api/v1/projects/:project_id/duty-weekly/review":              {model.SemanticAlertDuty, "duty_review", "project_id"},
	"PUT /api/v1/projects/:project_id/alert-duty":                      {model.SemanticAlertDuty, "alert_duty", "project_id"},
	"POST /api/v1/projects/:project_id/alert-silences":                 {model.SemanticAlertDuty, "alert_silence", ""},
	"DELETE /api/v1/projects/:project_id/alert-silences/:silence_id":   {model.SemanticAlertDuty, "alert_silence", "silence_id"},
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
