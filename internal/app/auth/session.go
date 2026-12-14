// session.go 控制台 Cookie 会话（issue #3 / manage-frontend#3 后端配套）。
//
// 会话 Cookie 存不透明会话 ID（非 JWT 明文），会话记录在服务端内存存储：
// 可吊销（登出/禁用用户即时失效）、空闲超时滑动续期、绝对过期——这是前端
// docs/auth-cookie-migration.md 验收标准 #2 的前提。会话签发/校验必须落在
// 同一 Service 实例（Default 单例）上，才能与认证缓存、防爆破锁保持一致。
//
// 多副本部署注意：会话为进程内存储，重启/多副本场景需会话粘滞或后续引入
// 共享存储（Redis）；本地开发与单副本控制面不受影响。
package auth

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/tuxbuddy/manage-service/internal/conf"
	apperrors "github.com/tuxbuddy/manage-service/internal/pkg/errors"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

const (
	// CSRFHeaderName 是 CSRF 双提交的请求头名（与前端 CSRF_HEADER_NAME 一致）。
	CSRFHeaderName = "X-CSRF-Token"

	// sessionTokenBytes 会话 ID 与 CSRF 令牌的随机字节数（256 位熵）。
	sessionTokenBytes = 32
	// maxLiveSessions 会话数软上限：达到后触发一次过期清扫（尽力回收，
	// 控制面登录频率下足够；不做强制淘汰以免挤掉活跃会话）。
	maxLiveSessions = 8192
	// sessionSweepEvery 每 N 次 Create 顺带清扫一次过期会话。
	sessionSweepEvery = 256
)

// Session 是给传输层用的会话视图（值拷贝，不含内部锁）。
type Session struct {
	ID        string    // 不透明会话 ID（Cookie manage_session 的值）
	UserID    uint64    // 所属用户
	CSRFToken string    // 双提交令牌（Cookie csrf_token 的值，前端回显 X-CSRF-Token）
	CreatedAt time.Time // 登录时间（绝对过期基准）
	LastSeen  time.Time // 最近活跃时间（空闲滑动超时基准，校验命中即续期）
}

// cookieSettings 是 NewService 时从 conf 固化的生效配置（测试与运行期一致）。
type cookieSettings struct {
	enabled    bool
	secureMode string // auto | always | never
	sameSite   string // lax | strict | none
	idle       time.Duration
	maxAbs     time.Duration
	csrfOn     bool
	csrfExempt map[string]bool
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

// sessionRecord 是会话存储的内部记录（字段小写不外泄）。
type sessionRecord struct {
	id        string
	userID    uint64
	csrfToken string
	createdAt time.Time
	lastSeen  time.Time
}

// sessionStore 进程内会话存储（RWMutex；会话量 = 控制台登录用户量级）。
type sessionStore struct {
	mu       sync.Mutex
	sessions map[string]*sessionRecord
	// byUser 是 userID → sessionID 反向索引：back-channel 登出联动
	// （issue #23 判据 3）按用户整批吊销会话，无索引就得全表扫。
	byUser  map[uint64]map[string]struct{}
	created int // Create 计数，用于按节奏顺带清扫
}

func newSessionStore() *sessionStore {
	return &sessionStore{
		sessions: make(map[string]*sessionRecord),
		byUser:   make(map[uint64]map[string]struct{}),
	}
}

func (st *sessionStore) add(rec *sessionRecord, sweep func()) {
	st.mu.Lock()
	if st.sessions == nil {
		st.sessions = make(map[string]*sessionRecord)
	}
	if st.byUser == nil {
		st.byUser = make(map[uint64]map[string]struct{})
	}
	st.sessions[rec.id] = rec
	if st.byUser[rec.userID] == nil {
		st.byUser[rec.userID] = make(map[string]struct{})
	}
	st.byUser[rec.userID][rec.id] = struct{}{}
	st.created++
	needSweep := st.created%sessionSweepEvery == 0 || len(st.sessions) >= maxLiveSessions
	st.mu.Unlock()
	// 清扫在锁外调用：sweep 自己加锁，嵌套加锁会死锁（原实现持锁调
	// sweep，第 256 次 CreateSession 必挂——顺手修掉）。
	if needSweep {
		sweep()
	}
}

func (st *sessionStore) get(id string) (*sessionRecord, bool) {
	st.mu.Lock()
	defer st.mu.Unlock()
	rec, ok := st.sessions[id]
	if !ok {
		return nil, false
	}
	// 返回拷贝，避免调用方持有引用绕过锁直接读写。
	cp := *rec
	return &cp, true
}

func (st *sessionStore) touch(id string, now time.Time) {
	st.mu.Lock()
	defer st.mu.Unlock()
	if rec, ok := st.sessions[id]; ok {
		rec.lastSeen = now
	}
}

func (st *sessionStore) del(id string) {
	st.mu.Lock()
	defer st.mu.Unlock()
	st.delLocked(id)
}

// delLocked 删除会话并同步反向索引（调用方须已持 st.mu）。
func (st *sessionStore) delLocked(id string) {
	rec, ok := st.sessions[id]
	if !ok {
		return
	}
	delete(st.sessions, id)
	if set, ok := st.byUser[rec.userID]; ok {
		delete(set, id)
		if len(set) == 0 {
			delete(st.byUser, rec.userID)
		}
	}
}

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

// CreateSession 登录成功后创建服务端会话：不透明会话 ID + CSRF 双提交令牌。
// 只在 AUTH_COOKIE_ENABLED 时由登录 handler 调用。
func (s *Service) CreateSession(userID uint64) (*Session, error) {
	if userID == 0 {
		return nil, apperrors.BadRequest("user id required for session")
	}
	sid, err := randomToken()
	if err != nil {
		return nil, apperrors.New(apperrors.CodeInternalError, "generate session id failed")
	}
	csrf, err := randomToken()
	if err != nil {
		return nil, apperrors.New(apperrors.CodeInternalError, "generate csrf token failed")
	}
	now := time.Now()
	rec := &sessionRecord{
		id:        sid,
		userID:    userID,
		csrfToken: csrf,
		createdAt: now,
		lastSeen:  now,
	}
	s.sessions.add(rec, func() { s.sweepExpiredSessions(now) })
	return &Session{
		ID:        rec.id,
		UserID:    rec.userID,
		CSRFToken: rec.csrfToken,
		CreatedAt: rec.createdAt,
		LastSeen:  rec.lastSeen,
	}, nil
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
	rec, ok := s.sessions.get(sid)
	if !ok {
		return unauthorized()
	}
	now := time.Now()
	if now.Sub(rec.createdAt) > s.cookie.maxAbs {
		s.RevokeSession(sid) // 绝对过期：到点即回收
		return unauthorized()
	}
	if now.Sub(rec.lastSeen) > s.cookie.idle {
		s.RevokeSession(sid) // 空闲超时：会话即吊销，Cookie 即使被复制也已失效
		return unauthorized()
	}
	s.sessions.touch(sid, now) // 滑动续期
	user, err := s.userCache.GetOrLoad(ctx, strconv.FormatUint(rec.userID, 10))
	if err != nil {
		return nil, nil, apperrors.Wrap(apperrors.CodeDBError, "database error", err)
	}
	if user == nil {
		s.RevokeSession(sid) // 用户已删除：存量会话一并回收
		return unauthorized()
	}
	if user.Status != model.UserStatusActive {
		s.RevokeSession(sid) // 被禁用用户：会话立即失效（与 Bearer 语义一致）
		return nil, nil, apperrors.Forbidden("user is disabled")
	}
	return &Session{
		ID:        rec.id,
		UserID:    rec.userID,
		CSRFToken: rec.csrfToken,
		CreatedAt: rec.createdAt,
		LastSeen:  rec.lastSeen,
	}, user, nil
}

// RevokeSession 吊销会话（登出/服务端踢出）；幂等，未知 ID 静默成功。
func (s *Service) RevokeSession(sid string) {
	if sid == "" {
		return
	}
	s.sessions.del(sid)
}

// RevokeUserSessions 整批吊销某用户名下全部服务端会话（OIDC back-channel
// 登出联动，issue #23 判据 3：平台侧登出 → manage 侧会话同步失效）。
// 返回吊销数量。
func (s *Service) RevokeUserSessions(userID uint64) int {
	if userID == 0 {
		return 0
	}
	s.sessions.mu.Lock()
	ids := make([]string, 0, 4)
	for id := range s.sessions.byUser[userID] {
		ids = append(ids, id)
	}
	s.sessions.mu.Unlock()
	for _, id := range ids {
		s.sessions.del(id)
	}
	return len(ids)
}

// sweepExpiredSessions 清扫已过期会话（Create 达到节奏或会话数软上限时触发）。
func (s *Service) sweepExpiredSessions(now time.Time) {
	s.sessions.mu.Lock()
	defer s.sessions.mu.Unlock()
	for id, rec := range s.sessions.sessions {
		if now.Sub(rec.createdAt) > s.cookie.maxAbs || now.Sub(rec.lastSeen) > s.cookie.idle {
			s.sessions.delLocked(id)
		}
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
