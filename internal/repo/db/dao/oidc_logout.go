package dao

import (
	"context"
	"errors"
	"github.com/tuxbuddy/manage-service/internal/peerlogout"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// OIDCRepository OIDC 协议侧的持久化账本（logout token jti 去重）。
type OIDCRepository struct {
	db *gorm.DB
}

func NewOIDCRepository() *OIDCRepository {
	return &OIDCRepository{db: db.GetDB()}
}

// RecordLogoutJTI 登记已处理的 logout token jti；返回 false 表示重放
// （主键冲突），调用方按幂等成功处理，不再执行吊销副作用。
func (r *OIDCRepository) RecordLogoutJTI(ctx context.Context, jti string, expiresAt time.Time) (bool, error) {
	row := &model.OIDCLogoutJTI{JTI: jti, ExpiresAt: expiresAt}
	res := r.db.WithContext(ctx).Clauses(clause.OnConflict{DoNothing: true}).Create(row)
	return res.RowsAffected > 0, res.Error
}

// ApplyLogout 只有会话删除和通知去重一起提交才算处理成功。
// 返回已提交的会话，供调用方在事务外更新 JWT 吊销缓存。
func (r *OIDCRepository) ApplyLogout(ctx context.Context, jti string, expiresAt time.Time, issuer, sid, sub string) ([]model.UserSession, error) {
	var rows []model.UserSession
	err := r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		recorded, err := (&OIDCRepository{db: tx}).RecordLogoutJTI(ctx, jti, expiresAt)
		if err != nil || !recorded {
			return err
		}
		sessions := &SessionRepository{db: tx}
		if sid != "" {
			rows, err = sessions.ListByOIDCSID(ctx, issuer, sid)
		} else {
			rows, err = sessions.ListByOIDCIdentity(ctx, issuer, sub)
		}
		if err != nil {
			return err
		}
		ids := make([]string, 0, len(rows))
		for _, row := range rows {
			ids = append(ids, row.ID)
		}
		_, err = sessions.DeleteIDs(ctx, ids)
		return err
	})
	if err != nil {
		return nil, err
	}
	return rows, nil
}

// CleanupLogoutJTI 清理已过期的 jti 记录。
func (r *OIDCRepository) CleanupLogoutJTI(ctx context.Context, now time.Time) error {
	return r.db.WithContext(ctx).Where("expires_at < ?", now).Delete(&model.OIDCLogoutJTI{}).Error
}

// LogoutBrowser consumes a peer handoff even when the cookie is missing or
// belongs to a different user. A later replay cannot affect another device.
func (r *OIDCRepository) LogoutBrowser(ctx context.Context, id, issuer, subjectHash, eventID string, before, expires time.Time) ([]model.UserSession, error) {
	var rows []model.UserSession
	err := r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if eventID != "" {
			ok, err := (&OIDCRepository{db: tx}).RecordLogoutJTI(ctx, eventID, expires)
			if err != nil || !ok {
				return err
			}
		}
		if id == "" {
			return nil
		}
		var current model.UserSession
		err := tx.Where("id = ? AND source = ?", id, model.SessionSourceOIDC).First(&current).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		if current.ID != id || current.OIDCIssuer != issuer || current.OIDCSub == "" || peerlogout.Digest(current.OIDCSub) != subjectHash || current.CreatedAt.After(before) {
			return nil
		}
		q := tx.Where("user_id = ? AND source = ? AND oidc_issuer = ? AND oidc_sub = ?", current.UserID, model.SessionSourceOIDC, issuer, current.OIDCSub)
		if current.OIDCSID == "" {
			q = q.Where("id = ?", id)
		} else {
			q = q.Where("oidc_sid = ?", current.OIDCSID)
		}
		var candidates []model.UserSession
		if err = q.Find(&candidates).Error; err != nil {
			return err
		}
		var ids []string
		for _, s := range candidates {
			// SQLite stores offsets as text. Compare instants in Go for UTC handoffs.
			if !s.CreatedAt.After(before) && s.OIDCSID == current.OIDCSID && s.OIDCSub == current.OIDCSub && s.OIDCIssuer == issuer {
				ids = append(ids, s.ID)
				rows = append(rows, s)
			}
		}
		if len(ids) == 0 {
			return nil
		}
		return tx.Where("id IN ?", ids).Delete(&model.UserSession{}).Error
	})
	return rows, err
}
