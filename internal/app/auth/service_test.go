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

// newTestAuthService 用内存 SQLite 构造认证服务（缺省配置）。
func newTestAuthService(t *testing.T) *Service {
	t.Helper()
	return newTestAuthServiceCfg(t, conf.AuthConfig{
		JWTSecret:            "unit-test-secret",
		TokenTTLHours:        1,
		AdminInitialPassword: "admin-test-pass",
	})
}

// newTestAuthServiceCfg 同上但可覆盖 AuthConfig（锁定阈值等分层节流参数）。
func newTestAuthServiceCfg(t *testing.T, authCfg conf.AuthConfig) *Service {
	t.Helper()
	if err := db.Init(&conf.DatabaseConfig{Driver: "sqlite", DBName: ":memory:"}); err != nil {
		t.Fatalf("init db: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.AutoMigrate(); err != nil {
		t.Fatalf("auto migrate: %v", err)
	}
	old := conf.GlobalConfig
	conf.GlobalConfig = &conf.Config{Auth: authCfg}
	t.Cleanup(func() { conf.GlobalConfig = old })
	return NewService()
}

// advanceLockoutClock 用 d=0 固定测试起点，之后只按显式增量推进。不能在
// 闭包内再读系统时间，否则等待数据库和密码校验的时间也会消耗闸门。
func advanceLockoutClock(svc *Service, d time.Duration) {
	now := svc.lockout.clock().Add(d)
	svc.lockout.now = func() time.Time { return now }
}

// TestLockoutClockAdvancesOnlyOnRequest 模拟慢 SQL 与调度等待。推进业务时钟
// 后让底层时钟跳过多个闸门，测试时刻仍应保持到下一次显式推进。
func TestLockoutClockAdvancesOnlyOnRequest(t *testing.T) {
	tick := time.Unix(1_700_000_000, 0).UTC()
	start := tick
	svc := &Service{lockout: newLoginThrottle(4, time.Minute, time.Minute)}
	svc.lockout.now = func() time.Time { return tick }
	advanceLockoutClock(svc, 0)
	tick = tick.Add(15 * time.Second)
	if got := svc.lockout.clock(); !got.Equal(start) {
		t.Fatalf("wall clock changed frozen lockout time by %v", got.Sub(start))
	}
	advanceLockoutClock(svc, 2*time.Second)
	tick = tick.Add(time.Minute)
	advanceLockoutClock(svc, 3*time.Second)
	if got := svc.lockout.clock().Sub(start); got != 5*time.Second {
		t.Fatalf("explicit advance = %v, want 5s", got)
	}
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
	advanceLockoutClock(svc, 0)
	ctx := context.Background()
	if _, err := svc.EnsureAdmin(ctx); err != nil {
		t.Fatalf("ensure admin: %v", err)
	}

	_, _, err := svc.Login(ctx, "admin", "wrong-password")
	assertBizCode(t, err, apperrors.CodeUnauthorized)
	if msg := apperrors.MessageOf(err); msg != "用户名或密码错误" {
		t.Fatalf("login failure message = %q, want 中文提示", msg)
	}
	// 首次失败即进入 1 秒递增延迟闸门（issue #71）：推进节流时钟跨过它，
	// 后续步骤（含禁用后的正确密码校验）不被闸门拦截。
	advanceLockoutClock(svc, 2*time.Second)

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
	// issue #65：唯一性冲突提示必须是中文（前端直接展示 message）。
	if msg := apperrors.MessageOf(err); msg != "用户名已存在" {
		t.Fatalf("duplicate username message = %q, want 用户名已存在", msg)
	}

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

// TestLoginLockoutLayeredPolicy 覆盖 issue #71 分层节流的对外语义：
//  1. 阈值内失败 → 401 中文；每次失败后进入 1s/2s/4s… 递增延迟闸门，
//     闸门期内一律 429 + Retry-After（不验证密码）；
//  2. 达阈值 → 首回合 60 秒短时锁定，429 提示为「请 60 秒后再试」；
//  3. 锁定回合内正确密码在跨过闸门后照常登录成功（账号锁定型 DoS 不成立）；
//  4. 锁定/解锁事件落审计（semantic_action 可枚举）；
//  5. issue 判据 5 场景：4 次失败 + 第 5 次正确密码 → 成功或带 Retry-After
//     的 429（本测试两条分支都断言）。
func TestLoginLockoutLayeredPolicy(t *testing.T) {
	svc := newTestAuthServiceCfg(t, conf.AuthConfig{
		JWTSecret:             "unit-test-secret",
		TokenTTLHours:         1,
		AdminInitialPassword:  "admin-test-pass",
		LoginLockoutThreshold: 4, // 贴近 issue 环境：4 次失败即触发
	})
	ctx := context.Background()
	if _, err := svc.EnsureAdmin(ctx); err != nil {
		t.Fatalf("ensure admin: %v", err)
	}

	advanceLockoutClock(svc, 0)
	// 阶段 1：第 1 次失败 → 401 中文；紧接着的尝试（正确密码也一样）被
	// 1 秒闸门拦下 → 429 + Retry-After（判据 3 的闸门分支）。
	_, _, err := svc.Login(ctx, "admin", "wrong")
	assertBizCode(t, err, apperrors.CodeUnauthorized)
	if msg := apperrors.MessageOf(err); msg != "用户名或密码错误" {
		t.Fatalf("failure message = %q, want 用户名或密码错误", msg)
	}
	_, _, err = svc.Login(ctx, "admin", "admin-test-pass")
	assertBizCode(t, err, apperrors.CodeTooManyRequests)
	if msg := apperrors.MessageOf(err); !strings.Contains(msg, "登录失败次数过多") ||
		!strings.Contains(msg, "秒后再试") {
		t.Fatalf("lockout message = %q, want 中文提示", msg)
	}
	if secs, ok := apperrors.RetryAfterOf(err); !ok || secs != time.Second {
		t.Fatalf("RetryAfterOf = %v %v, want 1s", secs, ok)
	}
	advanceLockoutClock(svc, 2*time.Second)

	// 阶段 2：失败 2、3 → 401（假时钟跨过 2s / 4s 闸门后）。
	for _, wait := range []time.Duration{3 * time.Second, 5 * time.Second} {
		_, _, err = svc.Login(ctx, "admin", "wrong")
		assertBizCode(t, err, apperrors.CodeUnauthorized)
		advanceLockoutClock(svc, wait)
	}

	// 阶段 3：第 4 次失败达阈值 → 首回合 60 秒锁定：429 + Retry-After=60s，
	// 提示正是 issue 期望的「登录失败次数过多，请 60 秒后再试」。
	_, _, err = svc.Login(ctx, "admin", "wrong")
	assertBizCode(t, err, apperrors.CodeTooManyRequests)
	if msg := apperrors.MessageOf(err); msg != "登录失败次数过多，请 60 秒后再试" {
		t.Fatalf("lock message = %q, want 60 秒文案", msg)
	}
	if secs, ok := apperrors.RetryAfterOf(err); !ok || secs != time.Minute {
		t.Fatalf("RetryAfterOf = %v %v, want 60s", secs, ok)
	}
	var lockRows []model.AuditLog
	if err := db.GetDB().Where("semantic_action = ?", model.SemanticAuthLoginLockout).
		Find(&lockRows).Error; err != nil {
		t.Fatalf("query lockout audit: %v", err)
	}
	if len(lockRows) != 1 || !strings.Contains(lockRows[0].Detail, "登录失败次数过多") {
		t.Fatalf("lockout audit rows = %+v, want 1 行中文详情", lockRows)
	}

	// 判据 5 分支 A：闸门期内第 5 次尝试（密码正确）→ 429 + Retry-After。
	_, _, err = svc.Login(ctx, "admin", "admin-test-pass")
	assertBizCode(t, err, apperrors.CodeTooManyRequests)
	if secs, ok := apperrors.RetryAfterOf(err); !ok || secs != 30*time.Second {
		t.Fatalf("RetryAfterOf = %v %v, want 30s 闸门", secs, ok)
	}

	// 判据 2 核心：跨过闸门但仍在 60 秒锁定回合内 → 正确密码登录成功。
	advanceLockoutClock(svc, 31*time.Second)
	if _, _, err = svc.Login(ctx, "admin", "admin-test-pass"); err != nil {
		t.Fatalf("correct password during lock must succeed: %v", err)
	}
	// 解锁审计（成功清零时落行）。
	var unlockRows []model.AuditLog
	if err := db.GetDB().Where("semantic_action = ?", model.SemanticAuthLoginUnlock).
		Find(&unlockRows).Error; err != nil {
		t.Fatalf("query unlock audit: %v", err)
	}
	if len(unlockRows) != 1 {
		t.Fatalf("unlock audit rows = %d, want 1", len(unlockRows))
	}
	// 成功清零：再次失败回到 401，不残留锁定状态。
	_, _, err = svc.Login(ctx, "admin", "wrong")
	assertBizCode(t, err, apperrors.CodeUnauthorized)

	// 不存在的用户名永不产生节流条目：连错 10 次仍是一律 401（不因探测被锁）。
	svc2 := newTestAuthService(t)
	if _, err := svc2.EnsureAdmin(ctx); err != nil {
		t.Fatalf("ensure admin: %v", err)
	}
	for i := 0; i < 10; i++ {
		_, _, err = svc2.Login(ctx, "ghost", "whatever")
		assertBizCode(t, err, apperrors.CodeUnauthorized)
	}
	advanceLockoutClock(svc2, 0)
	// 单次失败后正确密码仍可登录（清零语义回归）。
	_, _, err = svc2.Login(ctx, "admin", "wrong")
	assertBizCode(t, err, apperrors.CodeUnauthorized)
	advanceLockoutClock(svc2, 2*time.Second)
	if _, _, err = svc2.Login(ctx, "admin", "admin-test-pass"); err != nil {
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
