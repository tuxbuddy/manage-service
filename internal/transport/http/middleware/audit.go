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
)

func startAuditWorkers(svc *auditsvc.Service) {
	auditQueueOnce.Do(func() {
		auditQueue = make(chan auditsvc.Entry, auditQueueDepth)
		for i := 0; i < auditWorkers; i++ {
			async.GoSafeLabeled("audit-writer", func() {
				for entry := range auditQueue {
					ctx, cancel := context.WithTimeout(context.Background(), auditWriteBudget)
					svc.Record(ctx, entry)
					cancel()
				}
			})
		}
	})
}

// Audit 记录控制台写操作；AUDIT_READ_ENABLED=true 时也记录 GET 读操作。
// 只记录已认证请求；agent 端点、健康检查、登录不进入审计。
func Audit(svc *auditsvc.Service) app.HandlerFunc {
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
