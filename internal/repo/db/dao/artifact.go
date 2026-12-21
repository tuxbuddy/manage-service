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

// ArtifactRepository 物料与分片上传会话。
type ArtifactRepository struct {
	db *gorm.DB
}

func NewArtifactRepository() *ArtifactRepository {
	return &ArtifactRepository{db: db.GetDB()}
}

func (r *ArtifactRepository) Create(ctx context.Context, artifact *model.Artifact) error {
	return r.db.WithContext(ctx).Create(artifact).Error
}

func (r *ArtifactRepository) GetByID(ctx context.Context, id uint64) (*model.Artifact, error) {
	var artifact model.Artifact
	if err := r.db.WithContext(ctx).First(&artifact, id).Error; err != nil {
		return nil, err
	}
	return &artifact, nil
}

func (r *ArtifactRepository) GetBySHA256(ctx context.Context, sha string) (*model.Artifact, error) {
	var artifact model.Artifact
	if err := r.db.WithContext(ctx).Where("sha256 = ?", sha).First(&artifact).Error; err != nil {
		return nil, err
	}
	return &artifact, nil
}

// FindBySHAInScope 查找同作用域下已存在的同内容制品（内容寻址去重）。
// projectID>0 时项目成员共享同项目行；projectID=0（未指定项目/历史行）仅
// 创建者可见，必须同时匹配 createdBy，避免把他人不可见的行返回给上传者。
// 无匹配返回 (nil, nil)。
func (r *ArtifactRepository) FindBySHAInScope(ctx context.Context, sha string,
	projectID, createdBy uint64,
) (*model.Artifact, error) {
	q := r.db.WithContext(ctx).Where("sha256 = ? AND project_id = ?", sha, projectID)
	if projectID == 0 {
		q = q.Where("created_by = ?", createdBy)
	}
	var artifact model.Artifact
	if err := q.Order("id ASC").First(&artifact).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, nil
		}
		return nil, err
	}
	return &artifact, nil
}

// ArtifactScope 物料列表的数据范围（issue #75 跨部门隔离）。
// 三种互斥视角，按优先级：ProjectID 显式过滤 > All 超管全量 > 可见集合兜底。
type ArtifactScope struct {
	// All 超管视角：不过滤（ProjectID 非 0 时仍按项目过滤）。
	All bool
	// ProjectID 显式项目过滤（0 = 不指定）。
	ProjectID uint64
	// VisibleProjects 普通用户可见（成员）项目集合。
	VisibleProjects []uint64
	// UserID 兜底可见性：project_id=0 的行仅创建者可见。
	UserID uint64
}

func (r *ArtifactRepository) List(ctx context.Context, page, pageSize int, keyword string,
	scope ArtifactScope,
) ([]*model.Artifact, int64, error) {
	query := r.db.WithContext(ctx).Model(&model.Artifact{})
	if keyword != "" {
		like := "%" + keyword + "%"
		// 显式括号：与下方 scope 条件（含 OR）组合时保持优先级。
		query = query.Where("(name LIKE ? OR filename LIKE ? OR sha256 LIKE ?)", like, like, like)
	}
	switch {
	case scope.ProjectID != 0:
		query = query.Where("project_id = ?", scope.ProjectID)
	case scope.All:
		// 超管全量。
	default:
		// 成员项目 ∪ 自己上传的未指定项目行；括号防与 keyword 条件的 OR 串接。
		if len(scope.VisibleProjects) > 0 {
			query = query.Where(
				"(project_id IN ? OR (project_id = 0 AND created_by = ?))",
				scope.VisibleProjects, scope.UserID)
		} else {
			query = query.Where("project_id = 0 AND created_by = ?", scope.UserID)
		}
	}
	var total int64
	if err := query.Count(&total).Error; err != nil {
		return nil, 0, err
	}
	var rows []*model.Artifact
	err := query.Order("id DESC").Offset((page - 1) * pageSize).Limit(pageSize).Find(&rows).Error
	return rows, total, err
}

func (r *ArtifactRepository) Delete(ctx context.Context, id uint64) error {
	return r.db.WithContext(ctx).Delete(&model.Artifact{}, id).Error
}

func (r *ArtifactRepository) CreateUpload(ctx context.Context, upload *model.ArtifactUpload) error {
	return r.db.WithContext(ctx).Create(upload).Error
}

func (r *ArtifactRepository) GetUpload(ctx context.Context, id uint64) (*model.ArtifactUpload, error) {
	var upload model.ArtifactUpload
	if err := r.db.WithContext(ctx).First(&upload, id).Error; err != nil {
		return nil, err
	}
	return &upload, nil
}

func (r *ArtifactRepository) UpdateUpload(ctx context.Context, id uint64, fields map[string]any) error {
	return r.db.WithContext(ctx).Model(&model.ArtifactUpload{}).Where("id = ?", id).Updates(fields).Error
}

// ClaimUploadCompletion 原子抢占分片上传的合并权：仅当会话仍为 open 时
// 推进到 completing，成功返回 true。并发/多副本同时 complete 只有一个能
// 抢到，避免重复合并与重复写入制品行。
func (r *ArtifactRepository) ClaimUploadCompletion(ctx context.Context, id uint64,
	now time.Time,
) (bool, error) {
	res := r.db.WithContext(ctx).Model(&model.ArtifactUpload{}).
		Where("id = ? AND status = ?", id, model.ArtifactUploadStatusOpen).
		Updates(map[string]any{"status": model.ArtifactUploadStatusCompleting, "updated_at": now})
	return res.RowsAffected == 1, res.Error
}

// MarkUploadCompleted 把已抢占（completing）的会话置为 completed。
func (r *ArtifactRepository) MarkUploadCompleted(ctx context.Context, id uint64,
	now time.Time,
) (bool, error) {
	res := r.db.WithContext(ctx).Model(&model.ArtifactUpload{}).
		Where("id = ? AND status = ?", id, model.ArtifactUploadStatusCompleting).
		Updates(map[string]any{"status": model.ArtifactUploadStatusCompleted, "updated_at": now})
	return res.RowsAffected == 1, res.Error
}

// ReleaseUploadCompletion 合并失败时把 completing 会话退回 open，允许客户端重试。
func (r *ArtifactRepository) ReleaseUploadCompletion(ctx context.Context, id uint64,
	now time.Time,
) (bool, error) {
	res := r.db.WithContext(ctx).Model(&model.ArtifactUpload{}).
		Where("id = ? AND status = ?", id, model.ArtifactUploadStatusCompleting).
		Updates(map[string]any{"status": model.ArtifactUploadStatusOpen, "updated_at": now})
	return res.RowsAffected == 1, res.Error
}

func (r *ArtifactRepository) PutChunk(ctx context.Context, chunk *model.ArtifactChunk) error {
	// index 是保留字：用 map 让 GORM 按方言引用标识符（sqlite/mysql 反引号、pg 双引号）。
	return r.db.WithContext(ctx).Where(map[string]any{
		"upload_id": chunk.UploadID, "index": chunk.Index,
	}).Assign("size", chunk.Size).Assign("path", chunk.Path).
		FirstOrCreate(chunk).Error
}

func (r *ArtifactRepository) ListChunks(ctx context.Context, uploadID uint64) ([]*model.ArtifactChunk, error) {
	var rows []*model.ArtifactChunk
	err := r.db.WithContext(ctx).Where("upload_id = ?", uploadID).
		Order(clause.OrderByColumn{Column: clause.Column{Name: "index"}}).
		Find(&rows).Error
	return rows, err
}

// ListExpiredArtifacts 返回已过期（expires_at < now）的制品行（issue #53）。
// 只读：调用方先做「诊断引用保护」判定，再决定删除哪些行。
func (r *ArtifactRepository) ListExpiredArtifacts(ctx context.Context,
	now time.Time,
) ([]*model.Artifact, error) {
	var rows []*model.Artifact
	err := r.db.WithContext(ctx).
		Where("expires_at IS NOT NULL AND expires_at < ?", now).
		Order("id ASC").Find(&rows).Error
	return rows, err
}

// DeleteArtifactsByIDs 删除指定制品行（issue #53）。
func (r *ArtifactRepository) DeleteArtifactsByIDs(ctx context.Context, ids []uint64) error {
	if len(ids) == 0 {
		return nil
	}
	return r.db.WithContext(ctx).Delete(&model.Artifact{}, ids).Error
}

// SetArtifactOwnership 更新制品的归属与过期时刻（issue #53）：
// expiresAt 为 nil 表示永不过期（人工运维物料）。
func (r *ArtifactRepository) SetArtifactOwnership(ctx context.Context, id uint64,
	source string, expiresAt *time.Time,
) error {
	return r.db.WithContext(ctx).Model(&model.Artifact{}).Where("id = ?", id).
		Updates(map[string]any{"source": source, "expires_at": expiresAt}).Error
}

// ListArtifactDiagnosisRefs 返回引用了指定制品的诊断任务（issue #53）：
// 用于「诊断下载保障窗口内不删制品」的引用保护。
func (r *ArtifactRepository) ListArtifactDiagnosisRefs(ctx context.Context,
	artifactIDs []uint64,
) ([]*model.DiagnosisTask, error) {
	if len(artifactIDs) == 0 {
		return nil, nil
	}
	var rows []*model.DiagnosisTask
	err := r.db.WithContext(ctx).Where("artifact_id IN ?", artifactIDs).Find(&rows).Error
	return rows, err
}

// ListStaleUploads 返回超过宽限时间没有推进的分片上传会话（issue #53）：
// 进程崩溃会留下「孤儿」会话——临时分片与行都占着磁盘。
func (r *ArtifactRepository) ListStaleUploads(ctx context.Context,
	before time.Time,
) ([]*model.ArtifactUpload, error) {
	var rows []*model.ArtifactUpload
	err := r.db.WithContext(ctx).
		Where("updated_at < ? AND status <> ?", before, "completed").
		Order("id ASC").Find(&rows).Error
	return rows, err
}

func (r *ArtifactRepository) DeleteUpload(ctx context.Context, uploadID uint64) error {
	return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Where("upload_id = ?", uploadID).Delete(&model.ArtifactChunk{}).Error; err != nil {
			return err
		}
		return tx.Delete(&model.ArtifactUpload{}, uploadID).Error
	})
}

func (r *ArtifactRepository) GetByMD5(ctx context.Context, md5 string) (*model.Artifact, error) {
	var artifact model.Artifact
	if err := r.db.WithContext(ctx).Where("md5 = ?", md5).First(&artifact).Error; err != nil {
		return nil, err
	}
	return &artifact, nil
}
