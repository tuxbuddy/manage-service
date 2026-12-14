package dao

import (
	"context"
	"errors"
	"time"

	"gorm.io/gorm"

	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// ErrIdemConflict 同键不同请求（request_hash 不一致）：键被复用于另一个请求，
// 按判据返回 409 而不是静默执行，防止重试语义掩盖调用方的键误用。
var ErrIdemConflict = errors.New("idempotency key reused with a different request")

// IdemScope 幂等作用域三要素：项目 + 操作者 + 端点（键挂在作用域上）。
// endpoint 存路由模板（FullPath），资源实例差异由 RequestHash 兜住。
type IdemScope struct {
	ProjectID  uint64
	OperatorID uint64
	Endpoint   string
	Key        string
}

// IdempotencyRepository 业务写接口幂等键存储（issue #29）。
//
// Begin 用「唯一索引插入」做原子占位（不是查后写）：并发同键只有一个插入
// 成功拿到执行权，其余走已有行分支（回放 / 冲突 / 等待），满足
// 「并发同键请求只执行一次」的判据。
type IdempotencyRepository struct {
	db *gorm.DB
}

func NewIdempotencyRepository() *IdempotencyRepository {
	return &IdempotencyRepository{db: db.GetDB()}
}

// Begin 尝试占位执行权。
//
// 返回 (record, claimed, err)：
//   - claimed=true  ：占位成功（新插入或接管过期行），调用方执行业务逻辑；
//   - claimed=false、err=nil：已有行未过期——Status=completed 待回放，
//     Status=in-progress 为并发在途（调用方决定等待或 409）；
//   - err=ErrIdemConflict：同键但 request_hash 不一致（409）。
func (r *IdempotencyRepository) Begin(ctx context.Context, scope IdemScope, requestHash string,
	lease time.Duration,
) (*model.IdempotencyRecord, bool, error) {
	now := time.Now().UTC()
	rec := &model.IdempotencyRecord{
		ProjectID: scope.ProjectID, OperatorID: scope.OperatorID,
		Endpoint: scope.Endpoint, IdemKey: scope.Key,
		RequestHash: requestHash, Status: model.IdemStatusInProgress,
		ExpiresAt: now.Add(lease), CreatedAt: now, UpdatedAt: now,
	}
	err := r.db.WithContext(ctx).Create(rec).Error
	if err == nil {
		return rec, true, nil
	}
	if !isDuplicateKey(err) {
		return nil, false, err
	}

	// 撞唯一索引 = 已有同作用域记录：判定回放 / 冲突 / 接管。
	existing, err := r.Get(ctx, scope)
	if err != nil {
		return nil, false, err
	}
	if existing == nil {
		// 竞态：占位方刚释放（5xx 路径删除）——重试一次插入。
		err = r.db.WithContext(ctx).Create(rec).Error
		if err == nil {
			return rec, true, nil
		}
		if !isDuplicateKey(err) {
			return nil, false, err
		}
		existing, err = r.Get(ctx, scope)
		if err != nil {
			return nil, false, err
		}
		if existing == nil {
			return nil, false, errors.New("idempotency record vanished during claim")
		}
	}

	// TTL 过期语义：过期行（崩溃的 in-progress 或过保留期的 completed）
	// 视为不存在，CAS 接管后重新执行；CAS 失败说明被并发接管，交回等待路径。
	if now.After(existing.ExpiresAt) {
		result := r.db.WithContext(ctx).Model(&model.IdempotencyRecord{}).
			Where("id = ? AND expires_at < ?", existing.ID, now).
			Updates(map[string]any{
				"status":                model.IdemStatusInProgress,
				"request_hash":          requestHash,
				"response_status":       0,
				"response_body":         "",
				"response_content_type": "",
				"expires_at":            now.Add(lease),
				"updated_at":            now,
			})
		if result.Error != nil {
			return nil, false, result.Error
		}
		if result.RowsAffected == 1 {
			existing.Status = model.IdemStatusInProgress
			existing.RequestHash = requestHash
			existing.ExpiresAt = now.Add(lease)
			return existing, true, nil
		}
		fresh, err := r.Get(ctx, scope)
		if err != nil {
			return nil, false, err
		}
		if fresh == nil {
			return nil, false, errors.New("idempotency record vanished during takeover")
		}
		existing = fresh
	}

	if existing.RequestHash != requestHash {
		return existing, false, ErrIdemConflict
	}
	return existing, false, nil
}

// Get 按作用域取记录；不存在返回 (nil, nil)。
func (r *IdempotencyRepository) Get(ctx context.Context, scope IdemScope) (*model.IdempotencyRecord, error) {
	var row model.IdempotencyRecord
	err := r.db.WithContext(ctx).
		Where("project_id = ? AND operator_id = ? AND endpoint = ? AND idem_key = ?",
			scope.ProjectID, scope.OperatorID, scope.Endpoint, scope.Key).
		First(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &row, nil
}

// Complete 落响应快照（条件更新 status=in-progress，防止与接管方竞争覆盖）。
// expires_at = now + retention：完成行按保留期过期。
func (r *IdempotencyRepository) Complete(ctx context.Context, id uint64, status int,
	body, contentType string, retention time.Duration,
) error {
	now := time.Now().UTC()
	result := r.db.WithContext(ctx).Model(&model.IdempotencyRecord{}).
		Where("id = ? AND status = ?", id, model.IdemStatusInProgress).
		Updates(map[string]any{
			"status":                model.IdemStatusCompleted,
			"response_status":       status,
			"response_body":         body,
			"response_content_type": contentType,
			"expires_at":            now.Add(retention),
			"updated_at":            now,
		})
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected == 0 {
		// 占位已被接管（租约过期）：放弃写快照，副作用以业务侧落库为准。
		return nil
	}
	return nil
}

// Release 释放占位（5xx / handler panic 路径）：删除 in-progress 行，
// 让同键重试可以立即重新执行，而不是等租约过期。
func (r *IdempotencyRepository) Release(ctx context.Context, id uint64) error {
	return r.db.WithContext(ctx).
		Where("id = ? AND status = ?", id, model.IdemStatusInProgress).
		Delete(&model.IdempotencyRecord{}).Error
}

// DeleteExpired 删除 expires_at 之前的过期行（TTL 清理，返回删除行数）。
func (r *IdempotencyRepository) DeleteExpired(ctx context.Context, now time.Time) (int64, error) {
	result := r.db.WithContext(ctx).
		Where("expires_at < ?", now).
		Delete(&model.IdempotencyRecord{})
	return result.RowsAffected, result.Error
}
