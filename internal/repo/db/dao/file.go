// file.go 主机文件只读请求 DAO：请求行 + 下载分块 + 租约/清理。
package dao

import (
	"context"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

type FileRepository struct {
	db *gorm.DB
}

func NewFileRepository() *FileRepository {
	return &FileRepository{db: db.GetDB()}
}

func (r *FileRepository) CreateRequest(ctx context.Context, row *model.FileRequest) error {
	return r.db.WithContext(ctx).Create(row).Error
}

func (r *FileRepository) GetRequest(ctx context.Context, id uint64) (*model.FileRequest, error) {
	var row model.FileRequest
	if err := r.db.WithContext(ctx).First(&row, id).Error; err != nil {
		return nil, err
	}
	return &row, nil
}

// CountActiveByOperatorAgent 统计同一操作者在同一节点上未完成的请求数（并发闸）。
func (r *FileRepository) CountActiveByOperatorAgent(ctx context.Context, operatorID, agentID uint64) (int64, error) {
	var n int64
	err := r.db.WithContext(ctx).Model(&model.FileRequest{}).
		Where("operator_id = ? AND agent_id = ? AND status IN ?", operatorID, agentID,
			[]string{model.FileStatusPending, model.FileStatusRunning}).
		Count(&n).Error
	return n, err
}

// PullPending 领取该节点的待处理请求：pending，或 running 但租约已过期的重投。
// 逐条 CAS（status=pending 或 lease_until < now）置 running + 新租约，保证并发
// 拉取不会把同一条请求同时发给两个领取者。读操作幂等，租约过期可安全重投。
func (r *FileRepository) PullPending(ctx context.Context, agentID uint64, limit int,
	now time.Time, lease time.Duration,
) ([]*model.FileRequest, error) {
	if limit <= 0 || limit > 50 {
		limit = 10
	}
	var leased []*model.FileRequest
	err := r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var candidates []*model.FileRequest
		if err := tx.Where("agent_id = ? AND (status = ? OR (status = ? AND lease_until < ?))",
			agentID, model.FileStatusPending, model.FileStatusRunning, now).
			Order("id ASC").Limit(limit).Find(&candidates).Error; err != nil {
			return err
		}
		for _, row := range candidates {
			until := now.Add(lease)
			res := tx.Model(&model.FileRequest{}).
				Where("id = ? AND (status = ? OR (status = ? AND lease_until < ?))",
					row.ID, model.FileStatusPending, model.FileStatusRunning, now).
				Updates(map[string]any{
					"status":      model.FileStatusRunning,
					"lease_until": until,
					"updated_at":  now,
				})
			if res.Error != nil {
				return res.Error
			}
			if res.RowsAffected == 1 {
				row.Status = model.FileStatusRunning
				row.LeaseUntil = &until
				row.UpdatedAt = now
				leased = append(leased, row)
			}
		}
		return nil
	})
	return leased, err
}

// CompleteRequest 写入终态（done / failed / denied）。仅 pending/running 可转终态，
// 重复回执不覆盖已终态的行（幂等）。
func (r *FileRepository) CompleteRequest(ctx context.Context, id uint64, status, errorCode,
	errMsg, resultJSON string, now time.Time,
) error {
	return r.db.WithContext(ctx).Model(&model.FileRequest{}).
		Where("id = ? AND status IN ?", id,
			[]string{model.FileStatusPending, model.FileStatusRunning}).
		Updates(map[string]any{
			"status":       status,
			"error_code":   errorCode,
			"error":        errMsg,
			"result_json":  resultJSON,
			"completed_at": now,
			"updated_at":   now,
		}).Error
}

// SaveChunk 保存下载分块（(request_id, seq) 幂等 upsert，重投不产生重复行）；
// last=true 时在同一事务里把请求置 done 并写入分块数 / 总大小 / sha256。
func (r *FileRepository) SaveChunk(ctx context.Context, requestID uint64, seq int, data []byte,
	last bool, totalSize int64, sha256Hex string, now time.Time,
) error {
	return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		chunk := &model.FileChunk{RequestID: requestID, Seq: seq, Data: data, Size: len(data), CreatedAt: now}
		if err := tx.Clauses(clause.OnConflict{
			Columns:   []clause.Column{{Name: "request_id"}, {Name: "seq"}},
			DoUpdates: clause.AssignmentColumns([]string{"data", "size", "created_at"}),
		}).Create(chunk).Error; err != nil {
			return err
		}
		updates := map[string]any{"updated_at": now}
		if last {
			updates["status"] = model.FileStatusDone
			updates["chunk_count"] = seq + 1
			updates["total_size"] = totalSize
			updates["sha256"] = sha256Hex
			updates["completed_at"] = now
		}
		res := tx.Model(&model.FileRequest{}).
			Where("id = ? AND status = ?", requestID, model.FileStatusRunning).
			Updates(updates)
		if res.Error != nil {
			return res.Error
		}
		if last && res.RowsAffected != 1 {
			return gorm.ErrRecordNotFound
		}
		return nil
	})
}

func (r *FileRepository) ListChunks(ctx context.Context, requestID uint64) ([]*model.FileChunk, error) {
	var rows []*model.FileChunk
	err := r.db.WithContext(ctx).Where("request_id = ?", requestID).Order("seq ASC").Find(&rows).Error
	return rows, err
}

// ExpireStale 把超时未完成的请求置 expired：pending 按 created_at，running 按
// lease_until（节点长期失联导致租约不再续期）。
func (r *FileRepository) ExpireStale(ctx context.Context, cutoff, now time.Time) (int64, error) {
	res := r.db.WithContext(ctx).Model(&model.FileRequest{}).
		Where("(status = ? AND created_at < ?) OR (status = ? AND lease_until < ?)",
			model.FileStatusPending, cutoff, model.FileStatusRunning, cutoff).
		Updates(map[string]any{
			"status":       model.FileStatusExpired,
			"completed_at": now,
			"updated_at":   now,
		})
	return res.RowsAffected, res.Error
}

// PurgeTerminalBefore 分批清理超过保留期的终态请求及其分块。
func (r *FileRepository) PurgeTerminalBefore(ctx context.Context, cutoff time.Time) (int64, error) {
	terminal := []string{
		model.FileStatusDone, model.FileStatusFailed,
		model.FileStatusDenied, model.FileStatusExpired,
	}
	var removed int64
	const batch = 200
	for {
		var ids []uint64
		if err := r.db.WithContext(ctx).Model(&model.FileRequest{}).
			Where("status IN ? AND updated_at < ?", terminal, cutoff).
			Limit(batch).Pluck("id", &ids).Error; err != nil {
			return removed, err
		}
		if len(ids) == 0 {
			return removed, nil
		}
		err := r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			if err := tx.Where("request_id IN ?", ids).Delete(&model.FileChunk{}).Error; err != nil {
				return err
			}
			res := tx.Where("id IN ?", ids).Delete(&model.FileRequest{})
			removed += res.RowsAffected
			return res.Error
		})
		if err != nil {
			return removed, err
		}
		if len(ids) < batch {
			return removed, nil
		}
	}
}
