// oidc.go OIDC RP 单点登录（issue #23）：authorization code + PKCE，
// 对接平台统一身份（IdP 可配置，discovery 自动发现）。
//
// 流程：GET /api/v1/auth/oidc/login → 302 到 IdP（state/nonce/code_verifier
// 存进程内一次性存储，10 分钟 TTL）→ IdP 回调 /api/v1/auth/oidc/callback →
// 校验 state（重放即拒）→ PKCE 换 token → 验签 + nonce 比对 → 按 email
// 匹配/绑定本地用户（无则 JIT 建户，角色映射见 oidcAdminHit）→ 签发本服务
// JWT（与口令登录同一套 jti 吊销机制，Src=oidc）+ Cookie 会话。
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
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"sync"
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
	// oidcStateTTL state/nonce/PKCE verifier 的有效期（单次使用 + 到期作废）。
	oidcStateTTL = 10 * time.Minute
	// backChannelLogoutEvent back-channel logout token 必含的 events 键
	// （OpenID Connect Back-Channel Logout 1.0 §2.4）。
	backChannelLogoutEvent = "http://schemas.openid.net/event/backchannel-logout"
)

// oidcState 一次授权请求的临时凭据（全部单次消费）。
type oidcState struct {
	nonce     string
	verifier  string // PKCE code_verifier
	createdAt time.Time
}

// oidcStateStore 进程内一次性 state 存储：TTL 过期清扫、pop 即消费
// （重放同一 state 一律拒绝）。与 Cookie 会话同口径的多副本限制：需要
// 会话粘滞或后续换共享存储。
type oidcStateStore struct {
	mu     sync.Mutex
	states map[string]oidcState
}

func newOIDCStateStore() *oidcStateStore {
	return &oidcStateStore{states: map[string]oidcState{}}
}

func (st *oidcStateStore) put(state string, rec oidcState) {
	st.mu.Lock()
	defer st.mu.Unlock()
	now := time.Now()
	for k, v := range st.states {
		if now.Sub(v.createdAt) > oidcStateTTL {
			delete(st.states, k)
		}
	}
	st.states[state] = rec
}

// pop 取出并消费 state；不存在或已过期返回 ok=false（重放/伪造拒绝）。
func (st *oidcStateStore) pop(state string) (oidcState, bool) {
	st.mu.Lock()
	defer st.mu.Unlock()
	rec, ok := st.states[state]
	if !ok {
		return oidcState{}, false
	}
	delete(st.states, state)
	if time.Since(rec.createdAt) > oidcStateTTL {
		return oidcState{}, false
	}
	return rec, true
}

// oidcRandomToken 32 字节随机数的 URL-safe Base64（state/nonce/verifier 共用）。
func oidcRandomToken() (string, error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}

// OIDCEnabled 报告 OIDC 登录是否可用（开关 + 必填项齐备）。
func (s *Service) OIDCEnabled() bool {
	return s.oidc.Enabled && strings.TrimSpace(s.oidc.IssuerURL) != "" &&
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

// OIDCAuthorizeURL 生成跳转 IdP 的授权地址（state/nonce/PKCE 落一次性存储）。
func (s *Service) OIDCAuthorizeURL(ctx context.Context) (string, error) {
	_, cfg, err := s.oidcStack(ctx)
	if err != nil {
		return "", err
	}
	state, err := oidcRandomToken()
	if err != nil {
		return "", apperrors.New(apperrors.CodeInternalError, "generate state failed")
	}
	nonce, err := oidcRandomToken()
	if err != nil {
		return "", apperrors.New(apperrors.CodeInternalError, "generate nonce failed")
	}
	verifier, err := oidcRandomToken()
	if err != nil {
		return "", apperrors.New(apperrors.CodeInternalError, "generate code verifier failed")
	}
	s.oidcStates.put(state, oidcState{nonce: nonce, verifier: verifier, createdAt: time.Now()})
	sum := sha256.Sum256([]byte(verifier))
	challenge := base64.RawURLEncoding.EncodeToString(sum[:])
	return cfg.AuthCodeURL(state,
		oidc.Nonce(nonce),
		oauth2.SetAuthURLParam("code_challenge", challenge),
		oauth2.SetAuthURLParam("code_challenge_method", "S256"),
	), nil
}

// OIDCCallback 校验 state（单次消费，重放拒绝）→ PKCE 换 token → 验签 +
// nonce 比对 → 用户 upsert → 签发 JWT（Src=oidc，入 jti 吊销索引）。
func (s *Service) OIDCCallback(ctx context.Context, code, state string) (*View, string, TokenMeta, error) {
	if !s.OIDCEnabled() {
		return nil, "", TokenMeta{}, apperrors.Forbidden("OIDC login is disabled")
	}
	if strings.TrimSpace(code) == "" {
		return nil, "", TokenMeta{}, apperrors.BadRequest("code is required")
	}
	// state 必须存在、未过期、且只消费一次（伪造/重放一律 401）。
	rec, ok := s.oidcStates.pop(state)
	if !ok {
		return nil, "", TokenMeta{}, apperrors.Unauthorized("invalid or expired state")
	}
	provider, cfg, err := s.oidcStack(ctx)
	if err != nil {
		return nil, "", TokenMeta{}, err
	}
	// PKCE：换 token 时带上 code_verifier，IdP 侧校验与授权请求一致。
	token, err := cfg.Exchange(ctx, code, oauth2.VerifierOption(rec.verifier))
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
	if got, _ := claims["nonce"].(string); got == "" || got != rec.nonce {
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

// oidcAdminHit 角色映射（issue #23 判据 4）：AdminClaim 未配置 = 关闭
// （一律普通成员）；配置后 claim 值命中即超级管理员（只升不降）。
func (s *Service) oidcAdminHit(claims map[string]any) bool {
	if s.oidc.AdminClaim == "" {
		return false
	}
	v, ok := claims[s.oidc.AdminClaim]
	if !ok || v == nil {
		return false
	}
	want := strings.TrimSpace(s.oidc.AdminClaimValue)
	if want == "" {
		return true // claim 存在即命中
	}
	switch typed := v.(type) {
	case string:
		return typed == want
	case []any:
		for _, item := range typed {
			if s, ok := item.(string); ok && s == want {
				return true
			}
		}
		return false
	default:
		return false
	}
}

// upsertOIDCUser 用户映射（判据 4，JIT 建户策略）：
//  1. oidc_sub 已绑定 → 直接用（admin claim 命中时只升不降）；
//  2. 未绑定但 email 命中本地账号 → 绑定 sub 后作为该用户登录
//     （本地账号保留口令，回落路径不受影响）；
//  3. 都没有 → JIT 建户：用户名 = email（冲突退避 local-part-N），
//     口令为随机 bcrypt（不可登录，OIDC 用户只能走统一身份）。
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
	adminHit := s.oidcAdminHit(claims)

	applyRole := func(u *model.User) error {
		if adminHit && !u.IsSuperAdmin {
			if err := s.users.Update(ctx, u.ID, map[string]any{"is_super_admin": true}); err != nil {
				return apperrors.Wrap(apperrors.CodeDBError, "promote user failed", err)
			}
			u.IsSuperAdmin = true
		}
		return nil
	}

	// 1. sub 绑定优先。
	user, err := s.users.GetByOIDCSub(ctx, sub)
	if err == nil {
		if err := applyRole(user); err != nil {
			return nil, err
		}
		return user, nil
	}
	if !errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, apperrors.Wrap(apperrors.CodeDBError, "database error", err)
	}
	// 2. email 匹配本地账号（绑定 sub）。
	if email != "" {
		user, err = s.users.GetByEmail(ctx, email)
		if err == nil {
			fields := map[string]any{}
			if user.OIDCSub == "" {
				fields["oidc_sub"] = sub
			}
			if adminHit && !user.IsSuperAdmin {
				fields["is_super_admin"] = true
			}
			if len(fields) > 0 {
				if err := s.users.Update(ctx, user.ID, fields); err != nil {
					return nil, apperrors.Wrap(apperrors.CodeDBError, "bind oidc sub failed", err)
				}
				if v, ok := fields["is_super_admin"]; ok {
					user.IsSuperAdmin = v.(bool)
				}
				if v, ok := fields["oidc_sub"]; ok {
					user.OIDCSub = v.(string)
				}
			}
			return user, nil
		}
		if !errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, apperrors.Wrap(apperrors.CodeDBError, "database error", err)
		}
	}
	// 3. JIT 建户。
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
	displayName := strings.TrimSpace(name)
	if displayName == "" {
		displayName = username
	}
	created := &model.User{
		Username:     username,
		PasswordHash: string(hash),
		Email:        email,
		DisplayName:  displayName,
		IsSuperAdmin: adminHit,
		Status:       model.UserStatusActive,
		OIDCSub:      sub,
	}
	if err := s.users.Create(ctx, created); err != nil {
		return nil, apperrors.Wrap(apperrors.CodeDBError, "create user failed", err)
	}
	return created, nil
}

// uniqueOIDCUsername 用户名冲突退避：整串被占 → local-part → local-part-N。
func (s *Service) uniqueOIDCUsername(ctx context.Context, want string) string {
	base := want
	if at := strings.Index(base, "@"); at > 0 {
		base = base[:at]
	}
	base = strings.TrimSpace(base)
	if base == "" {
		base = "oidc-user"
	}
	candidate := want
	for i := 0; i < 50; i++ {
		if _, err := s.users.GetByUsername(ctx, candidate); err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return candidate
			}
			return fmt.Sprintf("%s-%d", base, time.Now().UnixNano()%100000)
		}
		candidate = fmt.Sprintf("%s-%d", base, i+1)
	}
	return fmt.Sprintf("%s-%d", base, time.Now().UnixNano()%100000)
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
