package repository

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"github.com/tuxbuddy/manage-service/internal/conf"
	apperrors "github.com/tuxbuddy/manage-service/internal/pkg/errors"
	"github.com/tuxbuddy/manage-service/internal/pkg/peerfs"
	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
	"gorm.io/gorm"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// distribution.go — 发行分发：节点分发/清单导出/节点物料登记与检索。

func (s *Service) DistributeToNode(ctx context.Context, operator *model.User, repositoryID, nodeID uint64,
	revisionKey string,
) (*model.RepositoryStorageDistribution, error) {
	repo, err := s.load(ctx, repositoryID)
	if err != nil {
		return nil, err
	}
	if err := s.requireProjectAdmin(ctx, operator, repo.ProjectID); err != nil {
		return nil, err
	}
	node, err := dao.NewStorageNodeRepository().Get(ctx, nodeID)
	if err != nil {
		return nil, apperrors.NotFound("storage node not found")
	}
	if node.ProjectID != repo.ProjectID {
		return nil, apperrors.BadRequest("storage node belongs to another project")
	}
	var revision *model.RepositoryRevision
	if strings.TrimSpace(revisionKey) == "" {
		revision, err = s.revisions.Latest(ctx, repositoryID)
	} else {
		revision, err = s.revisions.GetByKey(ctx, repositoryID, revisionKey)
	}
	if err != nil {
		return nil, apperrors.NotFound("revision not found")
	}
	if node.Kind == "remote" {
		if _, err := s.EnqueueNodeTask(ctx, operator, repositoryID, nodeID, "distribute",
			0, NodeTaskPayload{RepositoryID: repositoryID, Revision: revision.RevisionKey}); err != nil {
			return nil, err
		}
		now := time.Now().UTC()
		return &model.RepositoryStorageDistribution{RepositoryID: repositoryID, NodeID: nodeID,
			RevisionID: revision.ID, Status: model.DistributionPending,
			Message: "queued on remote node", CreatedAt: now, UpdatedAt: now}, nil
	}
	status, message := model.DistributionApplied, "distributed"
	switch node.Kind {
	case "local":
		if strings.TrimSpace(node.RootPath) == "" {
			status, message = model.DistributionFailed, "root_path is required"
			break
		}
		source, err := s.store.RevisionDir(repositoryID, revision.RevisionKey)
		if err != nil {
			status, message = model.DistributionFailed, err.Error()
			break
		}
		target := filepath.Join(node.RootPath, strconv.FormatUint(repositoryID, 10), "revisions", revision.RevisionKey)
		if err := copyTree(source, target); err != nil {
			status, message = model.DistributionFailed, err.Error()
			break
		}
		current := filepath.Join(node.RootPath, strconv.FormatUint(repositoryID, 10), "current")
		_ = os.RemoveAll(current)
		if err := os.Symlink(filepath.Join("revisions", revision.RevisionKey), current); err != nil {
			status, message = model.DistributionFailed, err.Error()
		}
	default:
		status, message = model.DistributionFailed, "unsupported node kind"
	}
	now := time.Now().UTC()
	row := &model.RepositoryStorageDistribution{RepositoryID: repositoryID, NodeID: nodeID,
		RevisionID: revision.ID, Status: status, Message: message, CreatedAt: now, UpdatedAt: now}
	if err := dao.NewStorageDistributionRepository().Upsert(ctx, row); err != nil {
		return nil, wrapDBError(err)
	}
	if status == model.DistributionFailed {
		return row, apperrors.BadRequest(message)
	}
	return row, nil
}

func (s *Service) ListStorageDistributions(ctx context.Context, operator *model.User,
	repositoryID uint64,
) ([]*model.RepositoryStorageDistribution, error) {
	repo, err := s.load(ctx, repositoryID)
	if err != nil {
		return nil, err
	}
	if _, err := s.projects.Get(ctx, operator, repo.ProjectID); err != nil {
		return nil, err
	}
	return dao.NewStorageDistributionRepository().List(ctx, repositoryID)
}

// SetPackageUploadPaused 暂停/恢复分片上传；paused 状态下 PutChunk 会被拒绝。
func (s *Service) SetPackageUploadPaused(ctx context.Context, operator *model.User,
	repositoryID, uploadID uint64, paused bool,
) (*model.RepositoryUpload, error) {
	upload, err := s.loadPackageUpload(ctx, operator, repositoryID, uploadID)
	if err != nil {
		return nil, err
	}
	if upload.Status != model.RepositoryUploadStatusOpen && upload.Status != model.RepositoryUploadStatusPaused {
		return nil, apperrors.Conflict("upload is already completed or aborted")
	}
	status := model.RepositoryUploadStatusOpen
	if paused {
		status = model.RepositoryUploadStatusPaused
	}
	// 条件更新（仅 open/paused 可切换）：并发 complete 已把会话推进到
	// completing 时，暂停/恢复不能把合并中状态覆盖回 open/paused。
	ok, err := dao.NewRepositoryUploadRepository().SetPaused(ctx, uploadID, paused, time.Now().UTC())
	if err != nil {
		return nil, wrapDBError(err)
	}
	if !ok {
		return nil, apperrors.Conflict("upload is already completed or aborted")
	}
	upload.Status = status
	return upload, nil
}

// GetDistribution 返回单个下发记录。
func (s *Service) GetDistribution(ctx context.Context, operator *model.User,
	repositoryID, distributionID uint64,
) (*model.RepositoryDistribution, error) {
	repo, err := s.load(ctx, repositoryID)
	if err != nil {
		return nil, err
	}
	if err := s.requireProjectAdmin(ctx, operator, repo.ProjectID); err != nil {
		return nil, err
	}
	row, err := s.distributions.GetByID(ctx, distributionID)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, apperrors.NotFound("distribution not found")
		}
		return nil, wrapDBError(err)
	}
	if row.RepositoryID != repositoryID {
		return nil, apperrors.NotFound("distribution not found")
	}
	return row, nil
}

// ExportDistributions 返回仓库全部分发记录（最多 10000 条）。
func (s *Service) ExportDistributions(ctx context.Context, operator *model.User,
	repositoryID uint64,
) ([]*model.RepositoryDistribution, error) {
	repo, err := s.load(ctx, repositoryID)
	if err != nil {
		return nil, err
	}
	if err := s.requireProjectAdmin(ctx, operator, repo.ProjectID); err != nil {
		return nil, err
	}
	rows, _, err := s.distributions.ListByRepository(ctx, repositoryID, 1, 10000)
	if err != nil {
		return nil, wrapDBError(err)
	}
	return rows, nil
}

// RegisterNodeArtifact 保存节点安装物料（文件 + 元数据）。
func (s *Service) RegisterNodeArtifact(ctx context.Context, operator *model.User, repositoryID,
	nodeID uint64, name, version, arch, filename string, size int64, reader io.Reader,
) (*model.RepositoryNodeArtifact, error) {
	repo, err := s.load(ctx, repositoryID)
	if err != nil {
		return nil, err
	}
	if err := s.requireProjectAdmin(ctx, operator, repo.ProjectID); err != nil {
		return nil, err
	}
	filename = filepath.Base(strings.TrimSpace(filename))
	if filename == "" || filename == "." || filename == ".." {
		return nil, apperrors.BadRequest("filename is required")
	}
	dir := filepath.Join(s.store.RepoRoot(repositoryID), "node-artifacts")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, apperrors.Wrap(apperrors.CodeInternalError, "create artifact dir failed", err)
	}
	tmp, err := os.CreateTemp(dir, ".upload-*")
	if err != nil {
		return nil, apperrors.Wrap(apperrors.CodeInternalError, "create artifact file failed", err)
	}
	tmpPath := tmp.Name()
	hasher := sha256.New()
	// LimitReader 封顶：超限即拒绝，任何已认证用户都不能借此写满节点磁盘。
	written, copyErr := io.Copy(io.MultiWriter(tmp, hasher),
		io.LimitReader(reader, s.store.maxPackageBytes+1))
	closeErr := tmp.Close()
	if copyErr != nil {
		_ = os.Remove(tmpPath)
		return nil, apperrors.Wrap(apperrors.CodeInternalError, "write artifact failed", copyErr)
	}
	if written > s.store.maxPackageBytes {
		_ = os.Remove(tmpPath)
		return nil, apperrors.BadRequest(fmt.Sprintf("artifact exceeds max package bytes (%d)", s.store.maxPackageBytes))
	}
	if closeErr != nil {
		_ = os.Remove(tmpPath)
		return nil, apperrors.Wrap(apperrors.CodeInternalError, "close artifact failed", closeErr)
	}
	checksum := hex.EncodeToString(hasher.Sum(nil))
	target := filepath.Join(dir, checksum[:12]+"-"+filename)
	if err := os.Rename(tmpPath, target); err != nil {
		_ = os.Remove(tmpPath)
		return nil, apperrors.Wrap(apperrors.CodeInternalError, "store artifact failed", err)
	}
	if size <= 0 {
		size = written
	}
	if strings.TrimSpace(name) == "" {
		name = filename
	}
	row := &model.RepositoryNodeArtifact{
		RepositoryID: repositoryID, NodeID: nodeID, Name: name, Version: version, Arch: arch,
		Filename: filename, Size: size, SHA256: checksum, StoragePath: target,
		CreatedAt: time.Now().UTC(),
	}
	if err := db.GetDB().Create(row).Error; err != nil {
		_ = os.Remove(target)
		return nil, wrapDBError(err)
	}
	return row, nil
}

// ListNodeArtifacts 返回仓库登记的所有节点物料。
func (s *Service) ListNodeArtifacts(ctx context.Context, operator *model.User,
	repositoryID uint64,
) ([]*model.RepositoryNodeArtifact, error) {
	repo, err := s.load(ctx, repositoryID)
	if err != nil {
		return nil, err
	}
	if _, err := s.projects.Get(ctx, operator, repo.ProjectID); err != nil {
		return nil, err
	}
	var rows []*model.RepositoryNodeArtifact
	err = db.GetDB().WithContext(ctx).Where("repository_id = ?", repositoryID).
		Order("id DESC").Limit(1000).Find(&rows).Error
	if err != nil {
		return nil, wrapDBError(err)
	}
	return rows, nil
}

// GetNodeArtifact 返回单个节点物料，并校验项目可见性。
func (s *Service) GetNodeArtifact(ctx context.Context, operator *model.User,
	repositoryID, artifactID uint64,
) (*model.RepositoryNodeArtifact, error) {
	repo, err := s.load(ctx, repositoryID)
	if err != nil {
		return nil, err
	}
	if _, err := s.projects.Get(ctx, operator, repo.ProjectID); err != nil {
		return nil, err
	}
	var row model.RepositoryNodeArtifact
	if err := db.GetDB().WithContext(ctx).First(&row, artifactID).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, apperrors.NotFound("node artifact not found")
		}
		return nil, wrapDBError(err)
	}
	if row.RepositoryID != repositoryID {
		return nil, apperrors.NotFound("node artifact not found")
	}
	if row.Legacy || strings.TrimSpace(row.StoragePath) == "" {
		return nil, apperrors.New(apperrors.CodeNotFound,
			"legacy node artifact metadata only; re-upload the artifact on the new storage node")
	}
	return &row, nil
}

// DeleteNodeArtifact 删除节点物料元数据与文件。
func (s *Service) DeleteNodeArtifact(ctx context.Context, operator *model.User,
	repositoryID, artifactID uint64,
) error {
	repo, err := s.load(ctx, repositoryID)
	if err != nil {
		return err
	}
	if err := s.requireProjectAdmin(ctx, operator, repo.ProjectID); err != nil {
		return err
	}
	row, err := s.GetNodeArtifact(ctx, operator, repositoryID, artifactID)
	if err != nil {
		return err
	}
	if err := db.GetDB().WithContext(ctx).Delete(&model.RepositoryNodeArtifact{}, row.ID).Error; err != nil {
		return wrapDBError(err)
	}
	_ = peerfs.Remove(ctx, row.StoragePath)
	return nil
}

// autoGCRevisions 按配置保留最近 N 个版本；0 表示关闭自动回收。
func (s *Service) autoGCRevisions(ctx context.Context, repositoryID uint64) {
	if conf.GlobalConfig == nil {
		return
	}
	keep := conf.GlobalConfig.Repository.RevisionKeep
	if keep <= 0 {
		return
	}
	_, _ = s.gcRevisionsKeep(ctx, repositoryID, keep)
}
