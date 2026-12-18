// oidc.go OIDC RP 单点登录（issue #23）：authorization code + PKCE，
// 对接平台统一身份（IdP 可配置，discovery 自动发现）。
//
// 流程：GET /api/v1/auth/oidc/login → 302 到 IdP（state/nonce/code_verifier
// 封装进 AES-256-GCM 加密的 HttpOnly state Cookie，10 分钟 TTL）→ IdP 回调
// /api/v1/auth/oidc/callback → 解封并比对 state → PKCE 换 token → 验签 +
// nonce 比对 → 账号映射（默认仅按已绑定的 oidc_sub 登录；无绑定则 JIT 建普通
// 用户，不按 email 自动接管存量账号，也不按 claim 自动升超管）→ 签发本服务
// JWT（与口令登录同一套 jti 吊销机制，Src=oidc）+ Cookie 会话。
//
// state 不落进程内存储：密文 Cookie 由全副本共享的 AUTH_JWT_SECRET 派生密钥
// 加密，登录与回调落在任意副本均可校验；一次消费由「回调即清除 Cookie」+
// IdP 授权码一次性（code 换票失败）保证。
//
// 登出联动（判据 3）：接收 IdP 的 back-channel logout token
// （POST /api/v1/auth/oidc/backchannel-logout），按 sub 定位用户批量吊销
// 其 JWT（jti 黑名单）与服务端会话——平台侧登出后 manage 侧同步失效。
//
// 本地回落（判据 2）：OIDC 只是登录入口之一，本地口令登录与初始化路径
// 完全不变；AUTH_OIDC_ENABLED 缺省关闭 = 登录面零变化。
package auth

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/crypto/bcrypt"
	"golang.org/x/oauth2"
	"gorm.io/gorm"

	apperrors "github.com/tuxbuddy/manage-service/internal/pkg/errors"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

const (
	// TokenSourceOIDC OIDC 登录签发的令牌来源（审计区分，入 jti 吊销索引）。
	TokenSourceOIDC = "oidc"
	// oidcStateTTL state/nonce/PKCE verifier 的有效期（到期作废）。
	oidcStateTTL = 10 * time.Minute
	// OIDCStateCookieName state 上下文加密 Cookie 名（HttpOnly）。
	OIDCStateCookieName = "manage_oidc_state"
	// OIDCStateCookiePath 只在 OIDC 端点下发送/清除。
	OIDCStateCookiePath = "/api/v1/auth/oidc"
	// OIDCStateCookieMaxAge state Cookie 的浏览器有效期（秒）。
	OIDCStateCookieMaxAge = int(oidcStateTTL / time.Second)
	// backChannelLogoutEvent back-channel logout token 必含的 events 键
	// （OpenID Connect Back-Channel Logout 1.0 §2.4）。
	backChannelLogoutEvent = "http://schemas.openid.net/event/backchannel-logout"
	// oidcStateAAD state Cookie 的 AES-GCM 附加认证数据（兼作密钥域分隔）。
	oidcStateAAD = "manage-service/oidc-state/v1"
)

// oidcState 一次授权请求的临时凭据（加密写入 HttpOnly Cookie，回调解封）。
type oidcState struct {
	State     string    `json:"state"`
	Nonce     string    `json:"nonce"`
	Verifier  string    `json:"verifier"` // PKCE code_verifier
	CreatedAt time.Time `json:"created_at"`
}

// oidcStateAEAD 由服务级共享密钥派生 AES-256-GCM：同一 AUTH_JWT_SECRET 的
// 多副本可互相解封；密钥轮换后旧 state Cookie 立即失效（fail-closed）。
func (s *Service) oidcStateAEAD() (cipher.AEAD, error) {
	key := sha256.Sum256(append(append([]byte{}, s.secret...), []byte(oidcStateAAD)...))
	block, err := aes.NewCipher(key[:])
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

// sealOIDCState 加密认证 state 上下文，输出 base64url(nonce||ciphertext)。
func (s *Service) sealOIDCState(rec oidcState) (string, error) {
	aead, err := s.oidcStateAEAD()
	if err != nil {
		return "", err
	}
	plain, err := json.Marshal(rec)
	if err != nil {
		return "", err
	}
	nonce := make([]byte, aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return "", err
	}
	sealed := aead.Seal(nonce, nonce, plain, []byte(oidcStateAAD))
	return base64.RawURLEncoding.EncodeToString(sealed), nil
}

// openOIDCState 解封 state 上下文并校验 TTL；篡改/过期/缺字段一律拒绝。
func (s *Service) openOIDCState(sealed string) (oidcState, error) {
	var rec oidcState
	// state Cookie 体积上限（正常密文约 300~400 字节），防止超大 Cookie 造成无谓解封开销。
	if len(sealed) == 0 || len(sealed) > 4096 {
		return rec, errors.New("state cookie size out of range")
	}
	raw, err := base64.RawURLEncoding.DecodeString(sealed)
	if err != nil {
		return rec, err
	}
	aead, err := s.oidcStateAEAD()
	if err != nil {
		return rec, err
	}
	if len(raw) < aead.NonceSize()+aead.Overhead() {
		return rec, errors.New("state cookie too short")
	}
	nonce, ciphertext := raw[:aead.NonceSize()], raw[aead.NonceSize():]
	plain, err := aead.Open(nil, nonce, ciphertext, []byte(oidcStateAAD))
	if err != nil {
		return rec, err
	}
	if err := json.Unmarshal(plain, &rec); err != nil {
		return rec, err
	}
	if rec.State == "" || rec.Nonce == "" || rec.Verifier == "" || rec.CreatedAt.IsZero() {
		return rec, errors.New("state cookie incomplete")
	}
	age := time.Since(rec.CreatedAt)
	if age > oidcStateTTL || age < -time.Minute {
		return rec, errors.New("state cookie expired")
	}
	return rec, nil
}

// oidcRandomToken 32 字节随机数的 URL-safe Base64（state/nonce/verifier 共用）。
func oidcRandomToken() (string, error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}

// OIDCEnabled 报告 OIDC 登录是否可用（开关 + 必填项齐备 + 非开发缺省密钥）。
// 开发缺省密钥是公开常量，不能用来加密 state Cookie（可伪造），故 fail-closed。
func (s *Service) OIDCEnabled() bool {
	return s.oidc.Enabled && !s.usingDevKey && strings.TrimSpace(s.oidc.IssuerURL) != "" &&
		strings.TrimSpace(s.oidc.ClientID) != ""
}

// OIDCLoginRedirect 登录成功后的浏览器跳转目标（缺省 "/"）。
func OIDCLoginRedirect(s *Service) string {
	if t := strings.TrimSpace(s.oidc.LoginRedirectURL); t != "" {
		return t
	}
	return "/"
}

// OIDCStatus 返回给前端的登录入口形态（GET /api/v1/auth/oidc/status）。
func (s *Service) OIDCStatus() map[string]any {
	return map[string]any{
		"enabled": s.OIDCEnabled(),
		"issuer":  s.oidc.IssuerURL,
	}
}

// oidcStack 惰性构造 discovery provider + oauth2 配置（成功才缓存——
// IdP 暂时不可用时不把失败固化，下次请求重试发现）。
func (s *Service) oidcStack(ctx context.Context) (*oidc.Provider, *oauth2.Config, error) {
	if !s.OIDCEnabled() {
		return nil, nil, apperrors.Forbidden("OIDC login is disabled")
	}
	s.oidcMu.Lock()
	provider, cfg := s.oidcProvider, s.oidcOAuth
	s.oidcMu.Unlock()
	if provider != nil {
		return provider, cfg, nil
	}
	provider, err := oidc.NewProvider(ctx, strings.TrimRight(s.oidc.IssuerURL, "/"))
	if err != nil {
		return nil, nil, apperrors.Wrap(apperrors.CodeInternalError,
			"oidc discovery failed", err)
	}
	scopes := s.oidc.Scopes
	if len(scopes) == 0 {
		scopes = []string{"openid", "profile", "email"}
	}
	cfg = &oauth2.Config{
		ClientID:     s.oidc.ClientID,
		ClientSecret: s.oidc.ClientSecret,
		Endpoint:     provider.Endpoint(),
		RedirectURL:  s.oidc.RedirectURL,
		Scopes:       scopes,
	}
	s.oidcMu.Lock()
	s.oidcProvider, s.oidcOAuth = provider, cfg
	s.oidcMu.Unlock()
	return provider, cfg, nil
}

// OIDCAuthorizeURL 生成跳转 IdP 的授权地址，以及待写入浏览器 Cookie 的
// state 密文（调用方负责 Set-Cookie，见 parity/oidc.go）。
func (s *Service) OIDCAuthorizeURL(ctx context.Context) (string, string, error) {
	_, cfg, err := s.oidcStack(ctx)
	if err != nil {
		return "", "", err
	}
	state, err := oidcRandomToken()
	if err != nil {
		return "", "", apperrors.New(apperrors.CodeInternalError, "generate state failed")
	}
	nonce, err := oidcRandomToken()
	if err != nil {
		return "", "", apperrors.New(apperrors.CodeInternalError, "generate nonce failed")
	}
	verifier, err := oidcRandomToken()
	if err != nil {
		return "", "", apperrors.New(apperrors.CodeInternalError, "generate code verifier failed")
	}
	sealed, err := s.sealOIDCState(oidcState{
		State: state, Nonce: nonce, Verifier: verifier, CreatedAt: time.Now(),
	})
	if err != nil {
		return "", "", apperrors.New(apperrors.CodeInternalError, "seal state failed")
	}
	sum := sha256.Sum256([]byte(verifier))
	challenge := base64.RawURLEncoding.EncodeToString(sum[:])
	return cfg.AuthCodeURL(state,
		oidc.Nonce(nonce),
		oauth2.SetAuthURLParam("code_challenge", challenge),
		oauth2.SetAuthURLParam("code_challenge_method", "S256"),
	), sealed, nil
}

// OIDCCallback 解封并校验 state Cookie（与 query state 比对、TTL、篡改拒绝）→
// PKCE 换 token → 验签 + nonce 比对 → 用户映射 → 签发 JWT（Src=oidc，入 jti
// 吊销索引）。sealedState 来自回调请求携带的 OIDCStateCookieName Cookie。
func (s *Service) OIDCCallback(ctx context.Context, code, state, sealedState string) (*View, string, TokenMeta, error) {
	if !s.OIDCEnabled() {
		return nil, "", TokenMeta{}, apperrors.Forbidden("OIDC login is disabled")
	}
	if strings.TrimSpace(code) == "" {
		return nil, "", TokenMeta{}, apperrors.BadRequest("code is required")
	}
	// state 必须与 Cookie 内密文一致、未过期、且不可被篡改（伪造/重放一律 401）。
	if strings.TrimSpace(state) == "" || strings.TrimSpace(sealedState) == "" {
		return nil, "", TokenMeta{}, apperrors.Unauthorized("invalid or expired state")
	}
	rec, err := s.openOIDCState(sealedState)
	if err != nil || subtle.ConstantTimeCompare([]byte(rec.State), []byte(state)) != 1 {
		return nil, "", TokenMeta{}, apperrors.Unauthorized("invalid or expired state")
	}
	provider, cfg, err := s.oidcStack(ctx)
	if err != nil {
		return nil, "", TokenMeta{}, err
	}
	// PKCE：换 token 时带上 code_verifier，IdP 侧校验与授权请求一致。
	token, err := cfg.Exchange(ctx, code, oauth2.VerifierOption(rec.Verifier))
	if err != nil {
		return nil, "", TokenMeta{}, apperrors.Unauthorized("oidc code exchange failed: " + err.Error())
	}
	rawIDToken, ok := token.Extra("id_token").(string)
	if !ok || rawIDToken == "" {
		return nil, "", TokenMeta{}, apperrors.Unauthorized("id_token missing")
	}
	verifier := provider.Verifier(&oidc.Config{ClientID: s.oidc.ClientID})
	idToken, err := verifier.Verify(ctx, rawIDToken)
	if err != nil {
		return nil, "", TokenMeta{}, apperrors.Unauthorized("invalid id_token: " + err.Error())
	}
	var claims map[string]any
	if err := idToken.Claims(&claims); err != nil {
		return nil, "", TokenMeta{}, apperrors.Unauthorized("read id_token claims failed")
	}
	// nonce 必须与授权请求一致（防 IdP/中间人重放旧 id_token）。
	if got, _ := claims["nonce"].(string); got == "" || got != rec.Nonce {
		return nil, "", TokenMeta{}, apperrors.Unauthorized("nonce mismatch")
	}
	user, err := s.upsertOIDCUser(ctx, idToken.Subject, claims)
	if err != nil {
		return nil, "", TokenMeta{}, err
	}
	// 与口令登录同一套签发路径：jti 恒写入、Src=oidc、进批量吊销索引。
	tokenStr, meta, err := s.issue(ctx, user, TokenSourceOIDC)
	if err != nil {
		return nil, "", TokenMeta{}, apperrors.New(apperrors.CodeInternalError, "issue token failed")
	}
	return toView(user), tokenStr, meta, nil
}

// upsertOIDCUser 用户映射（Q2 已定案：默认 JIT 新用户，禁止 email 自动绑定）：
//  1. oidc_sub 已绑定 → 直接用（禁用账号拒绝；不做任何 claim 提权）；
//  2. 显式开启 AUTH_OIDC_LINK_BY_EMAIL 且 email 命中本地账号 → 绑定 sub
//     （仅限普通 active 账号；超管、已绑其他 sub、禁用账号一律拒绝）；
//  3. 都没有 → JIT 建普通用户：用户名 = email（冲突退避 local-part-N），
//     口令为随机 bcrypt（不可登录，OIDC 用户只能走统一身份）；
//     不从 claim 推导任何管理员角色（zeus 不发角色/groups claim）。
func (s *Service) upsertOIDCUser(ctx context.Context, sub string, claims map[string]any) (*model.User, error) {
	if sub == "" {
		return nil, apperrors.Unauthorized("id_token sub missing")
	}
	emailClaim := s.oidc.EmailClaim
	if emailClaim == "" {
		emailClaim = "email"
	}
	email, _ := claims[emailClaim].(string)
	email = strings.TrimSpace(strings.ToLower(email))
	name, _ := claims["name"].(string)

	// 1. sub 绑定优先。
	user, err := s.users.GetByOIDCSub(ctx, sub)
	if err == nil {
		if user.Status != model.UserStatusActive {
			return nil, apperrors.Forbidden("user is disabled")
		}
		return user, nil
	}
	if !errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, apperrors.Wrap(apperrors.CodeDBError, "database error", err)
	}
	// 2. email 自动绑定：缺省关闭（zeus 不声明 email 已验证，防账号接管）；
	//    显式开启时也只绑定普通 active 账号。
	if s.oidc.LinkByEmail && email != "" {
		user, err = s.users.GetByEmail(ctx, email)
		if err == nil {
			if user.IsSuperAdmin {
				return nil, apperrors.Forbidden("cannot link OIDC identity to an administrator account")
			}
			if user.Status != model.UserStatusActive {
				return nil, apperrors.Forbidden("user is disabled")
			}
			if user.OIDCSub != "" {
				return nil, apperrors.Conflict("account is already bound to another OIDC identity")
			}
			if err := s.users.Update(ctx, user.ID, map[string]any{"oidc_sub": sub}); err != nil {
				return nil, apperrors.Wrap(apperrors.CodeDBError, "bind oidc sub failed", err)
			}
			user.OIDCSub = sub
			return user, nil
		}
		if !errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, apperrors.Wrap(apperrors.CodeDBError, "database error", err)
		}
	}
	// 3. JIT 建户（普通用户，不继承任何 claim 提权）。
	//    users.username 列宽 64：长邮箱（RFC 允许 >64）不能直接透传，否则
	//    MySQL 等严格模式建户失败；按 rune 截断后再走冲突退避。
	username := email
	if username == "" {
		username = "oidc-" + sub[:min(len(sub), 12)]
	}
	username = s.uniqueOIDCUsername(ctx, username)
	secret, err := oidcRandomToken()
	if err != nil {
		return nil, apperrors.New(apperrors.CodeInternalError, "generate placeholder password failed")
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(secret), bcrypt.DefaultCost)
	if err != nil {
		return nil, apperrors.New(apperrors.CodeInternalError, "hash placeholder password failed")
	}
	displayName := truncateRunes(strings.TrimSpace(name), 128)
	if displayName == "" {
		displayName = username
	}
	created := &model.User{
		Username:     username,
		PasswordHash: string(hash),
		Email:        truncateRunes(email, 255),
		DisplayName:  displayName,
		IsSuperAdmin: false,
		Status:       model.UserStatusActive,
		OIDCSub:      sub,
	}
	if err := s.users.Create(ctx, created); err != nil {
		return nil, apperrors.Wrap(apperrors.CodeDBError, "create user failed", err)
	}
	return created, nil
}

// truncateRunes 按字符数截断（对齐 users 表 size:64/128/255 的 varchar 语义）。
func truncateRunes(s string, max int) string {
	if max <= 0 || s == "" {
		return ""
	}
	rs := []rune(s)
	if len(rs) <= max {
		return s
	}
	return strings.TrimSpace(string(rs[:max]))
}

// uniqueOIDCUsername 用户名冲突退避：整串被占 → local-part → local-part-N，
// 所有候选都截断到 users.username 列宽 64 以内（为 -N 后缀预留空间）。
func (s *Service) uniqueOIDCUsername(ctx context.Context, want string) string {
	const maxLen = 64
	want = truncateRunes(strings.TrimSpace(want), maxLen)
	if want == "" {
		want = "oidc-user"
	}
	base := want
	if at := strings.Index(base, "@"); at > 0 {
		base = base[:at]
	}
	base = truncateRunes(strings.TrimSpace(base), maxLen-8)
	if base == "" {
		base = "oidc-user"
	}
	candidate := want
	for i := 0; i < 50; i++ {
		if _, err := s.users.GetByUsername(ctx, candidate); err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return candidate
			}
			suffix := fmt.Sprintf("-%d", time.Now().UnixNano()%100000)
			return truncateRunes(base, maxLen-len(suffix)) + suffix
		}
		candidate = fmt.Sprintf("%s-%d", base, i+1)
	}
	suffix := fmt.Sprintf("-%d", time.Now().UnixNano()%100000)
	return truncateRunes(base, maxLen-len(suffix)) + suffix
}

// OIDCBackChannelLogout 处理 IdP 发来的 back-channel logout token（判据 3）：
// 验签（JWKS）+ events 声明校验 → 按 sub 定位用户 → 批量吊销其全部 JWT
// （jti 黑名单）与服务端会话。sub 无绑定用户时幂等成功（不泄露存在性）。
func (s *Service) OIDCBackChannelLogout(ctx context.Context, rawToken string) error {
	if !s.OIDCEnabled() {
		return apperrors.Forbidden("OIDC login is disabled")
	}
	provider, _, err := s.oidcStack(ctx)
	if err != nil {
		return err
	}
	// logout token 的 aud 可能缺省或不含 client_id：跳过 aud 检查，
	// 但 issuer/签名/过期仍由 Verifier 强制（防伪造登出）。
	verifier := provider.Verifier(&oidc.Config{
		ClientID:          s.oidc.ClientID,
		SkipClientIDCheck: true,
	})
	idToken, err := verifier.Verify(ctx, rawToken)
	if err != nil {
		return apperrors.Unauthorized("invalid logout token: " + err.Error())
	}
	var claims map[string]any
	if err := idToken.Claims(&claims); err != nil {
		return apperrors.Unauthorized("read logout token claims failed")
	}
	events, _ := claims["events"].(map[string]any)
	if _, ok := events[backChannelLogoutEvent]; !ok {
		return apperrors.Unauthorized("logout token missing back-channel-logout event")
	}
	sub := idToken.Subject
	if sub == "" {
		sub, _ = claims["sub"].(string)
	}
	if sub == "" {
		return apperrors.Unauthorized("logout token missing sub")
	}
	user, err := s.users.GetByOIDCSub(ctx, sub)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil // 无绑定用户：幂等成功
		}
		return apperrors.Wrap(apperrors.CodeDBError, "database error", err)
	}
	// 平台侧登出 → manage 侧同步失效：JWT 批量吊销 + 会话吊销。
	s.revokeAllForUser(ctx, user.ID)
	s.RevokeUserSessions(user.ID)
	return nil
}
