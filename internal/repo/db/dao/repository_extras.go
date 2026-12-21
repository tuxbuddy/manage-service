package dao

import (
	"context"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// Delete 删除仓库记录（关联数据由 repository 域按需清理）。
func (r *RepositoryRepository) Delete(ctx context.Context, id uint64) error {
	return r.db.WithContext(ctx).Delete(&model.Repository{}, id).Error
}

func (r *SourceRepository) GetByID(ctx context.Context, id uint64) (*model.UpstreamSource, error) {
	var source model.UpstreamSource
	if err := r.db.WithContext(ctx).First(&source, id).Error; err != nil {
		return nil, err
	}
	return &source, nil
}

func (r *SourceRepository) Update(ctx context.Context, id uint64, fields map[string]any) error {
	return r.db.WithContext(ctx).Model(&model.UpstreamSource{}).Where("id = ?", id).Updates(fields).Error
}

func (r *SourceRepository) Delete(ctx context.Context, id, repositoryID uint64) error {
	return r.db.WithContext(ctx).Where("id = ? AND repository_id = ?", id, repositoryID).
		Delete(&model.UpstreamSource{}).Error
}

func (r *SourceRepository) DeleteByRepository(ctx context.Context, repositoryID uint64) error {
	return r.db.WithContext(ctx).Where("repository_id = ?", repositoryID).Delete(&model.UpstreamSource{}).Error
}

func (r *TaskRepository) DeleteByRepository(ctx context.Context, repositoryID uint64) error {
	return r.db.WithContext(ctx).Where("repository_id = ?", repositoryID).Delete(&model.RepositoryTask{}).Error
}

func (r *PackageRepository) GetByID(ctx context.Context, id uint64) (*model.RepositoryPackage, error) {
	var pkg model.RepositoryPackage
	if err := r.db.WithContext(ctx).First(&pkg, id).Error; err != nil {
		return nil, err
	}
	return &pkg, nil
}

func (r *PackageRepository) Delete(ctx context.Context, id uint64) error {
	return r.db.WithContext(ctx).Delete(&model.RepositoryPackage{}, id).Error
}

func (r *PackageRepository) DeleteByRepository(ctx context.Context, repositoryID uint64) error {
	return r.db.WithContext(ctx).Where("repository_id = ?", repositoryID).Delete(&model.RepositoryPackage{}).Error
}

func (r *PackageRepository) SetQuarantine(ctx context.Context, id uint64, quarantined bool, reason string) error {
	return r.db.WithContext(ctx).Model(&model.RepositoryPackage{}).Where("id = ?", id).
		Updates(map[string]any{"quarantined": quarantined, "quarantine_reason": reason}).Error
}

func (r *PackageRepository) ListQuarantined(ctx context.Context, repositoryID uint64) ([]*model.RepositoryPackage, error) {
	var rows []*model.RepositoryPackage
	err := r.db.WithContext(ctx).Where("repository_id = ? AND quarantined = ?", repositoryID, true).
		Order("id DESC").Find(&rows).Error
	return rows, err
}

// DeleteByRepository 清理仓库发布版本。
func (r *RevisionRepository) DeleteByRepository(ctx context.Context, repositoryID uint64) error {
	return r.db.WithContext(ctx).Where("repository_id = ?", repositoryID).Delete(&model.RepositoryRevision{}).Error
}

func (r *DistributionRepository) DeleteByRepository(ctx context.Context, repositoryID uint64) error {
	return r.db.WithContext(ctx).Where("repository_id = ?", repositoryID).Delete(&model.RepositoryDistribution{}).Error
}

// TaskLogRepository 仓库任务日志。
type TaskLogRepository struct {
	db *gorm.DB
}

func NewTaskLogRepository() *TaskLogRepository {
	return &TaskLogRepository{db: db.GetDB()}
}

func (r *TaskLogRepository) Create(ctx context.Context, row *model.RepositoryTaskLog) error {
	return r.db.WithContext(ctx).Create(row).Error
}

func (r *TaskLogRepository) ListByTask(ctx context.Context, taskID uint64) ([]*model.RepositoryTaskLog, error) {
	var rows []*model.RepositoryTaskLog
	err := r.db.WithContext(ctx).Where("task_id = ?", taskID).Order("id ASC").Find(&rows).Error
	return rows, err
}

func (r *TaskLogRepository) DeleteByRepository(ctx context.Context, repositoryID uint64) error {
	return r.db.WithContext(ctx).Where("repository_id = ?", repositoryID).Delete(&model.RepositoryTaskLog{}).Error
}

// ScheduleRepository 仓库定时同步。
type ScheduleRepository struct {
	db *gorm.DB
}

func NewScheduleRepository() *ScheduleRepository {
	return &ScheduleRepository{db: db.GetDB()}
}

func (r *ScheduleRepository) Upsert(ctx context.Context, schedule *model.RepositorySyncSchedule) error {
	var existing model.RepositorySyncSchedule
	err := r.db.WithContext(ctx).Where("repository_id = ?", schedule.RepositoryID).First(&existing).Error
	if err == nil {
		schedule.ID = existing.ID
		return r.db.WithContext(ctx).Model(&model.RepositorySyncSchedule{}).Where("id = ?", existing.ID).
			Updates(map[string]any{
				"interval_sec": schedule.IntervalSec, "enabled": schedule.Enabled,
				"next_run_at": schedule.NextRunAt, "updated_at": time.Now().UTC(),
			}).Error
	}
	if err != nil && err != gorm.ErrRecordNotFound {
		return err
	}
	return r.db.WithContext(ctx).Create(schedule).Error
}

func (r *ScheduleRepository) GetByRepository(ctx context.Context, repositoryID uint64) (*model.RepositorySyncSchedule, error) {
	var schedule model.RepositorySyncSchedule
	if err := r.db.WithContext(ctx).Where("repository_id = ?", repositoryID).First(&schedule).Error; err != nil {
		return nil, err
	}
	return &schedule, nil
}

func (r *ScheduleRepository) ListDue(ctx context.Context, now time.Time, limit int) ([]*model.RepositorySyncSchedule, error) {
	var rows []*model.RepositorySyncSchedule
	err := r.db.WithContext(ctx).Where("enabled = ? AND next_run_at <= ?", true, now).
		Order("next_run_at ASC").Limit(limit).Find(&rows).Error
	return rows, err
}

func (r *ScheduleRepository) MarkRun(ctx context.Context, id uint64, runAt time.Time, next time.Time) error {
	return r.db.WithContext(ctx).Model(&model.RepositorySyncSchedule{}).Where("id = ?", id).
		Updates(map[string]any{"last_run_at": runAt, "next_run_at": next, "updated_at": time.Now().UTC()}).Error
}

func (r *ScheduleRepository) SetEnabled(ctx context.Context, id uint64, enabled bool, next time.Time) error {
	return r.db.WithContext(ctx).Model(&model.RepositorySyncSchedule{}).Where("id = ?", id).
		Updates(map[string]any{"enabled": enabled, "next_run_at": next, "updated_at": time.Now().UTC()}).Error
}

func (r *ScheduleRepository) DeleteByRepository(ctx context.Context, repositoryID uint64) error {
	return r.db.WithContext(ctx).Where("repository_id = ?", repositoryID).Delete(&model.RepositorySyncSchedule{}).Error
}

// GPGKeyRepository 仓库授权公钥库存。
type GPGKeyRepository struct {
	db *gorm.DB
}

func NewGPGKeyRepository() *GPGKeyRepository {
	return &GPGKeyRepository{db: db.GetDB()}
}

func (r *GPGKeyRepository) Create(ctx context.Context, key *model.RepositoryGPGKey) error {
	return r.db.WithContext(ctx).Create(key).Error
}

func (r *GPGKeyRepository) List(ctx context.Context, repositoryID uint64) ([]*model.RepositoryGPGKey, error) {
	var rows []*model.RepositoryGPGKey
	err := r.db.WithContext(ctx).Where("repository_id = ?", repositoryID).Order("id ASC").Find(&rows).Error
	return rows, err
}

func (r *GPGKeyRepository) Delete(ctx context.Context, id uint64) error {
	return r.db.WithContext(ctx).Delete(&model.RepositoryGPGKey{}, id).Error
}

func (r *GPGKeyRepository) GetByID(ctx context.Context, id uint64) (*model.RepositoryGPGKey, error) {
	var key model.RepositoryGPGKey
	if err := r.db.WithContext(ctx).First(&key, id).Error; err != nil {
		return nil, err
	}
	return &key, nil
}

func (r *RepositoryRepository) ListEnabled(ctx context.Context) ([]*model.Repository, error) {
	var rows []*model.Repository
	err := r.db.WithContext(ctx).Where("status = ?", model.RepositoryStatusEnabled).Find(&rows).Error
	return rows, err
}

// RepositoryUploadRepository 仓库包分片上传。
type RepositoryUploadRepository struct {
	db *gorm.DB
}

func NewRepositoryUploadRepository() *RepositoryUploadRepository {
	return &RepositoryUploadRepository{db: db.GetDB()}
}

func (r *RepositoryUploadRepository) Create(ctx context.Context, upload *model.RepositoryUpload) error {
	return r.db.WithContext(ctx).Create(upload).Error
}

func (r *RepositoryUploadRepository) Get(ctx context.Context, id uint64) (*model.RepositoryUpload, error) {
	var upload model.RepositoryUpload
	if err := r.db.WithContext(ctx).First(&upload, id).Error; err != nil {
		return nil, err
	}
	return &upload, nil
}

func (r *RepositoryUploadRepository) Update(ctx context.Context, id uint64, fields map[string]any) error {
	return r.db.WithContext(ctx).Model(&model.RepositoryUpload{}).Where("id = ?", id).Updates(fields).Error
}

func (r *RepositoryUploadRepository) PutChunk(ctx context.Context, chunk *model.RepositoryUploadChunk) error {
	return r.db.WithContext(ctx).Where(map[string]any{
		"upload_id": chunk.UploadID, "index": chunk.Index,
	}).Assign("size", chunk.Size).Assign("path", chunk.Path).FirstOrCreate(chunk).Error
}

func (r *RepositoryUploadRepository) ListChunks(ctx context.Context, uploadID uint64) ([]*model.RepositoryUploadChunk, error) {
	var rows []*model.RepositoryUploadChunk
	err := r.db.WithContext(ctx).Where("upload_id = ?", uploadID).
		Order(clause.OrderByColumn{Column: clause.Column{Name: "index"}}).
		Find(&rows).Error
	return rows, err
}

// ClaimCompletion 原子抢占仓库包上传的合并权：仅当会话仍为 open 时推进到
// completing，成功返回 true。并发/多副本同时 complete 只有一个能继续
// 合并，避免重复写包文件/元数据与重复创建包行。
func (r *RepositoryUploadRepository) ClaimCompletion(ctx context.Context, id uint64,
	now time.Time,
) (bool, error) {
	res := r.db.WithContext(ctx).Model(&model.RepositoryUpload{}).
		Where("id = ? AND status = ?", id, model.RepositoryUploadStatusOpen).
		Updates(map[string]any{"status": model.RepositoryUploadStatusCompleting, "updated_at": now})
	return res.RowsAffected == 1, res.Error
}

// MarkCompleted 把已抢占（completing）的会话置为 completed。
func (r *RepositoryUploadRepository) MarkCompleted(ctx context.Context, id uint64,
	now time.Time,
) (bool, error) {
	res := r.db.WithContext(ctx).Model(&model.RepositoryUpload{}).
		Where("id = ? AND status = ?", id, model.RepositoryUploadStatusCompleting).
		Updates(map[string]any{"status": model.RepositoryUploadStatusCompleted, "updated_at": now})
	return res.RowsAffected == 1, res.Error
}

// ReleaseCompletion 合并失败时把 completing 会话退回 open，允许客户端重试。
func (r *RepositoryUploadRepository) ReleaseCompletion(ctx context.Context, id uint64,
	now time.Time,
) (bool, error) {
	res := r.db.WithContext(ctx).Model(&model.RepositoryUpload{}).
		Where("id = ? AND status = ?", id, model.RepositoryUploadStatusCompleting).
		Updates(map[string]any{"status": model.RepositoryUploadStatusOpen, "updated_at": now})
	return res.RowsAffected == 1, res.Error
}

// SetPaused 条件更新暂停/恢复状态：仅 open/paused 可切换（合并中 completing
// 或已完成的会话不可被覆盖）。返回是否命中。
func (r *RepositoryUploadRepository) SetPaused(ctx context.Context, id uint64, paused bool,
	now time.Time,
) (bool, error) {
	status := model.RepositoryUploadStatusOpen
	if paused {
		status = model.RepositoryUploadStatusPaused
	}
	res := r.db.WithContext(ctx).Model(&model.RepositoryUpload{}).
		Where("id = ? AND status IN ?", id,
			[]string{model.RepositoryUploadStatusOpen, model.RepositoryUploadStatusPaused}).
		Updates(map[string]any{"status": status, "updated_at": now})
	return res.RowsAffected == 1, res.Error
}

func (r *RepositoryUploadRepository) Delete(ctx context.Context, uploadID uint64) error {
	return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Where("upload_id = ?", uploadID).Delete(&model.RepositoryUploadChunk{}).Error; err != nil {
			return err
		}
		return tx.Delete(&model.RepositoryUpload{}, uploadID).Error
	})
}

// ListAllByRepository 返回仓库全部发布版本。
func (r *RevisionRepository) ListAllByRepository(ctx context.Context, repositoryID uint64) ([]*model.RepositoryRevision, error) {
	var rows []*model.RepositoryRevision
	err := r.db.WithContext(ctx).Where("repository_id = ?", repositoryID).Order("id DESC").Find(&rows).Error
	return rows, err
}

func (r *RevisionRepository) DeleteByID(ctx context.Context, id uint64) error {
	return r.db.WithContext(ctx).Delete(&model.RepositoryRevision{}, id).Error
}

// ListAllPublishable 返回可发布的包（排除隔离）。
func (r *PackageRepository) ListAllPublishable(ctx context.Context, repositoryID uint64) ([]*model.RepositoryPackage, error) {
	var pkgs []*model.RepositoryPackage
	err := r.db.WithContext(ctx).
		Where("repository_id = ? AND quarantined = ? AND location <> '' AND metadata_path <> ''", repositoryID, false).
		Order("name ASC, version ASC, release ASC, arch ASC").Find(&pkgs).Error
	return pkgs, err
}

type StorageDistributionRepository struct{ db *gorm.DB }

func NewStorageDistributionRepository() *StorageDistributionRepository {
	return &StorageDistributionRepository{db: db.GetDB()}
}

func (r *StorageDistributionRepository) Upsert(ctx context.Context, row *model.RepositoryStorageDistribution) error {
	return r.db.WithContext(ctx).Where("repository_id = ? AND node_id = ? AND revision_id = ?",
		row.RepositoryID, row.NodeID, row.RevisionID).
		Assign("status", row.Status).Assign("message", row.Message).
		Assign("updated_at", time.Now().UTC()).FirstOrCreate(row).Error
}

func (r *StorageDistributionRepository) List(ctx context.Context, repositoryID uint64) ([]*model.RepositoryStorageDistribution, error) {
	var rows []*model.RepositoryStorageDistribution
	err := r.db.WithContext(ctx).Where("repository_id = ?", repositoryID).Order("id DESC").Find(&rows).Error
	return rows, err
}
