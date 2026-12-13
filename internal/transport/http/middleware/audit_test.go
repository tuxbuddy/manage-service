package middleware

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/app/server"
	"github.com/cloudwego/hertz/pkg/common/ut"

	auditsvc "github.com/tuxbuddy/manage-service/internal/app/audit"
	authsvc "github.com/tuxbuddy/manage-service/internal/app/auth"
	"github.com/tuxbuddy/manage-service/internal/conf"
	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// newAuditTestEnv 用内存 SQLite 构造审计中间件测试环境：管理员账号 + 认证
// 服务（返回登录 token）。Hertz 实例由各用例自建，保证中间件栈可定制。
func newAuditTestEnv(t *testing.T) (*authsvc.Service, string) {
	t.Helper()
	if err := db.Init(&conf.DatabaseConfig{Driver: "sqlite", DBName: ":memory:"}); err != nil {
		t.Fatalf("init db: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.AutoMigrate(); err != nil {
		t.Fatalf("auto migrate: %v", err)
	}
	old := conf.GlobalConfig
	conf.GlobalConfig = &conf.Config{Auth: conf.AuthConfig{
		JWTSecret:            "audit-test-secret",
		TokenTTLHours:        1,
		AdminInitialPassword: "admin-test-pass",
	}, Audit: conf.AuditConfig{ReadEnabled: false}}
	t.Cleanup(func() { conf.GlobalConfig = old })

	auth := authsvc.NewService()
	if _, err := auth.EnsureAdmin(context.Background()); err != nil {
		t.Fatalf("ensure admin: %v", err)
	}
	_, token, err := auth.Login(context.Background(), "admin", "admin-test-pass")
	if err != nil {
		t.Fatalf("login admin: %v", err)
	}
	return auth, token
}

// waitForAuditRows 轮询等待审计异步落库（固定 worker 消费队列），直到行数
// 达到 want 或超时 3s；超时后返回当前行数由用例自行断言。
func waitForAuditRows(t *testing.T, want int) []*model.AuditLog {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if rows := auditRowCount(); rows >= want {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	rows, _, err := dao.NewAuditRepository().List(context.Background(), dao.AuditFilter{Page: 1, PageSize: 100})
	if err != nil {
		t.Fatalf("list audit logs: %v", err)
	}
	return rows
}

// auditRowCount 返回当前审计行数（忽略瞬时错误）。
func auditRowCount() int {
	rows, _, err := dao.NewAuditRepository().List(context.Background(), dao.AuditFilter{Page: 1, PageSize: 100})
	if err != nil {
		return -1
	}
	return len(rows)
}

// TestAuditLegacyTRPCWriteMatchesREST：旧 tRPC 路径（/trpc.*）带控制台 token
// 的写操作与新 REST 写操作一样产生审计记录，身份/动作/方法/路径一致
// （issue #5 验收第 3 条——兼容层审计行为与新协议一致）。
func TestAuditLegacyTRPCWriteMatchesREST(t *testing.T) {
	auth, token := newAuditTestEnv(t)
	svc := auditsvc.NewService()

	h := server.New()
	// 复刻生产栈：REST 路径经 RequireAuth 注入用户；/trpc.* 路径按生产
	// 行为跳过（兼容层自行校验 token），由 Audit 中间件补齐审计身份。
	h.Use(RequireAuth(auth, func(c *app.RequestContext) bool {
		return strings.HasPrefix(string(c.Path()), "/trpc.")
	}))
	h.Use(Audit(svc, auth))
	h.POST("/trpc.manage.repository.RepositoryService/SyncRepository",
		func(ctx context.Context, c *app.RequestContext) { c.String(200, "ok") })
	h.POST("/api/v1/repositories/7/sync",
		func(ctx context.Context, c *app.RequestContext) { c.String(200, "ok") })

	perform := func(path string, withToken bool) int {
		headers := []ut.Header{{Key: "Content-Type", Value: "application/json"}}
		if withToken {
			headers = append(headers, ut.Header{Key: "Authorization", Value: "Bearer " + token})
		}
		body := `{}`
		rec := ut.PerformRequest(h.Engine, http.MethodPost, path,
			&ut.Body{Body: strings.NewReader(body), Len: len(body)}, headers...)
		return rec.Code
	}

	// 串行触发并逐条等待落库：内存 SQLite 并发写会出现瞬时锁冲突，而
	// 审计是尽力而为（Record 失败静默丢弃），并发触发会让断言抖动。
	legacyCode := perform("/trpc.manage.repository.RepositoryService/SyncRepository", true)
	waitForAuditRows(t, 1)
	restCode := perform("/api/v1/repositories/7/sync", true)
	waitForAuditRows(t, 2)
	t.Logf("legacy code=%d rest code=%d auditDropped=%d", legacyCode, restCode, auditDropped.Load())
	rows := waitForAuditRows(t, 2)
	if len(rows) != 2 {
		var got []string
		for _, row := range rows {
			got = append(got, row.Username+" "+row.Path)
		}
		t.Fatalf("audit rows = %d (%v), want 2 (legacy + rest)", len(rows), got)
	}
	paths := map[string]bool{}
	for _, row := range rows {
		if row.UserID == 0 || row.Username != "admin" {
			t.Errorf("row user = %d/%q, want admin identity", row.UserID, row.Username)
		}
		if row.Action != model.AuditActionWrite || row.Method != "POST" || row.Status != 200 {
			t.Errorf("row action/method/status = %s/%s/%d", row.Action, row.Method, row.Status)
		}
		paths[row.Path] = true
	}
	if !paths["/trpc.manage.repository.RepositoryService/SyncRepository"] ||
		!paths["/api/v1/repositories/7/sync"] {
		t.Fatalf("audited paths = %v, want both legacy and REST", paths)
	}
}

// TestAuditLegacyTRPCWithoutTokenNotAudited：旧入口无有效 token（如节点内部
// RPC、未登录调用）不产生审计记录——与新协议「只记录已认证请求」的边界一致。
func TestAuditLegacyTRPCWithoutTokenNotAudited(t *testing.T) {
	auth, _ := newAuditTestEnv(t)
	svc := auditsvc.NewService()

	h := server.New()
	h.Use(Audit(svc, auth))
	h.POST("/trpc.manage.repositorynode.RepositoryNodeInternalService/HeartbeatNode",
		func(ctx context.Context, c *app.RequestContext) { c.String(200, "ok") })

	perform := func(headers ...ut.Header) {
		body := `{"node_id":"9"}`
		ut.PerformRequest(h.Engine, http.MethodPost,
			"/trpc.manage.repositorynode.RepositoryNodeInternalService/HeartbeatNode",
			&ut.Body{Body: strings.NewReader(body), Len: len(body)},
			append([]ut.Header{{Key: "Content-Type", Value: "application/json"}}, headers...)...)
	}
	// 无 token（节点内部 RPC 的常见形态）与无效 token 均不入审计。
	perform()
	perform(ut.Header{Key: "Authorization", Value: "Bearer not-a-jwt"})
	time.Sleep(300 * time.Millisecond)
	if got := auditRowCount(); got != 0 {
		t.Fatalf("audit rows = %d, want 0 (unauthenticated legacy calls must not be audited)", got)
	}
}
