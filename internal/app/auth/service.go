// Package auth 控制台认证：登录、JWT 签发/校验、用户管理。
package auth

import (
	"context"
	"crypto/sha512"
	"encoding/hex"
	"errors"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/oekit/concurrency/ratelimit"
	"github.com/oekit/pkg/cache"
	"golang.org/x/crypto/bcrypt"
	"gorm.io/gorm"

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

	// 登录防爆破缺省参数（fail2ban 形态，oekit/concurrency Lockout）。
	defaultLockoutThreshold = 5
	defaultLockoutWindow    = 10 * time.Minute
	defaultLockoutDuration  = 15 * time.Minute
)

// Service 认证与用户域服务。
type Service struct {
	users       *dao.UserRepository
	secret      []byte
	ttl         time.Duration
	adminPwd    string
	usingDevKey bool

	// userCache 认证用户行的进程内缓存（SingleFlight 合并回源防击穿）。
	// 命中返回共享引用，调用方一律只读；用户变更经 InvalidateAuthCache 失效。
	userCache *cache.SingleFlightCache[model.User]
	// lockout 登录防爆破锁：滑窗失败计数 → 阈值锁定 → 成功清零 / 到期自解。
	lockout *ratelimit.Lockout

	// cookie 会话生效配置（issue #3，NewService 时从 conf 固化）。
	cookie cookieSettings
	// sessions 服务端会话存储：会话签发（登录）与校验（中间件）必须落在
	// 同一实例上，因此登录 handler 统一走 Default 单例（见 session.go）。
	sessions *sessionStore
}

// NewService 构造服务；密钥与有效期来自 conf.GlobalConfig.Auth。
func NewService() *Service {
	cfg := conf.AuthConfig{}
	if conf.GlobalConfig != nil {
		cfg = conf.GlobalConfig.Auth
	}
	secret := cfg.JWTSecret
	usingDevKey := false
	if secret == "" {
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
	svc := &Service{
		users:       dao.NewUserRepository(),
		secret:      []byte(secret),
		ttl:         ttl,
		adminPwd:    adminPwd,
		usingDevKey: usingDevKey,
		cookie:      resolveCookieSettings(cfg.Cookie),
		sessions:    newSessionStore(),
		lockout: ratelimit.NewLockout(ratelimit.LockoutConfig{
			Window:       window,
			Threshold:    threshold,
			LockDuration: duration,
		}),
	}
	svc.userCache = cache.NewSingleFlightCache(cache.NewLocalCache(cache.LocalConfig[model.User]{
		TTL:     authCacheTTL,
		MaxSize: 4096,
		Source:  svc.loadAuthUser,
		// 用户不存在走 null marker 防穿透；被删用户 30 秒内不重复打库。
		NullTTL: authCacheTTL,
	}))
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
}

type claims struct {
	jwt.RegisteredClaims
	Username string `json:"username"`
	Super    bool   `json:"super"`
}

// Login 校验用户名密码并签发令牌。
// 带 Lockout 防爆破：窗口内失败达阈值即锁定该用户名，成功登录清零。
func (s *Service) Login(ctx context.Context, username, password string) (*View, string, error) {
	username = strings.TrimSpace(username)
	if username == "" || password == "" {
		return nil, "", apperrors.BadRequest("username and password are required")
	}
	if locked, remain := s.lockout.CheckLocked(username); locked {
		return nil, "", apperrors.New(apperrors.CodeTooManyRequests,
			"too many failed logins; try again in "+remain.Round(time.Second).String())
	}
	user, err := s.users.GetByUsername(ctx, username)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, "", apperrors.Unauthorized("invalid username or password")
		}
		return nil, "", apperrors.Wrap(apperrors.CodeDBError, "database error", err)
	}
	if !checkPassword(user.PasswordHash, password) {
		// 只对存在的用户名计失败，避免随机用户名灌爆锁定表。
		if locked, _ := s.lockout.RecordFailure(username); locked {
			return nil, "", apperrors.New(apperrors.CodeTooManyRequests,
				"too many failed logins; account temporarily locked")
		}
		return nil, "", apperrors.Unauthorized("invalid username or password")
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
	s.lockout.Reset(username)
	token, err := s.issue(user)
	if err != nil {
		return nil, "", apperrors.New(apperrors.CodeInternalError, "issue token failed")
	}
	return toView(user), token, nil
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

func (s *Service) issue(user *model.User) (string, error) {
	now := time.Now()
	tokenClaims := claims{
		RegisteredClaims: jwt.RegisteredClaims{
			Issuer:    tokenIssuer,
			Subject:   strconv.FormatUint(user.ID, 10),
			IssuedAt:  jwt.NewNumericDate(now),
			ExpiresAt: jwt.NewNumericDate(now.Add(s.ttl)),
		},
		Username: user.Username,
		Super:    user.IsSuperAdmin,
	}
	return jwt.NewWithClaims(jwt.SigningMethodHS256, tokenClaims).SignedString(s.secret)
}

// IssueToken 为已认证用户签发 JWT。Cookie 会话鉴权路径（RequireAuth 兜底分支）
// 用它在 ctx 里维持与 Bearer 路径同样的原始 JWT 语义——AI 兼容层（issue #4）
// 向 ai-service 透传用户凭据时两模式行为一致。
func (s *Service) IssueToken(user *model.User) (string, error) {
	return s.issue(user)
}

// authCacheTTL 是认证用户行的进程内缓存时长。每次请求读库（为了"禁用立即
// 生效"）是控制台所有 API 的延迟下限；TTL 缓存在两者间折中——禁用/改密
// 最多延迟 authCacheTTL 生效，换掉每请求一次 PK 查询。
const authCacheTTL = 30 * time.Second

// Authenticate 校验令牌并加载当前用户。
func (s *Service) Authenticate(ctx context.Context, token string) (*model.User, error) {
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
	uid, err := strconv.ParseUint(tokenClaims.Subject, 10, 64)
	if err != nil {
		return nil, apperrors.Unauthorized("invalid token subject")
	}
	user, err := s.userCache.GetOrLoad(ctx, strconv.FormatUint(uid, 10))
	if err != nil {
		return nil, apperrors.Wrap(apperrors.CodeDBError, "database error", err)
	}
	if user == nil {
		return nil, apperrors.Unauthorized("user not found")
	}
	if user.Status != model.UserStatusActive {
		return nil, apperrors.Forbidden("user is disabled")
	}
	return user, nil
}

// loadAuthUser 是认证缓存（SingleFlightCache）的回源函数。
// 用户不存在返回 (nil, nil)：LocalCache 缓存 null marker（TTL=authCacheTTL）
// 防穿透，被删用户的令牌不会反复打库。
func (s *Service) loadAuthUser(ctx context.Context, key string) (*model.User, error) {
	uid, parseErr := strconv.ParseUint(key, 10, 64)
	if parseErr != nil {
		return nil, nil
	}
	user, err := s.users.GetByID(ctx, uid)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, nil
		}
		return nil, err
	}
	return user, nil
}

// InvalidateAuthCache 在用户被禁用/删除/改密后调用，让下次认证立即回源。
func (s *Service) InvalidateAuthCache(uid uint64) {
	_ = s.userCache.Del(context.Background(), strconv.FormatUint(uid, 10))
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
		return nil, apperrors.Conflict("username already exists")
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
	return &View{
		ID:           user.ID,
		Username:     user.Username,
		DisplayName:  user.DisplayName,
		IsSuperAdmin: user.IsSuperAdmin,
		Status:       user.Status,
		CreatedAt:    user.CreatedAt,
	}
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
	if username != nil && strings.TrimSpace(*username) != "" && *username != user.Username {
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
	return nil
}
