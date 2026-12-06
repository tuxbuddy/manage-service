package dao

import (
	"context"

	"gorm.io/gorm"

	"github.com/yi-nology/manage-service/internal/repo/db"
	"github.com/yi-nology/manage-service/internal/repo/db/model"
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

func (r *ArtifactRepository) List(ctx context.Context, page, pageSize int, keyword string) ([]*model.Artifact, int64, error) {
	query := r.db.WithContext(ctx).Model(&model.Artifact{})
	if keyword != "" {
		like := "%" + keyword + "%"
		query = query.Where("name LIKE ? OR filename LIKE ? OR sha256 LIKE ?", like, like, like)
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

func (r *ArtifactRepository) PutChunk(ctx context.Context, chunk *model.ArtifactChunk) error {
	return r.db.WithContext(ctx).Where("upload_id = ? AND `index` = ?", chunk.UploadID, chunk.Index).
		Assign("size", chunk.Size).Assign("path", chunk.Path).
		FirstOrCreate(chunk).Error
}

func (r *ArtifactRepository) ListChunks(ctx context.Context, uploadID uint64) ([]*model.ArtifactChunk, error) {
	var rows []*model.ArtifactChunk
	err := r.db.WithContext(ctx).Where("upload_id = ?", uploadID).Order("`index` ASC").Find(&rows).Error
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
