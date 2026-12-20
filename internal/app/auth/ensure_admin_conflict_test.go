package auth

import (
	"context"
	"testing"

	"github.com/tuxbuddy/manage-service/internal/conf"
	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// EnsureAdmin 并发兜底（issue #110）：admin 行已存在时（并发副本先插入，
// 本副本 Create 撞唯一键）走 isDuplicateKeyErr 兜底重读，返回 (false,nil)
// 而不是 DB 错误；空库时正常创建。
func TestEnsureAdminDuplicateConflict(t *testing.T) {
	if err := db.Init(&conf.DatabaseConfig{Driver: "sqlite", DBName: ":memory:"}); err != nil {
		t.Fatalf("init db: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.AutoMigrate(); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	old := conf.GlobalConfig
	conf.GlobalConfig = &conf.Config{Auth: conf.AuthConfig{JWTSecret: "unit-test-secret", TokenTTLHours: 1, AdminInitialPassword: "admin-pass"}}
	t.Cleanup(func() { conf.GlobalConfig = old })

	ctx := context.Background()

	// 预置：另一副本已经插入 admin（同一唯一键）。
	users := dao.NewUserRepository()
	if err := users.Create(ctx, &model.User{Username: "admin", PasswordHash: "x",
		DisplayName: "Administrator", IsSuperAdmin: true, Status: model.UserStatusActive}); err != nil {
		t.Fatalf("preset admin: %v", err)
	}

	svc := NewService()
	created, err := svc.EnsureAdmin(ctx)
	if err != nil {
		t.Fatalf("EnsureAdmin must swallow the duplicate conflict, got: %v", err)
	}
	if created {
		t.Fatal("created must be false when admin already exists")
	}
	if _, err := users.GetByUsername(ctx, "admin"); err != nil {
		t.Fatalf("admin row must remain readable: %v", err)
	}
}
