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

// CleanupLogoutJTI 清理已过期的 jti 记录。
func (r *OIDCRepository) CleanupLogoutJTI(ctx context.Context, now time.Time) error {
	return r.db.WithContext(ctx).Where("expires_at < ?", now).Delete(&model.OIDCLogoutJTI{}).Error
}
