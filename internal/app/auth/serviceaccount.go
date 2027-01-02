// serviceaccount.go 服务账号（API Key）：机器凭据的签发/吊销/轮换/鉴权
// （issue #17）。与人类口令登录完全解耦——平台客户端（fuxi 后端等无人值守
// 服务）持长期密钥调用控制面，权限收敛到 scope、审计以服务身份记录。
//
// 密钥形态：msk_ + 43 位 base64url（256 位熵）。明文只在创建/轮换响应里
// 出现一次；库里只存 sha256 hex 与可展示前缀（msk_ + 8 位），鉴权走前缀
// 点查 + 常量时间哈希比对（沿用注册令牌「只存哈希」的既有做法）。
package auth

import (
	"context"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"math"
	"strings"
	"time"

	"gorm.io/gorm"

	"github.com/oekit/pkg/encoding"
	"github.com/oekit/pkg/stringx"
	apperrors "github.com/tuxbuddy/manage-service/internal/pkg/errors"
	"github.com/tuxbuddy/manage-service/internal/pkg/paging"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

const (
	// APIKeyPrefix 服务账号密钥前缀（X-API-Key 头值形如 msk_...）。
	APIKeyPrefix = "msk_"
	// apiKeyRandomBytes 密钥随机部分字节数（256 位熵，暴力不可行）。
	apiKeyRandomBytes = 32
	// apiKeyPrefixLen 展示/查找前缀取随机部分的前 8 字符（48 位，唯一索引）。
	apiKeyPrefixLen = 8
	// lastUsedThrottle 节流窗口：窗口内重复鉴权不刷 last_used_at，避免
	// 每请求一次写放大（平台客户端高频轮询时尤为重要）。
	lastUsedThrottle = time.Minute
	// saDefaultPageSize 服务账号列表缺省分页。
	saDefaultPageSize = 20
	saMaxPageSize     = 100
)

// 服务账号权限范围（scope，issue #17 判据 2）。
const (
	// ScopeObserveAgents 只可按明确的项目和节点 ID 读取主机预检快照。
	// 必须独占，不加入 read/write/admin 的继承链。
	ScopeObserveAgents = "agents:observe"
	// Project scopes are exclusive and never inherit generic reads.
	ScopeReadK8s          = "k8s:read"
	ScopeReadAgents       = "agents:read"
	ScopeReadRepositories = "repositories:read"
	ScopeCommandStatus    = "commands:status"
	// ScopeRead 只读：agents / repositories 等查询类端点（GET）。
	ScopeRead = "read"
	// ScopeWrite 写入：commands:run、distributions 等数据变更端点。
	ScopeWrite = "write"
	// ScopeAdmin 管理：权限/身份/生命周期端点（superset of write）。
	ScopeAdmin = "admin"
)

// TokenSourceAPIKey 令牌审计来源：服务账号 API Key（issue #17 判据 3，
// 审计里与 login/cookie 区分）。
const TokenSourceAPIKey = "api-key"

// validScopes 合法 scope 集合。
var validScopes = map[string]bool{ScopeRead: true, ScopeWrite: true, ScopeAdmin: true, ScopeObserveAgents: true,
	ScopeReadK8s: true, ScopeReadAgents: true, ScopeReadRepositories: true, ScopeCommandStatus: true}

func isProjectScope(scope string) bool {
	switch scope {
	case ScopeObserveAgents, ScopeReadK8s, ScopeReadAgents, ScopeReadRepositories, ScopeCommandStatus:
		return true
	}
	return false
}

// ParseScopes 解析逗号分隔的 scope 串，去重保序；未知值忽略（宽容读取
// 库里历史数据，写入侧一律经 NormalizeScopes 校验）。
func ParseScopes(raw string) []string {
	seen := map[string]bool{}
	out := []string{}
	for _, s := range strings.Split(raw, ",") {
		s = strings.TrimSpace(s)
		if s == "" || seen[s] || !validScopes[s] {
			continue
		}
		seen[s] = true
		out = append(out, s)
	}
	return out
}

// NormalizeScopes 校验并归一化创建/轮换入参的 scope：非空、无重复、全部合法。
func NormalizeScopes(in []string) ([]string, error) {
	seen := map[string]bool{}
	out := make([]string, 0, len(in))
	for _, s := range in {
		s = strings.TrimSpace(strings.ToLower(s))
		if s == "" {
			continue
		}
		if !validScopes[s] {
			return nil, apperrors.BadRequest("invalid scope " + s + " (allowed: agents:observe, agents:read, k8s:read, repositories:read, commands:status, read, write, admin)")
		}
		if seen[s] {
			continue
		}
		seen[s] = true
		out = append(out, s)
	}
	if len(out) == 0 {
		return nil, apperrors.BadRequest("at least one scope is required (agents:observe, agents:read, k8s:read, repositories:read, commands:status, read, write, admin)")
	}
	if len(out) > 1 {
		for _, scope := range out {
			if isProjectScope(scope) {
				return nil, apperrors.BadRequest(scope + " cannot be combined with other scopes")
			}
		}
	}
	return out, nil
}

// globalScopes accepts only the persisted legacy read/write/admin vocabulary.
// In particular an unknown or mixed entry must not silently become a global key.
func globalScopes(sa *model.ServiceAccount) bool {
	if sa == nil {
		return false
	}
	for _, scope := range strings.Split(sa.Scopes, ",") {
		switch strings.TrimSpace(scope) {
		case ScopeRead, ScopeWrite, ScopeAdmin:
		default:
			return false
		}
	}
	return true
}

// AllowsServiceOperation matches a project credential to one explicitly mapped
// operation. Unmapped routes have an empty operation. Legacy keys retain their
// existing global risk model.
func AllowsServiceOperation(sa *model.ServiceAccount, risk, operation string) bool {
	if sa == nil {
		return false
	}
	if isProjectScope(sa.Scopes) {
		return risk == modelRiskRead && sa.ProjectID > 0 && sa.ProjectID <= math.MaxInt64 && operation == sa.Scopes
	}
	return globalScopes(sa) && ScopeAllows(ParseScopes(sa.Scopes), risk)
}

// AllowsServiceRequest preserves the observation and generic authorization API.
func AllowsServiceRequest(sa *model.ServiceAccount, risk string, observeAgents bool) bool {
	operation := ""
	if observeAgents {
		operation = ScopeObserveAgents
	}
	return AllowsServiceOperation(sa, risk, operation)
}

// BoundProject identifies a restricted machine principal. A malformed machine
// principal is bound to no project and must never fall through to membership.
func BoundProject(ctx context.Context) (uint64, bool) {
	sa, ok := ServiceAccountFrom(ctx)
	if !ok || globalScopes(sa) {
		return 0, false
	}
	if sa == nil || !AllowsServiceOperation(sa, modelRiskRead, sa.Scopes) {
		return 0, true
	}
	return sa.ProjectID, true
}

// ReadProject returns a project restriction for the requested read capability.
// A zero ID and nil error leave ordinary user/legacy access checks in place.
func ReadProject(ctx context.Context, scope string) (uint64, error) {
	sa, ok := ServiceAccountFrom(ctx)
	if !ok {
		return 0, nil
	}
	if !AllowsServiceOperation(sa, modelRiskRead, scope) {
		return 0, apperrors.Forbidden("service account scope does not allow this read")
	}
	if isProjectScope(sa.Scopes) {
		return sa.ProjectID, nil
	}
	return 0, nil
}

// ScopeAllows 判断 scope 集合是否覆盖端点风险级别（admin ⊇ write ⊇ read；
// 风险级别取值与 routeinv 清单一致：read / write / admin）。
func ScopeAllows(scopes []string, risk string) bool {
	has := map[string]bool{}
	for _, s := range scopes {
		has[s] = true
	}
	switch risk {
	case modelRiskAdmin:
		return has[ScopeAdmin]
	case modelRiskWrite:
		return has[ScopeAdmin] || has[ScopeWrite]
	default: // read
		return has[ScopeAdmin] || has[ScopeWrite] || has[ScopeRead]
	}
}

// 风险级别取值（与 routeinv.Risk* 同值；中间件 RiskLevel 返回同口径）。
const (
	modelRiskRead  = "read"
	modelRiskWrite = "write"
	modelRiskAdmin = "admin"
)

// ---- 合成主体（审计与业务 ctx）----

// ServiceAccountPrincipal 构造服务账号的合成用户主体：审计以服务身份记录
// （username = svc:<name>），业务 handler 沿用既有 UserFrom(ctx) 口径。
// 旧通用凭据沿用风险等级校验。独占项目凭据不具有超管身份。
//
// IsSuperAdmin 只认 admin scope（#177）：GET 在中间件恒判 read 风险，
// 「scope 由中间件收敛」的旧设计对以 IsSuperAdmin 把关的管理型 GET 不成立
// （read-scope key 曾合成出超管位，读到全站审计/任意用户资料/事件订阅）。
func ServiceAccountPrincipal(sa *model.ServiceAccount) (*model.User, TokenMeta) {
	user := &model.User{
		ID:           sa.ID,
		Username:     "svc:" + sa.Name,
		DisplayName:  "service account " + sa.Name,
		IsSuperAdmin: hasAdminScope(sa),
		Status:       model.UserStatusActive,
		CreatedAt:    sa.CreatedAt,
	}
	// 审计元信息：jti 位放密钥前缀（令牌标识），src 标明 api-key 来源。
	return user, TokenMeta{JTI: sa.KeyPrefix, Src: TokenSourceAPIKey}
}

// hasAdminScope 报告服务账号是否持有 admin scope。机器凭据的超管身份
// 只认 admin（admin ⊇ write ⊇ read；read/write 合成主体一律非超管）。
func hasAdminScope(sa *model.ServiceAccount) bool {
	if sa == nil {
		return false
	}
	for _, scope := range strings.Split(sa.Scopes, ",") {
		if strings.TrimSpace(scope) == ScopeAdmin {
			return true
		}
	}
	return false
}

// serviceAccountCtxKey 请求级服务账号上下文键。
type serviceAccountCtxKey struct{}

// WithServiceAccount 把已鉴权的服务账号放入 context（handler 据此拒绝
// 「服务账号再管理服务账号」等敏感面）。
func WithServiceAccount(ctx context.Context, sa *model.ServiceAccount) context.Context {
	return context.WithValue(ctx, serviceAccountCtxKey{}, sa)
}

// ServiceAccountFrom 取出请求携带的服务账号；普通 JWT/Cookie 请求返回 false。
func ServiceAccountFrom(ctx context.Context) (*model.ServiceAccount, bool) {
	sa, ok := ctx.Value(serviceAccountCtxKey{}).(*model.ServiceAccount)
	return sa, ok
}

// ---- 视图与入参 ----

// ServiceAccountView 服务账号视图（明文密钥永不出现在视图里）。
type ServiceAccountView struct {
	ID          uint64     `json:"id"`
	Name        string     `json:"name"`
	Description string     `json:"description,omitempty"`
	ProjectID   uint64     `json:"project_id"`
	KeyPrefix   string     `json:"key_prefix"`
	Scopes      []string   `json:"scopes"`
	Status      string     `json:"status"` // active | expired | revoked
	CreatedBy   uint64     `json:"created_by"`
	CreatedAt   time.Time  `json:"created_at"`
	UpdatedAt   time.Time  `json:"updated_at"`
	ExpiresAt   *time.Time `json:"expires_at,omitempty"`
	LastUsedAt  *time.Time `json:"last_used_at,omitempty"`
	RevokedAt   *time.Time `json:"revoked_at,omitempty"`
}

// CreateServiceAccountInput 创建服务账号入参。
type CreateServiceAccountInput struct {
	Name        string
	Description string
	ProjectID   uint64
	Scopes      []string
	// TTLHours 有效期（小时）；0 = 不过期。
	TTLHours int
}

// serviceAccountStatus 按吊销/过期推导状态展示值。
func serviceAccountStatus(sa *model.ServiceAccount) string {
	switch {
	case sa.RevokedAt != nil:
		return "revoked"
	case sa.ExpiresAt != nil && time.Now().After(*sa.ExpiresAt):
		return "expired"
	default:
		return "active"
	}
}

func toServiceAccountView(sa *model.ServiceAccount) *ServiceAccountView {
	return &ServiceAccountView{
		ID:          sa.ID,
		Name:        sa.Name,
		Description: sa.Description,
		ProjectID:   sa.ProjectID,
		KeyPrefix:   sa.KeyPrefix,
		Scopes:      ParseScopes(sa.Scopes),
		Status:      serviceAccountStatus(sa),
		CreatedBy:   sa.CreatedBy,
		CreatedAt:   sa.CreatedAt,
		UpdatedAt:   sa.UpdatedAt,
		ExpiresAt:   sa.ExpiresAt,
		LastUsedAt:  sa.LastUsedAt,
		RevokedAt:   sa.RevokedAt,
	}
}

// ---- 签发 / 吊销 / 轮换（仅超管，issue #17 判据 1）----

// generateServiceAccountKey 生成 msk_ 明文密钥与展示前缀。
func generateServiceAccountKey() (plaintext, prefix string, err error) {
	randomPart, err := stringx.RandomToken(apiKeyRandomBytes, stringx.TokenBase64RawURL)
	if err != nil {
		return "", "", err
	}
	return APIKeyPrefix + randomPart, APIKeyPrefix + randomPart[:apiKeyPrefixLen], nil
}

// hashServiceAccountKey 密钥明文 → sha256 hex（库内唯一存法）。
func hashServiceAccountKey(plaintext string) string {
	return encoding.Sha256Hex([]byte(plaintext))
}

// CreateServiceAccount 创建服务账号并返回明文密钥（**只此一次**，响应后
// 无法再次取回）。仅超管可创建（机器凭据等同高危身份签发）。
func (s *Service) CreateServiceAccount(ctx context.Context, operator *model.User,
	in CreateServiceAccountInput,
) (*ServiceAccountView, string, error) {
	if operator == nil || !operator.IsSuperAdmin {
		return nil, "", apperrors.Forbidden("super admin required")
	}
	name := strings.TrimSpace(in.Name)
	if name == "" {
		return nil, "", apperrors.BadRequest("name is required")
	}
	scopes, err := NormalizeScopes(in.Scopes)
	if err != nil {
		return nil, "", err
	}
	if in.TTLHours < 0 || in.TTLHours > int(math.MaxInt64/time.Hour) {
		return nil, "", apperrors.BadRequest("invalid ttl_hours")
	}
	if isProjectScope(scopes[0]) {
		if in.ProjectID == 0 || in.ProjectID > math.MaxInt64 {
			return nil, "", apperrors.BadRequest(scopes[0] + " requires a project_id")
		}
		if _, err := dao.NewProjectRepository().GetByID(ctx, in.ProjectID); err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return nil, "", apperrors.NotFound("project not found")
			}
			return nil, "", apperrors.Wrap(apperrors.CodeDBError, "load project failed", err)
		}
	}
	plaintext, prefix, err := generateServiceAccountKey()
	if err != nil {
		return nil, "", apperrors.New(apperrors.CodeInternalError, "generate api key failed")
	}
	sa := &model.ServiceAccount{
		Name:        name,
		Description: strings.TrimSpace(in.Description),
		ProjectID:   in.ProjectID,
		KeyPrefix:   prefix,
		KeyHash:     hashServiceAccountKey(plaintext),
		Scopes:      strings.Join(scopes, ","),
		CreatedBy:   operator.ID,
	}
	if in.TTLHours > 0 {
		exp := time.Now().UTC().Add(time.Duration(in.TTLHours) * time.Hour)
		sa.ExpiresAt = &exp
	}
	// 前缀唯一索引冲突（8 位随机数理论碰撞）时重新生成，最多 3 次。
	for attempt := 0; ; attempt++ {
		err = s.serviceAccounts.Create(ctx, sa)
		if err == nil {
			break
		}
		if attempt >= 2 || !isDuplicateKeyErr(err) {
			return nil, "", apperrors.Wrap(apperrors.CodeDBError, "create service account failed", err)
		}
		plaintext, prefix, genErr := generateServiceAccountKey()
		if genErr != nil {
			return nil, "", apperrors.New(apperrors.CodeInternalError, "generate api key failed")
		}
		sa.KeyPrefix, sa.KeyHash = prefix, hashServiceAccountKey(plaintext)
	}
	return toServiceAccountView(sa), plaintext, nil
}

// ListServiceAccounts 分页列出服务账号（只回前缀，不含明文）。
func (s *Service) ListServiceAccounts(ctx context.Context, operator *model.User,
	page, pageSize int, keyword string, projectID uint64,
) ([]*ServiceAccountView, int64, int, int, error) {
	if operator == nil || !operator.IsSuperAdmin {
		return nil, 0, 0, 0, apperrors.Forbidden("super admin required")
	}
	page, pageSize = paging.Normalize(page, pageSize, saDefaultPageSize, saMaxPageSize)
	rows, total, err := s.serviceAccounts.List(ctx, page, pageSize, strings.TrimSpace(keyword), projectID)
	if err != nil {
		return nil, 0, 0, 0, apperrors.Wrap(apperrors.CodeDBError, "database error", err)
	}
	views := make([]*ServiceAccountView, 0, len(rows))
	for _, sa := range rows {
		views = append(views, toServiceAccountView(sa))
	}
	return views, total, page, pageSize, nil
}

// GetServiceAccount 查询单个服务账号。
func (s *Service) GetServiceAccount(ctx context.Context, operator *model.User,
	id uint64,
) (*ServiceAccountView, error) {
	if operator == nil || !operator.IsSuperAdmin {
		return nil, apperrors.Forbidden("super admin required")
	}
	sa, err := s.serviceAccounts.GetByID(ctx, id)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, apperrors.NotFound("service account not found")
		}
		return nil, apperrors.Wrap(apperrors.CodeDBError, "database error", err)
	}
	return toServiceAccountView(sa), nil
}

// RevokeServiceAccount 吊销服务账号（即时生效、幂等）：已吊销再次调用仍成功。
func (s *Service) RevokeServiceAccount(ctx context.Context, operator *model.User, id uint64) error {
	if operator == nil || !operator.IsSuperAdmin {
		return apperrors.Forbidden("super admin required")
	}
	sa, err := s.serviceAccounts.GetByID(ctx, id)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return apperrors.NotFound("service account not found")
		}
		return apperrors.Wrap(apperrors.CodeDBError, "database error", err)
	}
	if sa.RevokedAt != nil {
		return nil // 幂等
	}
	now := time.Now().UTC()
	if err := s.serviceAccounts.Update(ctx, id, map[string]any{"revoked_at": now}); err != nil {
		return apperrors.Wrap(apperrors.CodeDBError, "revoke failed", err)
	}
	return nil
}

// RotateServiceAccount 轮换密钥：同一服务账号换新前缀/新哈希，旧明文立即
// 失效（等价「换钥匙不换锁」），返回新明文（同样只出现一次）。
func (s *Service) RotateServiceAccount(ctx context.Context, operator *model.User,
	id uint64,
) (*ServiceAccountView, string, error) {
	if operator == nil || !operator.IsSuperAdmin {
		return nil, "", apperrors.Forbidden("super admin required")
	}
	sa, err := s.serviceAccounts.GetByID(ctx, id)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, "", apperrors.NotFound("service account not found")
		}
		return nil, "", apperrors.Wrap(apperrors.CodeDBError, "database error", err)
	}
	if sa.RevokedAt != nil {
		return nil, "", apperrors.Conflict("service account has been revoked")
	}
	plaintext, prefix, err := generateServiceAccountKey()
	if err != nil {
		return nil, "", apperrors.New(apperrors.CodeInternalError, "generate api key failed")
	}
	fields := map[string]any{"key_prefix": prefix, "key_hash": hashServiceAccountKey(plaintext)}
	for attempt := 0; ; attempt++ {
		err = s.serviceAccounts.Update(ctx, id, fields)
		if err == nil {
			break
		}
		if attempt >= 2 || !isDuplicateKeyErr(err) {
			return nil, "", apperrors.Wrap(apperrors.CodeDBError, "rotate failed", err)
		}
		plaintext, prefix, genErr := generateServiceAccountKey()
		if genErr != nil {
			return nil, "", apperrors.New(apperrors.CodeInternalError, "generate api key failed")
		}
		fields["key_prefix"], fields["key_hash"] = prefix, hashServiceAccountKey(plaintext)
	}
	sa.KeyPrefix = prefix
	sa.KeyHash = fields["key_hash"].(string)
	return toServiceAccountView(sa), plaintext, nil
}

// AuthenticateServiceAccount 校验 X-API-Key 明文：
//   - 形状（msk_ 前缀 + 定长）不符 → 401（统一文案，不区分失败原因防探测）；
//   - 前缀点查 → sha256 常量时间比对；
//   - 已吊销 / 已过期 → 401；
//   - 成功后按节流窗口刷新 last_used_at（issue #17 判据 1 可观测）。
func (s *Service) AuthenticateServiceAccount(ctx context.Context, key string) (*model.ServiceAccount, error) {
	unauthorized := func() (*model.ServiceAccount, error) {
		return nil, apperrors.Unauthorized("invalid api key")
	}
	key = strings.TrimSpace(key)
	// 形状校验：前缀 + 随机部分定长（43 位 base64url）。
	randomPart, ok := strings.CutPrefix(key, APIKeyPrefix)
	if !ok || len(randomPart) != base64.RawURLEncoding.EncodedLen(apiKeyRandomBytes) {
		return unauthorized()
	}
	prefix := APIKeyPrefix + randomPart[:apiKeyPrefixLen]
	sa, err := s.serviceAccounts.GetByPrefix(ctx, prefix)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return unauthorized()
		}
		return nil, apperrors.Wrap(apperrors.CodeDBError, "database error", err)
	}
	got := encoding.Sha256Hex([]byte(key))
	if subtle.ConstantTimeCompare([]byte(got), []byte(sa.KeyHash)) != 1 {
		return unauthorized()
	}
	if sa.RevokedAt != nil {
		return nil, apperrors.Unauthorized("api key has been revoked")
	}
	if sa.ExpiresAt != nil && time.Now().After(*sa.ExpiresAt) {
		return nil, apperrors.Unauthorized("api key has expired")
	}
	// last_used_at 节流刷新：尽力而为，失败不影响鉴权。
	if sa.LastUsedAt == nil || time.Since(*sa.LastUsedAt) > lastUsedThrottle {
		now := time.Now().UTC()
		if err := s.serviceAccounts.TouchLastUsed(ctx, sa.ID, now); err == nil {
			sa.LastUsedAt = &now
		}
	}
	return sa, nil
}

// isDuplicateKeyErr 识别 MySQL(1062)/SQLite 唯一约束冲突（前缀碰撞重试用）。
func isDuplicateKeyErr(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "Duplicate entry") ||
		strings.Contains(msg, "UNIQUE constraint failed") ||
		strings.Contains(msg, "duplicate key value")
}
