package dao

import (
	"context"
	"errors"
	"time"

	"gorm.io/gorm"

	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// LeaderLeaseRepository 通用领导租约（issue #22：周期入口协调）。
// CAS 语义与 RepositoryControlLease 相同，键从 repository_id 换成 name。
type LeaderLeaseRepository struct {
	db *gorm.DB
}

func NewLeaderLeaseRepository() *LeaderLeaseRepository {
	return &LeaderLeaseRepository{db: db.GetDB()}
}

// Acquire 尝试获取（或接管已过期的）领导权，返回 (row, acquired, err)。
// acquired=false 表示租约被其他持有者占用（未过期）。
// now 由调用方注入（测试用假时钟驱动过期判定）。
func (r *LeaderLeaseRepository) Acquire(ctx context.Context, name, holder string,
	ttl time.Duration, now time.Time,
) (*model.LeaderLease, bool, error) {
	expires := now.Add(ttl)
	for attempt := 0; attempt < 3; attempt++ {
		// CAS 接管：仅当无行（条件插入）或已过期时成功。
		result := r.db.WithContext(ctx).Model(&model.LeaderLease{}).
			Where("name = ? AND expires_at < ?", name, now).
			Updates(map[string]any{
				"holder":        holder,
				"fencing_token": gorm.Expr("fencing_token + 1"),
				"expires_at":    expires,
				"updated_at":    now,
			})
		if result.Error != nil {
			return nil, false, result.Error
		}
		if result.RowsAffected > 0 {
			var row model.LeaderLease
			if err := r.db.WithContext(ctx).Where("name = ?", name).First(&row).Error; err != nil {
				return nil, false, err
			}
			return &row, true, nil
		}
		// 无过期行：可能不存在（插入）或被他人持有（已有未过期行）。
		var existing model.LeaderLease
		err := r.db.WithContext(ctx).Where("name = ?", name).First(&existing).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			row := &model.LeaderLease{
				Name: name, Holder: holder, FencingToken: 1,
				ExpiresAt: expires, CreatedAt: now, UpdatedAt: now,
			}
			if err := r.db.WithContext(ctx).Create(row).Error; err == nil {
				return row, true, nil
			} else if !isDuplicateKey(err) {
				return nil, false, err
			}
			// 并发插入撞唯一索引：回到 CAS 分支判定归属。
			continue
		}
		if err != nil {
			return nil, false, err
		}
		// 已有未过期行且持有者不同 → 非 leader。
		return &existing, false, nil
	}
	return nil, false, ErrLeaseHeld
}

// Heartbeat 按 name + holder + token 续约；被接管/清理时返回 false。
func (r *LeaderLeaseRepository) Heartbeat(ctx context.Context, name, holder string,
	fencingToken uint64, ttl time.Duration, now time.Time,
) (bool, error) {
	result := r.db.WithContext(ctx).Model(&model.LeaderLease{}).
		Where("name = ? AND holder = ? AND fencing_token = ?", name, holder, fencingToken).
		Updates(map[string]any{"expires_at": now.Add(ttl), "updated_at": now})
	if result.Error != nil {
		return false, result.Error
	}
	return result.RowsAffected > 0, nil
}

// Release 按 name + holder + token 条件删除租约（token 不匹配返回 false）。
func (r *LeaderLeaseRepository) Release(ctx context.Context, name, holder string,
	fencingToken uint64,
) (bool, error) {
	result := r.db.WithContext(ctx).
		Where("name = ? AND holder = ? AND fencing_token = ?", name, holder, fencingToken).
		Delete(&model.LeaderLease{})
	if result.Error != nil {
		return false, result.Error
	}
	return result.RowsAffected > 0, nil
}

// DeleteExpired 清理过期租约行（持有者崩溃残留；由 leader 侧周期调用）。
func (r *LeaderLeaseRepository) DeleteExpired(ctx context.Context, now time.Time) (int64, error) {
	result := r.db.WithContext(ctx).Where("expires_at < ?", now).
		Delete(&model.LeaderLease{})
	return result.RowsAffected, result.Error
}
