package auth

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"golang.org/x/crypto/bcrypt"

	"github.com/tuxbuddy/manage-service/internal/conf"
	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// mockOIDCProvider 内存 IdP（httptest）：discovery + JWKS + token 端点，
// 按测试注入的 nonce/PKCE challenge 签发 id_token（RS256）。
type mockOIDCProvider struct {
	srv    *httptest.Server
	key    *rsa.PrivateKey
	issuer string

	mu        sync.Mutex
	nonce     string          // 下一枚 id_token 应带的 nonce
	challenge string          // PKCE challenge（token 端点校验 code_verifier）
	used      map[string]bool // 已换票的 challenge（授权码一次性）
	email     string
	sub       string
	name      string
	extra     map[string]any // 追加 claim
}

const mockClientID = "test-client"

func newMockOIDCProvider(t *testing.T) *mockOIDCProvider {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate rsa key: %v", err)
	}
	m := &mockOIDCProvider{key: key, sub: "sub-1", email: "alice@example.com", name: "Alice", used: map[string]bool{}}
	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"issuer":                                m.issuer,
			"authorization_endpoint":                m.issuer + "/authorize",
			"token_endpoint":                        m.issuer + "/token",
			"jwks_uri":                              m.issuer + "/jwks",
			"response_types_supported":              []string{"code"},
			"subject_types_supported":               []string{"public"},
			"id_token_signing_alg_values_supported": []string{"RS256"},
			"code_challenge_methods_supported":      []string{"S256"},
			"scopes_supported":                      []string{"openid", "profile", "email"},
		})
	})
	mux.HandleFunc("/jwks", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		pub := &m.key.PublicKey
		_ = json.NewEncoder(w).Encode(map[string]any{
			"keys": []map[string]string{{
				"kty": "RSA", "kid": "test-key", "alg": "RS256", "use": "sig",
				"n": base64.RawURLEncoding.EncodeToString(pub.N.Bytes()),
				"e": base64.RawURLEncoding.EncodeToString(big.NewInt(int64(pub.E)).Bytes()),
			}},
		})
	})
	mux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		m.mu.Lock()
		wantNonce, wantChallenge := m.nonce, m.challenge
		claims := map[string]any{
			"iss": m.issuer, "aud": mockClientID, "sub": m.sub,
			"email": m.email, "name": m.name, "nonce": wantNonce,
		}
		for k, v := range m.extra {
			claims[k] = v
		}
		m.mu.Unlock()

		if r.FormValue("grant_type") != "authorization_code" || r.FormValue("code") != "valid-code" {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":"invalid_grant"}`))
			return
		}
		// PKCE：S256(verifier) 必须等于授权请求里的 challenge；同一 challenge
		// 只允许换票一次（模拟真实 IdP 的授权码一次性）。
		sum := sha256.Sum256([]byte(r.FormValue("code_verifier")))
		got := base64.RawURLEncoding.EncodeToString(sum[:])
		m.mu.Lock()
		reused := m.used[got]
		if got == wantChallenge && !reused {
			m.used[got] = true
		}
		m.mu.Unlock()
		if got != wantChallenge || reused {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":"invalid_grant","error_description":"pkce mismatch or code reused"}`))
			return
		}
		now := time.Now()
		claims["iat"] = now.Unix()
		claims["exp"] = now.Add(time.Hour).Unix()
		tok := jwt.NewWithClaims(jwt.SigningMethodRS256, jwt.MapClaims(claims))
		tok.Header["kid"] = "test-key"
		signed, err := tok.SignedString(m.key)
		if err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token": "mock-access", "id_token": signed, "token_type": "Bearer",
		})
	})
	m.srv = httptest.NewServer(mux)
	t.Cleanup(m.srv.Close)
	m.issuer = m.srv.URL
	return m
}

// setFlow 注入本轮授权请求的期望（nonce/PKCE challenge/身份 claim）。
func (m *mockOIDCProvider) setFlow(nonce, challenge, email, sub string, extra map[string]any) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.nonce, m.challenge = nonce, challenge
	if email != "" {
		m.email = email
	}
	if sub != "" {
		m.sub = sub
	}
	m.extra = extra
}

// newOIDCTestService 内存库 + 指向 mock IdP 的 OIDC 配置。
// mutate 可覆盖 OIDC 配置（disabled 等场景传 nil 即默认启用形态）。
func newOIDCTestService(t *testing.T, m *mockOIDCProvider, mutate func(*conf.AuthOIDCConfig)) *Service {
	t.Helper()
	if err := db.Init(&conf.DatabaseConfig{Driver: "sqlite", DBName: ":memory:"}); err != nil {
		t.Fatalf("init db: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.AutoMigrate(); err != nil {
		t.Fatalf("auto migrate: %v", err)
	}
	oidcConf := conf.AuthOIDCConfig{
		Enabled: true, IssuerURL: m.issuer, ClientID: mockClientID, ClientSecret: "sec",
		RedirectURL: "http://localhost/api/v1/auth/oidc/callback",
		EmailClaim:  "email",
	}
	if mutate != nil {
		mutate(&oidcConf)
	}
	old := conf.GlobalConfig
	conf.GlobalConfig = &conf.Config{Auth: conf.AuthConfig{
		JWTSecret: "oidc-test-secret", TokenTTLHours: 1, AdminInitialPassword: "oidc-pass",
		OIDC: oidcConf,
	}}
	t.Cleanup(func() { conf.GlobalConfig = old })
	return NewService()
}

// startOIDCFlow 走 login：解析授权 URL 取 state/nonce/challenge 并注入 mock，
// 返回 query state 与待写入浏览器的 state Cookie 密文。
func startOIDCFlow(t *testing.T, s *Service, m *mockOIDCProvider, extra map[string]any) (state, sealedState string) {
	t.Helper()
	authURL, sealed, err := s.OIDCAuthorizeURL(context.Background())
	if err != nil {
		t.Fatalf("authorize url: %v", err)
	}
	parsed, err := url.Parse(authURL)
	if err != nil {
		t.Fatalf("parse auth url: %v", err)
	}
	q := parsed.Query()
	if q.Get("code_challenge_method") != "S256" || q.Get("code_challenge") == "" {
		t.Fatalf("授权请求缺 PKCE 参数: %s", authURL)
	}
	if sealed == "" {
		t.Fatal("login 应产出 state Cookie 密文")
	}
	m.setFlow(q.Get("nonce"), q.Get("code_challenge"), "", "", extra)
	return q.Get("state"), sealed
}

// TestOIDCDisabledByDefault 判据「disabled-by-default」：未配置 OIDC 时
// 登录面零变化（开关关闭、各入口全部拒绝）。
func TestOIDCDisabledByDefault(t *testing.T) {
	m := newMockOIDCProvider(t)
	s := newOIDCTestService(t, m, func(c *conf.AuthOIDCConfig) {
		c.Enabled = false
	})
	if s.OIDCEnabled() {
		t.Fatal("缺省应关闭")
	}
	if _, _, err := s.OIDCAuthorizeURL(context.Background()); err == nil {
		t.Fatal("关闭时 login 应报错")
	}
	if _, _, _, err := s.OIDCCallback(context.Background(), "code", "state", "sealed"); err == nil {
		t.Fatal("关闭时 callback 应报错")
	}
	if err := s.OIDCBackChannelLogout(context.Background(), "token"); err == nil {
		t.Fatal("关闭时 back-channel 应报错")
	}
	// 本地口令登录不受影响（回落，判据 2）。
	if _, err := s.EnsureAdmin(context.Background()); err != nil {
		t.Fatalf("ensure admin: %v", err)
	}
	if _, _, err := s.Login(context.Background(), "admin", "oidc-pass"); err != nil {
		t.Fatalf("本地登录应始终可用: %v", err)
	}
}

// TestOIDCLoginFlow 授权 URL 形态 + callback 全链路：验签/nonce/PKCE、
// JIT 建户、JWT 签发（Src=oidc、jti 入吊销索引）。
func TestOIDCLoginFlow(t *testing.T) {
	m := newMockOIDCProvider(t)
	s := newOIDCTestService(t, m, nil)
	ctx := context.Background()

	state, sealed := startOIDCFlow(t, s, m, nil)
	view, token, meta, err := s.OIDCCallback(ctx, "valid-code", state, sealed)
	if err != nil {
		t.Fatalf("callback: %v", err)
	}
	if view.Username != "alice@example.com" {
		t.Fatalf("JIT 用户名 = %q, want email", view.Username)
	}
	if meta.Src != TokenSourceOIDC || meta.JTI == "" {
		t.Fatalf("meta = %+v, want src=oidc 且带 jti", meta)
	}
	// 签发的 JWT 可正常认证。
	user, gotMeta, err := s.AuthenticateWithMeta(ctx, token)
	if err != nil {
		t.Fatalf("authenticate: %v", err)
	}
	if user.Username != view.Username || gotMeta.JTI != meta.JTI {
		t.Fatalf("认证用户/meta 不一致: %s %+v", user.Username, gotMeta)
	}
	// jti 入了吊销索引：RevokeToken 后立即失效（与口令登录同一机制）。
	if err := s.RevokeToken(ctx, token); err != nil {
		t.Fatalf("revoke: %v", err)
	}
	if _, _, err := s.AuthenticateWithMeta(ctx, token); err == nil {
		t.Fatal("吊销后令牌应立即 401")
	}
	// OIDCSub 已绑定（登出联动靠它定位用户）。
	u, err := dao.NewUserRepository().GetByOIDCSub(ctx, m.sub)
	if err != nil || u.Username != view.Username {
		t.Fatalf("oidc_sub 绑定失败: %v", err)
	}
}

// TestOIDCNoEmailLinkByDefault 默认禁止 email 自动绑定：同名邮箱的本地账号
// 不被接管，OIDC 首次登录单独 JIT 建普通用户；本地口令回落仍可用。
func TestOIDCNoEmailLinkByDefault(t *testing.T) {
	m := newMockOIDCProvider(t)
	s := newOIDCTestService(t, m, nil)
	ctx := context.Background()
	if _, err := s.EnsureAdmin(ctx); err != nil {
		t.Fatalf("ensure admin: %v", err)
	}
	repo := dao.NewUserRepository()
	local := &model.User{
		Username: "bob", PasswordHash: mustBcrypt(t, "bob-pass"),
		Email: "bob@example.com", DisplayName: "Bob",
		Status: model.UserStatusActive, CreatedAt: time.Now(),
	}
	if err := repo.Create(ctx, local); err != nil {
		t.Fatalf("create local: %v", err)
	}

	state, sealed := startOIDCFlow(t, s, m, nil)
	m.setFlow(m.nonce, m.challenge, "bob@example.com", "sub-bob", nil)
	view, _, _, err := s.OIDCCallback(ctx, "valid-code", state, sealed)
	if err != nil {
		t.Fatalf("callback: %v", err)
	}
	if view.ID == local.ID {
		t.Fatal("默认禁止 email 自动绑定：不应命中本地账号")
	}
	if view.IsSuperAdmin {
		t.Fatal("JIT 用户不应是超管")
	}
	got, err := repo.GetByUsername(ctx, "bob")
	if err != nil {
		t.Fatalf("load local: %v", err)
	}
	if got.OIDCSub != "" {
		t.Fatalf("本地账号不应被绑定 oidc_sub: %q", got.OIDCSub)
	}
	bound, err := repo.GetByOIDCSub(ctx, "sub-bob")
	if err != nil || bound.ID != view.ID {
		t.Fatalf("JIT 用户应绑定 sub-bob: %v (id=%d want=%d)", err, view.ID, local.ID)
	}
	// 本地口令登录回落仍可用。
	if _, _, err := s.Login(ctx, "bob", "bob-pass"); err != nil {
		t.Fatalf("本地口令登录应可用: %v", err)
	}
}

// TestOIDCLinkByEmailOptInAndGuards 显式开启 AUTH_OIDC_LINK_BY_EMAIL 时：
// 普通账号可绑定；超管、已绑其他 sub、禁用账号一律拒绝。
func TestOIDCLinkByEmailOptInAndGuards(t *testing.T) {
	m := newMockOIDCProvider(t)
	s := newOIDCTestService(t, m, func(c *conf.AuthOIDCConfig) {
		c.LinkByEmail = true
	})
	ctx := context.Background()
	if _, err := s.EnsureAdmin(ctx); err != nil {
		t.Fatalf("ensure admin: %v", err)
	}
	repo := dao.NewUserRepository()
	local := &model.User{
		Username: "bob", PasswordHash: mustBcrypt(t, "bob-pass"),
		Email: "bob@example.com", DisplayName: "Bob",
		Status: model.UserStatusActive, CreatedAt: time.Now(),
	}
	if err := repo.Create(ctx, local); err != nil {
		t.Fatalf("create local: %v", err)
	}
	state, sealed := startOIDCFlow(t, s, m, nil)
	m.setFlow(m.nonce, m.challenge, "bob@example.com", "sub-bob", nil)
	view, _, _, err := s.OIDCCallback(ctx, "valid-code", state, sealed)
	if err != nil {
		t.Fatalf("callback: %v", err)
	}
	if view.ID != local.ID {
		t.Fatalf("开启 link_by_email 应绑定本地账号: got %d want %d", view.ID, local.ID)
	}
	bound, err := repo.GetByOIDCSub(ctx, "sub-bob")
	if err != nil || bound.ID != local.ID {
		t.Fatalf("sub 绑定失败: %v", err)
	}

	// 已绑定其他 sub 的同邮箱账号 → 拒绝（防身份劫持）。
	state, sealed = startOIDCFlow(t, s, m, nil)
	m.setFlow(m.nonce, m.challenge, "bob@example.com", "sub-other", nil)
	if _, _, _, err := s.OIDCCallback(ctx, "valid-code", state, sealed); err == nil {
		t.Fatal("已绑定其他 sub 的账号不应被重新绑定")
	}

	// 超管账号即使 email 相同也不允许绑定。
	admin, err := repo.GetByUsername(ctx, "admin")
	if err != nil {
		t.Fatalf("load admin: %v", err)
	}
	if err := repo.Update(ctx, admin.ID, map[string]any{"email": "admin@example.com"}); err != nil {
		t.Fatalf("update admin email: %v", err)
	}
	state, sealed = startOIDCFlow(t, s, m, nil)
	m.setFlow(m.nonce, m.challenge, "admin@example.com", "sub-admin", nil)
	if _, _, _, err := s.OIDCCallback(ctx, "valid-code", state, sealed); err == nil {
		t.Fatal("超管账号不应被 email 自动绑定")
	}
	admin, err = repo.GetByUsername(ctx, "admin")
	if err != nil || admin.OIDCSub != "" {
		t.Fatalf("超管 oidc_sub 应保持为空: %+v err=%v", admin, err)
	}

	// 禁用账号拒绝（不绑定、不激活）。
	disabled := &model.User{
		Username: "off", PasswordHash: mustBcrypt(t, "off-pass"),
		Email: "off@example.com", DisplayName: "Off",
		Status: model.UserStatusDisabled, CreatedAt: time.Now(),
	}
	if err := repo.Create(ctx, disabled); err != nil {
		t.Fatalf("create disabled: %v", err)
	}
	// gorm default:1 会把零值 Status 落成 active，显式更新为禁用态。
	if err := repo.Update(ctx, disabled.ID, map[string]any{"status": model.UserStatusDisabled}); err != nil {
		t.Fatalf("disable user: %v", err)
	}
	state, sealed = startOIDCFlow(t, s, m, nil)
	m.setFlow(m.nonce, m.challenge, "off@example.com", "sub-off", nil)
	if _, _, _, err := s.OIDCCallback(ctx, "valid-code", state, sealed); err == nil {
		t.Fatal("禁用账号应拒绝")
	}
}

// TestOIDCClaimsDoNotElevate zeus 不发角色/groups claim：任何 claim 都不应
// 把 OIDC 用户提升为超管。
func TestOIDCClaimsDoNotElevate(t *testing.T) {
	m := newMockOIDCProvider(t)
	s := newOIDCTestService(t, m, nil)
	ctx := context.Background()

	state, sealed := startOIDCFlow(t, s, m, map[string]any{
		"groups": []any{"admins", "users"}, "role": "admin", "is_admin": true,
	})
	view, _, _, err := s.OIDCCallback(ctx, "valid-code", state, sealed)
	if err != nil {
		t.Fatalf("callback: %v", err)
	}
	if view.IsSuperAdmin {
		t.Fatal("任何 claim 都不应将 OIDC 用户提升为超管")
	}
	state, sealed = startOIDCFlow(t, s, m, nil)
	view2, _, _, err := s.OIDCCallback(ctx, "valid-code", state, sealed)
	if err != nil {
		t.Fatalf("callback #2: %v", err)
	}
	if view2.ID != view.ID || view2.IsSuperAdmin {
		t.Fatalf("复登应保持普通成员: id %d→%d super %v", view.ID, view2.ID, view2.IsSuperAdmin)
	}
}

// TestOIDCJITTruncatesLongClaims：长邮箱/长展示名不得超出 users 表列宽（64/128），
// 且同邮箱重复 JIT 仍能稳定生成带后缀的合法用户名。
func TestOIDCJITTruncatesLongClaims(t *testing.T) {
	m := newMockOIDCProvider(t)
	s := newOIDCTestService(t, m, nil)
	longEmail := strings.Repeat("a", 60) + "@" + strings.Repeat("b", 20) + ".example.com"
	longName := strings.Repeat("名", 200)
	state, sealed := startOIDCFlow(t, s, m, map[string]any{"email": longEmail, "name": longName})
	view, _, _, err := s.OIDCCallback(context.Background(), "valid-code", state, sealed)
	if err != nil {
		t.Fatalf("callback long claims: %v", err)
	}
	if n := len([]rune(view.Username)); n > 64 {
		t.Fatalf("JIT username runes = %d, want <=64", n)
	}
	if n := len([]rune(view.DisplayName)); n > 128 {
		t.Fatalf("display name runes = %d, want <=128", n)
	}
	user, err := s.users.GetByID(context.Background(), view.ID)
	if err != nil {
		t.Fatalf("load user: %v", err)
	}
	if n := len([]rune(user.DisplayName)); n > 128 {
		t.Fatalf("display name runes = %d, want <=128", n)
	}
	if n := len(user.Email); n > 255 {
		t.Fatalf("email bytes = %d, want <=255", n)
	}
}

// TestOIDCStateCookieAndReplay state Cookie 密文校验：缺失/伪造/篡改/state
// 不匹配/过期/重放/nonce 不匹配/PKCE 不匹配一律拒绝。
func TestOIDCStateCookieAndReplay(t *testing.T) {
	m := newMockOIDCProvider(t)
	s := newOIDCTestService(t, m, nil)
	ctx := context.Background()

	state, sealed := startOIDCFlow(t, s, m, nil)
	if _, _, _, err := s.OIDCCallback(ctx, "valid-code", state, ""); err == nil {
		t.Fatal("缺 state Cookie 应拒绝")
	}
	if _, _, _, err := s.OIDCCallback(ctx, "valid-code", "forged-state", "forged-cookie"); err == nil {
		t.Fatal("伪造 state/Cookie 应拒绝")
	}
	if _, _, _, err := s.OIDCCallback(ctx, "valid-code", state, strings.Repeat("A", 5000)); err == nil {
		t.Fatal("超大 state Cookie 应拒绝")
	}
	// 篡改密文（翻一个字符）必须认证失败。
	tampered := []byte(sealed)
	if tampered[5] == 'A' {
		tampered[5] = 'B'
	} else {
		tampered[5] = 'A'
	}
	if _, _, _, err := s.OIDCCallback(ctx, "valid-code", state, string(tampered)); err == nil {
		t.Fatal("篡改 state Cookie 应拒绝")
	}
	if _, _, _, err := s.OIDCCallback(ctx, "valid-code", "other-state", sealed); err == nil {
		t.Fatal("query state 与 Cookie 不一致应拒绝")
	}
	expired, err := s.sealOIDCState(oidcState{
		State: state, Nonce: "n", Verifier: "v",
		CreatedAt: time.Now().Add(-oidcStateTTL - time.Second),
	})
	if err != nil {
		t.Fatalf("seal expired: %v", err)
	}
	if _, _, _, err := s.OIDCCallback(ctx, "valid-code", state, expired); err == nil {
		t.Fatal("过期 state Cookie 应拒绝")
	}

	// 正常一次 → 成功；同 state+Cookie 重放 → 拒绝（Cookie 清除 + 授权码一次性）。
	if _, _, _, err := s.OIDCCallback(ctx, "valid-code", state, sealed); err != nil {
		t.Fatalf("首次 callback: %v", err)
	}
	if _, _, _, err := s.OIDCCallback(ctx, "valid-code", state, sealed); err == nil {
		t.Fatal("state 重放应拒绝")
	}

	// nonce 不匹配（mock 签发的 id_token 带错 nonce）→ 拒绝。
	state, sealed = startOIDCFlow(t, s, m, nil)
	m.setFlow("wrong-nonce", m.challenge, "", "", nil)
	if _, _, _, err := s.OIDCCallback(ctx, "valid-code", state, sealed); err == nil {
		t.Fatal("nonce 不匹配应拒绝")
	}

	// PKCE 不匹配（mock 期望的 challenge 与真实不符）→ 换 token 失败。
	state, sealed = startOIDCFlow(t, s, m, nil)
	m.setFlow(m.nonce, "mismatched-challenge", "", "", nil)
	if _, _, _, err := s.OIDCCallback(ctx, "valid-code", state, sealed); err == nil {
		t.Fatal("PKCE 校验失败应拒绝")
	}
}

// TestOIDCMultiReplicaStateCookie 多副本：副本 A 发起的 state Cookie 可在
// 共享同一 AUTH_JWT_SECRET 的副本 B 完成回调；密钥不同的副本拒绝旧 Cookie。
func TestOIDCMultiReplicaStateCookie(t *testing.T) {
	m := newMockOIDCProvider(t)
	s := newOIDCTestService(t, m, nil)
	ctx := context.Background()

	s2 := NewService()
	if s2 == s {
		t.Fatal("s2 应为独立实例")
	}
	state, sealed := startOIDCFlow(t, s, m, nil)
	if _, _, _, err := s2.OIDCCallback(ctx, "valid-code", state, sealed); err != nil {
		t.Fatalf("副本 A 发起的 state Cookie 应能在副本 B 完成回调: %v", err)
	}

	// JWT 密钥轮换后的副本应拒绝旧密钥封装的 state Cookie。
	conf.GlobalConfig.Auth.JWTSecret = "rotated-secret"
	s3 := NewService()
	state, sealed = startOIDCFlow(t, s, m, nil)
	if _, _, _, err := s3.OIDCCallback(ctx, "valid-code", state, sealed); err == nil {
		t.Fatal("密钥不一致的副本应拒绝 state Cookie")
	}
}

// TestOIDCRejectsDevSecret 使用公开开发缺省密钥时 OIDC 必须停用
// （state Cookie 密钥可由公开常量派生 ⇒ 可伪造）。
func TestOIDCRejectsDevSecret(t *testing.T) {
	m := newMockOIDCProvider(t)
	_ = newOIDCTestService(t, m, nil)
	conf.GlobalConfig.Auth.JWTSecret = ""
	s := NewService()
	if s.OIDCEnabled() {
		t.Fatal("使用开发缺省密钥时 OIDC 应停用")
	}
	if _, _, err := s.OIDCAuthorizeURL(context.Background()); err == nil {
		t.Fatal("dev 密钥形态下 login 应报错")
	}
	// 显式配置为公开开发密钥常量同样必须视为 dev 密钥并停用 OIDC。
	conf.GlobalConfig.Auth.JWTSecret = DevJWTSecret
	sExplicit := NewService()
	if sExplicit.OIDCEnabled() {
		t.Fatal("显式配置公开开发密钥常量时 OIDC 也必须停用")
	}
	if !sExplicit.UsingDevSecret() {
		t.Fatal("显式配置公开开发密钥常量时 UsingDevSecret 应为 true")
	}
}

// TestOIDCBackChannelLogout 判据 3 登出联动：IdP logout token 验签 +
// events 声明 → 该用户全部 JWT 与服务端会话同步失效。
func TestOIDCBackChannelLogout(t *testing.T) {
	m := newMockOIDCProvider(t)
	s := newOIDCTestService(t, m, nil)
	ctx := context.Background()

	state, sealed := startOIDCFlow(t, s, m, nil)
	view, token, _, err := s.OIDCCallback(ctx, "valid-code", state, sealed)
	if err != nil {
		t.Fatalf("callback: %v", err)
	}
	// 造一个服务端会话（cookie 模式登录形态）。
	sess, err := s.CreateSession(view.ID)
	if err != nil {
		t.Fatalf("create session: %v", err)
	}
	if _, _, err := s.ValidateSession(ctx, sess.ID); err != nil {
		t.Fatalf("会话应有效: %v", err)
	}

	// 平台侧登出：签发 back-channel logout token（RS256 + events 声明）。
	logoutToken := signLogoutToken(t, m, m.sub)
	if err := s.OIDCBackChannelLogout(ctx, logoutToken); err != nil {
		t.Fatalf("back-channel logout: %v", err)
	}
	if _, _, err := s.AuthenticateWithMeta(ctx, token); err == nil {
		t.Fatal("登出联动后 JWT 应失效")
	}
	if _, _, err := s.ValidateSession(ctx, sess.ID); err == nil {
		t.Fatal("登出联动后服务端会话应失效")
	}

	// 非法 / 缺 events 的 token 拒绝；未知 sub 幂等成功。
	if err := s.OIDCBackChannelLogout(ctx, "garbage"); err == nil {
		t.Fatal("垃圾 token 应拒绝")
	}
	noEvents := signClaims(t, m, map[string]any{
		"iss": m.issuer, "aud": mockClientID, "sub": "nobody",
		"iat": time.Now().Unix(), "exp": time.Now().Add(time.Minute).Unix(),
	})
	if err := s.OIDCBackChannelLogout(ctx, noEvents); err == nil {
		t.Fatal("缺 back-channel-logout events 应拒绝")
	}
	unknownSub := signLogoutToken(t, m, "unknown-sub")
	if err := s.OIDCBackChannelLogout(ctx, unknownSub); err != nil {
		t.Fatalf("未知 sub 应幂等成功: %v", err)
	}
}

// signClaims 用 mock 的 JWKS 私钥签任意 claims（RS256 + kid）。
func signClaims(t *testing.T, m *mockOIDCProvider, claims map[string]any) string {
	t.Helper()
	tok := jwt.NewWithClaims(jwt.SigningMethodRS256, jwt.MapClaims(claims))
	tok.Header["kid"] = "test-key"
	signed, err := tok.SignedString(m.key)
	if err != nil {
		t.Fatalf("sign: %v", err)
	}
	return signed
}

// signLogoutToken 签发合规的 back-channel logout token。
func signLogoutToken(t *testing.T, m *mockOIDCProvider, sub string) string {
	t.Helper()
	return signClaims(t, m, map[string]any{
		"iss": m.issuer, "aud": []string{mockClientID}, "sub": sub,
		"iat": time.Now().Unix(), "exp": time.Now().Add(time.Minute).Unix(),
		"events": map[string]any{backChannelLogoutEvent: map[string]any{}},
	})
}

// mustBcrypt 生成口令哈希（测试内失败即 fatal）。
func mustBcrypt(t *testing.T, password string) string {
	t.Helper()
	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	if err != nil {
		t.Fatalf("bcrypt: %v", err)
	}
	return string(hash)
}
