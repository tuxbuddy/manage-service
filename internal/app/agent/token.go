package agent

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"strings"
	"time"

	"gorm.io/gorm"

	apperrors "github.com/tuxbuddy/manage-service/internal/pkg/errors"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"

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
	RevokedAt     *time.Time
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

// RevokeRegisterToken 吊销一次性注册令牌；仅超级管理员可用。
// 吊销是即时生效的：即便令牌尚未过期、尚未使用，之后也不能再注册。
func (s *Service) RevokeRegisterToken(ctx context.Context, operator *model.User, tokenID uint64) error {
	if operator == nil || !operator.IsSuperAdmin {
		return apperrors.Forbidden("super admin required")
	}
	if tokenID == 0 {
		return apperrors.BadRequest("token_id must be a positive integer")
	}
	if _, err := s.tokens.GetByID(ctx, tokenID); err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return apperrors.NotFound("register token not found")
		}
		return wrapDBError(err)
	}
	revoked, err := s.tokens.Revoke(ctx, tokenID, time.Now().UTC())
	if err != nil {
		return wrapDBError(err)
	}
	if !revoked {
		return apperrors.Conflict("register token already revoked")
	}
	return nil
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
	if row.RevokedAt != nil {
		return nil, apperrors.Unauthorized("register token revoked")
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
	agent, err := s.repo.GetByID(ctx, agentID)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, apperrors.Unauthorized("invalid agent token")
		}
		return nil, wrapDBError(err)
	}
	if agent.Status != model.AgentStatusAllowed {
		return nil, apperrors.Forbidden("agent is blocked")
	}
	if agent.AuthTokenHash == "" {
		return nil, apperrors.Unauthorized("invalid agent token")
	}
	expected := []byte(agent.AuthTokenHash)
	actual := []byte(hashToken(provided))
	if subtle.ConstantTimeCompare(expected, actual) != 1 {
		return nil, apperrors.Unauthorized("invalid agent token")
	}
	return agent, nil
}

// newOpaqueToken 生成带前缀的随机令牌，返回明文、sha256 与短前缀。
func newOpaqueToken(prefix string) (plain, hash, shortPrefix string, err error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", "", "", err
	}
	plain = prefix + base64.RawURLEncoding.EncodeToString(buf)
	hash = hashToken(plain)
	if len(plain) > 12 {
		shortPrefix = plain[:12]
	} else {
		shortPrefix = plain
	}
	return plain, hash, shortPrefix, nil
}

func hashToken(plain string) string {
	sum := sha256.Sum256([]byte(plain))
	return hex.EncodeToString(sum[:])
}

func toRegisterTokenView(row *model.AgentRegisterToken) *RegisterTokenView {
	return &RegisterTokenView{
		ID:            row.ID,
		TokenPrefix:   row.TokenPrefix,
		Description:   row.Description,
		ExpiresAt:     row.ExpiresAt,
		UsedAt:        row.UsedAt,
		UsedByAgentID: row.UsedByAgentID,
		RevokedAt:     row.RevokedAt,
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
