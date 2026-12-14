package dao

import (
	"context"
	"time"

	"gorm.io/gorm"

	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// ApprovalRepository 一次性审批凭证（manage-service#48）：签发、按哈希
// 查询、原子消费（单行 UPDATE 抢占）、补偿退款与任务回链。
type ApprovalRepository struct {
	db *gorm.DB
}

func NewApprovalRepository() *ApprovalRepository {
	return &ApprovalRepository{db: db.GetDB()}
}

func (r *ApprovalRepository) Create(ctx context.Context, cred *model.ApprovalCredential) error {
	return r.db.WithContext(ctx).Create(cred).Error
}

// GetByTokenHash 按 token 哈希取凭证（校验阶段用；消费阶段用 Consume）。
func (r *ApprovalRepository) GetByTokenHash(ctx context.Context,
	tokenHash string,
) (*model.ApprovalCredential, error) {
	var cred model.ApprovalCredential
	if err := r.db.WithContext(ctx).
		Where("token_hash = ?", tokenHash).First(&cred).Error; err != nil {
		return nil, err
	}
	return &cred, nil
}

// Consume 原子消费：仅当凭证存在、未消费且未过期时置 consumed_at。
// 返回受影响行数——0 表示已被他人消费/过期（并发下至多一个赢家，
// 判据 2「同一凭证二次使用被拒」的落点）。
func (r *ApprovalRepository) Consume(ctx context.Context, tokenHash string,
	now time.Time,
) (int64, error) {
	result := r.db.WithContext(ctx).Model(&model.ApprovalCredential{}).
		Where("token_hash = ? AND consumed_at IS NULL AND expires_at > ?",
			tokenHash, now).
		Updates(map[string]any{"consumed_at": now})
	return result.RowsAffected, result.Error
}

// BindTask 消费成功后回链任务 ID（审批 → 执行的审计闭环）。
func (r *ApprovalRepository) BindTask(ctx context.Context, id, taskID uint64) error {
	return r.db.WithContext(ctx).Model(&model.ApprovalCredential{}).
		Where("id = ?", id).Update("consumed_by_task_id", taskID).Error
}

// Refund 任务创建失败时补偿：撤销消费，凭证回到可用（尽力而为；失败则
// 凭证保持已消费——fail closed，宁可让审批重签也不放任重复消费）。
func (r *ApprovalRepository) Refund(ctx context.Context, id uint64) error {
	return r.db.WithContext(ctx).Model(&model.ApprovalCredential{}).
		Where("id = ? AND consumed_by_task_id = 0", id).
		Update("consumed_at", nil).Error
}
