// Package auth 控制台认证：登录、JWT 签发/校验、用户管理。
package auth

import (
	"context"
	"crypto/cipher"
	"crypto/sha512"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	zeus "code.murphyyi.com/base-services/zeus/sdk"
	"github.com/golang-jwt/jwt/v5"
	"github.com/oekit/logx"
	"github.com/oekit/pkg/cache"
	"golang.org/x/crypto/bcrypt"
	"gorm.io/gorm"

	auditsvc "github.com/tuxbuddy/manage-service/internal/app/audit"
	"github.com/tuxbuddy/manage-service/internal/conf"
	apperrors "github.com/tuxbuddy/manage-service/internal/pkg/errors"
	"github.com/tuxbuddy/manage-service/internal/pkg/paging"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

const (
	// DevJWTSecret 是未配置 AUTH_JWT_SECRET 时使用的开发密钥，启动时会告警。
	DevJWTSecret = "dev-only-manage-service-secret"
	// DefaultAdminPassword 是首次启动未配置 ADMIN_INITIAL_PASSWORD 时的 admin 密码。
	DefaultAdminPassword = "admin123"
	tokenIssuer          = "manage-service"
	defaultPageSize      = 20
	maxPageSize          = 100
	// 登录防爆破缺省参数见 lockout.go（issue #71 分层节流）。
)

// Service 认证与用户域服务。
type Service struct {
	users       *dao.UserRepository
	secret      []byte
	ttl         time.Duration
	adminPwd    string
	usingDevKey bool

	// userCache 认证用户行的进程内缓存（SingleFlight 合并回源防击穿）。
	// 条目带加载时的跨副本代际戳（issue #111）：代际变化即视为过期回源；
	// 用户变更经 InvalidateAuthCache 失效（本地立即 + 跨副本 ≤5s）。
	userCache *cache.SingleFlightCache[authUserEntry]
	// authGenMu/authGenCached/authGenAt 是跨副本代际的 5s 读缓存
	// （认证路径每次都要比代际，不能每次打库）。
	authGenMu     sync.Mutex
	authGenCached int64
	authGenAt     time.Time
	// authGenTTL 代际轮询缓存窗口（缺省 5s；测试可置 0 直读）。
	authGenTTL time.Duration
	// lockout 登录防爆破分层节流（issue #71）：递增延迟闸门 → 阈值短时锁定
	// → 屡犯阶梯升级；锁定回合不拦截正确密码（见 lockout.go）。
	lockout *loginThrottle
	// audit 登录锁定/解锁事件的审计出口（issue #71 判据 4）。
	audit *auditsvc.Service

	// cookie 会话生效配置（issue #3，NewService 时从 conf 固化）。
	cookie cookieSettings
	// sessionRepo 服务端会话存储（数据库共享：多副本可校验/吊销，见 session.go）。
	sessionRepo *dao.SessionRepository
	// oidcRepo OIDC 协议侧持久化账本（logout token jti 去重）。
	oidcRepo *dao.OIDCRepository
	// sessionCreates CreateSession 计数（按节奏顺带清扫过期会话）。
	sessionCreates atomic.Uint64
	// sessionJWTs 会话级 JWT 复用缓存（#100 子项 2，Cookie 模式专用；
	// ttl<=0 = 每请求现签）。见 session.go。
	sessionJWTs *sessionJWTCache
	// revocations JWT 吊销存储（issue #32）：登出黑名单 + 用户 jti 索引；
	// 内存权威、Redis 可用时写穿共享（见 revocation.go）。
	revocations *revocationStore
	// serviceAccounts 服务账号（API Key）仓储（issue #17）：签发/吊销/
	// 轮换与请求鉴权共用同一句柄（见 serviceaccount.go）。
	serviceAccounts *dao.ServiceAccountRepository
	// oidc OIDC RP 登录配置与 SDK 客户端缓存（issue #23，见 oidc.go）。
	oidc conf.AuthOIDCConfig
	// oidcMu 保护 oidcClients：按 redirect_uri 缓存 zeus SDK Client（多 origin
	// 部署时每个回调地址对应一个 Client；discovery 结果已缓存在 Client 内）。
	oidcMu      sync.Mutex
	oidcClients map[string]*zeus.Client
	// oidcHTTP 透传给 zeus SDK 的 HTTP 客户端（测试可注入 mock IdP 的 TLS 证书）。
	oidcHTTP          *http.Client
	oidcStateCipher   cipher.AEAD // state Cookie AES-256-GCM（NewService 派生一次）
	oidcSessionCipher cipher.AEAD // 会话 id_token AES-256-GCM（NewService 派生一次）
	// oidcCleanupAt 上次清理过期 logout_token jti 的 unix 秒（节流，避免每通知一次全表 DELETE）。
	oidcCleanupAt atomic.Int64
}

// NewService 构造服务；密钥与有效期来自 conf.GlobalConfig.Auth。
func NewService() *Service {
	cfg := conf.AuthConfig{}
	if conf.GlobalConfig != nil {
		cfg = conf.GlobalConfig.Auth
	}
	secret := cfg.JWTSecret
	usingDevKey := false
	if secret == "" || secret == DevJWTSecret {
		secret = DevJWTSecret
		usingDevKey = true
	}
	ttl := 24 * time.Hour
	if cfg.TokenTTLHours > 0 {
		ttl = time.Duration(cfg.TokenTTLHours) * time.Hour
	}
	adminPwd := cfg.AdminInitialPassword
	if adminPwd == "" {
		adminPwd = DefaultAdminPassword
	}
	threshold := defaultLockoutThreshold
	if cfg.LoginLockoutThreshold > 0 {
		threshold = cfg.LoginLockoutThreshold
	}
	window := defaultLockoutWindow
	if cfg.LoginLockoutWindowMinutes > 0 {
		window = time.Duration(cfg.LoginLockoutWindowMinutes) * time.Minute
	}
	duration := defaultLockoutDuration
	if cfg.LoginLockoutDurationMinutes > 0 {
		duration = time.Duration(cfg.LoginLockoutDurationMinutes) * time.Minute
	}
	// OIDC issuer 归一化（去首尾空白与尾部斜杠）：discovery 校验、验签 iss、
	// 会话身份 (iss, sub)、Ark 授权请求的 issuer 比对与跨应用登出票据 AAD
	// 必须共用同一口径，否则配置带尾斜杠时登录成功但后续比对/解票全部失配。
	oidcCfg := cfg.OIDC
	oidcCfg.IssuerURL = strings.TrimRight(strings.TrimSpace(oidcCfg.IssuerURL), "/")
	svc := &Service{
		users:           dao.NewUserRepository(),
		secret:          []byte(secret),
		ttl:             ttl,
		adminPwd:        adminPwd,
		usingDevKey:     usingDevKey,
		cookie:          resolveCookieSettings(cfg.Cookie),
		sessionRepo:     dao.NewSessionRepository(),
		sessionJWTs:     newSessionJWTCache(),
		oidcRepo:        dao.NewOIDCRepository(),
		revocations:     newRevocationStore(),
		serviceAccounts: dao.NewServiceAccountRepository(),
		oidc:            oidcCfg,
		// 分层节流（issue #71）：duration为首回合锁定时长，后续回合按
		// 60s→5m→15m 阶梯升级（见 lockout.go）；状态落 DB 跨副本共享
		// （issue #111，单副本行为不变）。
		lockout: newLoginThrottle(threshold, window, duration),
		audit:   auditsvc.NewService(),
	}
	svc.lockout.store = throttleDB{repo: dao.NewAuthThrottleRepository()}
	// OIDC 加密上下文在构造期派生一次（state Cookie / 会话 id_token 热路径不再每次 SHA-256+AES 初始化）。
	svc.oidcStateCipher, _ = deriveDomainAEAD(svc.secret, oidcStateAAD)
	svc.oidcSessionCipher, _ = deriveDomainAEAD(svc.secret, oidcSessionTokenAAD)
	svc.oidcHTTP = oidcHTTPClient
	svc.userCache = cache.NewSingleFlightCache(cache.NewLocalCache(cache.LocalConfig[authUserEntry]{
		TTL:     authCacheTTL,
		MaxSize: 4096,
		// 读序淘汰（pkg v0.84 EvictLRU，pkg#25）：认证流量高度偏热账号，
		// FIFO 写序会把活跃账号挤出缓存；LRU 让冷条目先走。
		EvictPolicy: cache.EvictLRU,
		Source:      svc.loadAuthUserEntry,
		// 用户不存在走 null marker 防穿透；被删用户 30 秒内不重复打库。
		NullTTL: authCacheTTL,
	}))
	if cfg.OIDC.Enabled && !cfg.Cookie.Enabled {
		logx.Warn("AUTH_OIDC_ENABLED requires AUTH_COOKIE_ENABLED=true; OIDC login is disabled")
	}
	return svc
}

// Default 返回进程级共享实例：认证 TTL 缓存与用户变更失效必须落在同一实例
// 上才一致——parity 层每请求 NewService() 会让缓存互不命中、禁用操作失效
// 到错误的实例上。
func Default() *Service {
	defaultOnce.Do(func() {
		defaultService = NewService()
	})
	return defaultService
}

// ResetDefaultForTest 重置进程级共享实例，仅供测试在切换 conf.GlobalConfig
// 后重建实例（生产代码不得调用）。
func ResetDefaultForTest() {
	defaultOnce = sync.Once{}
	defaultService = nil
}

// SetOIDCHTTPClientForTest 仅供跨包集成测试注入信任 mock IdP 证书的 HTTP 客户端。
func (s *Service) SetOIDCHTTPClientForTest(client *http.Client) {
	s.oidcHTTP = client
}

var (
	defaultOnce    sync.Once
	defaultService *Service
)

// UsingDevSecret 报告当前是否使用开发密钥（bootstrap 启动告警用）。
func (s *Service) UsingDevSecret() bool {
	return s.usingDevKey
}

// View 返回给接口层的用户视图。
type View struct {
	ID           uint64    `json:"id"`
	Username     string    `json:"username"`
	DisplayName  string    `json:"display_name"`
	IsSuperAdmin bool      `json:"is_super_admin"`
	Status       int8      `json:"status"`
	CreatedAt    time.Time `json:"created_at"`
	OIDCBound    bool      `json:"oidc_bound"`
	OIDCSubject  string    `json:"oidc_sub,omitempty"`
}

// 令牌签发来源（issue #32，随 jti 落审计）。
const (
	// TokenSourceLogin 用户名密码登录签发的持久令牌（入批量吊销索引）。
	TokenSourceLogin = "login"
	// TokenSourceCookie Cookie 会话兜底逐请求现签的短命令牌（客户端不持有）。
	TokenSourceCookie = "cookie"
)

type claims struct {
	jwt.RegisteredClaims
	Username string `json:"username"`
	Super    bool   `json:"super"`
	// Src 签发来源（login / cookie），审计区分令牌出处。
	Src string `json:"src,omitempty"`
}

// TokenMeta 是令牌的审计元信息：jti（唯一标识）+ 签发来源；OIDC 登录另带
// 身份与会话标识（用于会话记录与 back-channel 按 sid 精确吊销）。
type TokenMeta struct {
	// JTI 令牌唯一标识；空 = 升级前签发的存量令牌（无 jti，宽限接受，
	// 无法定向吊销，最多存活一个 TTL——见 Authenticate 注释）。
	JTI string
	// Src 签发来源（TokenSourceLogin / TokenSourceCookie / 空 = 存量令牌）。
	Src string
	// OIDCIssuer / OIDCSub / OIDCSID：OIDC 登录身份主键与会话标识（仅 Src=oidc）。
	OIDCIssuer string
	OIDCSub    string
	OIDCSID    string
}

// Login 校验用户名密码并签发令牌。
// 带分层防爆破（issue #71）：递增延迟闸门先于密码验证（429 + Retry-After），
// 窗口内失败达阈值进入短时锁定回合（60s→5m→15m 阶梯）；锁定回合只拦截
// 错误密码，正确密码照常登录成功并清零——账号锁定型 DoS 不再成立。
func (s *Service) Login(ctx context.Context, username, password string) (*View, string, error) {
	username = strings.TrimSpace(username)
	if username == "" || password == "" {
		return nil, "", apperrors.BadRequest("用户名和密码不能为空")
	}
	// 分层闸门先于密码验证：递增延迟期内一律 429 + Retry-After（不进入
	// 验证，爆破吞吐被压到每闸门一次）；锁定回合不在此拦截——正确密码
	// 必须能登录成功（issue #71 判据 2）。
	if remain, gated := s.lockout.gate(username); gated {
		return nil, "", throttleLoginError(remain)
	}
	user, err := s.users.GetByUsername(ctx, username)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, "", apperrors.Unauthorized("用户名或密码错误")
		}
		return nil, "", apperrors.Wrap(apperrors.CodeDBError, "database error", err)
	}
	if !checkPassword(user.PasswordHash, password) {
		// 只对存在的用户名计失败，避免随机用户名灌爆节流表。
		if outcome := s.lockout.recordFailure(username); outcome.locked {
			if outcome.triggered {
				s.recordLockoutAudit(ctx, user, outcome)
			}
			return nil, "", throttleLoginError(outcome.remain)
		}
		return nil, "", apperrors.Unauthorized("用户名或密码错误")
	}
	// 旧控制面迁移过来的 SHA-512 密码：登录成功后透明升级为 bcrypt。
	if strings.HasPrefix(user.PasswordHash, legacySHA512Prefix) {
		if hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost); err == nil {
			_ = s.users.UpdatePassword(ctx, user.ID, string(hash))
			user.PasswordHash = string(hash)
		}
	}
	if user.Status != model.UserStatusActive {
		return nil, "", apperrors.Forbidden("user is disabled")
	}
	// 成功登录清零（issue #71）：移除失败计数 / 闸门 / 锁定；清掉的是生效
	// 中的闸门或锁定时补一条「解锁」审计（判据 4）。
	if res := s.lockout.reset(username); res.locked || res.gated {
		s.recordUnlockAudit(ctx, user)
	}
	// 登录签发的令牌带 jti（issue #32），并在 issue 内登记批量吊销索引。
	token, _, err := s.issue(ctx, user, TokenSourceLogin)
	if err != nil {
		return nil, "", apperrors.New(apperrors.CodeInternalError, "issue token failed")
	}
	return toView(user), token, nil
}

// throttleLoginError 构造分层节流的 429：中文提示 + Retry-After（秒数向上
// 取整、至少 1 秒；resp.Fail 识别 RetryAfterer 后写响应头，issue #71 判据 3）。
func throttleLoginError(remain time.Duration) error {
	secs := int((remain + time.Second - 1) / time.Second)
	if secs < 1 {
		secs = 1
	}
	return apperrors.TooManyRetryAfter(
		fmt.Sprintf("登录失败次数过多，请 %d 秒后再试", secs),
		time.Duration(secs)*time.Second)
}

// recordLockoutAudit 审计「账号被锁」（issue #71 判据 4）：只在进入新锁定
// 回合（含阶梯升级）时落一行，锁定期内的重复失败不重复记——审计页据此
// 能发现被针对的账号，又不至于被刷屏。
func (s *Service) recordLockoutAudit(ctx context.Context, user *model.User, outcome lockoutOutcome) {
	secs := int((outcome.remain + time.Second - 1) / time.Second)
	if secs < 0 {
		secs = 0
	}
	s.audit.Record(ctx, auditsvc.Entry{
		UserID:   user.ID,
		Username: user.Username,
		Action:   model.AuditActionWrite,
		Method:   "POST",
		Path:     "/api/v1/auth/login",
		Status:   429,
		Detail: fmt.Sprintf(`{"human":"登录失败次数过多，账号临时锁定 %d 秒","level":%d}`,
			secs, outcome.level),
		SemanticAction: model.SemanticAuthLoginLockout,
		ActorType:      model.ActorTypeSystem,
		ActorID:        user.Username,
	})
}

// recordUnlockAudit 审计「解锁」（issue #71 判据 4）：成功登录清掉生效中
// 的闸门/锁定时落一行，与「账号被锁」配对构成完整的锁定生命周期。
func (s *Service) recordUnlockAudit(ctx context.Context, user *model.User) {
	s.audit.Record(ctx, auditsvc.Entry{
		UserID:         user.ID,
		Username:       user.Username,
		Action:         model.AuditActionWrite,
		Method:         "POST",
		Path:           "/api/v1/auth/login",
		Status:         200,
		Detail:         `{"human":"登录成功，清除登录失败锁定"}`,
		SemanticAction: model.SemanticAuthLoginUnlock,
	})
}

const legacySHA512Prefix = "sha512:"

// checkPassword 兼容 bcrypt 与旧控制面的 sha512:<salt>:<hash> 格式。
func checkPassword(stored, password string) bool {
	if strings.HasPrefix(stored, legacySHA512Prefix) {
		parts := strings.SplitN(strings.TrimPrefix(stored, legacySHA512Prefix), ":", 2)
		if len(parts) != 2 {
			return false
		}
		sum := sha512.Sum512([]byte(password + parts[0]))
		return strings.EqualFold(hex.EncodeToString(sum[:]), parts[1])
	}
	return bcrypt.CompareHashAndPassword([]byte(stored), []byte(password)) == nil
}

// issue 签发 HS256 JWT：jti（UUID v4）恒定写入（issue #32 吊销面的前提），
// src 标记签发来源。登录来源的令牌登记进用户 jti 索引（改密/禁用/角色变更
// 批量吊销枚举用）；cookie 来源为逐请求现签、客户端不持有，不入索引。
func (s *Service) issue(ctx context.Context, user *model.User, source string) (string, TokenMeta, error) {
	now := time.Now()
	jti := newJTI()
	expiresAt := now.Add(s.ttl)
	tokenClaims := claims{
		RegisteredClaims: jwt.RegisteredClaims{
			Issuer:    tokenIssuer,
			Subject:   strconv.FormatUint(user.ID, 10),
			ID:        jti,
			IssuedAt:  jwt.NewNumericDate(now),
			ExpiresAt: jwt.NewNumericDate(expiresAt),
		},
		Username: user.Username,
		Super:    user.IsSuperAdmin,
		Src:      source,
	}
	token, err := jwt.NewWithClaims(jwt.SigningMethodHS256, tokenClaims).SignedString(s.secret)
	if err != nil {
		return "", TokenMeta{}, err
	}
	meta := TokenMeta{JTI: jti, Src: source}
	// 登录与 OIDC 签发的持久令牌入批量吊销索引（登出联动/改密/禁用枚举）；
	// cookie 来源为逐请求现签、客户端不持有，不入索引。
	if source == TokenSourceLogin || source == TokenSourceOIDC {
		s.revocations.register(ctx, jti, user.ID, expiresAt)
	}
	return token, meta, nil
}

// IssueToken 为已认证用户签发 JWT（source=cookie）。Cookie 会话鉴权路径
// （RequireAuth 兜底分支）用它在 ctx 里维持与 Bearer 路径同样的原始 JWT
// 语义——AI 兼容层（issue #4）向 ai-service 透传用户凭据时两模式行为一致。
func (s *Service) IssueToken(ctx context.Context, user *model.User) (string, TokenMeta, error) {
	return s.issue(ctx, user, TokenSourceCookie)
}

// authCacheTTL 是认证用户行的进程内缓存时长。每次请求读库（为了"禁用立即
// 生效"）是控制台所有 API 的延迟下限；TTL 缓存在两者间折中——禁用/改密
// 最多延迟 authCacheTTL 生效，换掉每请求一次 PK 查询。
const authCacheTTL = 30 * time.Second

// parseClaims 校验签名/签发方/有效期并返回声明；失败一律归一为 Unauthorized。
func (s *Service) parseClaims(token string) (*claims, error) {
	parsed, err := jwt.ParseWithClaims(token, &claims{}, func(t *jwt.Token) (interface{}, error) {
		if _, ok := t.Method.(*jwt.SigningMethodHMAC); !ok {
			return nil, errors.New("unexpected signing method")
		}
		return s.secret, nil
	}, jwt.WithIssuer(tokenIssuer), jwt.WithValidMethods([]string{jwt.SigningMethodHS256.Alg()}))
	if err != nil || !parsed.Valid {
		return nil, apperrors.Unauthorized("invalid or expired token")
	}
	tokenClaims, ok := parsed.Claims.(*claims)
	if !ok {
		return nil, apperrors.Unauthorized("invalid token claims")
	}
	return tokenClaims, nil
}

// Authenticate 校验令牌并加载当前用户（保留既有签名；审计需要 jti 的调用
// 方用 AuthenticateWithMeta）。
func (s *Service) Authenticate(ctx context.Context, token string) (*model.User, error) {
	user, _, err := s.AuthenticateWithMeta(ctx, token)
	return user, err
}

// AuthenticateWithMeta 同 Authenticate，另返回令牌审计元信息（jti/来源）。
//
// 吊销判定（issue #32 判据 3）：带 jti 的令牌查黑名单（本副本内存 + Redis
// 共享）；无 jti 的令牌是本改动之前签发的存量令牌——宽限接受直至自然过期
// （升级窗口内最多存活一个 TTL，无法定向吊销；新签发令牌恒带 jti）。
func (s *Service) AuthenticateWithMeta(ctx context.Context, token string) (*model.User, TokenMeta, error) {
	tokenClaims, err := s.parseClaims(token)
	if err != nil {
		return nil, TokenMeta{}, err
	}
	meta := TokenMeta{JTI: tokenClaims.ID, Src: tokenClaims.Src}
	if meta.JTI != "" && s.revocations.isRevoked(ctx, meta.JTI) {
		return nil, meta, apperrors.Unauthorized("token has been revoked")
	}
	uid, err := strconv.ParseUint(tokenClaims.Subject, 10, 64)
	if err != nil {
		return nil, meta, apperrors.Unauthorized("invalid token subject")
	}
	user, err := s.loadAuthUserCached(ctx, uid)
	if err != nil {
		return nil, meta, apperrors.Wrap(apperrors.CodeDBError, "database error", err)
	}
	if user == nil {
		return nil, meta, apperrors.Unauthorized("user not found")
	}
	if user.Status != model.UserStatusActive {
		return nil, meta, apperrors.Forbidden("user is disabled")
	}
	return user, meta, nil
}

// RevokeToken 吊销单枚令牌（登出 / 管理端踢下线）：把 jti 加入黑名单，
// TTL = 令牌剩余有效期，即时生效。无效 / 过期 / 无 jti 的令牌为幂等 no-op
// ——登出接口保持「未登录也成功」的既有语义（issue #32 判据 2）。
func (s *Service) RevokeToken(ctx context.Context, token string) error {
	tokenClaims, err := s.parseClaims(token)
	if err != nil || tokenClaims.ID == "" {
		return nil
	}
	expiresAt := time.Now().Add(s.ttl)
	if tokenClaims.ExpiresAt != nil {
		expiresAt = tokenClaims.ExpiresAt.Time
	}
	uid, _ := strconv.ParseUint(tokenClaims.Subject, 10, 64)
	s.revocations.revoke(ctx, tokenClaims.ID, uid, expiresAt)
	return nil
}

// RevokeUserTokens 管理员吊销某用户名下全部有效令牌（issue #32 判据 2
// 「管理员吊销」）。超管可吊销任意用户；普通用户可吊销自己（等价全端登出）。
// 返回被吊销的令牌数。
func (s *Service) RevokeUserTokens(ctx context.Context, operator *model.User, userID uint64) (int, error) {
	if operator == nil {
		return 0, apperrors.Unauthorized("login required")
	}
	if !operator.IsSuperAdmin && operator.ID != userID {
		return 0, apperrors.Forbidden("super admin required")
	}
	if _, err := s.users.GetByID(ctx, userID); err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return 0, apperrors.NotFound("user not found")
		}
		return 0, apperrors.Wrap(apperrors.CodeDBError, "database error", err)
	}
	return s.revokeAllForUser(ctx, userID), nil
}

// revokeAllForUser 联动吊销该用户名下全部在册令牌**与服务端 Cookie 会话**
// （改密 / 管理员重置 / 禁用 / 角色变更 / 删除用户 / 管理员吊销共用），
// 返回吊销的令牌数量。
// issue #70：Bearer（jti 黑名单）与 Cookie 会话必须共用同一吊销判定——
// 否则应急改密后旧 manage_session 仍存活 12 小时，泄漏的 Cookie 踢不掉。
func (s *Service) revokeAllForUser(ctx context.Context, userID uint64) int {
	s.RevokeUserSessions(userID)
	return s.revocations.revokeUser(ctx, userID, s.ttl)
}

// authUserEntry 是缓存条目：用户行 + 加载时的跨副本代际戳（issue #111）。
type authUserEntry struct {
	user *model.User
	gen  int64
}

// loadAuthUserEntry 是认证缓存的回源函数（条目携带当前代际）。
// 用户不存在返回 user=nil：LocalCache 缓存 null marker（TTL=authCacheTTL）
// 防穿透，被删用户的令牌不会反复打库。
func (s *Service) loadAuthUserEntry(ctx context.Context, key string) (*authUserEntry, error) {
	uid, parseErr := strconv.ParseUint(key, 10, 64)
	if parseErr != nil {
		return &authUserEntry{gen: s.currentAuthGen(ctx)}, nil
	}
	user, err := s.users.GetByID(ctx, uid)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return &authUserEntry{gen: s.currentAuthGen(ctx)}, nil
		}
		return nil, err
	}
	return &authUserEntry{user: user, gen: s.currentAuthGen(ctx)}, nil
}

// loadAuthUserCached 走缓存并做代际校验：条目代际落后于当前代际（其它
// 副本 bump 过）→ 失效重取一次。代际读有 5s 进程内缓存。
func (s *Service) loadAuthUserCached(ctx context.Context, uid uint64) (*model.User, error) {
	key := strconv.FormatUint(uid, 10)
	entry, err := s.userCache.GetOrLoad(ctx, key)
	if err != nil {
		return nil, err
	}
	if entry != nil && entry.gen != s.currentAuthGen(ctx) {
		_ = s.userCache.Del(ctx, key)
		entry, err = s.userCache.GetOrLoad(ctx, key)
		if err != nil {
			return nil, err
		}
	}
	if entry == nil {
		return nil, nil
	}
	return entry.user, nil
}

// currentAuthGen 读跨副本代际（5s 进程内缓存；单副本代价可忽略）。
func (s *Service) currentAuthGen(ctx context.Context) int64 {
	s.authGenMu.Lock()
	defer s.authGenMu.Unlock()
	now := time.Now()
	ttl := s.authGenTTL
	switch {
	case ttl < 0:
		ttl = 0 // 测试直读
	case ttl == 0:
		ttl = 5 * time.Second
	}
	if !s.authGenAt.IsZero() && now.Sub(s.authGenAt) < ttl {
		return s.authGenCached
	}
	gen, err := dao.NewAuthThrottleRepository().CurrentGeneration(ctx)
	if err != nil {
		// 读取失败沿用上次值（甚至零值——零值与任何条目代际不等会多回源
		// 一次，安全方向的失败）。
		if s.authGenAt.IsZero() {
			s.authGenAt = now
		}
		return s.authGenCached
	}
	s.authGenCached = gen
	s.authGenAt = now
	return gen
}

// InvalidateAuthCache 在用户被禁用/删除/改密后调用，让下次认证立即回源：
// 本副本 Del 即刻生效；跨副本 bump 代际，其它副本 ≤5s 轮询感知（issue #111）。
func (s *Service) InvalidateAuthCache(uid uint64) {
	ctx := context.Background()
	_ = s.userCache.Del(ctx, strconv.FormatUint(uid, 10))
	_, _ = dao.NewAuthThrottleRepository().BumpGeneration(ctx)
	s.authGenMu.Lock()
	if gen, err := dao.NewAuthThrottleRepository().CurrentGeneration(ctx); err == nil {
		s.authGenCached = gen
		s.authGenAt = time.Now()
	}
	s.authGenMu.Unlock()
}

// EnsureAdmin 在用户表为空时创建首个超级管理员，返回是否创建。
func (s *Service) EnsureAdmin(ctx context.Context) (bool, error) {
	count, err := s.users.Count(ctx)
	if err != nil {
		return false, apperrors.Wrap(apperrors.CodeDBError, "database error", err)
	}
	if count > 0 {
		return false, nil
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(s.adminPwd), bcrypt.DefaultCost)
	if err != nil {
		return false, apperrors.New(apperrors.CodeInternalError, "hash admin password failed")
	}
	admin := &model.User{
		Username:     "admin",
		PasswordHash: string(hash),
		DisplayName:  "Administrator",
		IsSuperAdmin: true,
		Status:       model.UserStatusActive,
	}
	if err := s.users.Create(ctx, admin); err != nil {
		// 多副本并发启动：另一副本可能已插入 admin——唯一键冲突视为
		// 已存在（issue #110），重读确认后按「未创建」返回。
		if isDuplicateKeyErr(err) {
			if _, gerr := s.users.GetByUsername(ctx, "admin"); gerr == nil {
				return false, nil
			}
		}
		return false, apperrors.Wrap(apperrors.CodeDBError, "create admin failed", err)
	}
	return true, nil
}

// CreateUserInput 创建用户入参。
type CreateUserInput struct {
	Username     string
	Password     string
	DisplayName  string
	IsSuperAdmin bool
}

// GetUser 返回单个用户；超管可看任意用户，普通用户只能看自己。
func (s *Service) GetUser(ctx context.Context, operator *model.User, userID uint64) (*View, error) {
	if operator == nil {
		return nil, apperrors.Unauthorized("login required")
	}
	if !operator.IsSuperAdmin && operator.ID != userID {
		return nil, apperrors.Forbidden("super admin required")
	}
	user, err := s.users.GetByID(ctx, userID)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, apperrors.NotFound("user not found")
		}
		return nil, apperrors.Wrap(apperrors.CodeDBError, "database error", err)
	}
	return toView(user), nil
}

// BindOIDCIdentity 超级管理员把已有本地账号显式绑定到当前 OIDC issuer 下指定的 sub。
// 这是管理员主动操作，因此允许绑定超管账号，与按 email 自动绑定的保守限制不同；
// 但仍要求账号启用、尚未绑定其他身份，且同一 (issuer, sub) 不能已被别的账号占用。
// 绑定后该账号下一次通过 Zeus 登录时按 (issuer, sub) 直接命中，不再 JIT 建新账号。
func (s *Service) BindOIDCIdentity(ctx context.Context, operator *model.User, userID uint64, sub string) (*View, error) {
	if operator == nil || !operator.IsSuperAdmin {
		return nil, apperrors.Forbidden("super admin required")
	}
	if !s.OIDCEnabled() {
		return nil, apperrors.BadRequest("OIDC is not enabled")
	}
	sub = strings.TrimSpace(sub)
	if sub == "" || len(sub) > 255 {
		return nil, apperrors.BadRequest("OIDC subject is required")
	}
	issuer := s.oidc.IssuerURL
	user, err := s.users.GetByID(ctx, userID)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, apperrors.NotFound("user not found")
		}
		return nil, apperrors.Wrap(apperrors.CodeDBError, "database error", err)
	}
	if user.Status != model.UserStatusActive {
		return nil, apperrors.BadRequest("disabled user cannot be bound")
	}
	if user.OIDCIssuer != nil || user.OIDCSub != nil {
		if user.OIDCIssuer != nil && user.OIDCSub != nil && *user.OIDCIssuer == issuer && *user.OIDCSub == sub {
			return toView(user), nil
		}
		return nil, apperrors.Conflict("user is already bound to another OIDC identity")
	}
	if existing, err := s.users.GetByOIDCIdentity(ctx, issuer, sub); err == nil {
		if existing.ID == userID {
			return toView(existing), nil
		}
		return nil, apperrors.Conflict("OIDC identity is already bound to another user")
	} else if !errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, apperrors.Wrap(apperrors.CodeDBError, "database error", err)
	}
	changed, err := s.users.BindOIDCIdentityExplicit(ctx, userID, issuer, sub)
	if err != nil {
		return nil, apperrors.Wrap(apperrors.CodeDBError, "bind oidc identity failed", err)
	}
	if changed == 0 {
		return nil, apperrors.Conflict("user changed during OIDC binding")
	}
	s.InvalidateAuthCache(userID)
	updated, err := s.users.GetByID(ctx, userID)
	if err != nil {
		return nil, apperrors.Wrap(apperrors.CodeDBError, "load user failed", err)
	}
	return toView(updated), nil
}

// UnbindOIDCIdentity 超级管理员解除本地账号的统一身份绑定。绑定是登录映射，
// 解除不会删除本地账号，也不会改变其本地口令与部门权限。
func (s *Service) UnbindOIDCIdentity(ctx context.Context, operator *model.User, userID uint64) (*View, error) {
	if operator == nil || !operator.IsSuperAdmin {
		return nil, apperrors.Forbidden("super admin required")
	}
	if _, err := s.users.GetByID(ctx, userID); err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, apperrors.NotFound("user not found")
		}
		return nil, apperrors.Wrap(apperrors.CodeDBError, "database error", err)
	}
	if err := s.users.UnbindOIDCIdentity(ctx, userID); err != nil {
		return nil, apperrors.Wrap(apperrors.CodeDBError, "unbind oidc identity failed", err)
	}
	s.InvalidateAuthCache(userID)
	updated, err := s.users.GetByID(ctx, userID)
	if err != nil {
		return nil, apperrors.Wrap(apperrors.CodeDBError, "load user failed", err)
	}
	return toView(updated), nil
}

// ListOIDCBindings 超级管理员查询所有已绑定统一身份的本地用户（用户 ID → sub）。
// 用户列表接口走 IDL 生成的 UserInfo 模型不带绑定字段，前端列表用它补齐展示。
func (s *Service) ListOIDCBindings(ctx context.Context, operator *model.User) (map[uint64]string, error) {
	if operator == nil || !operator.IsSuperAdmin {
		return nil, apperrors.Forbidden("super admin required")
	}
	users, err := s.users.ListOIDCBindings(ctx)
	if err != nil {
		return nil, apperrors.Wrap(apperrors.CodeDBError, "database error", err)
	}
	out := make(map[uint64]string, len(users))
	for _, user := range users {
		if user.OIDCSub != nil && *user.OIDCSub != "" {
			out[user.ID] = *user.OIDCSub
		}
	}
	return out, nil
}

// CreateUser 超级管理员创建用户。
func (s *Service) CreateUser(ctx context.Context, operator *model.User, in CreateUserInput) (*View, error) {
	if operator == nil || !operator.IsSuperAdmin {
		return nil, apperrors.Forbidden("super admin required")
	}
	in.Username = strings.TrimSpace(in.Username)
	if in.Username == "" || len(in.Password) < 6 {
		return nil, apperrors.BadRequest("username is required and password must be at least 6 characters")
	}
	if _, err := s.users.GetByUsername(ctx, in.Username); err == nil {
		return nil, apperrors.Conflict("用户名已存在")
	} else if !errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, apperrors.Wrap(apperrors.CodeDBError, "database error", err)
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(in.Password), bcrypt.DefaultCost)
	if err != nil {
		return nil, apperrors.New(apperrors.CodeInternalError, "hash password failed")
	}
	user := &model.User{
		Username:     in.Username,
		PasswordHash: string(hash),
		DisplayName:  strings.TrimSpace(in.DisplayName),
		IsSuperAdmin: in.IsSuperAdmin,
		Status:       model.UserStatusActive,
	}
	if err := s.users.Create(ctx, user); err != nil {
		return nil, apperrors.Wrap(apperrors.CodeDBError, "create user failed", err)
	}
	return toView(user), nil
}

// ListUsers 超级管理员查询用户列表。
func (s *Service) ListUsers(ctx context.Context, operator *model.User, page, pageSize int,
	keyword string) ([]*View, int64, int, int, error) {
	if operator == nil || !operator.IsSuperAdmin {
		return nil, 0, 0, 0, apperrors.Forbidden("super admin required")
	}
	page, pageSize = paging.Normalize(page, pageSize, defaultPageSize, maxPageSize)
	users, total, err := s.users.List(ctx, page, pageSize, strings.TrimSpace(keyword))
	if err != nil {
		return nil, 0, page, pageSize, apperrors.Wrap(apperrors.CodeDBError, "database error", err)
	}
	views := make([]*View, 0, len(users))
	for _, user := range users {
		views = append(views, toView(user))
	}
	return views, total, page, pageSize, nil
}

func toView(user *model.User) *View {
	v := &View{
		ID:           user.ID,
		Username:     user.Username,
		DisplayName:  user.DisplayName,
		IsSuperAdmin: user.IsSuperAdmin,
		Status:       user.Status,
		CreatedAt:    user.CreatedAt,
	}
	if user.OIDCSub != nil && user.OIDCIssuer != nil {
		v.OIDCBound = true
		v.OIDCSubject = *user.OIDCSub
	}
	return v
}

// ctxKey 是请求级用户上下文的键。
type ctxKey struct{}

// tokenKey 是请求级原始 JWT 的键（issue #4：/api/v1/ai 兼容层向
// ai-service 透传用户凭据时取用；不落日志、不写响应）。
type tokenKey struct{}

// WithUser 把已认证用户放入 context。
func WithUser(ctx context.Context, user *model.User) context.Context {
	return context.WithValue(ctx, ctxKey{}, user)
}

// WithToken 把已认证请求的原始 JWT 放入 context。
func WithToken(ctx context.Context, token string) context.Context {
	return context.WithValue(ctx, tokenKey{}, token)
}

// UserFrom 取出已认证用户。
func UserFrom(ctx context.Context) (*model.User, bool) {
	user, ok := ctx.Value(ctxKey{}).(*model.User)
	return user, ok
}

// TokenFrom 取出请求原始 JWT（未认证/内部调用时为空）。
func TokenFrom(ctx context.Context) string {
	token, _ := ctx.Value(tokenKey{}).(string)
	return token
}

// tokenInfoKey 是请求级令牌审计元信息（jti/来源）的键。
type tokenInfoKey struct{}

// WithTokenInfo 把令牌审计元信息放入 context（RequireAuth 认证成功后写入，
// 审计中间件读取——issue #32 判据 5「审计记录 jti / 令牌来源」）。
func WithTokenInfo(ctx context.Context, meta TokenMeta) context.Context {
	return context.WithValue(ctx, tokenInfoKey{}, meta)
}

// TokenInfoFrom 取出令牌审计元信息；未认证请求返回 ok=false。
func TokenInfoFrom(ctx context.Context) (TokenMeta, bool) {
	meta, ok := ctx.Value(tokenInfoKey{}).(TokenMeta)
	return meta, ok
}

// ChangePassword 修改当前用户密码；旧 SHA-512 密码同样兼容。
func (s *Service) ChangePassword(ctx context.Context, userID uint64, oldPassword, newPassword string) error {
	if strings.TrimSpace(newPassword) == "" || len(newPassword) < 6 {
		return apperrors.BadRequest("new password must be at least 6 characters")
	}
	user, err := s.users.GetByID(ctx, userID)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return apperrors.NotFound("user not found")
		}
		return apperrors.Wrap(apperrors.CodeDBError, "database error", err)
	}
	if !checkPassword(user.PasswordHash, oldPassword) {
		return apperrors.BadRequest("old password is incorrect")
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(newPassword), bcrypt.DefaultCost)
	if err != nil {
		return apperrors.New(apperrors.CodeInternalError, "hash password failed")
	}
	if err := s.users.UpdatePassword(ctx, userID, string(hash)); err != nil {
		return apperrors.Wrap(apperrors.CodeDBError, "update password failed", err)
	}
	s.InvalidateAuthCache(userID)
	// 改密联动吊销该用户名下全部有效令牌（issue #32 判据 4）：旧 JWT 即使
	// 未到 TTL 也立即失效（当前发起改密的这枚令牌同样被吊销，下次请求需重新登录）。
	s.revokeAllForUser(ctx, userID)
	return nil
}

// UpdateUser 修改用户资料/角色/状态（仅超管）。
func (s *Service) UpdateUser(ctx context.Context, operator *model.User, userID uint64,
	displayName, username *string, isSuperAdmin *bool, status *int8,
) (*View, error) {
	if operator == nil || !operator.IsSuperAdmin {
		return nil, apperrors.Forbidden("super admin required")
	}
	user, err := s.users.GetByID(ctx, userID)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, apperrors.NotFound("user not found")
		}
		return nil, apperrors.Wrap(apperrors.CodeDBError, "database error", err)
	}
	fields := map[string]any{}
	if displayName != nil {
		fields["display_name"] = strings.TrimSpace(*displayName)
	}
	if username != nil && strings.TrimSpace(*username) != "" && strings.TrimSpace(*username) != user.Username {
		fields["username"] = strings.TrimSpace(*username)
	}
	if isSuperAdmin != nil {
		if operator.ID == userID && !*isSuperAdmin {
			return nil, apperrors.BadRequest("cannot remove your own super admin role")
		}
		fields["is_super_admin"] = *isSuperAdmin
	}
	if status != nil {
		if operator.ID == userID && *status == model.UserStatusDisabled {
			return nil, apperrors.BadRequest("cannot disable yourself")
		}
		fields["status"] = *status
	}
	if len(fields) == 0 {
		return toView(user), nil
	}
	if err := s.users.Update(ctx, userID, fields); err != nil {
		return nil, apperrors.Wrap(apperrors.CodeDBError, "update user failed", err)
	}
	s.InvalidateAuthCache(userID)
	// 禁用 / 角色变更联动吊销该用户名下全部令牌（issue #32 判据 4）：
	// 仅改资料（显示名/用户名）不触发，避免无谓地把用户踢下线。
	if (status != nil && *status != user.Status) ||
		(isSuperAdmin != nil && *isSuperAdmin != user.IsSuperAdmin) {
		s.revokeAllForUser(ctx, userID)
	}
	updated, err := s.users.GetByID(ctx, userID)
	if err != nil {
		return nil, apperrors.Wrap(apperrors.CodeDBError, "load user failed", err)
	}
	return toView(updated), nil
}

// DeleteUser 删除用户（仅超管，不能删除自己）。
func (s *Service) DeleteUser(ctx context.Context, operator *model.User, userID uint64) error {
	if operator == nil || !operator.IsSuperAdmin {
		return apperrors.Forbidden("super admin required")
	}
	if operator.ID == userID {
		return apperrors.BadRequest("cannot delete yourself")
	}
	if _, err := s.users.GetByID(ctx, userID); err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return apperrors.NotFound("user not found")
		}
		return apperrors.Wrap(apperrors.CodeDBError, "database error", err)
	}
	if err := s.users.Delete(ctx, userID); err != nil {
		return apperrors.Wrap(apperrors.CodeDBError, "delete user failed", err)
	}
	s.InvalidateAuthCache(userID)
	// 删除用户联动吊销其名下令牌（issue #32 判据 4）：认证缓存有 30s TTL，
	// 黑名单让存量 JWT 在缓存刷新前也立即失效。
	s.revokeAllForUser(ctx, userID)
	return nil
}

// ResetPassword 超管重置任意用户密码。
func (s *Service) ResetPassword(ctx context.Context, operator *model.User, userID uint64,
	newPassword string,
) error {
	if operator == nil || !operator.IsSuperAdmin {
		return apperrors.Forbidden("super admin required")
	}
	if len(newPassword) < 6 {
		return apperrors.BadRequest("new password must be at least 6 characters")
	}
	if _, err := s.users.GetByID(ctx, userID); err != nil {
		return apperrors.NotFound("user not found")
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(newPassword), bcrypt.DefaultCost)
	if err != nil {
		return apperrors.New(apperrors.CodeInternalError, "hash password failed")
	}
	if err := s.users.UpdatePassword(ctx, userID, string(hash)); err != nil {
		return err
	}
	s.InvalidateAuthCache(userID)
	// 管理员重置密码同样联动吊销（issue #32 判据 4）：被重置账号的旧令牌全部失效。
	s.revokeAllForUser(ctx, userID)
	return nil
}

// newSessionJWTCache 构造会话级 JWT 复用缓存：AUTH_SESSION_JWT_CACHE_TTL_SEC
// （缺省 300s；0 = 关闭，每请求现签——旧行为逃生口）。
func newSessionJWTCache() *sessionJWTCache {
	ttl := sessionJWTCacheTTLDefault
	if raw := strings.TrimSpace(os.Getenv("AUTH_SESSION_JWT_CACHE_TTL_SEC")); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n >= 0 {
			ttl = time.Duration(n) * time.Second
		}
	}
	return &sessionJWTCache{entries: map[string]cachedSessionJWT{}, ttl: ttl}
}
