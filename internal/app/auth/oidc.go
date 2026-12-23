// oidc.go OIDC RP 单点登录（issue #23）：authorization code + PKCE，
// 对接平台统一身份（IdP 可配置，discovery 自动发现）。
//
// 流程：GET /api/v1/auth/oidc/login → 302 到 IdP（state/nonce/code_verifier
// 封装进 AES-256-GCM 加密的 HttpOnly state Cookie，按 state 派生 Cookie 名，
// 10 分钟 TTL）→ IdP 回调 /api/v1/auth/oidc/callback → 解封并比对 state →
// PKCE 换 token → 验签 + nonce 比对 → 账号映射（身份主键 (iss, sub)；默认仅按
// 已绑定身份登录，无绑定则 JIT 建普通用户，不按 email 自动接管存量账号，也不按
// claim 自动升超管）→ 签发本服务 JWT（与口令登录同一套 jti 吊销机制，Src=oidc）
// + Cookie 会话（数据库 user_sessions 共享存储）。
//
// state 不落进程内存储：密文 Cookie 由全副本共享的 AUTH_JWT_SECRET 派生密钥
// 加密，登录与回调落在任意副本均可校验；一次性语义由「回调即清除该 flow
// Cookie」+ IdP 授权码一次性（code 换票失败）保证。
//
// 登出联动（判据 3）：接收 IdP 的 back-channel logout token
// （POST /api/v1/auth/oidc/backchannel-logout），校验 typ/aud/iat/exp/jti/
// nonce/events 后按 sid 精确吊销对应 OIDC 会话（及其 JWT），保留其他设备与
// 本地口令会话；sid 缺失时按 (iss, sub) 降级。RP 发起的统一身份登出见
// oidc_logout.go（无 fragment 中转端点）。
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
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/oekit/logx"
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
	// OIDCStateCookieName state 上下文加密 Cookie 名前缀（HttpOnly）。
	// 实际写入时按 state 派生独立名称（见 OIDCStateCookieNameFor），避免同一
	// 浏览器多标签页并发登录时互相覆盖、旧回调清掉新登录的 state Cookie。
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
	// OIDCLoginPageURL 控制台登录页（hash 路由；登出落地与旧错误回跳兼容）。
	OIDCLoginPageURL = "/#/manage/login"
	// OIDCSSOCallbackURL SSO 回调落地页（hash 路由；成功/失败都先落到该过渡页）。
	OIDCSSOCallbackURL = "/#/manage/sso/callback"
	// OIDCSSORedirectURL SSO 发起过渡页（前端路由；登录页点击后进入）。
	OIDCSSORedirectURL = "/#/manage/sso/redirect"
)

// oidcPasswordSentinel 是 OIDC JIT 用户的占位口令哈希（非合法 bcrypt，无法本地登录）。
const oidcPasswordSentinel = "!oidc-sso-only"

// oidcState 一次授权请求的临时凭据（加密写入 HttpOnly Cookie，回调解封）。
type oidcState struct {
	State       string    `json:"state"`
	Nonce       string    `json:"nonce"`
	Verifier    string    `json:"verifier"`               // PKCE code_verifier
	RedirectURI string    `json:"redirect_uri,omitempty"` // 登录时选定的回调地址（回调换票只用它）
	ReturnTo    string    `json:"return_to,omitempty"`    // 站内回跳路径（已校验）
	CreatedAt   time.Time `json:"created_at"`
}

// OIDCStateCookieNameFor 返回该 state 对应的 state Cookie 名。按 state 派生
// （hash 前 8 字节 = 16 hex）使并发登录各自独立：每个标签页的 state Cookie
// 互不覆盖，旧回调也只清除自己的 Cookie，不会清掉新登录的 state。
func OIDCStateCookieNameFor(state string) string {
	sum := sha256.Sum256([]byte(oidcStateAAD + "\x00" + state))
	return OIDCStateCookieName + "_" + hex.EncodeToString(sum[:8])
}

// deriveDomainAEAD 由共享密钥与用途域派生 AES-256-GCM（同密钥多副本可互相解封；
// 密钥轮换后旧密文立即失效，fail-closed）。用 hash.Write 拼接避免每次构造切片。
func deriveDomainAEAD(secret []byte, domain string) (cipher.AEAD, error) {
	h := sha256.New()
	_, _ = h.Write(secret)
	_, _ = h.Write([]byte(domain))
	var key [32]byte
	h.Sum(key[:0])
	block, err := aes.NewCipher(key[:])
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

// oidcStateAADBytes / oidcSessionAADPrefix 预计算 AAD 字节，避免热路径重复转换。
var (
	oidcStateAADBytes    = []byte(oidcStateAAD)
	oidcSessionAADPrefix = oidcSessionTokenAAD + "\x00"
)

// oidcSessionAAD 构造会话级 AAD（绑定会话 ID，防跨会话挪用以伪造 id_token_hint）。
func oidcSessionAAD(sessionID string) []byte {
	buf := make([]byte, 0, len(oidcSessionAADPrefix)+len(sessionID))
	buf = append(buf, oidcSessionAADPrefix...)
	buf = append(buf, sessionID...)
	return buf
}

// oidcStateAEAD 返回构造期缓存的 state Cookie AEAD；直接构造的测试 Service 回落惰性派生。
// 同一 AUTH_JWT_SECRET 的多副本可互相解封；密钥轮换后旧 state Cookie 立即失效（fail-closed）。
func (s *Service) oidcStateAEAD() (cipher.AEAD, error) {
	if s.oidcStateCipher != nil {
		return s.oidcStateCipher, nil
	}
	return deriveDomainAEAD(s.secret, oidcStateAAD)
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
	sealed := aead.Seal(nonce, nonce, plain, oidcStateAADBytes)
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
	plain, err := aead.Open(nil, nonce, ciphertext, oidcStateAADBytes)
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

// OIDCEnabled 报告 OIDC 登录是否可用（开关 + 必填项齐备 + 非开发缺省密钥 +
// Cookie 会话已开启）。开发缺省密钥是公开常量，不能用来加密 state Cookie（可伪造）；
// OIDC 登录只支持 Cookie 会话形态（storage 模式无恢复路径），故 cookie 关闭时
// OIDC 视为未启用（fail-closed，status.enabled=false）。
func (s *Service) OIDCEnabled() bool {
	if !s.oidc.Enabled || !s.cookie.enabled || s.usingDevKey ||
		strings.TrimSpace(s.oidc.ClientID) == "" || strings.TrimSpace(s.oidc.ClientSecret) == "" {
		return false
	}
	// 授权范围必须显式含 openid（严格 OIDC 无默认 scope 补值）。
	if !s.oidcHasOpenID() {
		return false
	}
	issuer, err := url.Parse(strings.TrimSpace(s.oidc.IssuerURL))
	if err != nil || issuer.RawQuery != "" || !validOIDCURL(issuer) {
		return false
	}
	if raw := strings.TrimSpace(s.oidc.RedirectURL); raw != "" {
		u, err := url.Parse(raw)
		return err == nil && validOIDCURL(u) && !strings.Contains(raw, "#")
	}
	for _, origin := range s.oidc.PublicOrigins {
		if normalizeOrigin(origin) != "" {
			return true
		}
	}
	return false
}

// oidcHasOpenID 报告生效授权范围是否含 openid（未配置 scopes 时缺省含 openid）。
// 无切片分配：OIDCEnabled 在状态查询与跨应用 issuer 比对热路径上被频繁调用。
func (s *Service) oidcHasOpenID() bool {
	if len(s.oidc.Scopes) == 0 {
		return true
	}
	for _, sc := range s.oidc.Scopes {
		if strings.TrimSpace(sc) == "openid" {
			return true
		}
	}
	return false
}

// oidcScopes 返回生效授权范围（未配置时缺省 openid profile email；去空白项）。
// 请求 scope 必须显式含 openid，不依赖 IdP 补值。
func (s *Service) oidcScopes() []string {
	if len(s.oidc.Scopes) == 0 {
		return []string{"openid", "profile", "email"}
	}
	out := make([]string, 0, len(s.oidc.Scopes))
	for _, sc := range s.oidc.Scopes {
		if v := strings.TrimSpace(sc); v != "" {
			out = append(out, v)
		}
	}
	return out
}

// OIDCLoginRedirect 登录成功后的浏览器跳转目标（hash 路由站内路径，缺省
// "/manage/workbench"）。
func OIDCLoginRedirect(s *Service) string {
	if t := strings.TrimSpace(s.oidc.LoginRedirectURL); t != "" {
		return t
	}
	return "/manage/workbench"
}

// SanitizeReturnTo 校验站内回跳路径（以 / 开头、非 //、无控制字符/反斜杠）；
// 非法返回空串（调用方回落缺省落地页）。
func SanitizeReturnTo(raw string) string {
	v := strings.TrimSpace(raw)
	if v == "" || !strings.HasPrefix(v, "/") || strings.HasPrefix(v, "//") ||
		strings.ContainsAny(v, "\\") || len(v) > 512 {
		return ""
	}
	for _, r := range v {
		if r < 0x20 || r == 0x7f {
			return ""
		}
	}
	// 与前端 sanitizeReturnTo 同口径：排除登录与 SSO 过渡页，避免回跳重新发起授权。
	path := v
	if i := strings.IndexAny(path, "?#"); i >= 0 {
		path = path[:i]
	}
	lp := strings.ToLower(path)
	if lp == "/login" || strings.HasPrefix(lp, "/login/") || lp == "/manage/login" || strings.HasPrefix(lp, "/manage/login/") ||
		lp == "/manage/sso" || strings.HasPrefix(lp, "/manage/sso/") {
		return ""
	}
	return v
}

func validOIDCURL(u *url.URL) bool {
	return (u.Scheme == "http" || u.Scheme == "https") && u.Hostname() != "" &&
		u.User == nil && u.Fragment == "" && !strings.Contains(u.Host+u.Path, "\\")
}

// normalizeOrigin 归一 scheme://host（小写、去尾斜杠）；带路径/凭据/查询的
// 非 origin 形态一律判非法返回空串。
func normalizeOrigin(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil || !validOIDCURL(u) || strings.ContainsAny(raw, "?#") {
		return ""
	}
	if p := strings.TrimRight(u.Path, "/"); p != "" {
		return ""
	}
	return strings.ToLower(u.Scheme) + "://" + strings.ToLower(u.Host)
}

// OIDCAuthorizeOption 登录发起时的请求侧上下文。
type OIDCAuthorizeOption struct {
	// RequestOrigin 登录请求的 origin（scheme://host；X-Forwarded-Proto 优先，
	// 回退请求 scheme + Host），仅在未配置 RedirectURL 时参与白名单匹配。
	RequestOrigin string
	// ReturnTo 请求的站内回跳路径（非法值丢弃回落缺省）。
	ReturnTo string
}

// resolveRedirectURI 按 §3.2 选定回调地址：显式 RedirectURL 优先；否则要求
// 请求 origin 命中 PublicOrigins 白名单，返回 <origin>/api/v1/auth/oidc/callback。
func (s *Service) resolveRedirectURI(requestOrigin string) (string, error) {
	if v := strings.TrimSpace(s.oidc.RedirectURL); v != "" {
		return v, nil
	}
	origin := normalizeOrigin(requestOrigin)
	if origin == "" {
		logx.Warn("redirect_origin_not_allowed", "origin", requestOrigin)
		return "", apperrors.BadRequest("redirect origin not allowed")
	}
	for _, allowed := range s.oidc.PublicOrigins {
		if normalizeOrigin(allowed) == origin {
			return origin + "/api/v1/auth/oidc/callback", nil
		}
	}
	logx.Warn("redirect_origin_not_allowed", "origin", origin)
	return "", apperrors.BadRequest("redirect origin not allowed")
}

// oidcSessionTokenAAD 会话内 id_token 密文的 AES-GCM AAD 域分隔。
const oidcSessionTokenAAD = "manage-service/oidc-session-idtoken/v1"

// oidcSessionTokenAEAD 返回构造期缓存的会话 id_token AEAD；直接构造的测试 Service 回落惰性派生。
func (s *Service) oidcSessionTokenAEAD() (cipher.AEAD, error) {
	if s.oidcSessionCipher != nil {
		return s.oidcSessionCipher, nil
	}
	return deriveDomainAEAD(s.secret, oidcSessionTokenAAD)
}

// sealSessionIDToken 加密会话关联的 id_token（AAD 绑定会话 ID，防跨会话挪用以伪造 hint）。
func (s *Service) sealSessionIDToken(sessionID, raw string) (string, error) {
	aead, err := s.oidcSessionTokenAEAD()
	if err != nil {
		return "", err
	}
	nonce := make([]byte, aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return "", err
	}
	sealed := aead.Seal(nonce, nonce, []byte(raw), oidcSessionAAD(sessionID))
	return base64.RawURLEncoding.EncodeToString(sealed), nil
}

// openSessionIDToken 解密会话关联的 id_token；缺失/篡改/跨会话一律返回空串。
func (s *Service) openSessionIDToken(sessionID, sealed string) string {
	if sessionID == "" || sealed == "" || len(sealed) > 16384 {
		return ""
	}
	raw, err := base64.RawURLEncoding.DecodeString(sealed)
	if err != nil {
		return ""
	}
	aead, err := s.oidcSessionTokenAEAD()
	if err != nil || len(raw) < aead.NonceSize()+aead.Overhead() {
		return ""
	}
	nonce, ct := raw[:aead.NonceSize()], raw[aead.NonceSize():]
	plain, err := aead.Open(nil, nonce, ct, oidcSessionAAD(sessionID))
	if err != nil {
		return ""
	}
	return string(plain)
}

// browserSessionRow 返回当前浏览器有效会话的数据库行（不续期）；不存在/超时返回 nil。
func (s *Service) browserSessionRow(ctx context.Context, id string) (*model.UserSession, error) {
	if !s.CookieSessionsEnabled() || id == "" {
		return nil, nil
	}
	row, err := s.sessionRepo.Get(ctx, id)
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	now := time.Now()
	if row.ID != id || now.Sub(row.CreatedAt) > s.cookie.maxAbs || now.Sub(row.LastSeenAt) > s.cookie.idle {
		return nil, nil
	}
	return row, nil
}

// OIDCLogoutIDToken 取出该浏览器 OIDC 会话保存的 id_token（RP-Initiated Logout 的
// id_token_hint）。非 OIDC 会话、issuer 不符或密文不可解一律返回空串。
func (s *Service) OIDCLogoutIDToken(ctx context.Context, id string) string {
	row, err := s.browserSessionRow(ctx, id)
	if err != nil || row == nil || row.Source != model.SessionSourceOIDC || row.OIDCIDToken == "" {
		return ""
	}
	if !s.MatchesOIDCIssuer(row.OIDCIssuer) {
		return ""
	}
	return s.openSessionIDToken(row.ID, row.OIDCIDToken)
}

// OIDCStatus 返回给前端的登录入口形态（GET /api/v1/auth/oidc/status）。
func (s *Service) OIDCStatus(requestOrigin string) map[string]any {
	enabled := s.OIDCEnabled()
	if enabled && strings.TrimSpace(s.oidc.RedirectURL) == "" {
		_, err := s.resolveRedirectURI(requestOrigin)
		enabled = err == nil
	}
	return map[string]any{
		"enabled": enabled,
		"issuer":  s.oidc.IssuerURL,
	}
}

// oidcStack 惰性构造 discovery provider + oauth2 配置（成功才缓存——
// IdP 暂时不可用时不把失败固化，下次请求重试发现）。
// 并发首次登录只允许一个协程拉取 discovery，其余等待同一结果（合并惊群）；
// 等待方支持 ctx 取消；发现请求用独立超时上下文，单个调用方取消不毒化其他等待者。
func (s *Service) oidcStack(ctx context.Context) (*oidcRPProvider, *oauth2.Config, error) {
	if !s.OIDCEnabled() {
		return nil, nil, oidcError(OIDCErrSSODisabled, apperrors.Forbidden("OIDC login is disabled"))
	}
	for {
		s.oidcMu.Lock()
		if s.oidcProvider != nil {
			provider, cfg := s.oidcProvider, s.oidcOAuth
			s.oidcMu.Unlock()
			return provider, cfg, nil
		}
		if wait := s.oidcFetching; wait != nil {
			s.oidcMu.Unlock()
			select {
			case <-wait:
				continue
			case <-ctx.Done():
				return nil, nil, oidcError(OIDCErrProviderUnavailable, apperrors.Wrap(apperrors.CodeInternalError,
					"oidc discovery wait canceled", ctx.Err()))
			}
		}
		fetch := make(chan struct{})
		s.oidcFetching = fetch
		s.oidcMu.Unlock()

		discoveryCtx, cancel := context.WithTimeout(context.Background(), oidcDiscoveryTimeout)
		provider, err := newOIDCProvider(discoveryCtx, s.oidc.IssuerURL)
		cancel()

		var cfg *oauth2.Config
		if err == nil {
			cfg = &oauth2.Config{
				ClientID:     s.oidc.ClientID,
				ClientSecret: s.oidc.ClientSecret,
				Endpoint:     provider.Endpoint(),
				RedirectURL:  s.oidc.RedirectURL,
				Scopes:       s.oidcScopes(),
			}
		}
		s.oidcMu.Lock()
		if err == nil {
			s.oidcProvider, s.oidcOAuth = provider, cfg
		}
		s.oidcFetching = nil
		close(fetch)
		s.oidcMu.Unlock()
		if err != nil {
			return nil, nil, oidcError(OIDCErrProviderUnavailable, apperrors.Wrap(apperrors.CodeInternalError,
				"oidc discovery failed", err))
		}
		return provider, cfg, nil
	}
}

// OIDCAuthorizeURL 生成跳转 IdP 的授权地址、待写入浏览器 Cookie 的 state
// 密文与会话 state 值（调用方据此派生 Cookie 名并 Set-Cookie，见 parity/oidc.go）。
// 选定的 redirect_uri 与校验后的 return_to 一并加密写入 state，回调换票只使用
// state 内保存的 redirect_uri（不重算，避免代理/主机差异失配）。
func (s *Service) OIDCAuthorizeURL(ctx context.Context, opts ...OIDCAuthorizeOption) (authURL, sealedState, state string, err error) {
	var opt OIDCAuthorizeOption
	if len(opts) > 0 {
		opt = opts[0]
	}
	if !s.OIDCEnabled() {
		return "", "", "", oidcError(OIDCErrSSODisabled, apperrors.Forbidden("OIDC login is disabled"))
	}
	redirectURI, err := s.resolveRedirectURI(opt.RequestOrigin)
	if err != nil {
		return "", "", "", err
	}
	_, cfg, err := s.oidcStack(ctx)
	if err != nil {
		return "", "", "", err
	}
	returnTo := SanitizeReturnTo(opt.ReturnTo)
	state, err = oidcRandomToken()
	if err != nil {
		return "", "", "", apperrors.New(apperrors.CodeInternalError, "generate state failed")
	}
	nonce, err := oidcRandomToken()
	if err != nil {
		return "", "", "", apperrors.New(apperrors.CodeInternalError, "generate nonce failed")
	}
	verifier, err := oidcRandomToken()
	if err != nil {
		return "", "", "", apperrors.New(apperrors.CodeInternalError, "generate code verifier failed")
	}
	sealed, err := s.sealOIDCState(oidcState{
		State: state, Nonce: nonce, Verifier: verifier,
		RedirectURI: redirectURI, ReturnTo: returnTo, CreatedAt: time.Now(),
	})
	if err != nil {
		return "", "", "", apperrors.New(apperrors.CodeInternalError, "seal state failed")
	}
	sum := sha256.Sum256([]byte(verifier))
	challenge := base64.RawURLEncoding.EncodeToString(sum[:])
	// AuthCodeURL 使用配置副本的 RedirectURL（与 state 内保存值一致）。
	authCfg := *cfg
	authCfg.RedirectURL = redirectURI
	return authCfg.AuthCodeURL(state,
		oauth2.SetAuthURLParam("nonce", nonce),
		oauth2.SetAuthURLParam("code_challenge", challenge),
		oauth2.SetAuthURLParam("code_challenge_method", "S256"),
	), sealed, state, nil
}

// OIDCCallbackResult 回调成功后的完整结果（含站内回跳目标）。
type OIDCCallbackResult struct {
	View     *View
	Token    string
	Meta     TokenMeta
	ReturnTo string
	// OIDCIDToken IdP 签发的 id_token 原文，仅用于会话内加密保存作登出 hint。
	OIDCIDToken string
}

// OIDCCallbackResult 解封并校验 state Cookie（与 query state 比对、TTL、篡改拒绝）→
// PKCE 换 token（redirect_uri 只用 state 内保存值）→ 验签 + nonce 比对 → 用户映射
// → 签发 JWT（Src=oidc，入 jti 吊销索引）。sealedState 来自回调请求携带的
// OIDCStateCookieNameFor(state) Cookie。失败错误带 OIDCError 错误码。
func (s *Service) OIDCCallbackResult(ctx context.Context, code, state, sealedState string) (*OIDCCallbackResult, error) {
	var res *OIDCCallbackResult
	if !s.OIDCEnabled() {
		return nil, oidcError(OIDCErrSSODisabled, apperrors.Forbidden("OIDC login is disabled"))
	}
	// state 必须与 Cookie 内密文一致、未过期、且不可被篡改（伪造/篡改一律 state_invalid）。
	if strings.TrimSpace(state) == "" || strings.TrimSpace(sealedState) == "" {
		return nil, oidcError(OIDCErrStateInvalid, apperrors.Unauthorized("invalid or expired state"))
	}
	rec, err := s.openOIDCState(sealedState)
	if err != nil || subtle.ConstantTimeCompare([]byte(rec.State), []byte(state)) != 1 {
		return nil, oidcError(OIDCErrStateInvalid, apperrors.Unauthorized("invalid or expired state"))
	}
	// state 验真后即保留回跳目标：后续缺 code/换票/验签失败时回调页仍能带着
	// redirect 展示重试入口，不让用户丢掉原深链。
	res = &OIDCCallbackResult{ReturnTo: SanitizeReturnTo(rec.ReturnTo)}
	if strings.TrimSpace(code) == "" {
		return res, oidcError(OIDCErrExchangeFailed, apperrors.BadRequest("code is required"))
	}
	provider, cfg, err := s.oidcStack(ctx)
	if err != nil {
		return res, err
	}
	redirectURI := strings.TrimSpace(rec.RedirectURI)
	if redirectURI == "" {
		return res, oidcError(OIDCErrInternal, apperrors.New(apperrors.CodeInternalError, "oidc redirect_uri missing in state"))
	}
	exchangeCfg := *cfg
	exchangeCfg.RedirectURL = redirectURI
	// PKCE：换 token 时带上 code_verifier，IdP 侧校验与授权请求一致。
	token, err := exchangeCfg.Exchange(ctx, code, oauth2.VerifierOption(rec.Verifier))
	if err != nil {
		return res, oidcError(classifyOIDCExchangeError(err),
			apperrors.Unauthorized("oidc code exchange failed: "+err.Error()))
	}
	rawIDToken, ok := token.Extra("id_token").(string)
	if !ok || rawIDToken == "" {
		return res, oidcError(OIDCErrIDTokenInvalid, apperrors.Unauthorized("id_token missing"))
	}
	verified, err := provider.verifyToken(ctx, rawIDToken, s.oidc.ClientID)
	if err != nil {
		return res, oidcError(OIDCErrIDTokenInvalid, apperrors.Unauthorized("invalid id_token: "+err.Error()))
	}
	claims := verified.Claims
	// nonce 必须与授权请求一致（防 IdP/中间人重放旧 id_token）。
	if got, _ := claims["nonce"].(string); got == "" || got != rec.Nonce {
		return res, oidcError(OIDCErrIDTokenInvalid, apperrors.Unauthorized("nonce mismatch"))
	}
	// zeus 对接标准 §4.1.5：用 UserInfo 核对 sub 与 ID Token 一致（令牌只留后端）。
	if err := s.verifyUserInfoSub(ctx, provider.discovery.UserinfoEndpoint, token.AccessToken, verified.Subject); err != nil {
		return res, err
	}
	issuer := verified.Issuer
	if issuer == "" {
		issuer, _ = claims["iss"].(string)
	}
	sid, _ := claims["sid"].(string)
	user, err := s.upsertOIDCUser(ctx, issuer, verified.Subject, claims)
	if err != nil {
		return res, err
	}
	// 与口令登录同一套签发路径：jti 恒写入、Src=oidc、进批量吊销索引。
	tokenStr, meta, err := s.issue(ctx, user, TokenSourceOIDC)
	if err != nil {
		return res, oidcError(OIDCErrInternal, apperrors.New(apperrors.CodeInternalError, "issue token failed"))
	}
	meta.OIDCIssuer, meta.OIDCSub, meta.OIDCSID = issuer, verified.Subject, sid
	res.View, res.Token, res.Meta, res.OIDCIDToken = toView(user), tokenStr, meta, rawIDToken
	return res, nil
}

// verifyUserInfoSub 调用 OIDC UserInfo（Bearer access_token）并核对 sub 与 ID Token 一致
// （zeus 对接标准 §4.1 步骤 5）。网络/非 200/解析失败 → provider_unavailable；
// sub 不一致 → id_token_invalid（不建立会话）。原始细节只进服务端日志，不外泄给浏览器。
func (s *Service) verifyUserInfoSub(ctx context.Context, endpoint, accessToken, expectedSub string) error {
	if strings.TrimSpace(accessToken) == "" {
		return oidcError(OIDCErrExchangeFailed, apperrors.Unauthorized("oidc token response missing access_token"))
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return oidcError(OIDCErrProviderUnavailable, apperrors.Wrap(apperrors.CodeInternalError, "oidc userinfo request build failed", err))
	}
	req.Header.Set("Authorization", "Bearer "+accessToken)
	req.Header.Set("Accept", "application/json")
	resp, err := oidcHTTPClient.Do(req)
	if err != nil {
		return oidcError(OIDCErrProviderUnavailable, apperrors.Wrap(apperrors.CodeInternalError, "oidc userinfo request failed", err))
	}
	defer func() { _ = resp.Body.Close() }()
	const maxUserInfoBody = 1 << 20
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxUserInfoBody+1))
	if err != nil || resp.StatusCode != http.StatusOK || len(body) > maxUserInfoBody {
		return oidcError(OIDCErrProviderUnavailable, apperrors.New(apperrors.CodeInternalError, "oidc userinfo unavailable"))
	}
	var info struct {
		Sub string `json:"sub"`
	}
	if err := json.Unmarshal(body, &info); err != nil {
		return oidcError(OIDCErrProviderUnavailable, apperrors.Wrap(apperrors.CodeInternalError, "oidc userinfo decode failed", err))
	}
	if subtle.ConstantTimeCompare([]byte(info.Sub), []byte(expectedSub)) != 1 {
		return oidcError(OIDCErrIDTokenInvalid, apperrors.Unauthorized("oidc userinfo sub mismatch"))
	}
	return nil
}

// OIDCStateReturnTo 从已验真的加密 state Cookie 中取出回跳路径（不改动 Cookie）；
// 用于 IdP 回调带 error（如用户取消授权）但 state 仍可解封的场景，让回调页重试
// 时保留原 redirect。state 缺失/篡改/过期一律返回空串。
func (s *Service) OIDCStateReturnTo(state, sealedState string) string {
	if strings.TrimSpace(state) == "" || strings.TrimSpace(sealedState) == "" {
		return ""
	}
	rec, err := s.openOIDCState(sealedState)
	if err != nil || subtle.ConstantTimeCompare([]byte(rec.State), []byte(state)) != 1 {
		return ""
	}
	return SanitizeReturnTo(rec.ReturnTo)
}

// upsertOIDCUser 用户映射（Q2 已定案：默认 JIT 新用户，禁止 email 自动绑定）：
// 身份主键为 (issuer, sub)（OIDC Core §5.7）——不同 issuer 的同一 sub 视为
// 不同身份，不会关联到已有账号。
//  1. (issuer, sub) 已绑定 → 直接用（禁用账号拒绝；不做任何 claim 提权）；
//  2. 显式开启 AUTH_OIDC_LINK_BY_EMAIL 且 email 命中本地账号 → 条件绑定
//     （仅限普通 active 且未绑定的账号；超管、已绑其他身份、禁用账号一律拒绝；
//     条件更新防并发覆盖）；
//  3. 都没有 → JIT 建普通用户：用户名 = email（冲突退避 local-part-N），
//     口令为随机 bcrypt（不可登录，OIDC 用户只能走统一身份）；
//     不从 claim 推导任何管理员角色（zeus 不发角色/groups claim）。
func (s *Service) upsertOIDCUser(ctx context.Context, issuer, sub string, claims map[string]any) (*model.User, error) {
	if issuer == "" || sub == "" {
		return nil, oidcError(OIDCErrIDTokenInvalid, apperrors.Unauthorized("id_token identity missing"))
	}
	emailClaim := s.oidc.EmailClaim
	if emailClaim == "" {
		emailClaim = "email"
	}
	email, _ := claims[emailClaim].(string)
	email = strings.TrimSpace(strings.ToLower(email))
	// Zeus 的 profile 提供 preferred_username / nickname；只在首次建户时取用。
	var profileName string
	for _, key := range []string{"preferred_username", "nickname"} {
		v, _ := claims[key].(string)
		if profileName = strings.TrimSpace(v); profileName != "" {
			break
		}
	}

	// 1. (issuer, sub) 绑定优先。
	user, err := s.users.GetByOIDCIdentity(ctx, issuer, sub)
	if err == nil {
		if user.Status != model.UserStatusActive {
			return nil, oidcError(OIDCErrAccountDisabled, apperrors.Forbidden("user is disabled"))
		}
		return user, nil
	}
	if !errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, oidcError(OIDCErrInternal, apperrors.Wrap(apperrors.CodeDBError, "database error", err))
	}
	// 2. email 自动绑定：缺省关闭（zeus 不声明 email 已验证，防账号接管）；
	//    显式开启时也只绑定普通 active 账号。
	if s.oidc.LinkByEmail && email != "" {
		candidate, err := s.users.GetByEmail(ctx, email)
		if err == nil {
			if candidate.IsSuperAdmin {
				return nil, oidcError(OIDCErrAccountLinkDenied,
					apperrors.Forbidden("cannot link OIDC identity to an administrator account"))
			}
			if candidate.Status != model.UserStatusActive {
				return nil, oidcError(OIDCErrAccountDisabled, apperrors.Forbidden("user is disabled"))
			}
			if candidate.OIDCSub != nil || candidate.OIDCIssuer != nil {
				return nil, oidcError(OIDCErrAccountLinkDenied,
					apperrors.Conflict("account is already bound to another OIDC identity"))
			}
			bound, err := s.users.BindOIDCIdentity(ctx, candidate.ID, issuer, sub)
			if err != nil {
				return nil, oidcError(OIDCErrInternal,
					apperrors.Wrap(apperrors.CodeDBError, "bind oidc identity failed", err))
			}
			if bound == 0 {
				// 并发窗口内状态已变（被绑走/禁用）：按身份回读，命中同一身份则成功。
				if existing, e2 := s.users.GetByOIDCIdentity(ctx, issuer, sub); e2 == nil {
					if existing.Status != model.UserStatusActive {
						return nil, oidcError(OIDCErrAccountDisabled, apperrors.Forbidden("user is disabled"))
					}
					return existing, nil
				}
				return nil, oidcError(OIDCErrAccountLinkDenied,
					apperrors.Conflict("account changed during OIDC link"))
			}
			candidate.OIDCIssuer, candidate.OIDCSub = &issuer, &sub
			return candidate, nil
		}
		if !errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, oidcError(OIDCErrInternal, apperrors.Wrap(apperrors.CodeDBError, "database error", err))
		}
	}
	// 3. JIT 建户（普通用户，不继承任何 claim 提权）。
	//    users.username 列宽 64：长邮箱（RFC 允许 >64）不能直接透传，否则
	//    MySQL 等严格模式建户失败；按 rune 截断后再走冲突退避。
	username := profileName
	if username == "" {
		username = email
	}
	if username == "" {
		username = "oidc-" + truncateRunes(sub, 12)
	}
	username = s.uniqueOIDCUsername(ctx, username)
	displayName := profileName
	if displayName == "" {
		name, _ := claims["name"].(string) // 兼容其他 IdP
		displayName = strings.TrimSpace(name)
	}
	if displayName == "" {
		displayName, _, _ = strings.Cut(email, "@")
	}
	if displayName == "" {
		displayName = username
	}
	displayName = truncateRunes(displayName, 128)
	// OIDC 用户没有本地口令：存非 bcrypt 哨兵值，本地口令登录路径对非法哈希
	// 快速拒绝（不做无谓的 bcrypt 计算），JIT 建户也不再付出一次 bcrypt 成本。
	created := &model.User{
		Username:     username,
		PasswordHash: oidcPasswordSentinel,
		Email:        truncateRunes(email, 255),
		DisplayName:  displayName,
		IsSuperAdmin: false,
		Status:       model.UserStatusActive,
		OIDCIssuer:   &issuer,
		OIDCSub:      &sub,
	}
	if err := s.users.Create(ctx, created); err != nil {
		// 并发首登同一 (issuer, sub)：唯一索引冲突时回读已绑定用户。
		if existing, e2 := s.users.GetByOIDCIdentity(ctx, issuer, sub); e2 == nil {
			if existing.Status != model.UserStatusActive {
				return nil, oidcError(OIDCErrAccountDisabled, apperrors.Forbidden("user is disabled"))
			}
			return existing, nil
		}
		return nil, oidcError(OIDCErrInternal, apperrors.Wrap(apperrors.CodeDBError, "create user failed", err))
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

// OIDCBackChannelLogout 处理 IdP 发来的 back-channel logout token：
// 校验 typ=logout+jwt、RS256 签名、iss、aud 含本 client_id、exp/iat、events、
// 禁 nonce、jti 去重（跨副本账本，重放幂等无副作用）。吊销作用域按 sid 精确
// 定位 OIDC 会话（并联动该会话签发的 JWT），保留其他设备与本地口令会话；
// 仅在 sid 缺失时按 (iss, sub) 降级吊销该用户的 OIDC 会话。未知会话幂等成功。
func (s *Service) OIDCBackChannelLogout(ctx context.Context, rawToken string) error {
	if !s.OIDCEnabled() {
		return apperrors.Forbidden("OIDC login is disabled")
	}
	provider, _, err := s.oidcStack(ctx)
	if err != nil {
		return err
	}
	// aud 必须指向本 client（OIDC Back-Channel Logout §2.6）；iss/exp/签名
	// 仍由 Verifier 强制。typ 从验签后的 header 读取（去掉验签前的重复解析）。
	verified, err := provider.verifyToken(ctx, rawToken, s.oidc.ClientID)
	if err != nil {
		return apperrors.Unauthorized("invalid logout token: " + err.Error())
	}
	if typ, _ := verified.Header["typ"].(string); typ != "logout+jwt" {
		return apperrors.Unauthorized("invalid logout token type")
	}
	if verified.IssuedAt.IsZero() {
		return apperrors.Unauthorized("logout token missing iat")
	}
	claims := verified.Claims
	// Back-Channel Logout §2.4：logout token 绝不得包含 nonce。
	if _, hasNonce := claims["nonce"]; hasNonce {
		return apperrors.Unauthorized("logout token must not contain nonce")
	}
	events, _ := claims["events"].(map[string]any)
	if _, ok := events[backChannelLogoutEvent].(map[string]any); !ok {
		return apperrors.Unauthorized("logout token missing back-channel-logout event")
	}
	jti, _ := claims["jti"].(string)
	if jti == "" {
		return apperrors.Unauthorized("logout token missing jti")
	}
	expiresAt := time.Now().Add(5 * time.Minute)
	if !verified.ExpiresAt.IsZero() {
		expiresAt = verified.ExpiresAt
	}
	issuer := verified.Issuer
	if issuer == "" {
		issuer, _ = claims["iss"].(string)
	}
	sid, _ := claims["sid"].(string)
	sub := verified.Subject
	if sub == "" {
		sub, _ = claims["sub"].(string)
	}
	if sid == "" && sub == "" {
		return apperrors.Unauthorized("logout token missing sid and sub")
	}
	rows, err := s.oidcRepo.ApplyLogout(ctx, jti, expiresAt, issuer, sid, sub)
	if err != nil {
		return apperrors.Wrap(apperrors.CodeDBError, "apply oidc logout failed", err)
	}
	s.invalidateSessionTokens(ctx, rows)
	// 过期 jti 清理按分钟节流（每次通知都全表 DELETE 属于写放大）。
	now := time.Now()
	if last := s.oidcCleanupAt.Load(); now.Unix()-last >= 60 && s.oidcCleanupAt.CompareAndSwap(last, now.Unix()) {
		_ = s.oidcRepo.CleanupLogoutJTI(ctx, now)
	}
	return nil
}

// MatchesOIDCIssuer checks the currently enabled issuer byte for byte.
func (s *Service) MatchesOIDCIssuer(issuer string) bool {
	return s.OIDCEnabled() && issuer != "" && issuer == s.oidc.IssuerURL
}
