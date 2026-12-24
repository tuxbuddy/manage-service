package middleware

import (
	"context"
	"testing"
	"time"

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
