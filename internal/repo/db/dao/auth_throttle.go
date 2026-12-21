package dao

import (
	"context"
	"errors"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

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

// Mutate 在事务内原子更新用户名对应的节流行（登录失败记账专用）。
// 并发安全：先以 ON CONFLICT DO NOTHING 补种行，再 SELECT ... FOR UPDATE
// 锁行（SQLite 由 DSN 的 _txlock=immediate 开启事务即取写锁），最后 Save
// 写回。旧实现是事务外 Get + Save，多个副本/并发请求同时读到同一 FailCount
// 后各自加一再覆盖写，会把并发失败吞成一次，削弱跨副本防爆破阈值。
func (r *AuthThrottleRepository) Mutate(ctx context.Context, username string,
	mutate func(row *model.AuthLoginThrottle) error,
) error {
	now := time.Now().UTC()
	return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		seed := &model.AuthLoginThrottle{
			Username: username, WindowStart: now, UpdatedAt: now,
		}
		if err := tx.Clauses(clause.OnConflict{
			Columns: []clause.Column{{Name: "username"}}, DoNothing: true,
		}).Create(seed).Error; err != nil {
			return err
		}
		var row model.AuthLoginThrottle
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
			Where("username = ?", username).First(&row).Error; err != nil {
			return err
		}
		if err := mutate(&row); err != nil {
			return err
		}
		row.UpdatedAt = time.Now().UTC()
		return tx.Save(&row).Error
	})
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
// 用 SQL 侧 generation + 1 原子自增：旧实现先读当前值再写回、
// 并发失效会互相覆盖；自增保证每次失效都产生新的代际。
func (r *AuthThrottleRepository) BumpGeneration(ctx context.Context) (int64, error) {
	if _, err := r.CurrentGeneration(ctx); err != nil {
		return 0, err
	}
	if err := r.db.WithContext(ctx).Model(&model.AuthCacheGeneration{}).
		Where("id = ?", 1).
		Updates(map[string]any{
			"generation": gorm.Expr("generation + 1"),
			"updated_at": time.Now().UTC(),
		}).Error; err != nil {
		return 0, err
	}
	return r.CurrentGeneration(ctx)
}
