package dao

import (
	"context"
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
