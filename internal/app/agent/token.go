package agent

import (
	"context"
	"crypto/subtle"
	"errors"
	"strings"
	"time"

	"gorm.io/gorm"

	apperrors "github.com/tuxbuddy/manage-service/internal/pkg/errors"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"

	"github.com/oekit/pkg/encoding"
	"github.com/oekit/pkg/stringx"
)

const (
	registerTokenPrefix = "mrt_"
	agentTokenPrefix    = "mat_"
	defaultTokenTTL     = 24 * time.Hour
	maxTokenTTL         = 30 * 24 * time.Hour
)

// RegisterTokenView 注册令牌视图（不含明文）。
type RegisterTokenView struct {
	ID            uint64
	TokenPrefix   string
	Description   string
	ExpiresAt     time.Time
	UsedAt        *time.Time
	UsedByAgentID uint64
	CreatedBy     uint64
	CreatedAt     time.Time
}

// CreateRegisterToken 签发一次性注册令牌；仅超级管理员可用。
// 返回值中的明文字符串只出现一次。
func (s *Service) CreateRegisterToken(ctx context.Context, operator *model.User, description string,
	ttl time.Duration,
) (*RegisterTokenView, string, error) {
	if operator == nil || !operator.IsSuperAdmin {
		return nil, "", apperrors.Forbidden("super admin required")
	}
	if ttl <= 0 {
		ttl = defaultTokenTTL
	}
	if ttl > maxTokenTTL {
		ttl = maxTokenTTL
	}
	plain, hash, prefix, err := newOpaqueToken(registerTokenPrefix)
	if err != nil {
		return nil, "", apperrors.Wrap(apperrors.CodeInternalError, "generate register token", err)
	}
	row := &model.AgentRegisterToken{
		TokenHash:   hash,
		TokenPrefix: prefix,
		Description: truncateText(strings.TrimSpace(description), 255),
		ExpiresAt:   time.Now().UTC().Add(ttl),
		CreatedBy:   operator.ID,
		CreatedAt:   time.Now().UTC(),
	}
	if err := s.tokens.Create(ctx, row); err != nil {
		return nil, "", wrapDBError(err)
	}
	return toRegisterTokenView(row), plain, nil
}

// ListRegisterTokens 分页查询注册令牌；仅超级管理员可用。
func (s *Service) ListRegisterTokens(ctx context.Context, operator *model.User, page, pageSize int) (
	[]*RegisterTokenView, int64, int, int, error,
) {
	if operator == nil || !operator.IsSuperAdmin {
		return nil, 0, 0, 0, apperrors.Forbidden("super admin required")
	}
	page, pageSize = normalizePaging(page, pageSize)
	rows, total, err := s.tokens.List(ctx, page, pageSize)
	if err != nil {
		return nil, 0, page, pageSize, wrapDBError(err)
	}
	views := make([]*RegisterTokenView, 0, len(rows))
	for _, row := range rows {
		views = append(views, toRegisterTokenView(row))
	}
	return views, total, page, pageSize, nil
}

// consumeRegisterToken 校验并原子占用一次性令牌；失败时返回可读错误。
func (s *Service) consumeRegisterToken(ctx context.Context, plain string) (*model.AgentRegisterToken, error) {
	plain = strings.TrimSpace(plain)
	if !strings.HasPrefix(plain, registerTokenPrefix) {
		return nil, apperrors.Unauthorized("invalid register token")
	}
	row, err := s.tokens.GetByHash(ctx, hashToken(plain))
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, apperrors.Unauthorized("invalid register token")
		}
		return nil, wrapDBError(err)
	}
	if row.UsedAt != nil {
		return nil, apperrors.Conflict("register token already used")
	}
	if time.Now().UTC().After(row.ExpiresAt) {
		return nil, apperrors.Unauthorized("register token expired")
	}
	consumed, err := s.tokens.Consume(ctx, row.ID, time.Now().UTC())
	if err != nil {
		return nil, wrapDBError(err)
	}
	if !consumed {
		return nil, apperrors.Conflict("register token already used")
	}
	return row, nil
}

func (s *Service) bindRegisterToken(ctx context.Context, tokenID, agentID uint64) {
	if tokenID == 0 {
		return
	}
	_ = s.tokens.BindAgent(ctx, tokenID, agentID)
}

// Authenticate 校验 agent 接入令牌（sha256 + 常量时间比较）。
func (s *Service) Authenticate(ctx context.Context, agentID uint64, provided string) (*model.Agent, error) {
	provided = strings.TrimSpace(provided)
	if provided == "" {
		return nil, apperrors.Unauthorized("agent token required")
	}
	actualHash := hashToken(provided)
	// 令牌哈希维度的缓存（issue #95，AGENT_TOKEN_CACHE_TTL_SEC 开启时生效）：
	// 命中时以缓存条目应答，免 DB 点查；未命中回落到 agent:auth:<id> 快照
	// 缓存与数据库校验（口径逐条一致）。
	if cached := s.cachedTokenAuth(ctx, agentID, actualHash); cached != nil {
		return cached, nil
	}
	// 鉴权缓存命中（Redis 共享 / 单机进程内 map）：校验状态/过期/令牌哈希后直接返回，免 DB 点查。
	if cached := cachedAgentAuth(ctx, agentID); cached != nil &&
		cached.Status == model.AgentStatusAllowed && cached.AuthTokenHash != "" &&
		(cached.AuthTokenExpiresAt == nil || !time.Now().UTC().After(*cached.AuthTokenExpiresAt)) &&
		subtle.ConstantTimeCompare([]byte(cached.AuthTokenHash), []byte(actualHash)) == 1 {
		return cached, nil
	}
	row, err := s.repo.AuthStateByID(ctx, agentID)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, apperrors.Unauthorized("invalid agent token")
		}
		return nil, wrapDBError(err)
	}
	agent := &model.Agent{
		ID: row.ID, ProjectID: row.ProjectID, AgentInstalled: row.AgentInstalled,
		Status: row.Status, AuthTokenHash: row.AuthTokenHash,
		AuthTokenExpiresAt: row.AuthTokenExpiresAt,
	}
	if agent.Status != model.AgentStatusAllowed {
		return nil, apperrors.Forbidden("agent is blocked")
	}
	if agent.AuthTokenHash == "" {
		return nil, apperrors.Unauthorized("invalid agent token")
	}
	// 令牌过期（issue #34）：过期时间只在配置 AGENT_TOKEN_TTL_HOURS 时写入，
	// 存量 NULL 令牌不受影响；到期即拒，节点带一次性注册令牌重新注册轮换。
	if agent.AuthTokenExpiresAt != nil && time.Now().UTC().After(*agent.AuthTokenExpiresAt) {
		return nil, apperrors.Unauthorized("agent token expired; re-register to rotate it")
	}
	expected := []byte(agent.AuthTokenHash)
	actual := []byte(actualHash)
	if subtle.ConstantTimeCompare(expected, actual) != 1 {
		return nil, apperrors.Unauthorized("invalid agent token")
	}
	rememberAgentAuth(ctx, agent)
	s.rememberTokenAuth(ctx, agent)
	return agent, nil
}

// authTokenExpiry 返回新签发接入令牌的过期时间（issue #34）；TTL 未配置
// 返回 nil = 不过期（缺省与存量行为——agent 侧自动轮换未上线前不强制）。
func (s *Service) authTokenExpiry(now time.Time) *time.Time {
	if s.tokenTTL <= 0 {
		return nil
	}
	expiry := now.Add(s.tokenTTL)
	return &expiry
}

// RevokeAgentToken 吊销节点接入令牌（issue #34，超管生命周期操作，与 kick
// 同级）：清空 auth_token_hash / prefix / 过期时间 → 下一次心跳等接入请求
// 401（invalid agent token），节点须带一次性注册令牌重新注册轮换新令牌
// （register 按 uuid 幂等）。幂等：已吊销节点重复吊销仍成功。
func (s *Service) RevokeAgentToken(ctx context.Context, operator *model.User, agentID uint64) error {
	if operator == nil {
		return apperrors.Unauthorized("login required")
	}
	if !operator.IsSuperAdmin {
		return apperrors.Forbidden("super admin required")
	}
	if _, err := s.loadAgent(ctx, agentID); err != nil {
		return err
	}
	fields := map[string]any{
		"auth_token_hash":       "",
		"auth_token_prefix":     "",
		"auth_token_expires_at": nil,
	}
	if err := s.repo.UpdateRegistration(ctx, agentID, fields); err != nil {
		return wrapDBError(err)
	}
	invalidateAgentAuthCache(ctx, agentID)
	return nil
}

// newOpaqueToken 生成带前缀的随机令牌，返回明文、sha256 与短前缀。
func newOpaqueToken(prefix string) (plain, hash, shortPrefix string, err error) {
	randomPart, err := stringx.RandomToken(32, stringx.TokenBase64RawURL)
	if err != nil {
		return "", "", "", err
	}
	plain = prefix + randomPart
	hash = hashToken(plain)
	if len(plain) > 12 {
		shortPrefix = plain[:12]
	} else {
		shortPrefix = plain
	}
	return plain, hash, shortPrefix, nil
}

func hashToken(plain string) string {
	return encoding.Sha256Hex([]byte(plain))
}

func toRegisterTokenView(row *model.AgentRegisterToken) *RegisterTokenView {
	return &RegisterTokenView{
		ID:            row.ID,
		TokenPrefix:   row.TokenPrefix,
		Description:   row.Description,
		ExpiresAt:     row.ExpiresAt,
		UsedAt:        row.UsedAt,
		UsedByAgentID: row.UsedByAgentID,
		CreatedBy:     row.CreatedBy,
		CreatedAt:     row.CreatedAt,
	}
}

// truncateText 收敛 oekit stringx 单源（按 rune 截断：VARCHAR 列宽按字符计，
// 此前按字节切会把中文描述腰斩成半个字符）。
func truncateText(value string, max int) string {
	out, _ := stringx.TruncRunes(value, max)
	return out
}
