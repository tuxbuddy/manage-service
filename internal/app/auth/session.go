// session.go 控制台 Cookie 会话（issue #3 / manage-frontend#3 后端配套）。
//
// 会话 Cookie 存不透明会话 ID（非 JWT 明文），会话记录存数据库（user_sessions）：
// 登录/校验/吊销在任意副本间共享（多副本部署与滚动发版不掉登录）、支持空闲
// 滑动续期与绝对过期、登出/禁用/back-channel 立即删行失效。记录同时保存登录
// 来源与 OIDC 身份元数据（issuer/sub/sid/jti），用于按 sid 精确吊销 OIDC 会话
// 而保留其他设备与本地口令会话。
package auth

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/oekit/logx"
	"gorm.io/gorm"

	"github.com/tuxbuddy/manage-service/internal/conf"
	apperrors "github.com/tuxbuddy/manage-service/internal/pkg/errors"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

const (
	// SessionSourceOIDC / SessionSourcePassword 会话登录来源枚举（同 model 常量）。
	SessionSourceOIDC     = model.SessionSourceOIDC
	SessionSourcePassword = model.SessionSourcePassword

	// CSRFHeaderName 是 CSRF 双提交的请求头名（与前端 CSRF_HEADER_NAME 一致）。
	CSRFHeaderName = "X-CSRF-Token"

	// sessionTokenBytes 会话 ID 与 CSRF 令牌的随机字节数（256 位熵）。
	sessionTokenBytes = 32
	// sessionSweepEvery 每 N 次 Create 顺带清扫一次过期会话。
	sessionSweepEvery = 256
)

// Session 是给传输层用的会话视图（值拷贝）。
type Session struct {
	ID         string    // 不透明会话 ID（Cookie manage_session 的值）
	UserID     uint64    // 所属用户
	CSRFToken  string    // 双提交令牌（Cookie csrf_token 的值，前端回显 X-CSRF-Token）
	Source     string    // 登录来源：password / oidc
	OIDCIssuer string    // OIDC issuer（仅 Source=oidc）
	OIDCSub    string    // OIDC subject（仅 Source=oidc）
	OIDCSID    string    // OIDC 会话标识（仅 Source=oidc）
	TokenJTI   string    // 登录签发的 JWT jti（仅 Source=oidc 用于精确吊销）
	CreatedAt  time.Time // 登录时间（绝对过期基准）
	LastSeen   time.Time // 最近活跃时间（空闲滑动超时基准，校验命中即续期）
}

// SessionMeta 创建会话时的附加元数据（登录来源与 OIDC 身份）。
type SessionMeta struct {
	Source     string
	OIDCIssuer string
	OIDCSub    string
	OIDCSID    string
	TokenJTI   string
	// OIDCIDToken 登录时签发的 id_token（仅 Source=oidc；落库前加密）。
	OIDCIDToken string
}

// cachedSessionJWT 会话级复用的短命 JWT（#100 子项 2）：Cookie 模式此前
// 每个请求现签一枚 HS256（签名本身 µs 级，纯浪费）；按会话缓存、TTL 内
// 复用同一枚。吊销会话即失效（RevokeSession 清缓存；且吊销后下一次请求
// 的 Get 即拒绝，缓存凭据不会再被发放出去）。
type cachedSessionJWT struct {
	token     string
	meta      TokenMeta
	expiresAt time.Time
}

type sessionJWTCache struct {
	mu      sync.Mutex
	entries map[string]cachedSessionJWT
	ttl     time.Duration
}

const (
	sessionJWTCacheTTLDefault = 5 * time.Minute
	sessionJWTCacheMaxEntries = 4096
)

// cookieSettings 是 NewService 时从 conf 固化的生效配置（测试与运行期一致）。
type cookieSettings struct {
	enabled    bool
	secureMode string // auto | always | never
	sameSite   string // lax | strict | none
	idle       time.Duration
	maxAbs     time.Duration
	csrfOn     bool
	csrfExempt map[string]bool
	// touchInterval 滑动续期的最小写入间隔（#100）：<=0 = 每请求续期（旧行为）。
	touchInterval time.Duration
}

// resolveCookieSettings 从全局配置解析 Cookie 会话参数（缺省对齐前端迁移文档：
// 30 分钟滑动 + 12 小时绝对过期；默认关闭保证 storage 模式零变化）。
func resolveCookieSettings(cfg conf.AuthCookieConfig) cookieSettings {
	settings := cookieSettings{
		enabled:    cfg.Enabled,
		secureMode: strings.ToLower(strings.TrimSpace(cfg.SecureMode)),
		sameSite:   strings.ToLower(strings.TrimSpace(cfg.SameSite)),
		idle:       30 * time.Minute,
		maxAbs:     12 * time.Hour,
		csrfOn:     cfg.CSRFEnabled,
		csrfExempt: map[string]bool{},
		// 缺省 60s：空闲超时是分钟级，续期精度足够；<=0 = 每请求续期。
		touchInterval: 60 * time.Second,
	}
	switch settings.secureMode {
	case "auto", "always", "never":
	default:
		settings.secureMode = "auto"
	}
	switch settings.sameSite {
	case "lax", "strict", "none":
	default:
		settings.sameSite = "lax"
	}
	if cfg.IdleMinutes > 0 {
		settings.idle = time.Duration(cfg.IdleMinutes) * time.Minute
	}
	if cfg.MaxHours > 0 {
		settings.maxAbs = time.Duration(cfg.MaxHours) * time.Hour
	}
	// conf 层缺省回填 60；显式 <=0（env/yaml）= 每请求续期（旧行为逃生口）。
	if cfg.TouchIntervalSec > 0 {
		settings.touchInterval = time.Duration(cfg.TouchIntervalSec) * time.Second
	} else if cfg.TouchIntervalSec < 0 {
		settings.touchInterval = 0
	}
	exempt := cfg.CSRFExemptPaths
	if len(exempt) == 0 {
		// 未配置时回落缺省豁免：登录无会话天然在豁免面内，仍显式列出以防
		// skip 列表被改动后误伤登录。
		exempt = []string{"/api/v1/auth/login"}
	}
	for _, p := range exempt {
		if trimmed := strings.TrimSpace(p); trimmed != "" {
			settings.csrfExempt[trimmed] = true
		}
	}
	return settings
}

// CookieSettings 是暴露给传输层的会话 Cookie 生效参数（用于设置 Cookie 属性）。
type CookieSettings struct {
	Enabled    bool
	SecureMode string // auto | always | never
	SameSite   string // lax | strict | none
	// MaxAgeSec 会话 Cookie 浏览器侧 Max-Age（= 服务端绝对过期，单位秒）。
	MaxAgeSec int
}

// CookieSessionsEnabled 报告 Cookie 会话是否启用（登录签发与登出清理共用该开关）。
func (s *Service) CookieSessionsEnabled() bool { return s.cookie.enabled }

// CookieSettings 返回生效配置快照；未启用时 Enabled=false（传输层据此 no-op）。
func (s *Service) CookieSettings() CookieSettings {
	return CookieSettings{
		Enabled:    s.cookie.enabled,
		SecureMode: s.cookie.secureMode,
		SameSite:   s.cookie.sameSite,
		MaxAgeSec:  int(s.cookie.maxAbs / time.Second),
	}
}

// CSRFEnabled 报告写方法的 CSRF 双提交校验是否开启。
func (s *Service) CSRFEnabled() bool { return s.cookie.csrfOn }

// ExemptFromCSRF 判断路径是否豁免 CSRF 校验（精确匹配；GET/HEAD/OPTIONS
// 由传输层按安全方法统一豁免，不在此列）。
func (s *Service) ExemptFromCSRF(path string) bool { return s.cookie.csrfExempt[path] }

// randomToken 生成 32 字节随机数的 URL-safe Base64（无填充）：仅含
// [A-Za-z0-9_-]，hertz SetCookie 的 QueryEscape 不会改写，读取侧无需解码，
// 避免 Cookie 序列化/解析口径不一致。
func randomToken() (string, error) {
	buf := make([]byte, sessionTokenBytes)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}

func sessionFromRecord(rec *model.UserSession, lastSeen time.Time) *Session {
	return &Session{
		ID:         rec.ID,
		UserID:     rec.UserID,
		CSRFToken:  rec.CSRFToken,
		Source:     rec.Source,
		OIDCIssuer: rec.OIDCIssuer,
		OIDCSub:    rec.OIDCSub,
		OIDCSID:    rec.OIDCSID,
		TokenJTI:   rec.TokenJTI,
		CreatedAt:  rec.CreatedAt,
		LastSeen:   lastSeen,
	}
}

// CreateSession 登录成功后创建服务端会话：不透明会话 ID + CSRF 双提交令牌。
// meta 可携带登录来源与 OIDC 身份元数据。只在 AUTH_COOKIE_ENABLED 时由登录
// handler 调用；存储故障返回错误（调用方 fail-closed，不得假装登录成功）。
func (s *Service) CreateSession(userID uint64, metas ...SessionMeta) (*Session, error) {
	if userID == 0 {
		return nil, apperrors.BadRequest("user id required for session")
	}
	meta := SessionMeta{Source: model.SessionSourcePassword}
	if len(metas) > 0 {
		meta = metas[0]
	}
	if meta.Source == "" {
		meta.Source = model.SessionSourcePassword
	}
	if meta.Source != model.SessionSourceOIDC {
		// 非 OIDC 会话不携带 OIDC 元数据，避免 back-channel 误匹配。
		meta.OIDCIssuer, meta.OIDCSub, meta.OIDCSID, meta.TokenJTI, meta.OIDCIDToken = "", "", "", "", ""
	}
	sid, err := randomToken()
	if err != nil {
		return nil, apperrors.New(apperrors.CodeInternalError, "generate session id failed")
	}
	csrf, err := randomToken()
	if err != nil {
		return nil, apperrors.New(apperrors.CodeInternalError, "generate csrf token failed")
	}
	sealedIDToken := ""
	if meta.Source == model.SessionSourceOIDC && meta.OIDCIDToken != "" {
		if sealedIDToken, err = s.sealSessionIDToken(sid, meta.OIDCIDToken); err != nil {
			return nil, apperrors.New(apperrors.CodeInternalError, "seal oidc id_token failed")
		}
	}
	now := time.Now()
	rec := &model.UserSession{
		ID:          sid,
		UserID:      userID,
		CSRFToken:   csrf,
		Source:      meta.Source,
		OIDCIssuer:  meta.OIDCIssuer,
		OIDCSub:     meta.OIDCSub,
		OIDCSID:     meta.OIDCSID,
		TokenJTI:    meta.TokenJTI,
		OIDCIDToken: sealedIDToken,
		CreatedAt:   now,
		LastSeenAt:  now,
	}
	if err := s.sessionRepo.Create(context.Background(), rec); err != nil {
		return nil, apperrors.Wrap(apperrors.CodeDBError, "create session failed", err)
	}
	if s.sessionCreates.Add(1)%sessionSweepEvery == 0 {
		s.sweepExpiredSessions(now)
	}
	return sessionFromRecord(rec, now), nil
}

// ValidateSession 校验会话并返回当前用户：绝对过期/空闲滑动超时/用户状态
// 任一不满足即吊销并拒绝；命中则滑动续期（lastSeen 前移）。
func (s *Service) ValidateSession(ctx context.Context, sid string) (*Session, *model.User, error) {
	unauthorized := func() (*Session, *model.User, error) {
		return nil, nil, apperrors.Unauthorized("invalid or expired session")
	}
	if sid == "" {
		return unauthorized()
	}
	rec, err := s.sessionRepo.Get(ctx, sid)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return unauthorized()
		}
		return nil, nil, apperrors.Wrap(apperrors.CodeDBError, "database error", err)
	}
	now := time.Now()
	if now.Sub(rec.CreatedAt) > s.cookie.maxAbs || now.Sub(rec.LastSeenAt) > s.cookie.idle {
		_ = s.sessionRepo.Delete(ctx, sid) // 过期：到点即回收
		return unauthorized()
	}
	// 滑动续期节流（#100）：窗口内的请求跳过 UPDATE——Cookie 模式此前每个
	// 控制台请求都写一次库，与 agent 写路径抢 SQLite 写锁。会话行一旦被并发
	// 吊销，下一次请求的 Get 即 NotFound 拒绝，吊销语义不受节流影响。
	// touchInterval <= 0 = 每请求续期（旧行为）。
	if s.cookie.touchInterval <= 0 || now.Sub(rec.LastSeenAt) >= s.cookie.touchInterval {
		touched, err := s.sessionRepo.Touch(ctx, sid, now) // 滑动续期
		if err != nil {
			return nil, nil, apperrors.Wrap(apperrors.CodeDBError, "database error", err)
		}
		if !touched { // 校验与并发吊销竞态：记录已不在
			return unauthorized()
		}
	}
	user, err := s.loadAuthUserCached(ctx, rec.UserID)
	if err != nil {
		return nil, nil, apperrors.Wrap(apperrors.CodeDBError, "database error", err)
	}
	if user == nil {
		_ = s.sessionRepo.Delete(ctx, sid) // 用户已删除：存量会话一并回收
		return unauthorized()
	}
	if user.Status != model.UserStatusActive {
		_ = s.sessionRepo.Delete(ctx, sid) // 被禁用用户：会话立即失效（与 Bearer 语义一致）
		return nil, nil, apperrors.Forbidden("user is disabled")
	}
	return sessionFromRecord(rec, now), user, nil
}

// BrowserSession 读取当前浏览器的登录方法与会话视图（不续期），供状态查询与
// 登出 hint 读取；无效/过期返回 nil。
func (s *Service) BrowserSession(ctx context.Context, id string) (*Session, error) {
	row, err := s.browserSessionRow(ctx, id)
	if err != nil || row == nil {
		return nil, err
	}
	return sessionFromRecord(row, row.LastSeenAt), nil
}

// RevokeSession 吊销会话（登出/服务端踢出）；幂等，未知 ID 静默成功。
// 同时失效该会话的复用 JWT 缓存（#100 子项 2）。
func (s *Service) RevokeSession(sid string) {
	if s.sessionJWTs != nil {
		s.sessionJWTs.mu.Lock()
		delete(s.sessionJWTs.entries, sid)
		s.sessionJWTs.mu.Unlock()
	}
	if sid == "" {
		return
	}
	if err := s.sessionRepo.Delete(context.Background(), sid); err != nil {
		logx.Warn("revoke session failed", logx.ErrKey, err)
	}
}

// RevokeUserSessions 整批吊销某用户名下全部服务端会话（改密/禁用/删用户联动）。
// 返回吊销数量。
func (s *Service) RevokeUserSessions(userID uint64) int {
	if userID == 0 {
		return 0
	}
	n, err := s.sessionRepo.DeleteByUser(context.Background(), userID)
	if err != nil {
		logx.Warn("revoke user sessions failed", logx.ErrKey, err)
		return 0
	}
	return int(n)
}

// RevokeSessionsByOIDCSID 按 OIDC sid 精确吊销该设备的 OIDC 会话，并联动吊销
// 该会话登录时签发的 JWT（jti）；其他设备与本地口令会话不受影响。
func (s *Service) RevokeSessionsByOIDCSID(ctx context.Context, issuer, sid string) int {
	if issuer == "" || sid == "" {
		return 0
	}
	rows, err := s.sessionRepo.ListByOIDCSID(ctx, issuer, sid)
	if err != nil {
		logx.Warn("list OIDC sessions by sid failed", logx.ErrKey, err)
		return 0
	}
	return s.revokeSessionRows(ctx, rows)
}

// RevokeSessionsByOIDCIdentity 按 (issuer, sub) 吊销该用户的全部 OIDC 会话
// （logout token 缺 sid 时的降级路径；仍保留本地口令会话）。
func (s *Service) RevokeSessionsByOIDCIdentity(ctx context.Context, issuer, sub string) int {
	if issuer == "" || sub == "" {
		return 0
	}
	rows, err := s.sessionRepo.ListByOIDCIdentity(ctx, issuer, sub)
	if err != nil {
		logx.Warn("list OIDC sessions by identity failed", logx.ErrKey, err)
		return 0
	}
	return s.revokeSessionRows(ctx, rows)
}

// invalidateSessionTokens follows the committed deletion of browser sessions.
func (s *Service) invalidateSessionTokens(ctx context.Context, rows []model.UserSession) {
	expiresAt := time.Now().Add(s.ttl)
	for _, row := range rows {
		if s.sessionJWTs != nil {
			s.sessionJWTs.mu.Lock()
			delete(s.sessionJWTs.entries, row.ID)
			s.sessionJWTs.mu.Unlock()
		}
		if row.TokenJTI != "" {
			s.revocations.revoke(ctx, row.TokenJTI, row.UserID, expiresAt)
		}
	}
}

// revokeSessionRows 删除会话行并吊销各自关联的 JWT jti（按会话精确作用域）。
func (s *Service) revokeSessionRows(ctx context.Context, rows []model.UserSession) int {
	if len(rows) == 0 {
		return 0
	}
	s.invalidateSessionTokens(ctx, rows)
	ids := make([]string, 0, len(rows))
	for _, row := range rows {
		ids = append(ids, row.ID)
	}
	n, err := s.sessionRepo.DeleteIDs(ctx, ids)
	if err != nil {
		logx.Warn("delete OIDC sessions failed", logx.ErrKey, err)
		return 0
	}
	return int(n)
}

// sweepExpiredSessions 清扫已过期会话（Create 达到节奏时顺带触发）。
func (s *Service) sweepExpiredSessions(now time.Time) {
	if _, err := s.sessionRepo.DeleteExpired(context.Background(), now, s.cookie.idle, s.cookie.maxAbs); err != nil {
		logx.Warn("sweep expired sessions failed", logx.ErrKey, err)
	}
}

// CSRFTokenValid 校验 CSRF 双提交（常量时间比对）：
//  1. 头 X-CSRF-Token 与 Cookie csrf_token 一致（双提交本体）；
//  2. 两者均与会话存储的令牌一致（登出/吊销后旧令牌立即失效）。
//
// 任一为空或不一致即拒绝；比较用 subtle.ConstantTimeCompare 防时序侧信道。
func (s *Service) CSRFTokenValid(sess *Session, headerValue, cookieValue string) bool {
	if sess == nil || sess.CSRFToken == "" {
		return false
	}
	if headerValue == "" || cookieValue == "" {
		return false
	}
	stored := []byte(sess.CSRFToken)
	return subtle.ConstantTimeCompare([]byte(headerValue), []byte(cookieValue)) == 1 &&
		subtle.ConstantTimeCompare([]byte(headerValue), stored) == 1
}

// SessionJWT 返回该会话当前可用的短命 JWT（#100 子项 2）：TTL 内复用缓存
// 中的同一枚，过期或缓存关闭（ttl<=0）时现签。仅服务端内部使用——客户端
// 不持有（Cookie 会话不落 JWT）。
func (s *Service) SessionJWT(sid string, user *model.User) (string, TokenMeta) {
	if s.sessionJWTs == nil || s.sessionJWTs.ttl <= 0 {
		token, meta, err := s.IssueToken(context.Background(), user)
		if err != nil {
			return "", TokenMeta{}
		}
		return token, meta
	}
	now := time.Now()
	s.sessionJWTs.mu.Lock()
	defer s.sessionJWTs.mu.Unlock()
	if c, ok := s.sessionJWTs.entries[sid]; ok && now.Before(c.expiresAt) {
		return c.token, c.meta
	}
	if len(s.sessionJWTs.entries) >= sessionJWTCacheMaxEntries {
		// 粗 prune：过期项先删；仍满则整体重置（可接受的极端路径）。
		for k, c := range s.sessionJWTs.entries {
			if now.After(c.expiresAt) {
				delete(s.sessionJWTs.entries, k)
			}
		}
		if len(s.sessionJWTs.entries) >= sessionJWTCacheMaxEntries {
			s.sessionJWTs.entries = map[string]cachedSessionJWT{}
		}
	}
	token, meta, err := s.IssueToken(context.Background(), user)
	if err != nil {
		return "", TokenMeta{}
	}
	s.sessionJWTs.entries[sid] = cachedSessionJWT{
		token: token, meta: meta, expiresAt: now.Add(s.sessionJWTs.ttl),
	}
	return token, meta
}
