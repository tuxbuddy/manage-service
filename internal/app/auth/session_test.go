package auth

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/tuxbuddy/manage-service/internal/conf"
	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// newTestCookieAuthService 在 newTestAuthService 基础上启用 Cookie 会话并施加
// 自定义参数（空闲/绝对过期按分钟/小时配置，秒级值便于测试窗口）。
func newTestCookieAuthService(t *testing.T, mutate func(c *conf.AuthCookieConfig)) *Service {
	t.Helper()
	newTestAuthService(t)
	old := conf.GlobalConfig
	cookie := conf.AuthCookieConfig{
		Enabled:     true,
		SecureMode:  "auto",
		SameSite:    "lax",
		IdleMinutes: 30,
		MaxHours:    12,
		CSRFEnabled: true,
	}
	if mutate != nil {
		mutate(&cookie)
	}
	conf.GlobalConfig = &conf.Config{Auth: conf.AuthConfig{
		JWTSecret:            "unit-test-secret",
		TokenTTLHours:        1,
		AdminInitialPassword: "admin-test-pass",
		Cookie:               cookie,
	}}
	t.Cleanup(func() { conf.GlobalConfig = old })
	// 配置在 NewService 时固化：改完 conf 后重建实例，保证本用例配置生效。
	return NewService()
}

func TestCreateAndValidateSession(t *testing.T) {
	svc := newTestCookieAuthService(t, nil)
	ctx := context.Background()
	if _, err := svc.EnsureAdmin(ctx); err != nil {
		t.Fatalf("ensure admin: %v", err)
	}

	sess, err := svc.CreateSession(1)
	if err != nil {
		t.Fatalf("create session: %v", err)
	}
	if sess.ID == "" || sess.CSRFToken == "" {
		t.Fatalf("session id/csrf empty: %+v", sess)
	}
	if sess.ID == sess.CSRFToken {
		t.Fatal("session id and csrf token must be distinct")
	}
	// 令牌仅含 URL-safe Base64 字符，避免 Cookie 序列化转义口径不一致。
	for _, tok := range []string{sess.ID, sess.CSRFToken} {
		if strings.ContainsAny(tok, "+/=") {
			t.Fatalf("token %q must be URL-safe base64 (no +/=)", tok)
		}
	}

	got, user, err := svc.ValidateSession(ctx, sess.ID)
	if err != nil {
		t.Fatalf("validate session: %v", err)
	}
	if got.ID != sess.ID || got.UserID != 1 || user.Username != "admin" {
		t.Fatalf("validated = %+v user=%s, want same session/admin", got, user.Username)
	}

	// 未知/空会话 ID 一律 401。
	if _, _, err := svc.ValidateSession(ctx, "bogus-session-id"); err == nil {
		t.Fatal("unknown session id must be rejected")
	}
	if _, _, err := svc.ValidateSession(ctx, ""); err == nil {
		t.Fatal("empty session id must be rejected")
	}
}

func sessionRowExists(t *testing.T, id string) bool {
	t.Helper()
	var n int64
	if err := db.GetDB().Model(&model.UserSession{}).Where("id = ?", id).Count(&n).Error; err != nil {
		t.Fatalf("count session: %v", err)
	}
	return n > 0
}

func setSessionTimes(t *testing.T, id string, createdAt, lastSeen time.Time) {
	t.Helper()
	if err := db.GetDB().Model(&model.UserSession{}).Where("id = ?", id).
		Updates(map[string]any{"created_at": createdAt, "last_seen_at": lastSeen}).Error; err != nil {
		t.Fatalf("set session times: %v", err)
	}
}

func TestSessionIdleAndAbsoluteExpiry(t *testing.T) {
	// 空闲 1 分钟、绝对 1 小时：把 lastSeen/createdAt 拨到过期边界做断言。
	svc := newTestCookieAuthService(t, func(c *conf.AuthCookieConfig) {
		c.IdleMinutes = 1
		c.MaxHours = 1
	})
	ctx := context.Background()
	if _, err := svc.EnsureAdmin(ctx); err != nil {
		t.Fatalf("ensure admin: %v", err)
	}
	sess, err := svc.CreateSession(1)
	if err != nil {
		t.Fatalf("create session: %v", err)
	}

	// 滑动续期：lastSeen 在空闲窗口内持续推进的会话始终有效。
	if !sessionRowExists(t, sess.ID) {
		t.Fatal("session record missing")
	}
	now := time.Now()
	setSessionTimes(t, sess.ID, now, now.Add(-30*time.Second))
	if _, _, err := svc.ValidateSession(ctx, sess.ID); err != nil {
		t.Fatalf("validate with fresh lastSeen: %v", err)
	}

	// 空闲超时：lastSeen 距今超过 idle 即吊销，旧 Cookie 即使被复制也不可用。
	setSessionTimes(t, sess.ID, now, now.Add(-90*time.Second))
	if _, _, err := svc.ValidateSession(ctx, sess.ID); err == nil {
		t.Fatal("idle-expired session must be rejected")
	}
	if sessionRowExists(t, sess.ID) {
		t.Fatal("idle-expired session must be revoked server-side")
	}

	// 绝对过期：createdAt 距今超过 max 即拒绝，即使一直活跃（lastSeen 新鲜）。
	sess2, err := svc.CreateSession(1)
	if err != nil {
		t.Fatalf("create session 2: %v", err)
	}
	setSessionTimes(t, sess2.ID, now.Add(-2*time.Hour), now)
	if _, _, err := svc.ValidateSession(ctx, sess2.ID); err == nil {
		t.Fatal("absolute-expired session must be rejected")
	}
	if sessionRowExists(t, sess2.ID) {
		t.Fatal("absolute-expired session must be revoked server-side")
	}
}

func TestRevokeSession(t *testing.T) {
	svc := newTestCookieAuthService(t, nil)
	ctx := context.Background()
	if _, err := svc.EnsureAdmin(ctx); err != nil {
		t.Fatalf("ensure admin: %v", err)
	}
	sess, err := svc.CreateSession(1)
	if err != nil {
		t.Fatalf("create session: %v", err)
	}
	svc.RevokeSession(sess.ID)
	if _, _, err := svc.ValidateSession(ctx, sess.ID); err == nil {
		t.Fatal("revoked session must be rejected")
	}
	// 幂等：重复吊销/未知 ID 不报错。
	svc.RevokeSession(sess.ID)
	svc.RevokeSession("")
}

func TestSessionUserLifecycle(t *testing.T) {
	svc := newTestCookieAuthService(t, nil)
	ctx := context.Background()
	if _, err := svc.EnsureAdmin(ctx); err != nil {
		t.Fatalf("ensure admin: %v", err)
	}

	// 禁用用户：存量会话立即失效（与 Bearer 语义一致）。
	sess, err := svc.CreateSession(1)
	if err != nil {
		t.Fatalf("create session: %v", err)
	}
	if err := db.GetDB().Table("users").Where("id = ?", 1).Update("status", 2).Error; err != nil {
		t.Fatalf("disable admin: %v", err)
	}
	svc.InvalidateAuthCache(1)
	if _, _, err := svc.ValidateSession(ctx, sess.ID); err == nil {
		t.Fatal("disabled user session must be rejected")
	}
	if sessionRowExists(t, sess.ID) {
		t.Fatal("disabled user session must be revoked")
	}

	// 删除用户：会话一并回收。
	sess2, err := svc.CreateSession(2)
	if err != nil {
		t.Fatalf("create session for missing user: %v", err)
	}
	if _, _, err := svc.ValidateSession(ctx, sess2.ID); err == nil {
		t.Fatal("session for missing user must be rejected")
	}
	if sessionRowExists(t, sess2.ID) {
		t.Fatal("session of deleted user must be revoked")
	}
}

// TestSessionSharedAcrossInstances 多副本语义：副本 A 创建的会话副本 B 可校验，
// 副本 B 吊销后副本 A 立即拒绝（会话记录在共享数据库而非进程内 map）。
func TestSessionSharedAcrossInstances(t *testing.T) {
	svc := newTestCookieAuthService(t, nil)
	if _, err := svc.EnsureAdmin(context.Background()); err != nil {
		t.Fatalf("ensure admin: %v", err)
	}
	ctx := context.Background()
	sess, err := svc.CreateSession(1, SessionMeta{
		Source: SessionSourceOIDC, OIDCIssuer: "https://issuer.example",
		OIDCSub: "123", OIDCSID: "sid-1", TokenJTI: "jti-1",
	})
	if err != nil {
		t.Fatalf("create session: %v", err)
	}
	other := NewService()
	if other == svc {
		t.Fatal("other should be an independent service instance")
	}
	got, _, err := other.ValidateSession(ctx, sess.ID)
	if err != nil {
		t.Fatalf("replica B must validate session created on A: %v", err)
	}
	if got.Source != SessionSourceOIDC || got.OIDCIssuer != "https://issuer.example" ||
		got.OIDCSub != "123" || got.OIDCSID != "sid-1" || got.TokenJTI != "jti-1" {
		t.Fatalf("session meta not persisted: %+v", got)
	}
	// 副本 B 吊销 → 副本 A 立即拒绝。
	other.RevokeSession(sess.ID)
	if _, _, err := svc.ValidateSession(ctx, sess.ID); err == nil {
		t.Fatal("revocation on replica B must be visible on A")
	}
}

// TestRevokeSessionsByOIDCSID 按 sid 精确吊销 OIDC 会话：同用户其他 OIDC 会话
// 与本地口令会话不受影响；issuer 不同则不错杀。
func TestRevokeSessionsByOIDCSID(t *testing.T) {
	svc := newTestCookieAuthService(t, nil)
	if _, err := svc.EnsureAdmin(context.Background()); err != nil {
		t.Fatalf("ensure admin: %v", err)
	}
	ctx := context.Background()
	local, err := svc.CreateSession(1)
	if err != nil {
		t.Fatalf("local session: %v", err)
	}
	oidcA, err := svc.CreateSession(1, SessionMeta{
		Source: SessionSourceOIDC, OIDCIssuer: "iss-1", OIDCSub: "123", OIDCSID: "sid-a",
	})
	if err != nil {
		t.Fatalf("oidc session A: %v", err)
	}
	oidcB, err := svc.CreateSession(1, SessionMeta{
		Source: SessionSourceOIDC, OIDCIssuer: "iss-1", OIDCSub: "123", OIDCSID: "sid-b",
	})
	if err != nil {
		t.Fatalf("oidc session B: %v", err)
	}
	if n := svc.RevokeSessionsByOIDCSID(ctx, "other-issuer", "sid-a"); n != 0 {
		t.Fatalf("issuer mismatch revoked %d sessions, want 0", n)
	}
	if n := svc.RevokeSessionsByOIDCSID(ctx, "iss-1", "sid-a"); n != 1 {
		t.Fatalf("revoke by sid = %d, want 1", n)
	}
	if sessionRowExists(t, oidcA.ID) {
		t.Fatal("target OIDC session must be revoked")
	}
	if _, _, err := svc.ValidateSession(ctx, oidcB.ID); err != nil {
		t.Fatalf("other OIDC session must survive: %v", err)
	}
	if _, _, err := svc.ValidateSession(ctx, local.ID); err != nil {
		t.Fatalf("local password session must survive: %v", err)
	}
}

func TestCSRFTokenValid(t *testing.T) {
	svc := newTestCookieAuthService(t, nil)
	sess := &Session{ID: "sid", CSRFToken: "csrf-secret"}
	if !svc.CSRFTokenValid(sess, "csrf-secret", "csrf-secret") {
		t.Fatal("matching header+cookie+stored must pass")
	}
	cases := []struct{ header, cookie string }{
		{"", ""},            // 双提交两个输入缺一不可
		{"csrf-secret", ""}, // 只带头没有 Cookie
		{"", "csrf-secret"}, // 只有 Cookie（跨站自动携带的典型形态）
		{"wrong", "csrf-secret"},
		{"csrf-secret", "wrong"},
		{"wrong", "wrong"}, // 双提交一致但与会话存储不符（吊销后的旧令牌）
	}
	for _, tc := range cases {
		if svc.CSRFTokenValid(sess, tc.header, tc.cookie) {
			t.Fatalf("csrf check must reject header=%q cookie=%q", tc.header, tc.cookie)
		}
	}
	if svc.CSRFTokenValid(nil, "csrf-secret", "csrf-secret") {
		t.Fatal("nil session must be rejected")
	}
}

func TestExemptFromCSRFAndDefaults(t *testing.T) {
	// 未配置豁免清单时回落缺省：仅登录路径。
	svc := newTestCookieAuthService(t, nil)
	if !svc.ExemptFromCSRF("/api/v1/auth/login") {
		t.Fatal("login path must be CSRF-exempt by default")
	}
	if svc.ExemptFromCSRF("/api/v1/users") {
		t.Fatal("non-exempt path must not be exempt")
	}

	// CSRF 校验开关与非法值回落。
	if !svc.CSRFEnabled() {
		t.Fatal("csrf enabled by default")
	}
	svc2 := newTestCookieAuthService(t, func(c *conf.AuthCookieConfig) {
		c.SecureMode = "bogus"
		c.SameSite = "bogus"
		c.CSRFEnabled = false
	})
	if svc2.CSRFEnabled() {
		t.Fatal("csrf toggle must be configurable")
	}
	settings := svc2.CookieSettings()
	if !settings.Enabled || settings.SecureMode != "auto" || settings.SameSite != "lax" {
		t.Fatalf("illegal secure/samesite must fall back to auto/lax: %+v", settings)
	}
	if settings.MaxAgeSec <= 0 {
		t.Fatalf("cookie max-age must follow absolute expiry: %+v", settings)
	}
}

func TestIssueTokenForSessionUser(t *testing.T) {
	svc := newTestCookieAuthService(t, nil)
	ctx := context.Background()
	if _, err := svc.EnsureAdmin(ctx); err != nil {
		t.Fatalf("ensure admin: %v", err)
	}
	user, err := svc.users.GetByID(ctx, 1)
	if err != nil {
		t.Fatalf("load user: %v", err)
	}
	token, _, err := svc.IssueToken(ctx, user)
	if err != nil || token == "" {
		t.Fatalf("issue token: %v", err)
	}
	got, err := svc.Authenticate(ctx, token)
	if err != nil || got.ID != user.ID {
		t.Fatalf("authenticate issued token: %v", err)
	}
}

func TestDisabledCookieSessions(t *testing.T) {
	// 默认关闭（Storage 兼容）：CookieSettings().Enabled=false。
	svc := newTestAuthService(t)
	if svc.CookieSessionsEnabled() {
		t.Fatal("cookie sessions must be disabled by default")
	}
	if svc.CookieSettings().Enabled {
		t.Fatal("cookie settings must report disabled")
	}
}

// TestRevokeAllForUserPathsRevokesSessions issue #70：改密 / 管理员重置 /
// 禁用 / 删除四条路径都经 revokeAllForUser 统一入口——除 Bearer jti 黑名单外
// 还必须整批吊销服务端会话，旧 manage_session 立即 401（此前只有登出与
// OIDC back-channel 联动会话，改密后 12 小时 Cookie 会话不受影响）。
func TestRevokeAllForUserPathsRevokesSessions(t *testing.T) {
	svc := newTestCookieAuthService(t, nil)
	ctx := context.Background()
	if _, err := svc.EnsureAdmin(ctx); err != nil {
		t.Fatalf("ensure admin: %v", err)
	}
	admin, err := svc.users.GetByUsername(ctx, "admin")
	if err != nil {
		t.Fatalf("load admin: %v", err)
	}

	// 新建用户并登录态建一个服务端会话。
	newSessionUser := func(name string) (uint64, string) {
		t.Helper()
		view, err := svc.CreateUser(ctx, admin, CreateUserInput{Username: name, Password: "pass-123"})
		if err != nil {
			t.Fatalf("create %s: %v", name, err)
		}
		sess, err := svc.CreateSession(view.ID)
		if err != nil {
			t.Fatalf("session for %s: %v", name, err)
		}
		if _, _, err := svc.ValidateSession(ctx, sess.ID); err != nil {
			t.Fatalf("session for %s must be valid: %v", name, err)
		}
		return view.ID, sess.ID
	}
	assertSessionDead := func(sid, what string) {
		t.Helper()
		if _, _, err := svc.ValidateSession(ctx, sid); err == nil {
			t.Fatalf("%s: old session must be revoked (issue #70)", what)
		}
	}

	// 本人改密。
	uid, sid := newSessionUser("u1")
	if err := svc.ChangePassword(ctx, uid, "pass-123", "new-pass-1"); err != nil {
		t.Fatalf("change password: %v", err)
	}
	assertSessionDead(sid, "change password")

	// 管理员重置。
	uid, sid = newSessionUser("u2")
	if err := svc.ResetPassword(ctx, admin, uid, "new-pass-2"); err != nil {
		t.Fatalf("reset password: %v", err)
	}
	assertSessionDead(sid, "reset password")

	// 禁用。
	uid, sid = newSessionUser("u3")
	status := model.UserStatusDisabled
	if _, err := svc.UpdateUser(ctx, admin, uid, nil, nil, nil, &status); err != nil {
		t.Fatalf("disable user: %v", err)
	}
	assertSessionDead(sid, "disable user")

	// 删除。
	uid, sid = newSessionUser("u4")
	if err := svc.DeleteUser(ctx, admin, uid); err != nil {
		t.Fatalf("delete user: %v", err)
	}
	assertSessionDead(sid, "delete user")
}

// TestSessionTouchThrottle 滑动续期节流（#100）：窗口内的重复校验不再每个
// 请求写库；负值配置 = 旧行为（每请求续期）。会话吊销不受节流影响——
// 会话行已删时下一次 Get 即 NotFound 拒绝。
func TestSessionTouchThrottle(t *testing.T) {
	ctx := context.Background()
	readLastSeen := func(t *testing.T, svc *Service, sid string) time.Time {
		t.Helper()
		rec, err := svc.sessionRepo.Get(ctx, sid)
		if err != nil {
			t.Fatalf("load session row: %v", err)
		}
		return rec.LastSeenAt
	}
	run := func(t *testing.T, touchIntervalSec int) (first, second time.Time) {
		svc := newTestCookieAuthService(t, func(c *conf.AuthCookieConfig) {
			c.TouchIntervalSec = touchIntervalSec
		})
		if _, err := svc.EnsureAdmin(ctx); err != nil {
			t.Fatalf("ensure admin: %v", err)
		}
		sess, err := svc.CreateSession(1)
		if err != nil {
			t.Fatalf("create session: %v", err)
		}
		if _, _, err := svc.ValidateSession(ctx, sess.ID); err != nil {
			t.Fatalf("first validate: %v", err)
		}
		first = readLastSeen(t, svc, sess.ID)
		time.Sleep(30 * time.Millisecond)
		if _, _, err := svc.ValidateSession(ctx, sess.ID); err != nil {
			t.Fatalf("second validate: %v", err)
		}
		return first, readLastSeen(t, svc, sess.ID)
	}

	// 节流窗口内：第二次校验不写库。
	{
		first, second := run(t, 3600)
		if !second.Equal(first) {
			t.Fatalf("touch throttling expected: last_seen moved %s -> %s within the window", first, second)
		}
	}
	// 旧行为（touch_interval < 0）：每请求续期。
	{
		first, second := run(t, -1)
		if !second.After(first) {
			t.Fatalf("legacy per-request touch expected: last_seen stayed %s", first)
		}
	}
}

// TestSessionJWTCache 会话级 JWT 复用（#100 子项 2）：TTL 内同一枚；ttl=0
// 退化为每请求现签（旧行为）；吊销会话清缓存并拒绝后续请求。
func TestSessionJWTCache(t *testing.T) {
	ctx := context.Background()
	svc := newTestCookieAuthService(t, func(c *conf.AuthCookieConfig) { c.Enabled = true })
	if _, err := svc.EnsureAdmin(ctx); err != nil {
		t.Fatalf("ensure admin: %v", err)
	}
	if _, err := svc.EnsureAdmin(ctx); err != nil {
		t.Fatalf("ensure admin: %v", err)
	}
	sess, err := svc.CreateSession(1)
	if err != nil {
		t.Fatalf("create session: %v", err)
	}
	// 校验一次建立缓存（SessionJWT 由鉴权路径调用）。
	if _, _, err := svc.ValidateSession(ctx, sess.ID); err != nil {
		t.Fatalf("validate: %v", err)
	}
	admin := svc.cacheProbeUser(ctx, t)
	tok1, _ := svc.SessionJWT(sess.ID, admin)
	tok2, _ := svc.SessionJWT(sess.ID, admin)
	if tok1 == "" || tok1 != tok2 {
		t.Fatalf("JWT not reused within TTL: %q vs %q", tok1, tok2)
	}
	// 关闭缓存：每次现签（jti 不同）。
	svc.sessionJWTs.ttl = 0
	tok3, _ := svc.SessionJWT(sess.ID, admin)
	if tok3 == tok1 {
		t.Fatal("ttl=0 must mint a fresh token")
	}
	// 吊销会话：缓存清空，ValidateSession 拒绝。
	svc.RevokeSession(sess.ID)
	if _, _, err := svc.ValidateSession(ctx, sess.ID); err == nil {
		t.Fatal("revoked session must be rejected")
	}
	if svc.sessionJWTs.entries[sess.ID].token != "" {
		t.Fatal("revocation must drop the cached JWT entry")
	}
}

// cacheProbeUser 载入测试管理员行（SessionJWT 需要）。
func (s *Service) cacheProbeUser(ctx context.Context, t *testing.T) *model.User {
	t.Helper()
	row, err := dao.NewUserRepository().GetByUsername(ctx, "admin")
	if err != nil {
		t.Fatalf("load admin: %v", err)
	}
	return row
}
