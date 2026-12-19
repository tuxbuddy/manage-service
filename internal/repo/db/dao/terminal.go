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

// MarkBrowserPoll 记录浏览器输出轮询时刻（issue #96 空闲口径）：只写
// last_browser_poll_at，不动 updated_at（后者保持「agent 侧活动」语义）。
func (r *TerminalRepository) MarkBrowserPoll(ctx context.Context, id uint64, now time.Time) error {
	return r.db.WithContext(ctx).Model(&model.TerminalSession{}).
		Where("id = ?", id).Update("last_browser_poll_at", now).Error
}

func (r *TerminalRepository) ListActiveSessionsByAgent(ctx context.Context, agentID uint64,
) ([]*model.TerminalSession, error) {
	var rows []*model.TerminalSession
	err := r.db.WithContext(ctx).
		Where("agent_id = ? AND state = ?", agentID, model.TerminalStateActive).
		Order("id ASC").Find(&rows).Error
	return rows, err
}

// CloseIdleSessions 关闭浏览器轮询停更超过窗口的活跃会话（issue #96 空闲
// 口径：COALESCE(last_browser_poll_at, created_at) < cutoff——agent 持续
// 回传输出不再保活；从未轮询过的会话按 created_at 兜底）。
// 浏览器异常退出 / agent 长时间失联的兜底，防止僵尸 shell 常驻。
func (r *TerminalRepository) CloseIdleSessions(ctx context.Context, cutoff, now time.Time,
) (int64, error) {
	res := r.db.WithContext(ctx).Model(&model.TerminalSession{}).
		Where("state = ? AND COALESCE(last_browser_poll_at, created_at) < ?",
			model.TerminalStateActive, cutoff).
		Updates(map[string]any{
			"state": model.TerminalStateClosed, "closed_at": now, "updated_at": now,
		})
	return res.RowsAffected, res.Error
}

func (r *TerminalRepository) CreateInput(ctx context.Context, row *model.TerminalInput) error {
	return r.db.WithContext(ctx).Create(row).Error
}

// inputLeaseDuration 输入投递租约时长（issue #96）：拉取方在此窗口内独占
// 该输入，窗口内 agent 未确认（ack_input_ids）则租约过期、重新可投递。
const inputLeaseDuration = 15 * time.Second

// PullDeliverableInputs 领取当前可投递的输入并对每条发放投递租约。
//
// 可投递 = 未确认（acked_at IS NULL）且无有效租约（lease_until IS NULL 或
// 已过期）。逐条 CAS（WHERE acked_at IS NULL AND (lease_until IS NULL OR
// lease_until < ?)）保证两个并发拉取不会重复投递同一条：只有把租约写进去
// 的拉取者把该输入带给 agent（issue #96 判据「至多一个在途投递」）。
func (r *TerminalRepository) PullDeliverableInputs(ctx context.Context, sessionIDs []uint64,
	limit int, now time.Time,
) ([]*model.TerminalInput, error) {
	if len(sessionIDs) == 0 {
		return nil, nil
	}
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	var leased []*model.TerminalInput
	err := r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var candidates []*model.TerminalInput
		if err := tx.Where("session_id IN ? AND acked_at IS NULL AND (lease_until IS NULL OR lease_until < ?)",
			sessionIDs, now).Order("id ASC").Limit(limit).Find(&candidates).Error; err != nil {
			return err
		}
		for _, row := range candidates {
			until := now.Add(inputLeaseDuration)
			result := tx.Model(&model.TerminalInput{}).
				Where("id = ? AND acked_at IS NULL AND (lease_until IS NULL OR lease_until < ?)",
					row.ID, now).
				Updates(map[string]any{
					"lease_until":  until,
					"delivered_at": gorm.Expr("COALESCE(delivered_at, ?)", now),
				})
			if result.Error != nil {
				return result.Error
			}
			if result.RowsAffected == 1 {
				row.LeaseUntil = &until
				if row.DeliveredAt == nil {
					row.DeliveredAt = &now
				}
				leased = append(leased, row)
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return leased, nil
}

// AckInputs agent 确认一批输入已处理（issue #96）：置 acked_at 并清租约。
// 只确认归属该 agent 会话的输入（按 agent_id 过滤），越权 id 静默忽略；
// 幂等：重复确认仍成功。
func (r *TerminalRepository) AckInputs(ctx context.Context, agentID uint64,
	inputIDs []uint64, now time.Time,
) (int64, error) {
	if len(inputIDs) == 0 {
		return 0, nil
	}
	res := r.db.WithContext(ctx).Model(&model.TerminalInput{}).
		Where("id IN ? AND acked_at IS NULL AND session_id IN (?)", inputIDs,
			r.db.Model(&model.TerminalSession{}).Select("id").Where("agent_id = ?", agentID)).
		Updates(map[string]any{"acked_at": now, "lease_until": nil})
	return res.RowsAffected, res.Error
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

// PurgeBefore 保留期清理：分批删除过期的输出/输入行与已关闭会话；活跃会话
// 永不清理（#98：单语句 DELETE 会长时间持写锁，见 dao/purge.go）。
func (r *TerminalRepository) PurgeBefore(ctx context.Context, cutoff time.Time) (int64, error) {
	var total int64
	removed, err := deleteBatched(ctx, r.db, "terminal_outputs", "id", "created_at < ?", cutoff)
	if err != nil {
		return total, err
	}
	total += removed
	removed, err = deleteBatched(ctx, r.db, "terminal_inputs", "id", "created_at < ?", cutoff)
	if err != nil {
		return total, err
	}
	total += removed
	removed, err = deleteBatched(ctx, r.db, "terminal_sessions", "id",
		"state = 'closed' AND updated_at < ?", cutoff)
	if err != nil {
		return total, err
	}
	total += removed
	return total, nil
}
