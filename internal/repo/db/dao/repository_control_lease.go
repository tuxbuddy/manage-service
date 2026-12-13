package dao

import (
	"context"
	"errors"
	"strings"
	"time"

	"gorm.io/gorm"

	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// ErrLeaseHeld 租约被其他持有者占用（未过期）；ErrLeaseLost 租约已被接管或清除。
// 应用层把 ErrLeaseHeld 映射为 Conflict，与原进程内锁的对外行为一致。
var (
	ErrLeaseHeld = errors.New("repository control lease held by another holder")
	ErrLeaseLost = errors.New("repository control lease lost")
)

// RepositoryControlLeaseRepository 仓库控制面租约（sync/publish/migrate 跨副本互斥）。
type RepositoryControlLeaseRepository struct {
	db *gorm.DB
}

func NewRepositoryControlLeaseRepository() *RepositoryControlLeaseRepository {
	return &RepositoryControlLeaseRepository{db: db.GetDB()}
}

// Acquire 获取（或接管已过期的）仓库租约，返回带自增 fencing_token 的租约行。
//
// 流程：先 CAS 接管（仅当 expires_at 已过，token 单调自增），无匹配行则条件
// 插入（唯一索引兜住并发插入，撞上后重试 CAS）；3 次仍拿不到视为被占。
// 不做同持有者重入：holder 相同也不能绕过互斥（同一进程的并发操作同样冲突），
// 持有者崩溃后由接管路径凭过期条件拿回租约。
func (r *RepositoryControlLeaseRepository) Acquire(ctx context.Context, repositoryID uint64,
	holder string, lease time.Duration,
) (*model.RepositoryControlLease, error) {
	now := time.Now().UTC()
	leaseUntil := now.Add(lease)
	for attempt := 0; attempt < 3; attempt++ {
		result := r.db.WithContext(ctx).Model(&model.RepositoryControlLease{}).
			Where("repository_id = ? AND expires_at < ?", repositoryID, now).
			Updates(map[string]any{
				"holder":        holder,
				"fencing_token": gorm.Expr("fencing_token + 1"),
				"expires_at":    leaseUntil,
				"updated_at":    now,
			})
		if result.Error != nil {
			return nil, result.Error
		}
		if result.RowsAffected > 0 {
			var row model.RepositoryControlLease
			if err := r.db.WithContext(ctx).
				Where("repository_id = ?", repositoryID).First(&row).Error; err != nil {
				return nil, err
			}
			return &row, nil
		}
		row := &model.RepositoryControlLease{
			RepositoryID: repositoryID, Holder: holder, FencingToken: 1,
			ExpiresAt: leaseUntil, CreatedAt: now, UpdatedAt: now,
		}
		if err := r.db.WithContext(ctx).Create(row).Error; err == nil {
			return row, nil
		} else if !isDuplicateKey(err) {
			return nil, err
		}
		// 并发插入撞唯一索引：另一副本先建了行，回到 CAS 分支判定归属。
	}
	return nil, ErrLeaseHeld
}

// Heartbeat 按 holder + token 条件续约；租约已被接管或被清理时返回 false
// （fencing：旧持有者凭这一点在提交前放弃写入）。
func (r *RepositoryControlLeaseRepository) Heartbeat(ctx context.Context, repositoryID uint64,
	holder string, fencingToken uint64, lease time.Duration,
) (bool, error) {
	now := time.Now().UTC()
	result := r.db.WithContext(ctx).Model(&model.RepositoryControlLease{}).
		Where("repository_id = ? AND holder = ? AND fencing_token = ?", repositoryID, holder, fencingToken).
		Updates(map[string]any{"expires_at": now.Add(lease), "updated_at": now})
	if result.Error != nil {
		return false, result.Error
	}
	return result.RowsAffected > 0, nil
}

// Release 按 holder + token 条件删除租约；token 不匹配（已被接管）返回 false，
// 拒绝释放。
func (r *RepositoryControlLeaseRepository) Release(ctx context.Context, repositoryID uint64,
	holder string, fencingToken uint64,
) (bool, error) {
	result := r.db.WithContext(ctx).
		Where("repository_id = ? AND holder = ? AND fencing_token = ?", repositoryID, holder, fencingToken).
		Delete(&model.RepositoryControlLease{})
	if result.Error != nil {
		return false, result.Error
	}
	return result.RowsAffected > 0, nil
}

// DeleteExpired 清理过期租约（持有者进程崩溃后的残留行，reaper 周期调用）。
func (r *RepositoryControlLeaseRepository) DeleteExpired(ctx context.Context, now time.Time) (int64, error) {
	result := r.db.WithContext(ctx).
		Where("expires_at < ?", now).
		Delete(&model.RepositoryControlLease{})
	return result.RowsAffected, result.Error
}

// isDuplicateKey 识别并发插入撞唯一索引（SQLite/MySQL/PG 文案不同）。
func isDuplicateKey(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, gorm.ErrDuplicatedKey) {
		return true
	}
	msg := err.Error()
	return strings.Contains(msg, "UNIQUE constraint failed") ||
		strings.Contains(msg, "unique constraint") ||
		strings.Contains(msg, "Duplicate entry") ||
		strings.Contains(msg, "duplicate key value")
}
