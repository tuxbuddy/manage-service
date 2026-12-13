package repository

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"gorm.io/gorm"

	"github.com/tuxbuddy/manage-service/internal/conf"
	apperrors "github.com/tuxbuddy/manage-service/internal/pkg/errors"
	"github.com/tuxbuddy/manage-service/internal/pkg/paging"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// RevisionView 发布版本视图。
type RevisionView struct {
	ID             uint64
	RepositoryID   uint64
	RevisionKey    string
	Status         string
	PackageFormat  string
	PackageCount   int32
	Signed         bool
	SigningKeyID   string
	SigningKeyName string
	MetadataSHA256 string
	ManifestSHA256 string
	CreatedAt      time.Time
}

type revisionManifest struct {
	SchemaVersion  int            `json:"schema_version"`
	RepositoryID   uint64         `json:"repository_id"`
	Revision       string         `json:"revision"`
	PackageFormat  string         `json:"package_format"`
	PackageCount   int            `json:"package_count"`
	Signed         bool           `json:"signed"`
	SigningKeyID   string         `json:"signing_key_id,omitempty"`
	SigningKeyName string         `json:"signing_key_name,omitempty"`
	Files          []revisionFile `json:"files"`
	CreatedAt      time.Time      `json:"created_at"`
}

type publishDetail struct {
	Revision       string `json:"revision"`
	PackageCount   int    `json:"package_count"`
	Signed         bool   `json:"signed"`
	SigningKeyID   string `json:"signing_key_id,omitempty"`
	MetadataSHA256 string `json:"metadata_sha256"`
	Files          int    `json:"files"`
}

// Publish 生成并签名发布元数据，原子切换 current 指向新版本。
func (s *Service) Publish(ctx context.Context, operator *model.User, repositoryID uint64) (*TaskView, error) {
	repo, err := s.load(ctx, repositoryID)
	if err != nil {
		return nil, err
	}
	lease, err := lockRepo(ctx, repositoryID)
	if err != nil {
		return nil, err
	}
	defer lease.Release()
	if err := s.requireProjectAdmin(ctx, operator, repo.ProjectID); err != nil {
		return nil, err
	}
	pkgs, err := s.pkgs.ListAllPublishable(ctx, repositoryID)
	if err != nil {
		return nil, wrapDBError(err)
	}

	startedAt := time.Now().UTC()
	task := &model.RepositoryTask{
		RepositoryID:  repositoryID,
		Type:          model.TaskTypeRepositoryPublish,
		Status:        model.TaskStatusSuccess,
		Total:         1,
		CreatedAt:     startedAt,
		StartedAt:     &startedAt,
		TriggerSource: model.TaskTriggerManual,
		FencingToken:  lease.FencingToken,
	}
	if err := s.tasks.Create(ctx, task); err != nil {
		return nil, wrapDBError(err)
	}

	if err := s.store.VerifyPayloads(repositoryID, pkgs); err != nil {
		return s.finishPublishTask(ctx, task, model.TaskStatusFailed, err.Error(), nil)
	}
	signer, err := loadConfiguredSigner()
	if err != nil {
		return s.finishPublishTask(ctx, task, model.TaskStatusFailed, err.Error(), nil)
	}

	revisionKey := newRevisionKey(time.Now())
	staging, err := s.prepareStaging(repositoryID, revisionKey)
	if err != nil {
		return s.finishPublishTask(ctx, task, model.TaskStatusFailed, err.Error(), nil)
	}
	published := false
	defer func() {
		if !published {
			_ = os.RemoveAll(staging)
		}
	}()

	build, err := buildRevision(repo, pkgs, staging, revisionKey, signer)
	if err != nil {
		return s.finishPublishTask(ctx, task, model.TaskStatusFailed, err.Error(), nil)
	}
	// 包体硬链接进版本目录：revision 不可变，且后续 sync 覆盖共享 pool 不影响旧版本。
	if err := s.store.LinkPayloads(repositoryID, staging, pkgs); err != nil {
		return s.finishPublishTask(ctx, task, model.TaskStatusFailed, err.Error(), nil)
	}
	manifest := revisionManifest{
		SchemaVersion:  1,
		RepositoryID:   repositoryID,
		Revision:       revisionKey,
		PackageFormat:  repo.PackageFormat,
		PackageCount:   build.PackageCount,
		Signed:         build.Signed,
		SigningKeyID:   build.SigningKeyID,
		SigningKeyName: build.SigningKeyName,
		Files:          build.Files,
		CreatedAt:      time.Now().UTC(),
	}
	manifestRaw, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return s.finishPublishTask(ctx, task, model.TaskStatusFailed, err.Error(), nil)
	}
	manifestRaw = append(manifestRaw, '\n')
	if err := writeFile(filepath.Join(staging, "manifest.json"), manifestRaw); err != nil {
		return s.finishPublishTask(ctx, task, model.TaskStatusFailed, err.Error(), nil)
	}
	manifestSHA := sha256Hex(manifestRaw)

	// fencing：提交序列（rename / current 切换 / revision 落库）前校验租约
	// 仍归本持有者，旧持有者的迟到发布被拒绝。
	if err := lease.Validate(ctx); err != nil {
		return s.finishPublishTask(ctx, task, model.TaskStatusFailed, err.Error(), nil)
	}

	final := filepath.Join(s.store.RepoRoot(repositoryID), "revisions", revisionKey)
	if err := os.MkdirAll(filepath.Dir(final), 0o755); err != nil {
		return s.finishPublishTask(ctx, task, model.TaskStatusFailed, err.Error(), nil)
	}
	if err := os.Rename(staging, final); err != nil {
		return s.finishPublishTask(ctx, task, model.TaskStatusFailed,
			fmt.Sprintf("commit revision: %v", err), nil)
	}
	published = true

	revision := &model.RepositoryRevision{
		RepositoryID:   repositoryID,
		RevisionKey:    revisionKey,
		Status:         model.RevisionStatusPublished,
		PackageFormat:  repo.PackageFormat,
		PackageCount:   int32(build.PackageCount),
		Signed:         build.Signed,
		SigningKeyID:   build.SigningKeyID,
		SigningKeyName: build.SigningKeyName,
		MetadataSHA256: build.MetadataSHA256,
		ManifestSHA256: manifestSHA,
		FencingToken:   lease.FencingToken,
		CreatedAt:      time.Now().UTC(),
	}
	if err := s.revisions.Create(ctx, revision); err != nil {
		return s.finishPublishTask(ctx, task, model.TaskStatusFailed,
			fmt.Sprintf("persist revision: %v", err), nil)
	}
	if err := s.store.SwitchCurrent(repositoryID, revisionKey); err != nil {
		return s.finishPublishTask(ctx, task, model.TaskStatusFailed,
			fmt.Sprintf("switch current revision: %v", err), nil)
	}
	// 发布成功后按 retention 自动回收旧 revision；被分发引用的版本会跳过。
	s.autoGCRevisions(ctx, repositoryID)

	detail := publishDetail{
		Revision:       revisionKey,
		PackageCount:   build.PackageCount,
		Signed:         build.Signed,
		SigningKeyID:   build.SigningKeyID,
		MetadataSHA256: build.MetadataSHA256,
		Files:          len(build.Files),
	}
	summary := fmt.Sprintf("revision %s: %d packages, signed=%t", revisionKey, build.PackageCount, build.Signed)
	if signer == nil {
		summary += " (no signing key configured)"
	}
	return s.finishPublishTask(ctx, task, model.TaskStatusSuccess, summary, &detail)
}

// prepareStaging 创建版本暂存目录；同名版本已存在时报错。
func (s *Service) prepareStaging(repositoryID uint64, revisionKey string) (string, error) {
	revisionsRoot := filepath.Join(s.store.RepoRoot(repositoryID), "revisions")
	if err := os.MkdirAll(revisionsRoot, 0o755); err != nil {
		return "", err
	}
	if _, err := os.Stat(filepath.Join(revisionsRoot, revisionKey)); err == nil {
		return "", fmt.Errorf("revision %s already exists", revisionKey)
	}
	staging := filepath.Join(revisionsRoot, ".staging-"+revisionKey)
	if err := os.MkdirAll(staging, 0o755); err != nil {
		return "", err
	}
	return staging, nil
}

func (s *Service) finishPublishTask(ctx context.Context, task *model.RepositoryTask, status, summary string,
	detail *publishDetail,
) (*TaskView, error) {
	task.Status = status
	task.Summary = truncate(summary, 255)
	task.FinishedAt = time.Now().UTC()
	if status == model.TaskStatusSuccess {
		task.Succeeded = 1
	} else {
		task.Failed = 1
	}
	fields := map[string]any{
		"status":      task.Status,
		"summary":     task.Summary,
		"succeeded":   task.Succeeded,
		"failed":      task.Failed,
		"finished_at": task.FinishedAt,
	}
	if detail != nil {
		if raw, err := json.Marshal(detail); err == nil {
			task.Detail = string(raw)
			fields["detail"] = task.Detail
		}
	}
	if err := s.tasks.Update(ctx, task.ID, fields); err != nil {
		return nil, wrapDBError(err)
	}
	return toTaskView(task), nil
}

// ListRevisions 分页查询发布版本（项目成员可读）。
func (s *Service) ListRevisions(ctx context.Context, operator *model.User, repositoryID uint64,
	page, pageSize int) ([]*RevisionView, int64, int, int, error) {
	repo, err := s.load(ctx, repositoryID)
	if err != nil {
		return nil, 0, 0, 0, err
	}
	if _, err := s.projects.Get(ctx, operator, repo.ProjectID); err != nil {
		return nil, 0, 0, 0, err
	}
	page, pageSize = paging.Normalize(page, pageSize, defaultPageSize, maxPageSize)
	revisions, total, err := s.revisions.ListByRepository(ctx, repositoryID, page, pageSize)
	if err != nil {
		return nil, 0, page, pageSize, wrapDBError(err)
	}
	views := make([]*RevisionView, 0, len(revisions))
	for _, revision := range revisions {
		views = append(views, toRevisionView(revision))
	}
	return views, total, page, pageSize, nil
}

// loadRevision 解析发布版本：空 key 表示最新版本。
func (s *Service) loadRevision(ctx context.Context, repositoryID uint64, key string) (*model.RepositoryRevision, error) {
	key = strings.TrimSpace(key)
	if key == "" || key == "latest" || key == "current" {
		revision, err := s.revisions.Latest(ctx, repositoryID)
		if err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return nil, apperrors.NotFound("repository has not been published yet")
			}
			return nil, wrapDBError(err)
		}
		return revision, nil
	}
	revision, err := s.revisions.GetByKey(ctx, repositoryID, key)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, apperrors.NotFound("revision not found")
		}
		return nil, wrapDBError(err)
	}
	return revision, nil
}

func loadConfiguredSigner() (*Signer, error) {
	if conf.GlobalConfig == nil {
		return nil, nil
	}
	cfg := conf.GlobalConfig.Repository
	if strings.TrimSpace(cfg.SigningKeyFile) == "" {
		return nil, nil
	}
	signer, err := LoadSigner(cfg.SigningKeyFile, cfg.SigningKeyPassphrase, cfg.SigningKeyName)
	if err != nil {
		return nil, fmt.Errorf("load repository signing key: %w", err)
	}
	return signer, nil
}

func newRevisionKey(now time.Time) string {
	suffix := make([]byte, 4)
	if _, err := rand.Read(suffix); err != nil {
		return fmt.Sprintf("%s-%08x", now.UTC().Format("20060102T150405Z"), now.UnixNano()&0xffffffff)
	}
	return now.UTC().Format("20060102T150405Z") + "-" + hex.EncodeToString(suffix)
}

func toRevisionView(revision *model.RepositoryRevision) *RevisionView {
	return &RevisionView{
		ID:             revision.ID,
		RepositoryID:   revision.RepositoryID,
		RevisionKey:    revision.RevisionKey,
		Status:         revision.Status,
		PackageFormat:  revision.PackageFormat,
		PackageCount:   revision.PackageCount,
		Signed:         revision.Signed,
		SigningKeyID:   revision.SigningKeyID,
		SigningKeyName: revision.SigningKeyName,
		MetadataSHA256: revision.MetadataSHA256,
		ManifestSHA256: revision.ManifestSHA256,
		CreatedAt:      revision.CreatedAt,
	}
}
