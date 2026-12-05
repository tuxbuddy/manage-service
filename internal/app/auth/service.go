// Package auth 控制台认证：登录、JWT 签发/校验、用户管理。
package auth

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"golang.org/x/crypto/bcrypt"
	"gorm.io/gorm"

	"github.com/yi-nology/manage-service/internal/conf"
	apperrors "github.com/yi-nology/manage-service/internal/pkg/errors"
	"github.com/yi-nology/manage-service/internal/pkg/paging"
	"github.com/yi-nology/manage-service/internal/repo/db/dao"
	"github.com/yi-nology/manage-service/internal/repo/db/model"
)

const (
	// DevJWTSecret 是未配置 AUTH_JWT_SECRET 时使用的开发密钥，启动时会告警。
	DevJWTSecret = "dev-only-manage-service-secret"
	// DefaultAdminPassword 是首次启动未配置 ADMIN_INITIAL_PASSWORD 时的 admin 密码。
	DefaultAdminPassword = "admin123"
	tokenIssuer          = "manage-service"
	defaultPageSize      = 20
	maxPageSize          = 100
)

// Service 认证与用户域服务。
type Service struct {
	users       *dao.UserRepository
	secret      []byte
	ttl         time.Duration
	adminPwd    string
	usingDevKey bool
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
	return &Service{
		users:       dao.NewUserRepository(),
		secret:      []byte(secret),
		ttl:         ttl,
		adminPwd:    adminPwd,
		usingDevKey: usingDevKey,
	}
}

// UsingDevSecret 报告当前是否使用开发密钥（bootstrap 启动告警用）。
func (s *Service) UsingDevSecret() bool {
	return s.usingDevKey
}

// View 返回给接口层的用户视图。
type View struct {
	ID           uint64
	Username     string
	DisplayName  string
	IsSuperAdmin bool
	Status       int8
	CreatedAt    time.Time
}

type claims struct {
	jwt.RegisteredClaims
	Username string `json:"username"`
	Super    bool   `json:"super"`
}

// Login 校验用户名密码并签发令牌。
func (s *Service) Login(ctx context.Context, username, password string) (*View, string, error) {
	username = strings.TrimSpace(username)
	if username == "" || password == "" {
		return nil, "", apperrors.BadRequest("username and password are required")
	}
	user, err := s.users.GetByUsername(ctx, username)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, "", apperrors.Unauthorized("invalid username or password")
		}
		return nil, "", apperrors.Wrap(apperrors.CodeDBError, "database error", err)
	}
	if bcrypt.CompareHashAndPassword([]byte(user.PasswordHash), []byte(password)) != nil {
		return nil, "", apperrors.Unauthorized("invalid username or password")
	}
	if user.Status != model.UserStatusActive {
		return nil, "", apperrors.Forbidden("user is disabled")
	}
	token, err := s.issue(user)
	if err != nil {
		return nil, "", apperrors.New(apperrors.CodeInternalError, "issue token failed")
	}
	return toView(user), token, nil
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

// Authenticate 校验令牌并加载当前用户（每次校验都读库，禁用立即生效）。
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
	user, err := s.users.GetByID(ctx, uid)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, apperrors.Unauthorized("user not found")
		}
		return nil, apperrors.Wrap(apperrors.CodeDBError, "database error", err)
	}
	if user.Status != model.UserStatusActive {
		return nil, apperrors.Forbidden("user is disabled")
	}
	return user, nil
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

// WithUser 把已认证用户放入 context。
func WithUser(ctx context.Context, user *model.User) context.Context {
	return context.WithValue(ctx, ctxKey{}, user)
}

// UserFrom 取出已认证用户。
func UserFrom(ctx context.Context) (*model.User, bool) {
	user, ok := ctx.Value(ctxKey{}).(*model.User)
	return user, ok
}
