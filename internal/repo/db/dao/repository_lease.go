package dao

import (
	"context"
	"errors"
	"time"

	"gorm.io/gorm"

	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// RepositoryLeaseRepository 仓库租约的持久化访问。
// 所有方法都是单语句条件写 / 事务，SQLite（WAL + immediate）、MySQL、PostgreSQL
// 语义一致：并发 Acquire 恰好一胜，Fencing 校验拒绝过期持有者。
type RepositoryLeaseRepository struct {
	db *gorm.DB
}

func NewRepositoryLeaseRepository() *RepositoryLeaseRepository {
	return &RepositoryLeaseRepository{db: db.GetDB()}
}

// Acquire 原子获取租约，返回 fencing token：
//   - 无租约行 → 插入 fencing_token=1（并发插入撞唯一约束时按「未获取」处理）；
//   - 已有行且 lease_until 已过期 → 条件 UPDATE 接管，fencing_token 自增；
//   - 已有行且未过期 → 获取失败（返回 false），调用方映射为 Conflict。
//
// 全程在事务内完成「接管 UPDATE + 读回 token」或「插入」，跨方言一致。
func (r *RepositoryLeaseRepository) Acquire(ctx context.Context, resourceType string, resourceID uint64,
	holder string, ttl time.Duration, now time.Time,
) (uint64, bool, error) {
	until := now.Add(ttl)
	var token uint64
	acquired := false
	err := r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		for attempt := 0; attempt < 2; attempt++ {
			// 1) 尝试接管已过期租约（含自己此前的残留过期租约），token 自增。
			res := tx.Model(&model.RepositoryLease{}).
				Where("resource_type = ? AND resource_id = ? AND lease_until <= ?", resourceType, resourceID, now).
				Updates(map[string]any{
					"holder_id":     holder,
					"fencing_token": gorm.Expr("fencing_token + 1"),
					"lease_until":   until,
					"updated_at":    now,
				})
			if res.Error != nil {
				return res.Error
			}
			if res.RowsAffected == 1 {
				var row model.RepositoryLease
				if err := tx.Where("resource_type = ? AND resource_id = ?", resourceType, resourceID).
					First(&row).Error; err != nil {
					return err
				}
				token, acquired = row.FencingToken, true
				return nil
			}
			// 2) 无行（或行存在但未过期）→ 尝试首次插入。
			row := model.RepositoryLease{
				ResourceType: resourceType, ResourceID: resourceID,
				HolderID: holder, FencingToken: 1, LeaseUntil: until, UpdatedAt: now,
			}
			if err := tx.Create(&row).Error; err != nil {
				// 并发插入撞唯一约束：对方未过期租约已就位 → 本轮获取失败；
				// 探测不到行则是真实数据库错误，向上返回。
				var probe model.RepositoryLease
				if perr := tx.Where("resource_type = ? AND resource_id = ?", resourceType, resourceID).
					First(&probe).Error; perr == nil {
					return nil
				}
				return err
			}
			token, acquired = 1, true
			return nil
		}
		return nil
	})
	if err != nil {
		return 0, false, err
	}
	return token, acquired, nil
}

// Renew 持有者续约（心跳）：仅当租约仍归该持有者、token 未变且未过期时延长。
// 返回 false 表示租约已丢失（过期被接管 / token 过期），持有者应尽快停止关键写。
func (r *RepositoryLeaseRepository) Renew(ctx context.Context, resourceType string, resourceID uint64,
	holder string, fencingToken uint64, ttl time.Duration, now time.Time,
) (bool, error) {
	res := r.db.WithContext(ctx).Model(&model.RepositoryLease{}).
		Where("resource_type = ? AND resource_id = ? AND holder_id = ? AND fencing_token = ? AND lease_until > ?",
			resourceType, resourceID, holder, fencingToken, now).
		Updates(map[string]any{"lease_until": now.Add(ttl), "updated_at": now})
	if res.Error != nil {
		return false, res.Error
	}
	return res.RowsAffected == 1, nil
}

// VerifyFencing 关键写前的 fencing 校验：租约行仍属于该持有者、token 仍是
// 获取时返回的值且未过期才放行。旧持有者（token 已被接管方推进）在此被拒绝。
func (r *RepositoryLeaseRepository) VerifyFencing(ctx context.Context, resourceType string, resourceID uint64,
	holder string, fencingToken uint64, now time.Time,
) (bool, error) {
	var row model.RepositoryLease
	err := r.db.WithContext(ctx).
		Where("resource_type = ? AND resource_id = ?", resourceType, resourceID).
		First(&row).Error
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return false, nil
		}
		return false, err
	}
	return row.HolderID == holder && row.FencingToken == fencingToken && row.LeaseUntil.After(now), nil
}

// Release 释放租约：按 holder + token 条件删除，token 不匹配（已过期被接管）
// 则拒绝释放——旧持有者不能移除新持有者的租约。
func (r *RepositoryLeaseRepository) Release(ctx context.Context, resourceType string, resourceID uint64,
	holder string, fencingToken uint64,
) (bool, error) {
	res := r.db.WithContext(ctx).
		Where("resource_type = ? AND resource_id = ? AND holder_id = ? AND fencing_token = ?",
			resourceType, resourceID, holder, fencingToken).
		Delete(&model.RepositoryLease{})
	if res.Error != nil {
		return false, res.Error
	}
	return res.RowsAffected == 1, nil
}
