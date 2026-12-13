package middleware

import (
	"context"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cloudwego/hertz/pkg/app"

	"github.com/oekit/concurrency/async"
	"github.com/oekit/logx"
	ekitmetrics "github.com/oekit/metrics"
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
	auditQueueDepth  = 1024
	auditWorkers     = 2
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
					ctx, cancel := context.WithTimeout(context.Background(), auditWriteBudget)
					if current := auditService.Load(); current != nil {
						current.Record(ctx, entry)
					}
					cancel()
				}
			})
		}
	})
}

// registerAuditQueueMetrics 暴露审计异步队列水位（manage-service#15：
// 积压可观测）。scrape 时实时读 channel 深度与累计丢弃数，平时零开销；
// 深度持续顶到 1024 即写入侧积压、dropped 增长即已开始丢审计。
func registerAuditQueueMetrics() {
	auditQueueMetricsOnce.Do(func() {
		ekitmetrics.Registry.MustRegister(prometheus.NewGaugeFunc(prometheus.GaugeOpts{
			Name: "app_audit_queue_depth",
			Help: "Current depth of the bounded async audit write queue (capacity 1024).",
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
		c.Next(ctx)
		user, ok := authsvc.UserFrom(ctx)
		if !ok {
			return
		}
		action := model.AuditActionWrite
		if isRead {
			action = model.AuditActionRead
		}
		entry := auditsvc.Entry{
			UserID: user.ID, Username: user.Username, Action: action,
			Method: method, Path: path, Status: c.Response.StatusCode(),
			IP: c.ClientIP(), UserAgent: string(c.UserAgent()),
			// 令牌审计（issue #32 判据 5）：记录 jti 与签发来源，区分
			// 「用哪一枚令牌 / 用户登录还是 cookie 现签」发起的操作。
			Detail: tokenAuditDetail(ctx),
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

// tokenAuditDetail 拼装审计 Detail 的令牌字段："jti=<id> src=<source>"。
// 无 jti 的存量令牌或未认证路径返回空（Detail 留空 = 与既有行为一致）。
func tokenAuditDetail(ctx context.Context) string {
	meta, ok := authsvc.TokenInfoFrom(ctx)
	if !ok || meta.JTI == "" {
		return ""
	}
	detail := "jti=" + meta.JTI
	if meta.Src != "" {
		detail += " src=" + meta.Src
	}
	return detail
}

// legacyToken 按旧 tRPC 兼容层的取法提取控制台 token：优先 X-Token，
// 其次 Authorization: Bearer（与 internal/transport/legacytrpc 的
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
