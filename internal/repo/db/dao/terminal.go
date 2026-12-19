// terminal.go 远程终端会话 / 输入 / 输出 DAO。
package dao

import (
	"context"
	"time"

	"gorm.io/gorm"

	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

type TerminalRepository struct {
	db *gorm.DB
}

func NewTerminalRepository() *TerminalRepository {
	return &TerminalRepository{db: db.GetDB()}
}

func (r *TerminalRepository) CreateSession(ctx context.Context, row *model.TerminalSession) error {
	return r.db.WithContext(ctx).Create(row).Error
}

func (r *TerminalRepository) GetSession(ctx context.Context, id uint64) (*model.TerminalSession, error) {
	var row model.TerminalSession
	if err := r.db.WithContext(ctx).First(&row, id).Error; err != nil {
		return nil, err
	}
	return &row, nil
}

// CloseActiveForOperator 关闭同一操作者 + 节点上的旧活跃会话（新会话顶替旧会话）。
func (r *TerminalRepository) CloseActiveForOperator(ctx context.Context, agentID, operatorID uint64,
	now time.Time,
) error {
	return r.db.WithContext(ctx).Model(&model.TerminalSession{}).
		Where("agent_id = ? AND operator_id = ? AND state = ?", agentID, operatorID, model.TerminalStateActive).
		Updates(map[string]any{"state": model.TerminalStateClosed, "closed_at": now, "updated_at": now}).Error
}

func (r *TerminalRepository) CloseSession(ctx context.Context, id uint64, now time.Time) error {
	return r.db.WithContext(ctx).Model(&model.TerminalSession{}).
		Where("id = ? AND state = ?", id, model.TerminalStateActive).
		Updates(map[string]any{"state": model.TerminalStateClosed, "closed_at": now, "updated_at": now}).Error
}

func (r *TerminalRepository) TouchSession(ctx context.Context, id uint64, now time.Time) error {
	return r.db.WithContext(ctx).Model(&model.TerminalSession{}).
		Where("id = ?", id).Update("updated_at", now).Error
}

func (r *TerminalRepository) ListActiveSessionsByAgent(ctx context.Context, agentID uint64,
) ([]*model.TerminalSession, error) {
	var rows []*model.TerminalSession
	err := r.db.WithContext(ctx).
		Where("agent_id = ? AND state = ?", agentID, model.TerminalStateActive).
		Order("id ASC").Find(&rows).Error
	return rows, err
}

func (r *TerminalRepository) CreateInput(ctx context.Context, row *model.TerminalInput) error {
	return r.db.WithContext(ctx).Create(row).Error
}

// PullUndeliveredInputs 领取并标记已投递的输入（单事务；无会话时直接返回空）。
func (r *TerminalRepository) PullUndeliveredInputs(ctx context.Context, sessionIDs []uint64,
	limit int,
) ([]*model.TerminalInput, error) {
	if len(sessionIDs) == 0 {
		return nil, nil
	}
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	var rows []*model.TerminalInput
	err := r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Where("session_id IN ? AND delivered = ?", sessionIDs, false).
			Order("id ASC").Limit(limit).Find(&rows).Error; err != nil {
			return err
		}
		if len(rows) == 0 {
			return nil
		}
		ids := make([]uint64, 0, len(rows))
		for _, row := range rows {
			ids = append(ids, row.ID)
		}
		return tx.Model(&model.TerminalInput{}).Where("id IN ?", ids).Update("delivered", true).Error
	})
	if err != nil {
		return nil, err
	}
	return rows, nil
}

func (r *TerminalRepository) AppendOutput(ctx context.Context, row *model.TerminalOutput) error {
	return r.db.WithContext(ctx).Create(row).Error
}

func (r *TerminalRepository) ListOutputs(ctx context.Context, sessionID, afterID uint64,
	limit int,
) ([]*model.TerminalOutput, error) {
	if limit <= 0 || limit > 500 {
		limit = 200
	}
	var rows []*model.TerminalOutput
	err := r.db.WithContext(ctx).
		Where("session_id = ? AND id > ?", sessionID, afterID).
		Order("id ASC").Limit(limit).Find(&rows).Error
	return rows, err
}
