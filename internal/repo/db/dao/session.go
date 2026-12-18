package dao

import (
	"context"
	"time"

	"gorm.io/gorm"

	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// SessionRepository 控制台 Cookie 会话的服务端持久化（多副本共享、可吊销）。
type SessionRepository struct {
	db *gorm.DB
}

func NewSessionRepository() *SessionRepository {
	return &SessionRepository{db: db.GetDB()}
}

func (r *SessionRepository) Create(ctx context.Context, rec *model.UserSession) error {
	return r.db.WithContext(ctx).Create(rec).Error
}

func (r *SessionRepository) Get(ctx context.Context, id string) (*model.UserSession, error) {
	var rec model.UserSession
	if err := r.db.WithContext(ctx).Where("id = ?", id).First(&rec).Error; err != nil {
		return nil, err
	}
	return &rec, nil
}

// Touch 滑动续期；返回是否仍命中记录（并发吊销后 rows=0，调用方据此拒绝）。
func (r *SessionRepository) Touch(ctx context.Context, id string, now time.Time) (bool, error) {
	res := r.db.WithContext(ctx).Model(&model.UserSession{}).
		Where("id = ?", id).Update("last_seen_at", now)
	return res.RowsAffected > 0, res.Error
}

func (r *SessionRepository) Delete(ctx context.Context, id string) error {
	return r.db.WithContext(ctx).Where("id = ?", id).Delete(&model.UserSession{}).Error
}

func (r *SessionRepository) DeleteByUser(ctx context.Context, userID uint64) (int64, error) {
	res := r.db.WithContext(ctx).Where("user_id = ?", userID).Delete(&model.UserSession{})
	return res.RowsAffected, res.Error
}

// ListByOIDCSID 按 OIDC 会话标识定位会话记录（back-channel 登出精确吊销）。
func (r *SessionRepository) ListByOIDCSID(ctx context.Context, issuer, sid string) ([]model.UserSession, error) {
	var rows []model.UserSession
	err := r.db.WithContext(ctx).
		Where("source = ? AND oidc_issuer = ? AND oidc_sid = ?",
			model.SessionSourceOIDC, issuer, sid).
		Find(&rows).Error
	return rows, err
}

// ListByOIDCIdentity 按 (issuer, sub) 定位该用户的全部 OIDC 会话（sid 缺失时的
// 降级吊销；不含本地口令会话）。
func (r *SessionRepository) ListByOIDCIdentity(ctx context.Context, issuer, sub string) ([]model.UserSession, error) {
	var rows []model.UserSession
	err := r.db.WithContext(ctx).
		Where("source = ? AND oidc_issuer = ? AND oidc_sub = ?",
			model.SessionSourceOIDC, issuer, sub).
		Find(&rows).Error
	return rows, err
}

func (r *SessionRepository) DeleteIDs(ctx context.Context, ids []string) (int64, error) {
	if len(ids) == 0 {
		return 0, nil
	}
	res := r.db.WithContext(ctx).Where("id IN ?", ids).Delete(&model.UserSession{})
	return res.RowsAffected, res.Error
}

// DeleteExpired 清理超过绝对过期或空闲超时的会话。
func (r *SessionRepository) DeleteExpired(ctx context.Context, now time.Time, idle, maxAbs time.Duration) (int64, error) {
	res := r.db.WithContext(ctx).
		Where("created_at < ? OR last_seen_at < ?", now.Add(-maxAbs), now.Add(-idle)).
		Delete(&model.UserSession{})
	return res.RowsAffected, res.Error
}
