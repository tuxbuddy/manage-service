package dao

import (
	"context"
	"errors"
	"time"

	"gorm.io/gorm"

	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// AuthThrottleRepository 登录节流共享状态与缓存代际（issue #111）。
type AuthThrottleRepository struct{ db *gorm.DB }

func NewAuthThrottleRepository() *AuthThrottleRepository {
	return &AuthThrottleRepository{db: db.GetDB()}
}

// Get 读取用户名节流行；无行返回 (nil, nil)。
func (r *AuthThrottleRepository) Get(ctx context.Context, username string) (*model.AuthLoginThrottle, error) {
	var row model.AuthLoginThrottle
	err := r.db.WithContext(ctx).Where("username = ?", username).First(&row).Error
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, nil
		}
		return nil, err
	}
	return &row, nil
}

// Upsert 写回节流行（记录/清零路径共用）。
func (r *AuthThrottleRepository) Upsert(ctx context.Context, row *model.AuthLoginThrottle) error {
	return r.db.WithContext(ctx).Save(row).Error
}

// Delete 清零（成功登录）。
func (r *AuthThrottleRepository) Delete(ctx context.Context, username string) error {
	return r.db.WithContext(ctx).Where("username = ?", username).
		Delete(&model.AuthLoginThrottle{}).Error
}

// CurrentGeneration 读缓存代际（行不存在返回 1 并落默认行）。
func (r *AuthThrottleRepository) CurrentGeneration(ctx context.Context) (int64, error) {
	var row model.AuthCacheGeneration
	err := r.db.WithContext(ctx).Where("id = ?", 1).First(&row).Error
	if err == nil {
		return row.Generation, nil
	}
	if !errors.Is(err, gorm.ErrRecordNotFound) {
		return 0, err
	}
	seed := model.AuthCacheGeneration{ID: 1, Generation: 1, UpdatedAt: time.Now().UTC()}
	if err := r.db.WithContext(ctx).Create(&seed).Error; err != nil {
		// 并发播种冲突：另一副本已建行，重读。
		var again model.AuthCacheGeneration
		if rerr := r.db.WithContext(ctx).Where("id = ?", 1).First(&again).Error; rerr == nil {
			return again.Generation, nil
		}
		return 0, err
	}
	return seed.Generation, nil
}

// BumpGeneration 代际自增（InvalidateAuthCache 触发）。
func (r *AuthThrottleRepository) BumpGeneration(ctx context.Context) (int64, error) {
	gen, err := r.CurrentGeneration(ctx)
	if err != nil {
		return 0, err
	}
	next := gen + 1
	err = r.db.WithContext(ctx).Model(&model.AuthCacheGeneration{}).
		Where("id = ?", 1).
		Updates(map[string]any{"generation": next, "updated_at": time.Now().UTC()}).Error
	return next, err
}
