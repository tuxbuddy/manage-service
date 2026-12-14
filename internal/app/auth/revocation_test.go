// revocation_test.go issue #32：JWT 吊销面——登出黑名单 / 联动批量吊销 /
// 存量无 jti 令牌宽限 / 黑名单 TTL 到期释放。
package auth

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"

	apperrors "github.com/tuxbuddy/manage-service/internal/pkg/errors"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// assertUnauthorized 断言令牌校验被拒（登出/联动吊销后的 401 语义）。
func assertUnauthorized(t *testing.T, svc *Service, token, what string) {
	t.Helper()
	_, err := svc.Authenticate(context.Background(), token)
	if err == nil {
		t.Fatalf("%s: token must be rejected after revocation", what)
	}
	var biz *apperrors.AppError
	if !errors.As(err, &biz) || biz.BizCode != apperrors.CodeUnauthorized {
		t.Fatalf("%s: err = %v, want unauthorized", what, err)
	}
}

// assertAuthenticated 断言令牌仍然有效。
func assertAuthenticated(t *testing.T, svc *Service, token, what string) {
	t.Helper()
	if _, err := svc.Authenticate(context.Background(), token); err != nil {
		t.Fatalf("%s: token must stay valid: %v", what, err)
	}
}

// TestLoginTokenCarriesJTI 登出令牌恒带 jti（UUID v4 形态）与签发来源，
// 且 AuthenticateWithMeta 回传同一 jti（审计对账用）。
func TestLoginTokenCarriesJTI(t *testing.T) {
	svc := newTestAuthService(t)
	ctx := context.Background()
	if _, err := svc.EnsureAdmin(ctx); err != nil {
		t.Fatalf("ensure admin: %v", err)
	}
	token := mustLogin(t, svc, "admin", "admin-test-pass")

	claims, err := svc.parseClaims(token)
	if err != nil {
		t.Fatalf("parse claims: %v", err)
	}
	if claims.ID == "" {
		t.Fatal("login token must carry jti")
	}
	// UUID v4 形态：8-4-4-4-12 十六进制段。
	segments := strings.Split(claims.ID, "-")
	if len(segments) != 5 || len(segments[0]) != 8 || len(segments[4]) != 12 {
		t.Fatalf("jti %q is not UUID v4 shaped", claims.ID)
	}
	if claims.Src != TokenSourceLogin {
		t.Fatalf("src = %q, want %q", claims.Src, TokenSourceLogin)
	}

	user, meta, err := svc.AuthenticateWithMeta(ctx, token)
	if err != nil {
		t.Fatalf("authenticate: %v", err)
	}
	if meta.JTI != claims.ID || meta.Src != TokenSourceLogin {
		t.Fatalf("meta = %+v, want jti %q src login", meta, claims.ID)
	}
	if user.Username != "admin" {
		t.Fatalf("user = %q, want admin", user.Username)
	}
}

// TestLogoutRevokesOnlyThatToken 登出吊销单枚令牌：被登出的立即 401，
// 同一用户的其它令牌不受影响（判据 2）。
func TestLogoutRevokesOnlyThatToken(t *testing.T) {
	svc := newTestAuthService(t)
	ctx := context.Background()
	if _, err := svc.EnsureAdmin(ctx); err != nil {
		t.Fatalf("ensure admin: %v", err)
	}
	tokenA := mustLogin(t, svc, "admin", "admin-test-pass")
	tokenB := mustLogin(t, svc, "admin", "admin-test-pass")
	assertAuthenticated(t, svc, tokenA, "pre-logout A")
	assertAuthenticated(t, svc, tokenB, "pre-logout B")

	if err := svc.RevokeToken(ctx, tokenA); err != nil {
		t.Fatalf("revoke: %v", err)
	}
	assertUnauthorized(t, svc, tokenA, "logout A")
	assertAuthenticated(t, svc, tokenB, "sibling token B")

	// 幂等：重复登出同一令牌不报错。
	if err := svc.RevokeToken(ctx, tokenA); err != nil {
		t.Fatalf("second revoke: %v", err)
	}
	// 无效令牌登出为 no-op（登出接口保持成功语义）。
	if err := svc.RevokeToken(ctx, "not-a-jwt"); err != nil {
		t.Fatalf("revoke garbage: %v", err)
	}
}

// TestRevocationExpiresWithTokenTTL 黑名单条目 TTL = 令牌剩余有效期，
// 到期自动释放（store 级直接验证时间行为）。
func TestRevocationExpiresWithTokenTTL(t *testing.T) {
	st := newRevocationStore()
	ctx := context.Background()

	st.revoke(ctx, "jti-short", 1, time.Now().Add(80*time.Millisecond))
	if !st.isRevoked(ctx, "jti-short") {
		t.Fatal("jti must be revoked before blacklist expiry")
	}
	time.Sleep(140 * time.Millisecond)
	if st.isRevoked(ctx, "jti-short") {
		t.Fatal("blacklist entry must expire with token TTL")
	}

	// 已过期令牌的吊销是 no-op（不落黑名单）。
	st.revoke(ctx, "jti-dead", 1, time.Now().Add(-time.Second))
	if st.isRevoked(ctx, "jti-dead") {
		t.Fatal("expired token revocation must be a no-op")
	}
}

// TestRevocationStoreUserIndex 用户索引：登记 → 批量吊销命中、数量正确，
// 二次批量吊销为空操作（索引已清）。
func TestRevocationStoreUserIndex(t *testing.T) {
	st := newRevocationStore()
	ctx := context.Background()
	expires := time.Now().Add(time.Hour)

	st.register(ctx, "jti-1", 7, expires)
	st.register(ctx, "jti-2", 7, expires)
	st.register(ctx, "jti-other", 8, expires)

	if n := st.revokeUser(ctx, 7, time.Hour); n != 2 {
		t.Fatalf("revokeUser = %d, want 2", n)
	}
	if !st.isRevoked(ctx, "jti-1") || !st.isRevoked(ctx, "jti-2") {
		t.Fatal("mass-revoked jtis must be blacklisted")
	}
	if st.isRevoked(ctx, "jti-other") {
		t.Fatal("other user's jti must stay valid")
	}
	if n := st.revokeUser(ctx, 7, time.Hour); n != 0 {
		t.Fatalf("second revokeUser = %d, want 0 (index drained)", n)
	}
}

// TestLegacyTokenWithoutJTIGrace 升级前签发的存量令牌（无 jti）宽限接受：
// 校验通过、批量吊销无法触达，直至自然过期——部署窗口内最多存活一个 TTL。
func TestLegacyTokenWithoutJTIGrace(t *testing.T) {
	svc := newTestAuthService(t)
	ctx := context.Background()
	if _, err := svc.EnsureAdmin(ctx); err != nil {
		t.Fatalf("ensure admin: %v", err)
	}
	admin, err := svc.users.GetByUsername(ctx, "admin")
	if err != nil {
		t.Fatalf("load admin: %v", err)
	}

	// 手工签发无 jti 的存量形态令牌。
	now := time.Now()
	legacy := claims{
		RegisteredClaims: jwt.RegisteredClaims{
			Issuer:    tokenIssuer,
			Subject:   "1",
			IssuedAt:  jwt.NewNumericDate(now),
			ExpiresAt: jwt.NewNumericDate(now.Add(time.Hour)),
		},
		Username: admin.Username,
		Super:    admin.IsSuperAdmin,
	}
	legacyToken, err := jwt.NewWithClaims(jwt.SigningMethodHS256, legacy).SignedString(svc.secret)
	if err != nil {
		t.Fatalf("sign legacy token: %v", err)
	}

	assertAuthenticated(t, svc, legacyToken, "legacy token grace")
	if user, meta, err := svc.AuthenticateWithMeta(ctx, legacyToken); err != nil || meta.JTI != "" {
		t.Fatalf("legacy meta = %+v err = %v, want empty jti", meta, err)
	} else if user.ID != admin.ID {
		t.Fatalf("legacy user = %d, want %d", user.ID, admin.ID)
	}

	// 批量吊销对无 jti 存量令牌不可达（宽限语义），新签发令牌正常吊销。
	newToken := mustLogin(t, svc, "admin", "admin-test-pass")
	if n := svc.revokeAllForUser(ctx, admin.ID); n < 1 {
		t.Fatalf("revokeAllForUser = %d, want >= 1", n)
	}
	assertUnauthorized(t, svc, newToken, "new token after mass revoke")
	assertAuthenticated(t, svc, legacyToken, "legacy token survives mass revoke (documented grace)")
}

// TestChangePasswordRevokesAllTokens 改密联动吊销该用户名下全部令牌
// （判据 4）：改密后旧令牌立即 401，新密码可重新登录。
func TestChangePasswordRevokesAllTokens(t *testing.T) {
	svc := newTestAuthService(t)
	ctx := context.Background()
	if _, err := svc.EnsureAdmin(ctx); err != nil {
		t.Fatalf("ensure admin: %v", err)
	}
	tokenA := mustLogin(t, svc, "admin", "admin-test-pass")
	tokenB := mustLogin(t, svc, "admin", "admin-test-pass")

	admin, err := svc.users.GetByUsername(ctx, "admin")
	if err != nil {
		t.Fatalf("load admin: %v", err)
	}
	if err := svc.ChangePassword(ctx, admin.ID, "admin-test-pass", "rotated-pass-9"); err != nil {
		t.Fatalf("change password: %v", err)
	}
	assertUnauthorized(t, svc, tokenA, "token A after password change")
	assertUnauthorized(t, svc, tokenB, "token B after password change")

	// 新密码登录签发的新令牌有效（只影响改密前的存量）。
	fresh := mustLogin(t, svc, "admin", "rotated-pass-9")
	assertAuthenticated(t, svc, fresh, "fresh token after password change")
}

// TestDisableAndRoleChangeRevokeTokens 禁用与角色变更联动吊销（判据 4）；
// 仅改显示名不触发（无谓踢下线）。
func TestDisableAndRoleChangeRevokeTokens(t *testing.T) {
	svc := newTestAuthService(t)
	ctx := context.Background()
	if _, err := svc.EnsureAdmin(ctx); err != nil {
		t.Fatalf("ensure admin: %v", err)
	}
	admin, err := svc.users.GetByUsername(ctx, "admin")
	if err != nil {
		t.Fatalf("load admin: %v", err)
	}
	aliceView, err := svc.CreateUser(ctx, admin, CreateUserInput{
		Username: "alice", Password: "alice-pass", DisplayName: "Alice",
	})
	if err != nil {
		t.Fatalf("create alice: %v", err)
	}
	aliceToken := mustLogin(t, svc, "alice", "alice-pass")

	// 仅改显示名：令牌保持有效。
	display := "Alice Renamed"
	if _, err := svc.UpdateUser(ctx, admin, aliceView.ID, &display, nil, nil, nil); err != nil {
		t.Fatalf("update display name: %v", err)
	}
	assertAuthenticated(t, svc, aliceToken, "token after display-name-only update")

	// 角色变更：立即吊销（status 未变，纯角色联动）。
	isSuper := true
	if _, err := svc.UpdateUser(ctx, admin, aliceView.ID, nil, nil, &isSuper, nil); err != nil {
		t.Fatalf("grant super admin: %v", err)
	}
	assertUnauthorized(t, svc, aliceToken, "token after role change")

	// 重新登录后禁用：立即吊销。
	aliceToken = mustLogin(t, svc, "alice", "alice-pass")
	disabled := model.UserStatusDisabled
	if _, err := svc.UpdateUser(ctx, admin, aliceView.ID, nil, nil, nil, &disabled); err != nil {
		t.Fatalf("disable alice: %v", err)
	}
	assertUnauthorized(t, svc, aliceToken, "token after disable")

	// 管理员自己的令牌不受影响。
	adminToken := mustLogin(t, svc, "admin", "admin-test-pass")
	assertAuthenticated(t, svc, adminToken, "admin token unaffected")
}

// TestAdminRevokeUserTokens 管理员吊销 API 的服务层语义（判据 2）：
// 超管可吊销任意用户、普通用户仅可吊销自己、越权 403、未知用户 404。
func TestAdminRevokeUserTokens(t *testing.T) {
	svc := newTestAuthService(t)
	ctx := context.Background()
	if _, err := svc.EnsureAdmin(ctx); err != nil {
		t.Fatalf("ensure admin: %v", err)
	}
	admin, err := svc.users.GetByUsername(ctx, "admin")
	if err != nil {
		t.Fatalf("load admin: %v", err)
	}
	aliceView, err := svc.CreateUser(ctx, admin, CreateUserInput{
		Username: "alice", Password: "alice-pass", DisplayName: "Alice",
	})
	if err != nil {
		t.Fatalf("create alice: %v", err)
	}
	adminToken := mustLogin(t, svc, "admin", "admin-test-pass")
	aliceToken := mustLogin(t, svc, "alice", "alice-pass")
	alice, err := svc.users.GetByUsername(ctx, "alice")
	if err != nil {
		t.Fatalf("load alice: %v", err)
	}

	// 越权：alice 吊销 admin → 403。
	if _, err := svc.RevokeUserTokens(ctx, alice, admin.ID); err == nil {
		t.Fatal("non-superadmin must not revoke another user's tokens")
	} else {
		var biz *apperrors.AppError
		if !errors.As(err, &biz) || biz.BizCode != apperrors.CodeForbidden {
			t.Fatalf("err = %v, want forbidden", err)
		}
	}

	// 超管吊销 alice：即时生效，admin 自身令牌不受影响。
	revoked, err := svc.RevokeUserTokens(ctx, admin, aliceView.ID)
	if err != nil || revoked < 1 {
		t.Fatalf("admin revoke = %d, %v; want >= 1", revoked, err)
	}
	assertUnauthorized(t, svc, aliceToken, "alice token after admin revoke")
	assertAuthenticated(t, svc, adminToken, "admin token after revoking alice")

	// 普通用户吊销自己（等价全端登出）：允许。
	aliceToken = mustLogin(t, svc, "alice", "alice-pass")
	revoked, err = svc.RevokeUserTokens(ctx, alice, alice.ID)
	if err != nil || revoked < 1 {
		t.Fatalf("self revoke = %d, %v; want >= 1", revoked, err)
	}
	assertUnauthorized(t, svc, aliceToken, "alice token after self revoke")

	// 未知用户 404。
	if _, err := svc.RevokeUserTokens(ctx, admin, 99999); err == nil {
		t.Fatal("unknown user must 404")
	} else {
		var biz *apperrors.AppError
		if !errors.As(err, &biz) || biz.BizCode != apperrors.CodeNotFound {
			t.Fatalf("err = %v, want not found", err)
		}
	}
}

// TestResetPasswordRevokesTargetTokens 管理员重置密码同样联动吊销目标
// 用户的全部令牌（判据 4）。
func TestResetPasswordRevokesTargetTokens(t *testing.T) {
	svc := newTestAuthService(t)
	ctx := context.Background()
	if _, err := svc.EnsureAdmin(ctx); err != nil {
		t.Fatalf("ensure admin: %v", err)
	}
	admin, err := svc.users.GetByUsername(ctx, "admin")
	if err != nil {
		t.Fatalf("load admin: %v", err)
	}
	aliceView, err := svc.CreateUser(ctx, admin, CreateUserInput{
		Username: "alice", Password: "alice-pass", DisplayName: "Alice",
	})
	if err != nil {
		t.Fatalf("create alice: %v", err)
	}
	aliceToken := mustLogin(t, svc, "alice", "alice-pass")

	if err := svc.ResetPassword(ctx, admin, aliceView.ID, "reset-pass-42"); err != nil {
		t.Fatalf("reset password: %v", err)
	}
	assertUnauthorized(t, svc, aliceToken, "alice token after admin reset")

	// 重置后旧密码失效、新密码可登录。旧密码失败会进入 1 秒递增延迟闸门
	//（issue #71），推进节流时钟跨过它再验证新密码。
	if _, _, err := svc.Login(ctx, "alice", "alice-pass"); err == nil {
		t.Fatal("old password must stop working after reset")
	}
	advanceLockoutClock(svc, 2*time.Second)
	fresh := mustLogin(t, svc, "alice", "reset-pass-42")
	assertAuthenticated(t, svc, fresh, "token after reset login")
}

// TestDeleteUserRevokesTokens 删除用户联动吊销（判据 4）：认证缓存有 30s
// TTL，黑名单让存量 JWT 在缓存刷新前也立即失效。
func TestDeleteUserRevokesTokens(t *testing.T) {
	svc := newTestAuthService(t)
	ctx := context.Background()
	if _, err := svc.EnsureAdmin(ctx); err != nil {
		t.Fatalf("ensure admin: %v", err)
	}
	admin, err := svc.users.GetByUsername(ctx, "admin")
	if err != nil {
		t.Fatalf("load admin: %v", err)
	}
	bobView, err := svc.CreateUser(ctx, admin, CreateUserInput{
		Username: "bob", Password: "bob-pass", DisplayName: "Bob",
	})
	if err != nil {
		t.Fatalf("create bob: %v", err)
	}
	bobToken := mustLogin(t, svc, "bob", "bob-pass")

	if err := svc.DeleteUser(ctx, admin, bobView.ID); err != nil {
		t.Fatalf("delete bob: %v", err)
	}
	assertUnauthorized(t, svc, bobToken, "bob token after delete")
}
