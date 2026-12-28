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
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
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

	mu            sync.Mutex
	nonce         string          // 下一枚 id_token 应带的 nonce
	challenge     string          // PKCE challenge（token 端点校验 code_verifier）
	wantRedirect  string          // 非空时校验 token 交换表单的 redirect_uri
	used          map[string]bool // 已换票的 challenge（授权码一次性）
	email         string
	sub           string
	name          string
	extra         map[string]any // 追加 claim
	userinfoSub   string         // 非空时 userinfo 返回该 sub（校验不一致路径）
	mutateDoc     func(map[string]any)
	discoveryHits atomic.Int32
	discoveryGate chan struct{}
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
		m.discoveryHits.Add(1)
		if gate := m.discoveryGate; gate != nil {
			<-gate
		}
		w.Header().Set("Content-Type", "application/json")
		doc := map[string]any{
			"issuer":                                m.issuer,
			"authorization_endpoint":                m.issuer + "/authorize",
			"token_endpoint":                        m.issuer + "/token",
			"userinfo_endpoint":                     m.issuer + "/userinfo",
			"jwks_uri":                              m.issuer + "/jwks",
			"end_session_endpoint":                  m.issuer + "/endsession",
			"revocation_endpoint":                   m.issuer + "/revoke",
			"introspection_endpoint":                m.issuer + "/introspect",
			"response_types_supported":              []string{"code"},
			"subject_types_supported":               []string{"public"},
			"id_token_signing_alg_values_supported": []string{"RS256"},
			"code_challenge_methods_supported":      []string{"S256"},
			"token_endpoint_auth_methods_supported": []string{"client_secret_basic", "client_secret_post"},
			"scopes_supported":                      []string{"openid", "profile", "email"},
		}
		m.mu.Lock()
		mutate := m.mutateDoc
		m.mu.Unlock()
		if mutate != nil {
			mutate(doc)
		}
		_ = json.NewEncoder(w).Encode(doc)
	})
	mux.HandleFunc("/userinfo", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer mock-access" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		m.mu.Lock()
		sub := m.sub
		if m.userinfoSub != "" {
			sub = m.userinfoSub
		}
		m.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"sub": sub})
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
		wantNonce, wantChallenge, wantRedirect := m.nonce, m.challenge, m.wantRedirect
		claims := map[string]any{
			"iss": m.issuer, "aud": mockClientID, "sub": m.sub,
			"email": m.email, "name": m.name, "nonce": wantNonce,
		}
		for k, v := range m.extra {
			claims[k] = v
		}
		if _, ok := claims["sid"]; !ok {
			claims["sid"] = "sid-test"
		}
		m.mu.Unlock()

		if r.FormValue("grant_type") != "authorization_code" || r.FormValue("code") != "valid-code" {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":"invalid_grant"}`))
			return
		}
		if wantRedirect != "" && r.FormValue("redirect_uri") != wantRedirect {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":"invalid_grant","error_description":"redirect_uri mismatch"}`))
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
			"access_token": "mock-access", "id_token": signed, "token_type": "Bearer", "expires_in": 3600,
		})
	})
	m.srv = httptest.NewTLSServer(mux)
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

// TestOIDCIssuerTrailingSlashNormalized：issuer 带尾斜杠时登录仍可用，且会话
// 身份、跨应用 issuer 比对与登出票据 AAD 统一使用归一化后的 issuer。
func TestOIDCIssuerTrailingSlashNormalized(t *testing.T) {
	m := newMockOIDCProvider(t)
	s := newOIDCTestService(t, m, func(c *conf.AuthOIDCConfig) {
		c.IssuerURL = m.issuer + "/"
	})
	if !s.OIDCEnabled() {
		t.Fatal("带尾斜杠的 issuer 归一化后应保持启用")
	}
	if s.oidc.IssuerURL != m.issuer {
		t.Fatalf("issuer 未归一化: %q", s.oidc.IssuerURL)
	}
	if !s.MatchesOIDCIssuer(m.issuer) {
		t.Fatal("归一化后的 issuer 应与会话/对端 issuer 匹配")
	}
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
		RedirectURL: "https://app.example.test/api/v1/auth/oidc/callback",
		EmailClaim:  "email",
	}
	if mutate != nil {
		mutate(&oidcConf)
	}
	old := conf.GlobalConfig
	conf.GlobalConfig = &conf.Config{Auth: conf.AuthConfig{
		JWTSecret: "oidc-test-secret", TokenTTLHours: 1, AdminInitialPassword: "oidc-pass",
		Cookie: conf.AuthCookieConfig{Enabled: true, SecureMode: "auto", SameSite: "lax", CSRFEnabled: true},
		OIDC:   oidcConf,
	}}
	t.Cleanup(func() { conf.GlobalConfig = old })
	svc := NewService()
	svc.oidcHTTP = m.srv.Client()
	return svc
}

// startOIDCFlow 走 login：解析授权 URL 取 state/nonce/challenge 并注入 mock，
// 返回 query state 与待写入浏览器的 state Cookie 密文。
func startOIDCFlow(t *testing.T, s *Service, m *mockOIDCProvider, extra map[string]any) (state, sealedState string) {
	t.Helper()
	authURL, sealed, state, err := s.OIDCAuthorizeURL(context.Background())
	if err != nil {
		t.Fatalf("authorize url: %v", err)
	}
	if state == "" {
		t.Fatal("login 应返回 state")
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
	if _, _, _, err := s.OIDCAuthorizeURL(context.Background()); err == nil {
		t.Fatal("关闭时 login 应报错")
	}
	if _, err := s.OIDCCallbackResult(context.Background(), "code", "state", "sealed"); err == nil {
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
	res, err := s.OIDCCallbackResult(ctx, "valid-code", state, sealed)
	var view *View
	var token string
	var meta TokenMeta
	if res != nil {
		view = res.View
		token = res.Token
		meta = res.Meta
	}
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
	// (iss, sub) 身份绑定已落库（登出联动/会话精确吊销靠它定位身份）。
	u, err := dao.NewUserRepository().GetByOIDCIdentity(ctx, m.issuer, m.sub)
	if err != nil || u.Username != view.Username {
		t.Fatalf("oidc identity 绑定失败: %v", err)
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
	res, err := s.OIDCCallbackResult(ctx, "valid-code", state, sealed)
	var view *View
	if res != nil {
		view = res.View
	}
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
	if got.OIDCSub != nil || got.OIDCIssuer != nil {
		t.Fatalf("本地账号不应被绑定 oidc 身份: %+v", got)
	}
	bound, err := repo.GetByOIDCIdentity(ctx, m.issuer, "sub-bob")
	if err != nil || bound.ID != view.ID {
		t.Fatalf("JIT 用户应绑定 (iss, sub-bob): %v (id=%d want=%d)", err, view.ID, local.ID)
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
	res, err := s.OIDCCallbackResult(ctx, "valid-code", state, sealed)
	var view *View
	if res != nil {
		view = res.View
	}
	if err != nil {
		t.Fatalf("callback: %v", err)
	}
	if view.ID != local.ID {
		t.Fatalf("开启 link_by_email 应绑定本地账号: got %d want %d", view.ID, local.ID)
	}
	bound, err := repo.GetByOIDCIdentity(ctx, m.issuer, "sub-bob")
	if err != nil || bound.ID != local.ID {
		t.Fatalf("OIDC 身份绑定失败: %v", err)
	}

	// 已绑定其他 sub 的同邮箱账号 → 拒绝（防身份劫持）。
	state, sealed = startOIDCFlow(t, s, m, nil)
	m.setFlow(m.nonce, m.challenge, "bob@example.com", "sub-other", nil)
	if _, err := s.OIDCCallbackResult(ctx, "valid-code", state, sealed); err == nil {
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
	if _, err := s.OIDCCallbackResult(ctx, "valid-code", state, sealed); err == nil {
		t.Fatal("超管账号不应被 email 自动绑定")
	}
	admin, err = repo.GetByUsername(ctx, "admin")
	if err != nil || admin.OIDCSub != nil || admin.OIDCIssuer != nil {
		t.Fatalf("超管 oidc 绑定应保持为空: %+v err=%v", admin, err)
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
	if _, err := s.OIDCCallbackResult(ctx, "valid-code", state, sealed); err == nil {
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
	res, err := s.OIDCCallbackResult(ctx, "valid-code", state, sealed)
	var view *View
	if res != nil {
		view = res.View
	}
	if err != nil {
		t.Fatalf("callback: %v", err)
	}
	if view.IsSuperAdmin {
		t.Fatal("任何 claim 都不应将 OIDC 用户提升为超管")
	}
	state, sealed = startOIDCFlow(t, s, m, nil)
	res, err = s.OIDCCallbackResult(ctx, "valid-code", state, sealed)
	var view2 *View
	if res != nil {
		view2 = res.View
	}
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
	res, err := s.OIDCCallbackResult(context.Background(), "valid-code", state, sealed)
	var view *View
	if res != nil {
		view = res.View
	}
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
	if _, err := s.OIDCCallbackResult(ctx, "valid-code", state, ""); err == nil {
		t.Fatal("缺 state Cookie 应拒绝")
	}
	if _, err := s.OIDCCallbackResult(ctx, "valid-code", "forged-state", "forged-cookie"); err == nil {
		t.Fatal("伪造 state/Cookie 应拒绝")
	}
	if _, err := s.OIDCCallbackResult(ctx, "valid-code", state, strings.Repeat("A", 5000)); err == nil {
		t.Fatal("超大 state Cookie 应拒绝")
	}
	// 篡改密文（翻一个字符）必须认证失败。
	tampered := []byte(sealed)
	if tampered[5] == 'A' {
		tampered[5] = 'B'
	} else {
		tampered[5] = 'A'
	}
	if _, err := s.OIDCCallbackResult(ctx, "valid-code", state, string(tampered)); err == nil {
		t.Fatal("篡改 state Cookie 应拒绝")
	}
	if _, err := s.OIDCCallbackResult(ctx, "valid-code", "other-state", sealed); err == nil {
		t.Fatal("query state 与 Cookie 不一致应拒绝")
	}
	expired, err := s.sealOIDCState(oidcState{
		State: state, Nonce: "n", Verifier: "v",
		CreatedAt: time.Now().Add(-oidcStateTTL - time.Second),
	})
	if err != nil {
		t.Fatalf("seal expired: %v", err)
	}
	if _, err := s.OIDCCallbackResult(ctx, "valid-code", state, expired); err == nil {
		t.Fatal("过期 state Cookie 应拒绝")
	}

	// 正常一次 → 成功；同 state+Cookie 重放 → 拒绝（Cookie 清除 + 授权码一次性）。
	if _, err := s.OIDCCallbackResult(ctx, "valid-code", state, sealed); err != nil {
		t.Fatalf("首次 callback: %v", err)
	}
	if _, err := s.OIDCCallbackResult(ctx, "valid-code", state, sealed); err == nil {
		t.Fatal("state 重放应拒绝")
	}

	// nonce 不匹配（mock 签发的 id_token 带错 nonce）→ 拒绝。
	state, sealed = startOIDCFlow(t, s, m, nil)
	m.setFlow("wrong-nonce", m.challenge, "", "", nil)
	if _, err := s.OIDCCallbackResult(ctx, "valid-code", state, sealed); err == nil {
		t.Fatal("nonce 不匹配应拒绝")
	}

	// PKCE 不匹配（mock 期望的 challenge 与真实不符）→ 换 token 失败。
	state, sealed = startOIDCFlow(t, s, m, nil)
	m.setFlow(m.nonce, "mismatched-challenge", "", "", nil)
	if _, err := s.OIDCCallbackResult(ctx, "valid-code", state, sealed); err == nil {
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
	s2.oidcHTTP = m.srv.Client()
	if s2 == s {
		t.Fatal("s2 应为独立实例")
	}
	state, sealed := startOIDCFlow(t, s, m, nil)
	if _, err := s2.OIDCCallbackResult(ctx, "valid-code", state, sealed); err != nil {
		t.Fatalf("副本 A 发起的 state Cookie 应能在副本 B 完成回调: %v", err)
	}

	// JWT 密钥轮换后的副本应拒绝旧密钥封装的 state Cookie。
	conf.GlobalConfig.Auth.JWTSecret = "rotated-secret"
	s3 := NewService()
	s3.oidcHTTP = m.srv.Client()
	state, sealed = startOIDCFlow(t, s, m, nil)
	if _, err := s3.OIDCCallbackResult(ctx, "valid-code", state, sealed); err == nil {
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
	if _, _, _, err := s.OIDCAuthorizeURL(context.Background()); err == nil {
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

// TestOIDCIdentityKeyIncludesIssuer 身份主键是 (iss, sub)：不同 issuer 下的
// 同一 sub 不得关联到已有账号（zeus 的 sub 是十进制用户 ID，跨环境会撞号）。
func TestOIDCIdentityKeyIncludesIssuer(t *testing.T) {
	m := newMockOIDCProvider(t)
	s := newOIDCTestService(t, m, nil)
	ctx := context.Background()
	repo := dao.NewUserRepository()
	otherIssuer, otherSub := "https://other-idp.example", m.sub
	existing := &model.User{
		Username: "other-issuer-user", PasswordHash: mustBcrypt(t, "x-pass"),
		Status: model.UserStatusActive, CreatedAt: time.Now(),
		OIDCIssuer: &otherIssuer, OIDCSub: &otherSub,
	}
	if err := repo.Create(ctx, existing); err != nil {
		t.Fatalf("create existing: %v", err)
	}
	state, sealed := startOIDCFlow(t, s, m, nil)
	res, err := s.OIDCCallbackResult(ctx, "valid-code", state, sealed)
	var view *View
	if res != nil {
		view = res.View
	}
	if err != nil {
		t.Fatalf("callback: %v", err)
	}
	if view.ID == existing.ID {
		t.Fatal("不同 issuer 的同一 sub 不应关联到已有账号")
	}
	bound, err := repo.GetByOIDCIdentity(ctx, m.issuer, m.sub)
	if err != nil || bound.ID != view.ID {
		t.Fatalf("新身份应绑定到新账号: %v", err)
	}
	// 原 issuer 的绑定不受影响。
	kept, err := repo.GetByOIDCIdentity(ctx, otherIssuer, otherSub)
	if err != nil || kept.ID != existing.ID {
		t.Fatalf("原 issuer 绑定被破坏: %v", err)
	}
}

// TestOIDCBackChannelLogout 判据 3 登出联动（按 sid 精确吊销）：
// 只吊销 sid 对应的 OIDC 会话及其 JWT，其他设备 OIDC 会话与本地口令会话保留；
// 校验 typ/aud/iat/jti/nonce/events；jti 重放幂等；SDK 要求 logout token 必须带 sid。
func TestOIDCBackChannelLogout(t *testing.T) {
	m := newMockOIDCProvider(t)
	s := newOIDCTestService(t, m, nil)
	ctx := context.Background()

	// 第一次 OIDC 登录（sid-1）→ 会话 + JWT。
	state, sealed := startOIDCFlow(t, s, m, map[string]any{"sid": "sid-1"})
	res, err := s.OIDCCallbackResult(ctx, "valid-code", state, sealed)
	var view *View
	var token string
	var meta TokenMeta
	if res != nil {
		view = res.View
		token = res.Token
		meta = res.Meta
	}
	if err != nil {
		t.Fatalf("callback: %v", err)
	}
	if meta.OIDCIssuer != m.issuer || meta.OIDCSub != m.sub || meta.OIDCSID != "sid-1" {
		t.Fatalf("callback meta 缺 OIDC 身份: %+v", meta)
	}
	oidcSess1, err := s.CreateSession(view.ID, SessionMeta{
		Source: SessionSourceOIDC, OIDCIssuer: meta.OIDCIssuer,
		OIDCSub: meta.OIDCSub, OIDCSID: meta.OIDCSID, TokenJTI: meta.JTI,
	})
	if err != nil {
		t.Fatalf("create session 1: %v", err)
	}
	// 第二次 OIDC 登录（同一用户，sid-2）→ 另一会话 + JWT。
	state2, sealed2 := startOIDCFlow(t, s, m, map[string]any{"sid": "sid-2"})
	res, err = s.OIDCCallbackResult(ctx, "valid-code", state2, sealed2)
	var token2 string
	var meta2 TokenMeta
	if res != nil {
		token2 = res.Token
		meta2 = res.Meta
	}
	if err != nil {
		t.Fatalf("callback 2: %v", err)
	}
	oidcSess2, err := s.CreateSession(view.ID, SessionMeta{
		Source: SessionSourceOIDC, OIDCIssuer: meta2.OIDCIssuer,
		OIDCSub: meta2.OIDCSub, OIDCSID: meta2.OIDCSID, TokenJTI: meta2.JTI,
	})
	if err != nil {
		t.Fatalf("create session 2: %v", err)
	}
	// 同用户的本地口令会话。
	localSess, err := s.CreateSession(view.ID)
	if err != nil {
		t.Fatalf("create local session: %v", err)
	}

	// 平台侧登出 sid-1：仅该设备的 OIDC 会话 + JWT 失效。
	// zeus 一定签发 sid、sub 可能缺失——这里刻意不带 sub 验证 sid 路径独立可用。
	logoutToken := signLogoutTokenFor(t, m, "", "sid-1")
	if err := s.OIDCBackChannelLogout(ctx, logoutToken); err != nil {
		t.Fatalf("back-channel logout: %v", err)
	}
	if _, _, err := s.AuthenticateWithMeta(ctx, token); err == nil {
		t.Fatal("sid-1 的 JWT 应失效")
	}
	if _, _, err := s.ValidateSession(ctx, oidcSess1.ID); err == nil {
		t.Fatal("sid-1 的 OIDC 会话应失效")
	}
	if _, _, err := s.AuthenticateWithMeta(ctx, token2); err != nil {
		t.Fatalf("其他设备 JWT 不应被误吊销: %v", err)
	}
	if _, _, err := s.ValidateSession(ctx, oidcSess2.ID); err != nil {
		t.Fatalf("其他设备 OIDC 会话不应被误吊销: %v", err)
	}
	if _, _, err := s.ValidateSession(ctx, localSess.ID); err != nil {
		t.Fatalf("本地口令会话不应被误吊销: %v", err)
	}

	// 同一 token 重放：幂等成功，无副作用。
	if err := s.OIDCBackChannelLogout(ctx, logoutToken); err != nil {
		t.Fatalf("重放应幂等成功: %v", err)
	}
	if _, _, err := s.ValidateSession(ctx, oidcSess2.ID); err != nil {
		t.Fatalf("重放不应影响其他会话: %v", err)
	}

	// 非法 / 缺字段 token 拒绝。
	if err := s.OIDCBackChannelLogout(ctx, "garbage"); err == nil {
		t.Fatal("垃圾 token 应拒绝")
	}
	now := time.Now()
	validClaims := func() map[string]any {
		return map[string]any{
			"iss": m.issuer, "aud": []string{mockClientID}, "sub": m.sub, "sid": "sid-unknown",
			"iat": now.Unix(), "exp": now.Add(time.Minute).Unix(),
			"jti":    nextTestJTI(),
			"events": map[string]any{backChannelLogoutEvent: map[string]any{}},
		}
	}
	noEvents := validClaims()
	delete(noEvents, "events")
	if err := s.OIDCBackChannelLogout(ctx, signClaimsTyp(t, m, noEvents, "logout+jwt")); err == nil {
		t.Fatal("缺 back-channel-logout events 应拒绝")
	}
	wrongAud := validClaims()
	wrongAud["aud"] = []string{"other-client"}
	if err := s.OIDCBackChannelLogout(ctx, signClaimsTyp(t, m, wrongAud, "logout+jwt")); err == nil {
		t.Fatal("aud 不含本 client 应拒绝")
	}
	withNonce := validClaims()
	withNonce["nonce"] = "n-1"
	if err := s.OIDCBackChannelLogout(ctx, signClaimsTyp(t, m, withNonce, "logout+jwt")); err == nil {
		t.Fatal("含 nonce 的 logout token 应拒绝")
	}
	noJTI := validClaims()
	delete(noJTI, "jti")
	if err := s.OIDCBackChannelLogout(ctx, signClaimsTyp(t, m, noJTI, "logout+jwt")); err == nil {
		t.Fatal("缺 jti 应拒绝")
	}
	if err := s.OIDCBackChannelLogout(ctx, signClaimsTyp(t, m, validClaims(), "JWT")); err == nil {
		t.Fatal("typ != logout+jwt 应拒绝")
	}
	if err := s.OIDCBackChannelLogout(ctx, signClaimsTyp(t, m, validClaims(), "logout+jwt")); err != nil {
		t.Fatalf("未知 sid（含 sub）应幂等成功: %v", err)
	}

	// 缺 sid 的 logout token 由 SDK 拒绝（Zeus 的 back-channel 通知必带 sid）。
	if err := s.OIDCBackChannelLogout(ctx, signLogoutTokenFor(t, m, m.sub, "")); err == nil {
		t.Fatal("缺 sid 的 logout token 应拒绝")
	}
	if _, _, err := s.ValidateSession(ctx, oidcSess2.ID); err != nil {
		t.Fatalf("被拒通知不得吊销现有 OIDC 会话: %v", err)
	}
	if _, _, err := s.ValidateSession(ctx, localSess.ID); err != nil {
		t.Fatalf("被拒通知不得吊销本地口令会话: %v", err)
	}
}

var testLogoutJTISeq int

func nextTestJTI() string {
	testLogoutJTISeq++
	return "jti-" + strconv.Itoa(testLogoutJTISeq)
}

// signClaimsTyp 用 mock 的 JWKS 私钥签任意 claims（RS256 + kid + 可选 typ）。
func signClaimsTyp(t *testing.T, m *mockOIDCProvider, claims map[string]any, typ string) string {
	t.Helper()
	tok := jwt.NewWithClaims(jwt.SigningMethodRS256, jwt.MapClaims(claims))
	tok.Header["kid"] = "test-key"
	if typ != "" {
		tok.Header["typ"] = typ
	}
	signed, err := tok.SignedString(m.key)
	if err != nil {
		t.Fatalf("sign: %v", err)
	}
	return signed
}

// signLogoutTokenFor 签发合规的 back-channel logout token（sid/sub 按需）。
func signLogoutTokenFor(t *testing.T, m *mockOIDCProvider, sub, sid string) string {
	t.Helper()
	claims := map[string]any{
		"iss": m.issuer, "aud": []string{mockClientID},
		"iat": time.Now().Unix(), "exp": time.Now().Add(time.Minute).Unix(),
		"jti":    nextTestJTI(),
		"events": map[string]any{backChannelLogoutEvent: map[string]any{}},
	}
	if sub != "" {
		claims["sub"] = sub
	}
	if sid != "" {
		claims["sid"] = sid
	}
	return signClaimsTyp(t, m, claims, "logout+jwt")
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

// TestOIDCJITUsernameCollisionRequiresExplicitBinding：统一身份首次登录时若用户名
// 与本地既有账号冲突，不再 JIT 造一个带后缀的副本，而是拒绝并交由管理员显式绑定。
func TestOIDCJITUsernameCollisionRequiresExplicitBinding(t *testing.T) {
	m := newMockOIDCProvider(t)
	s := newOIDCTestService(t, m, nil)
	ctx := context.Background()
	if _, err := s.EnsureAdmin(ctx); err != nil {
		t.Fatalf("ensure admin: %v", err)
	}
	repo := dao.NewUserRepository()
	local := &model.User{
		Username: "bob", PasswordHash: mustBcrypt(t, "bob-pass"), Email: "bob@example.com",
		DisplayName: "Bob", Status: model.UserStatusActive, CreatedAt: time.Now(),
	}
	if err := repo.Create(ctx, local); err != nil {
		t.Fatalf("create local: %v", err)
	}

	state, sealed := startOIDCFlow(t, s, m, map[string]any{"preferred_username": "bob"})
	m.setFlow(m.nonce, m.challenge, "bob-new@example.com", "sub-bob", map[string]any{"preferred_username": "bob"})
	if _, err := s.OIDCCallbackResult(ctx, "valid-code", state, sealed); err == nil {
		t.Fatal("用户名冲突不应自动 JIT 建 admin-1 之类副本")
	} else if got := OIDCErrorCode(err); got != OIDCErrAccountLinkDenied {
		t.Fatalf("error code = %q, want %q", got, OIDCErrAccountLinkDenied)
	}
	got, err := repo.GetByUsername(ctx, "bob")
	if err != nil || got.ID != local.ID || got.OIDCSub != nil || got.OIDCIssuer != nil {
		t.Fatalf("同名本地账号应保持未绑定: %+v err=%v", got, err)
	}
	if _, err := repo.GetByOIDCIdentity(ctx, m.issuer, "sub-bob"); err == nil {
		t.Fatal("冲突时不应绑定/创建 OIDC 身份")
	}
}

// TestOIDCExplicitBindingKeepsExistingLocalAccount：管理员把既有本地账号（包括超管）
// 显式绑定到 Zeus sub 后，统一身份登录命中该账号并保留其本地权限。
func TestOIDCExplicitBindingKeepsExistingLocalAccount(t *testing.T) {
	m := newMockOIDCProvider(t)
	s := newOIDCTestService(t, m, nil)
	ctx := context.Background()
	if _, err := s.EnsureAdmin(ctx); err != nil {
		t.Fatalf("ensure admin: %v", err)
	}
	repo := dao.NewUserRepository()
	admin, err := repo.GetByUsername(ctx, "admin")
	if err != nil {
		t.Fatalf("load admin: %v", err)
	}
	bound, err := s.BindOIDCIdentity(ctx, admin, admin.ID, "1")
	if err != nil {
		t.Fatalf("explicit bind: %v", err)
	}
	if !bound.OIDCBound || bound.OIDCSubject != "1" || !bound.IsSuperAdmin {
		t.Fatalf("bind view = %+v", bound)
	}
	bindings, err := s.ListOIDCBindings(ctx, admin)
	if err != nil || bindings[admin.ID] != "1" {
		t.Fatalf("bindings = %v err=%v", bindings, err)
	}

	state, sealed := startOIDCFlow(t, s, m, map[string]any{"preferred_username": "admin"})
	m.setFlow(m.nonce, m.challenge, "admin@example.com", "1", map[string]any{"preferred_username": "admin"})
	res, err := s.OIDCCallbackResult(ctx, "valid-code", state, sealed)
	if err != nil {
		t.Fatalf("oidc login after explicit bind: %v", err)
	}
	if res.View.ID != admin.ID || !res.View.IsSuperAdmin {
		t.Fatalf("登录应命中既有超管账号: %+v", res.View)
	}

	bob := &model.User{
		Username: "bob2", PasswordHash: mustBcrypt(t, "bob-pass"), DisplayName: "Bob",
		Status: model.UserStatusActive, CreatedAt: time.Now(),
	}
	if err := repo.Create(ctx, bob); err != nil {
		t.Fatalf("create bob: %v", err)
	}
	if _, err := s.BindOIDCIdentity(ctx, admin, bob.ID, "1"); err == nil {
		t.Fatal("同一 (issuer, sub) 不应绑定到第二个账号")
	}
	if _, err := s.BindOIDCIdentity(ctx, bob, bob.ID, "2"); err == nil {
		t.Fatal("非超管不应调用显式绑定")
	}
	unbound, err := s.UnbindOIDCIdentity(ctx, admin, admin.ID)
	if err != nil || unbound.OIDCBound {
		t.Fatalf("unbind = %+v err=%v", unbound, err)
	}
	bindings, _ = s.ListOIDCBindings(ctx, admin)
	if _, ok := bindings[admin.ID]; ok {
		t.Fatalf("unbind 后仍出现在绑定列表: %v", bindings)
	}
}
