// Package artifact 实现运维物料的 CAS 存储与分片上传。
package artifact

import (
	"context"
	"crypto/md5"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"gorm.io/gorm"

	"github.com/yi-nology/manage-service/internal/conf"
	apperrors "github.com/yi-nology/manage-service/internal/pkg/errors"
	"github.com/yi-nology/manage-service/internal/pkg/paging"
	"github.com/yi-nology/manage-service/internal/repo/db/dao"
	"github.com/yi-nology/manage-service/internal/repo/db/model"
)

const (
	uploadStatusOpen      = "open"
	uploadStatusCompleted = "completed"
)

type Service struct {
	repo       *dao.ArtifactRepository
	root       string
	maxBytes   int64
	chunkBytes int64
}

func NewService() *Service {
	root, maxBytes, chunkBytes := "./data/artifacts", int64(2<<30), int64(8<<20)
	if conf.GlobalConfig != nil {
		if conf.GlobalConfig.Artifact.Root != "" {
			root = conf.GlobalConfig.Artifact.Root
		}
		if conf.GlobalConfig.Artifact.MaxBytes > 0 {
			maxBytes = conf.GlobalConfig.Artifact.MaxBytes
		}
		if conf.GlobalConfig.Artifact.ChunkBytes > 0 {
			chunkBytes = conf.GlobalConfig.Artifact.ChunkBytes
		}
	}
	return &Service{repo: dao.NewArtifactRepository(), root: root, maxBytes: maxBytes, chunkBytes: chunkBytes}
}

// Save 保存一个完整文件（multipart / 单请求上传）。
func (s *Service) Save(ctx context.Context, operator *model.User, name, filename, contentType string,
	reader io.Reader, size int64,
) (*model.Artifact, error) {
	if operator == nil {
		return nil, apperrors.Unauthorized("login required")
	}
	if size > s.maxBytes {
		return nil, apperrors.BadRequest("artifact is too large")
	}
	if err := os.MkdirAll(filepath.Join(s.root, "tmp"), 0o755); err != nil {
		return nil, apperrors.Wrap(apperrors.CodeInternalError, "create artifact dir failed", err)
	}
	tmp, err := os.CreateTemp(filepath.Join(s.root, "tmp"), "upload-*")
	if err != nil {
		return nil, apperrors.Wrap(apperrors.CodeInternalError, "create temp file failed", err)
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()
	sha := sha256.New()
	md5Hash := md5.New()
	writer := io.MultiWriter(tmp, sha, md5Hash)
	written, err := io.Copy(writer, io.LimitReader(reader, s.maxBytes+1))
	if err != nil {
		_ = tmp.Close()
		return nil, apperrors.Wrap(apperrors.CodeInternalError, "write artifact failed", err)
	}
	if err := tmp.Close(); err != nil {
		return nil, apperrors.Wrap(apperrors.CodeInternalError, "close artifact failed", err)
	}
	if written > s.maxBytes {
		return nil, apperrors.BadRequest("artifact is too large")
	}
	if size > 0 && written != size {
		return nil, apperrors.BadRequest("artifact size mismatch")
	}
	shaHex := hex.EncodeToString(sha.Sum(nil))
	md5Hex := hex.EncodeToString(md5Hash.Sum(nil))
	storagePath := s.casPath(shaHex)
	if existing, err := s.repo.GetBySHA256(ctx, shaHex); err == nil && existing != nil {
		_ = os.Remove(tmpPath)
		cleanup = false
		return existing, nil
	}
	if err := os.MkdirAll(filepath.Dir(storagePath), 0o755); err != nil {
		return nil, apperrors.Wrap(apperrors.CodeInternalError, "create cas dir failed", err)
	}
	if err := os.Rename(tmpPath, storagePath); err != nil {
		return nil, apperrors.Wrap(apperrors.CodeInternalError, "move artifact failed", err)
	}
	cleanup = false
	artifact := &model.Artifact{
		Name: strings.TrimSpace(name), Filename: strings.TrimSpace(filename),
		MD5: md5Hex, SHA256: shaHex, Size: written, ContentType: contentType,
		StoragePath: storagePath, CreatedBy: operator.ID, CreatedName: operator.Username,
		CreatedAt: time.Now().UTC(),
	}
	if artifact.Name == "" {
		artifact.Name = artifact.Filename
	}
	if err := s.repo.Create(ctx, artifact); err != nil {
		return nil, apperrors.Wrap(apperrors.CodeDBError, "save artifact metadata failed", err)
	}
	return artifact, nil
}

func (s *Service) Get(ctx context.Context, id uint64) (*model.Artifact, error) {
	artifact, err := s.repo.GetByID(ctx, id)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, apperrors.NotFound("artifact not found")
		}
		return nil, apperrors.Wrap(apperrors.CodeDBError, "database error", err)
	}
	return artifact, nil
}

func (s *Service) List(ctx context.Context, page, pageSize int, keyword string) ([]*model.Artifact, int64, int, int, error) {
	page, pageSize = paging.Normalize(page, pageSize, 20, 100)
	rows, total, err := s.repo.List(ctx, page, pageSize, strings.TrimSpace(keyword))
	if err != nil {
		return nil, 0, page, pageSize, apperrors.Wrap(apperrors.CodeDBError, "list artifacts failed", err)
	}
	return rows, total, page, pageSize, nil
}

func (s *Service) Delete(ctx context.Context, id uint64) error {
	artifact, err := s.Get(ctx, id)
	if err != nil {
		return err
	}
	// CAS 文件可能被同 sha 的其它记录共享；只有最后一条元数据删除时才删文件。
	if err := s.repo.Delete(ctx, id); err != nil {
		return apperrors.Wrap(apperrors.CodeDBError, "delete artifact failed", err)
	}
	if _, err := s.repo.GetBySHA256(ctx, artifact.SHA256); err != nil {
		_ = os.Remove(artifact.StoragePath)
	}
	return nil
}

func (s *Service) Open(artifact *model.Artifact) (*os.File, error) {
	return os.Open(artifact.StoragePath)
}

// ---- 分片上传 ----

func (s *Service) BeginUpload(ctx context.Context, operator *model.User, name, filename string,
	size, chunkSize int64,
) (*model.ArtifactUpload, error) {
	if operator == nil {
		return nil, apperrors.Unauthorized("login required")
	}
	if size <= 0 || size > s.maxBytes {
		return nil, apperrors.BadRequest("invalid artifact size")
	}
	if chunkSize <= 0 {
		chunkSize = s.chunkBytes
	}
	total := int((size + chunkSize - 1) / chunkSize)
	if total <= 0 || total > 100000 {
		return nil, apperrors.BadRequest("invalid chunk count")
	}
	upload := &model.ArtifactUpload{
		Name: strings.TrimSpace(name), Filename: strings.TrimSpace(filename), Size: size,
		ChunkSize: chunkSize, TotalChunks: total, Status: uploadStatusOpen,
		CreatedBy: operator.ID, CreatedName: operator.Username, CreatedAt: time.Now().UTC(),
	}
	if err := s.repo.CreateUpload(ctx, upload); err != nil {
		return nil, apperrors.Wrap(apperrors.CodeDBError, "create upload failed", err)
	}
	_ = os.MkdirAll(s.uploadDir(upload.ID), 0o755)
	return upload, nil
}

// PutChunk 写入一个分片；index 从 0 开始。
func (s *Service) PutChunk(ctx context.Context, operator *model.User, uploadID uint64, index int,
	data []byte,
) (*model.ArtifactUpload, error) {
	upload, err := s.loadUpload(ctx, operator, uploadID)
	if err != nil {
		return nil, err
	}
	if upload.Status != uploadStatusOpen {
		return nil, apperrors.Conflict("upload is not open")
	}
	if index < 0 || index >= upload.TotalChunks {
		return nil, apperrors.BadRequest("invalid chunk index")
	}
	if int64(len(data)) > upload.ChunkSize {
		return nil, apperrors.BadRequest("chunk exceeds chunk_size")
	}
	path := filepath.Join(s.uploadDir(upload.ID), fmt.Sprintf("%06d.part", index))
	if err := os.WriteFile(path, data, 0o644); err != nil {
		return nil, apperrors.Wrap(apperrors.CodeInternalError, "write chunk failed", err)
	}
	if err := s.repo.PutChunk(ctx, &model.ArtifactChunk{
		UploadID: upload.ID, Index: index, Size: int64(len(data)), Path: path,
	}); err != nil {
		return nil, apperrors.Wrap(apperrors.CodeDBError, "save chunk failed", err)
	}
	return upload, nil
}

// CompleteUpload 合并分片并落 CAS。
func (s *Service) CompleteUpload(ctx context.Context, operator *model.User, uploadID uint64,
	name string,
) (*model.Artifact, error) {
	upload, err := s.loadUpload(ctx, operator, uploadID)
	if err != nil {
		return nil, err
	}
	if upload.Status != uploadStatusOpen {
		return nil, apperrors.Conflict("upload is already completed")
	}
	chunks, err := s.repo.ListChunks(ctx, uploadID)
	if err != nil {
		return nil, apperrors.Wrap(apperrors.CodeDBError, "list chunks failed", err)
	}
	if len(chunks) != upload.TotalChunks {
		return nil, apperrors.BadRequest(fmt.Sprintf("missing chunks: %d/%d", len(chunks), upload.TotalChunks))
	}
	if err := os.MkdirAll(filepath.Join(s.root, "tmp"), 0o755); err != nil {
		return nil, apperrors.Wrap(apperrors.CodeInternalError, "create temp dir failed", err)
	}
	tmp, err := os.CreateTemp(filepath.Join(s.root, "tmp"), "assemble-*")
	if err != nil {
		return nil, apperrors.Wrap(apperrors.CodeInternalError, "create temp file failed", err)
	}
	tmpPath := tmp.Name()
	defer func() {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
	}()
	for _, chunk := range chunks {
		file, err := os.Open(chunk.Path)
		if err != nil {
			return nil, apperrors.Wrap(apperrors.CodeInternalError, "open chunk failed", err)
		}
		if _, err := io.Copy(tmp, file); err != nil {
			_ = file.Close()
			return nil, apperrors.Wrap(apperrors.CodeInternalError, "append chunk failed", err)
		}
		_ = file.Close()
	}
	if _, err := tmp.Seek(0, io.SeekStart); err != nil {
		return nil, apperrors.Wrap(apperrors.CodeInternalError, "seek artifact failed", err)
	}
	if name == "" {
		name = upload.Name
	}
	artifact, err := s.Save(ctx, operator, name, upload.Filename, "", tmp, upload.Size)
	if err != nil {
		return nil, err
	}
	_ = s.repo.UpdateUpload(ctx, uploadID, map[string]any{"status": uploadStatusCompleted, "updated_at": time.Now().UTC()})
	_ = os.RemoveAll(s.uploadDir(uploadID))
	return artifact, nil
}

func (s *Service) AbortUpload(ctx context.Context, operator *model.User, uploadID uint64) error {
	if _, err := s.loadUpload(ctx, operator, uploadID); err != nil {
		return err
	}
	_ = os.RemoveAll(s.uploadDir(uploadID))
	return s.repo.DeleteUpload(ctx, uploadID)
}

func (s *Service) GetUpload(ctx context.Context, operator *model.User, uploadID uint64) (*model.ArtifactUpload, error) {
	return s.loadUpload(ctx, operator, uploadID)
}

func (s *Service) loadUpload(ctx context.Context, operator *model.User, uploadID uint64) (*model.ArtifactUpload, error) {
	if operator == nil {
		return nil, apperrors.Unauthorized("login required")
	}
	upload, err := s.repo.GetUpload(ctx, uploadID)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, apperrors.NotFound("upload not found")
		}
		return nil, apperrors.Wrap(apperrors.CodeDBError, "database error", err)
	}
	if upload.CreatedBy != 0 && upload.CreatedBy != operator.ID && !operator.IsSuperAdmin {
		return nil, apperrors.Forbidden("no permission for this upload")
	}
	return upload, nil
}

func (s *Service) uploadDir(uploadID uint64) string {
	return filepath.Join(s.root, "uploads", fmt.Sprintf("%d", uploadID))
}

func (s *Service) casPath(sha string) string {
	if len(sha) < 2 {
		return filepath.Join(s.root, "objects", sha)
	}
	return filepath.Join(s.root, "objects", sha[:2], sha)
}
