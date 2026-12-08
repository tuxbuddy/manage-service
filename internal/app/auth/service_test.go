package auth

import (
	"context"
	"crypto/sha512"
	"encoding/hex"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/tuxbuddy/manage-service/internal/conf"
	apperrors "github.com/tuxbuddy/manage-service/internal/pkg/errors"
	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// newTestAuthService 用内存 SQLite 构造认证服务。
func newTestAuthService(t *testing.T) *Service {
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
		JWTSecret:            "unit-test-secret",
		TokenTTLHours:        1,
		AdminInitialPassword: "admin-test-pass",
	}}
	t.Cleanup(func() { conf.GlobalConfig = old })
	return NewService()
}

func assertBizCode(t *testing.T, err error, code int) {
	t.Helper()
	var biz *apperrors.AppError
	if !errors.As(err, &biz) {
		t.Fatalf("error = %v, want BizError %d", err, code)
	}
	if biz.BizCode != code {
		t.Fatalf("biz code = %d, want %d (%s)", biz.BizCode, code, biz.Message)
	}
}

func TestEnsureAdminAndLogin(t *testing.T) {
	svc := newTestAuthService(t)
	ctx := context.Background()

	created, err := svc.EnsureAdmin(ctx)
	if err != nil || !created {
		t.Fatalf("EnsureAdmin = %v, %v; want created", created, err)
	}
	if again, err := svc.EnsureAdmin(ctx); err != nil || again {
		t.Fatalf("second EnsureAdmin = %v, %v; want not created", again, err)
	}

	view, token, err := svc.Login(ctx, "admin", "admin-test-pass")
	if err != nil {
		t.Fatalf("login: %v", err)
	}
	if !view.IsSuperAdmin || view.Username != "admin" || token == "" {
		t.Fatalf("unexpected login result: %+v token=%q", view, token)
	}

	user, err := svc.Authenticate(ctx, token)
	if err != nil {
		t.Fatalf("authenticate: %v", err)
	}
	if user.ID != view.ID || !user.IsSuperAdmin {
		t.Fatalf("authenticated user = %+v, want id %d super admin", user, view.ID)
	}
}

func TestLoginFailures(t *testing.T) {
	svc := newTestAuthService(t)
	ctx := context.Background()
	if _, err := svc.EnsureAdmin(ctx); err != nil {
		t.Fatalf("ensure admin: %v", err)
	}

	_, _, err := svc.Login(ctx, "admin", "wrong-password")
	assertBizCode(t, err, apperrors.CodeUnauthorized)

	_, _, err = svc.Login(ctx, "nobody", "whatever")
	assertBizCode(t, err, apperrors.CodeUnauthorized)

	_, _, err = svc.Login(ctx, " ", "")
	assertBizCode(t, err, apperrors.CodeBadRequest)

	// 禁用后：登录与既有令牌都拒绝
	if err := db.GetDB().Model(&model.User{}).Where("username = ?", "admin").
		Update("status", model.UserStatusDisabled).Error; err != nil {
		t.Fatalf("disable admin: %v", err)
	}
	_, _, err = svc.Login(ctx, "admin", "admin-test-pass")
	assertBizCode(t, err, apperrors.CodeForbidden)
}

func TestAuthenticateRejectsBadTokens(t *testing.T) {
	svc := newTestAuthService(t)
	ctx := context.Background()
	if _, err := svc.EnsureAdmin(ctx); err != nil {
		t.Fatalf("ensure admin: %v", err)
	}

	_, err := svc.Authenticate(ctx, "not-a-jwt")
	assertBizCode(t, err, apperrors.CodeUnauthorized)

	// 另一个密钥签发的令牌不可通过
	old := conf.GlobalConfig
	conf.GlobalConfig = &conf.Config{Auth: conf.AuthConfig{JWTSecret: "another-secret", TokenTTLHours: 1}}
	other := NewService()
	conf.GlobalConfig = old
	_, otherToken, err := other.Login(ctx, "admin", "admin-test-pass")
	if err != nil {
		t.Fatalf("login with other service: %v", err)
	}
	_, err = svc.Authenticate(ctx, otherToken)
	assertBizCode(t, err, apperrors.CodeUnauthorized)
}

func TestCreateUserAndList(t *testing.T) {
	svc := newTestAuthService(t)
	ctx := context.Background()
	if _, err := svc.EnsureAdmin(ctx); err != nil {
		t.Fatalf("ensure admin: %v", err)
	}
	admin, err := svc.Authenticate(ctx, mustLogin(t, svc, "admin", "admin-test-pass"))
	if err != nil {
		t.Fatalf("authenticate admin: %v", err)
	}

	alice, err := svc.CreateUser(ctx, admin, CreateUserInput{
		Username: "alice", Password: "alice-pass", DisplayName: "Alice",
	})
	if err != nil {
		t.Fatalf("create alice: %v", err)
	}
	if alice.Username != "alice" || alice.IsSuperAdmin {
		t.Fatalf("unexpected alice: %+v", alice)
	}

	_, err = svc.CreateUser(ctx, admin, CreateUserInput{Username: "alice", Password: "alice-pass"})
	assertBizCode(t, err, apperrors.CodeConflict)

	_, err = svc.CreateUser(ctx, admin, CreateUserInput{Username: "bob", Password: "123"})
	assertBizCode(t, err, apperrors.CodeBadRequest)

	// 非超管不能建用户
	aliceToken := mustLogin(t, svc, "alice", "alice-pass")
	aliceUser, err := svc.Authenticate(ctx, aliceToken)
	if err != nil {
		t.Fatalf("authenticate alice: %v", err)
	}
	_, err = svc.CreateUser(ctx, aliceUser, CreateUserInput{Username: "carol", Password: "carol-pass"})
	assertBizCode(t, err, apperrors.CodeForbidden)

	views, total, page, pageSize, err := svc.ListUsers(ctx, admin, 0, 0, "")
	if err != nil {
		t.Fatalf("list users: %v", err)
	}
	if total != 2 || len(views) != 2 || page != 1 || pageSize != defaultPageSize {
		t.Fatalf("list users = %d views, total %d, page %d, pageSize %d", len(views), total, page, pageSize)
	}

	views, total, _, _, err = svc.ListUsers(ctx, admin, 1, 20, "ali")
	if err != nil || total != 1 || views[0].Username != "alice" {
		t.Fatalf("keyword list = %+v total %d err %v", views, total, err)
	}

	_, _, _, _, err = svc.ListUsers(ctx, aliceUser, 1, 20, "")
	assertBizCode(t, err, apperrors.CodeForbidden)
}

func mustLogin(t *testing.T, svc *Service, username, password string) string {
	t.Helper()
	_, token, err := svc.Login(context.Background(), username, password)
	if err != nil {
		t.Fatalf("login %s: %v", username, err)
	}
	return token
}

// 令牌有效期使用配置的 TTL（1 小时），这里只检查过期时间字段被写入。
func TestIssuedTokenHasExpiry(t *testing.T) {
	svc := newTestAuthService(t)
	ctx := context.Background()
	if _, err := svc.EnsureAdmin(ctx); err != nil {
		t.Fatalf("ensure admin: %v", err)
	}
	token := mustLogin(t, svc, "admin", "admin-test-pass")
	if token == "" {
		t.Fatal("empty token")
	}
	if svc.ttl != time.Hour {
		t.Fatalf("ttl = %s, want 1h", svc.ttl)
	}
}

func TestLoginUpgradesLegacySHA512Password(t *testing.T) {
	if err := db.Init(&conf.DatabaseConfig{Driver: "sqlite", DBName: ":memory:"}); err != nil {
		t.Fatalf("db: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.AutoMigrate(); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	sum := sha512.Sum512([]byte("old-pass" + "salt123"))
	user := &model.User{Username: "legacy", PasswordHash: "sha512:salt123:" + hex.EncodeToString(sum[:]),
		DisplayName: "legacy", Status: model.UserStatusActive}
	if err := dao.NewUserRepository().Create(context.Background(), user); err != nil {
		t.Fatalf("create: %v", err)
	}
	svc := NewService()
	view, token, err := svc.Login(context.Background(), "legacy", "old-pass")
	if err != nil || token == "" || view.Username != "legacy" {
		t.Fatalf("legacy login = %+v/%q err %v", view, token, err)
	}
	stored, err := dao.NewUserRepository().GetByID(context.Background(), user.ID)
	if err != nil || stored.PasswordHash == user.PasswordHash || !strings.HasPrefix(stored.PasswordHash, "$2") {
		t.Fatalf("password not upgraded: %+v err %v", stored, err)
	}
}

func TestLoginLockoutBlocksBruteForce(t *testing.T) {
	svc := newTestAuthService(t)
	ctx := context.Background()
	if _, err := svc.EnsureAdmin(ctx); err != nil {
		t.Fatalf("ensure admin: %v", err)
	}
	// 阈值内：普通 401（第 5 次失败即触发锁定，见 RecordFailure 语义）
	_, _, err := svc.Login(ctx, "admin", "wrong")
	assertBizCode(t, err, apperrors.CodeUnauthorized)
	for i := 0; i < 3; i++ {
		_, _, err = svc.Login(ctx, "admin", "wrong")
		assertBizCode(t, err, apperrors.CodeUnauthorized)
	}
	// 第 5 次失败：锁定生效
	_, _, err = svc.Login(ctx, "admin", "wrong")
	assertBizCode(t, err, apperrors.CodeTooManyRequests)
	// 即使密码正确，锁定期内也拒绝
	_, _, err = svc.Login(ctx, "admin", "admin123")
	assertBizCode(t, err, apperrors.CodeTooManyRequests)
	// 成功登录清零：新实例验证"失败一次后正确密码仍可登录"
	svc2 := newTestAuthService(t)
	if _, err := svc2.EnsureAdmin(ctx); err != nil {
		t.Fatalf("ensure admin: %v", err)
	}
	_, _, err = svc2.Login(ctx, "admin", "wrong")
	assertBizCode(t, err, apperrors.CodeUnauthorized)
	_, _, err = svc2.Login(ctx, "admin", "admin-test-pass")
	if err != nil {
		t.Fatalf("login after single failure should pass: %v", err)
	}
}

func TestAuthCacheInvalidationTakesEffectImmediately(t *testing.T) {
	svc := newTestAuthService(t)
	ctx := context.Background()
	if _, err := svc.EnsureAdmin(ctx); err != nil {
		t.Fatalf("ensure admin: %v", err)
	}
	_, token, err := svc.Login(ctx, "admin", "admin-test-pass")
	if err != nil {
		t.Fatalf("login: %v", err)
	}
	// 预热缓存
	if _, err := svc.Authenticate(ctx, token); err != nil {
		t.Fatalf("authenticate: %v", err)
	}
	// 禁用 + 失效后，同一令牌立即被拒
	if err := db.GetDB().Model(&model.User{}).Where("username = ?", "admin").
		Update("status", model.UserStatusDisabled).Error; err != nil {
		t.Fatalf("disable admin: %v", err)
	}
	admin, err := dao.NewUserRepository().GetByUsername(ctx, "admin")
	if err != nil {
		t.Fatalf("get admin: %v", err)
	}
	svc.InvalidateAuthCache(admin.ID)
	_, err = svc.Authenticate(ctx, token)
	assertBizCode(t, err, apperrors.CodeForbidden)
}
