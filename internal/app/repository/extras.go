package repository

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/oekit/concurrency/async"
	"github.com/oekit/concurrency/breaker"

	"github.com/ProtonMail/go-crypto/openpgp"
	"gorm.io/gorm"

	"github.com/tuxbuddy/manage-service/internal/conf"
	apperrors "github.com/tuxbuddy/manage-service/internal/pkg/errors"
	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

var packageNamePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:+@/-]*$`)

// Delete 删除仓库及其关联元数据/文件；有运行中任务时拒绝。
func (s *Service) Delete(ctx context.Context, operator *model.User, repositoryID uint64) error {
	repo, err := s.load(ctx, repositoryID)
	if err != nil {
		return err
	}
	if err := s.requireProjectAdmin(ctx, operator, repo.ProjectID); err != nil {
		return err
	}
	tasks, _, err := s.tasks.ListByRepository(ctx, repositoryID, 1, 50)
	if err != nil {
		return wrapDBError(err)
	}
	for _, task := range tasks {
		if task.Status == model.TaskStatusRunning || task.Status == "pending" {
			return apperrors.Conflict("repository has running tasks")
		}
	}
	for _, cleanup := range []func(context.Context) error{
		func(ctx context.Context) error { return s.distributions.DeleteByRepository(ctx, repositoryID) },
		func(ctx context.Context) error { return s.revisions.DeleteByRepository(ctx, repositoryID) },
		func(ctx context.Context) error { return s.pkgs.DeleteByRepository(ctx, repositoryID) },
		func(ctx context.Context) error { return s.taskLogs.DeleteByRepository(ctx, repositoryID) },
		func(ctx context.Context) error { return s.tasks.DeleteByRepository(ctx, repositoryID) },
		func(ctx context.Context) error { return s.schedules.DeleteByRepository(ctx, repositoryID) },
		func(ctx context.Context) error { return s.sources.DeleteByRepository(ctx, repositoryID) },
		func(ctx context.Context) error {
			// AI 分析历史含问答全文，仓库删掉后必须一起清理，避免成为孤儿数据。
			return dao.NewRepositoryAIRepository().DeleteByRepository(ctx, repositoryID)
		},
	} {
		if err := cleanup(ctx); err != nil {
			return wrapDBError(err)
		}
	}
	if err := s.repos.Delete(ctx, repositoryID); err != nil {
		return wrapDBError(err)
	}
	_ = os.RemoveAll(s.store.RepoRoot(repositoryID))
	return nil
}

type SourceUpdate struct {
	Name          *string
	URL           *string
	PackageFormat *string
	Arch          *string
	Description   *string
	Enabled       *bool
}

func (s *Service) UpdateSource(ctx context.Context, operator *model.User, repositoryID, sourceID uint64,
	in SourceUpdate,
) (*SourceView, error) {
	repo, err := s.load(ctx, repositoryID)
	if err != nil {
		return nil, err
	}
	if err := s.requireProjectAdmin(ctx, operator, repo.ProjectID); err != nil {
		return nil, err
	}
	source, err := s.sources.GetByID(ctx, sourceID)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, apperrors.NotFound("source not found")
		}
		return nil, wrapDBError(err)
	}
	if source.RepositoryID != repositoryID {
		return nil, apperrors.NotFound("source not found")
	}
	fields := map[string]any{}
	if in.Name != nil {
		fields["name"] = strings.TrimSpace(*in.Name)
	}
	if in.URL != nil {
		value := strings.TrimSpace(*in.URL)
		if !strings.HasPrefix(value, "http://") && !strings.HasPrefix(value, "https://") {
			return nil, apperrors.BadRequest("source URL must be http(s)")
		}
		fields["url"] = value
	}
	if in.PackageFormat != nil {
		fields["package_format"] = strings.ToLower(strings.TrimSpace(*in.PackageFormat))
	}
	if in.Arch != nil {
		fields["arch"] = strings.TrimSpace(*in.Arch)
	}
	if in.Description != nil {
		fields["description"] = strings.TrimSpace(*in.Description)
	}
	if in.Enabled != nil {
		fields["enabled"] = *in.Enabled
	}
	if len(fields) == 0 {
		return toSourceView(source), nil
	}
	fields["updated_at"] = time.Now().UTC()
	if err := s.sources.Update(ctx, sourceID, fields); err != nil {
		return nil, wrapDBError(err)
	}
	updated, err := s.sources.GetByID(ctx, sourceID)
	if err != nil {
		return nil, wrapDBError(err)
	}
	return toSourceView(updated), nil
}

func (s *Service) DeleteSource(ctx context.Context, operator *model.User, repositoryID, sourceID uint64) error {
	repo, err := s.load(ctx, repositoryID)
	if err != nil {
		return err
	}
	if err := s.requireProjectAdmin(ctx, operator, repo.ProjectID); err != nil {
		return err
	}
	if err := s.sources.Delete(ctx, sourceID, repositoryID); err != nil {
		return wrapDBError(err)
	}
	return nil
}

// ---- 任务日志/取消/重试 ----

type TaskLogView struct {
	ID        uint64    `json:"id"`
	Level     string    `json:"level"`
	Message   string    `json:"message"`
	CreatedAt time.Time `json:"created_at"`
}

type TaskDetail struct {
	Task *TaskView      `json:"task"`
	Logs []*TaskLogView `json:"logs"`
}

func (s *Service) GetTaskDetail(ctx context.Context, operator *model.User, repositoryID, taskID uint64) (*TaskDetail, error) {
	repo, err := s.load(ctx, repositoryID)
	if err != nil {
		return nil, err
	}
	if _, err := s.projects.Get(ctx, operator, repo.ProjectID); err != nil {
		return nil, err
	}
	task, err := s.tasks.GetByID(ctx, taskID)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, apperrors.NotFound("task not found")
		}
		return nil, wrapDBError(err)
	}
	if task.RepositoryID != repositoryID {
		return nil, apperrors.NotFound("task not found")
	}
	logs, err := s.taskLogs.ListByTask(ctx, taskID)
	if err != nil {
		return nil, wrapDBError(err)
	}
	detail := &TaskDetail{Task: toTaskView(task), Logs: make([]*TaskLogView, 0, len(logs))}
	for _, row := range logs {
		detail.Logs = append(detail.Logs, &TaskLogView{
			ID: row.ID, Level: row.Level, Message: row.Message, CreatedAt: row.CreatedAt,
		})
	}
	return detail, nil
}

func (s *Service) CancelTask(ctx context.Context, operator *model.User, repositoryID, taskID uint64) (*TaskView, error) {
	repo, err := s.load(ctx, repositoryID)
	if err != nil {
		return nil, err
	}
	if err := s.requireProjectAdmin(ctx, operator, repo.ProjectID); err != nil {
		return nil, err
	}
	task, err := s.tasks.GetByID(ctx, taskID)
	if err != nil {
		return nil, wrapDBError(err)
	}
	if task.RepositoryID != repositoryID {
		return nil, apperrors.NotFound("task not found")
	}
	s.cancelMu.Lock()
	cancel := s.cancelFuncs[taskID]
	s.cancelMu.Unlock()
	if cancel != nil {
		cancel()
	}
	now := time.Now().UTC()
	if err := s.tasks.Update(ctx, taskID, map[string]any{
		"status": model.TaskStatusCanceled, "summary": "canceled by user", "finished_at": now,
	}); err != nil {
		return nil, wrapDBError(err)
	}
	_ = s.nodeTasks.CancelByTaskID(ctx, repositoryID, taskID)
	s.appendTaskLog(ctx, repositoryID, taskID, "warn", "task canceled by "+operator.Username)
	updated, err := s.tasks.GetByID(ctx, taskID)
	if err != nil {
		return nil, wrapDBError(err)
	}
	return toTaskView(updated), nil
}

func (s *Service) RetryTask(ctx context.Context, operator *model.User, repositoryID, taskID uint64) (*TaskView, error) {
	repo, err := s.load(ctx, repositoryID)
	if err != nil {
		return nil, err
	}
	if err := s.requireProjectAdmin(ctx, operator, repo.ProjectID); err != nil {
		return nil, err
	}
	task, err := s.tasks.GetByID(ctx, taskID)
	if err != nil {
		return nil, wrapDBError(err)
	}
	if task.RepositoryID != repositoryID {
		return nil, apperrors.NotFound("task not found")
	}
	if requeued, err := s.nodeTasks.RequeueByTaskID(ctx, repositoryID, taskID); err == nil && requeued {
		if err := s.tasks.Update(ctx, taskID, map[string]any{
			"status": model.TaskStatusPending, "summary": "requeued",
			"failed": 0, "succeeded": 0, "finished_at": nil,
		}); err != nil {
			return nil, wrapDBError(err)
		}
		updated, err := s.tasks.GetByID(ctx, taskID)
		if err != nil {
			return nil, wrapDBError(err)
		}
		return toTaskView(updated), nil
	}
	switch task.Type {
	case model.TaskTypeRepositorySync:
		return s.TriggerSync(ctx, operator, repositoryID)
	case model.TaskTypeRepositoryPublish:
		return s.Publish(ctx, operator, repositoryID)
	case model.TaskTypeRepositoryCheck:
		return s.TriggerCheck(ctx, operator, repositoryID)
	default:
		return nil, apperrors.BadRequest("task type cannot be retried")
	}
}

func (s *Service) registerCancel(taskID uint64, cancel context.CancelFunc) {
	s.cancelMu.Lock()
	s.cancelFuncs[taskID] = cancel
	s.cancelMu.Unlock()
}

func (s *Service) unregisterCancel(taskID uint64) {
	s.cancelMu.Lock()
	delete(s.cancelFuncs, taskID)
	s.cancelMu.Unlock()
}

func (s *Service) appendTaskLog(ctx context.Context, repositoryID, taskID uint64, level, message string) {
	if s.taskLogs == nil {
		return
	}
	_ = s.taskLogs.Create(ctx, &model.RepositoryTaskLog{
		TaskID: taskID, RepositoryID: repositoryID, Level: level, Message: message,
		CreatedAt: time.Now().UTC(),
	})
}

// ---- 定时同步 ----

type ScheduleView struct {
	ID           uint64     `json:"id"`
	RepositoryID uint64     `json:"repository_id"`
	IntervalSec  int        `json:"interval_sec"`
	Enabled      bool       `json:"enabled"`
	LastRunAt    *time.Time `json:"last_run_at,omitempty"`
	NextRunAt    time.Time  `json:"next_run_at"`
	CreatedAt    time.Time  `json:"created_at"`
	UpdatedAt    time.Time  `json:"updated_at"`
}

func (s *Service) UpsertSchedule(ctx context.Context, operator *model.User, repositoryID uint64,
	intervalSec int, enabled bool,
) (*ScheduleView, error) {
	repo, err := s.load(ctx, repositoryID)
	if err != nil {
		return nil, err
	}
	if err := s.requireProjectAdmin(ctx, operator, repo.ProjectID); err != nil {
		return nil, err
	}
	if intervalSec < 60 {
		return nil, apperrors.BadRequest("interval_sec must be at least 60")
	}
	now := time.Now().UTC()
	next := now.Add(time.Duration(intervalSec) * time.Second)
	schedule := &model.RepositorySyncSchedule{
		RepositoryID: repositoryID, IntervalSec: intervalSec, Enabled: enabled,
		NextRunAt: next, CreatedAt: now, UpdatedAt: now,
	}
	if err := s.schedules.Upsert(ctx, schedule); err != nil {
		return nil, wrapDBError(err)
	}
	return s.GetSchedule(ctx, operator, repositoryID)
}

func (s *Service) GetSchedule(ctx context.Context, operator *model.User, repositoryID uint64) (*ScheduleView, error) {
	repo, err := s.load(ctx, repositoryID)
	if err != nil {
		return nil, err
	}
	if _, err := s.projects.Get(ctx, operator, repo.ProjectID); err != nil {
		return nil, err
	}
	schedule, err := s.schedules.GetByRepository(ctx, repositoryID)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, apperrors.NotFound("schedule not found")
		}
		return nil, wrapDBError(err)
	}
	return toScheduleView(schedule), nil
}

func (s *Service) SetScheduleEnabled(ctx context.Context, operator *model.User, repositoryID uint64,
	enabled bool,
) (*ScheduleView, error) {
	repo, err := s.load(ctx, repositoryID)
	if err != nil {
		return nil, err
	}
	if err := s.requireProjectAdmin(ctx, operator, repo.ProjectID); err != nil {
		return nil, err
	}
	schedule, err := s.schedules.GetByRepository(ctx, repositoryID)
	if err != nil {
		return nil, apperrors.NotFound("schedule not found")
	}
	next := time.Now().UTC().Add(time.Duration(schedule.IntervalSec) * time.Second)
	if err := s.schedules.SetEnabled(ctx, schedule.ID, enabled, next); err != nil {
		return nil, wrapDBError(err)
	}
	return s.GetSchedule(ctx, operator, repositoryID)
}

// RunScheduler 周期执行到期的同步计划；由 bootstrap 启动。
func (s *Service) RunScheduler(ctx context.Context, logger interface {
	Info(string, ...any)
	Error(string, ...any)
}) {
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			now := time.Now().UTC()
			due, err := s.schedules.ListDue(ctx, now, 10)
			if err != nil {
				logger.Error("list repository schedules failed", "error", err)
				continue
			}
			for _, schedule := range due {
				next := now.Add(time.Duration(schedule.IntervalSec) * time.Second)
				_ = s.schedules.MarkRun(ctx, schedule.ID, now, next)
				scheduledRepoID := schedule.RepositoryID
				async.GoSafeLabeled("repo-schedule-sync", func() {
					system := &model.User{ID: 0, Username: "scheduler", IsSuperAdmin: true}
					if _, err := s.TriggerSync(context.Background(), system, scheduledRepoID); err != nil {
						logger.Error("scheduled repository sync failed", "repository_id", scheduledRepoID, "error", err)
					}
				})
			}
		}
	}
}

func toScheduleView(schedule *model.RepositorySyncSchedule) *ScheduleView {
	if schedule == nil {
		return nil
	}
	return &ScheduleView{ID: schedule.ID, RepositoryID: schedule.RepositoryID,
		IntervalSec: schedule.IntervalSec, Enabled: schedule.Enabled, LastRunAt: schedule.LastRunAt,
		NextRunAt: schedule.NextRunAt, CreatedAt: schedule.CreatedAt, UpdatedAt: schedule.UpdatedAt}
}

// ---- GPG 公钥库存 ----

type GPGKeyView struct {
	ID           uint64    `json:"id"`
	RepositoryID uint64    `json:"repository_id"`
	Name         string    `json:"name"`
	Fingerprint  string    `json:"fingerprint"`
	CreatedAt    time.Time `json:"created_at"`
}

func (s *Service) RegisterGPGKey(ctx context.Context, operator *model.User, repositoryID uint64,
	name, publicKey string,
) (*GPGKeyView, error) {
	repo, err := s.load(ctx, repositoryID)
	if err != nil {
		return nil, err
	}
	if err := s.requireProjectAdmin(ctx, operator, repo.ProjectID); err != nil {
		return nil, err
	}
	publicKey = strings.TrimSpace(publicKey)
	if publicKey == "" {
		return nil, apperrors.BadRequest("public_key is required")
	}
	entities, err := openpgp.ReadArmoredKeyRing(bytes.NewReader([]byte(publicKey)))
	if err != nil {
		return nil, apperrors.BadRequest("public_key must be an ASCII-armored OpenPGP key")
	}
	if len(entities) == 0 || entities[0].PrimaryKey == nil {
		return nil, apperrors.BadRequest("public_key contains no key")
	}
	fingerprint := strings.ToUpper(hex.EncodeToString(entities[0].PrimaryKey.Fingerprint))
	key := &model.RepositoryGPGKey{
		RepositoryID: repositoryID, Name: strings.TrimSpace(name), Fingerprint: fingerprint,
		PublicKey: publicKey, CreatedAt: time.Now().UTC(),
	}
	if key.Name == "" {
		key.Name = fingerprint[len(fingerprint)-8:]
	}
	if err := s.gpgKeys.Create(ctx, key); err != nil {
		return nil, wrapDBError(err)
	}
	return &GPGKeyView{ID: key.ID, RepositoryID: key.RepositoryID, Name: key.Name,
		Fingerprint: key.Fingerprint, CreatedAt: key.CreatedAt}, nil
}

func (s *Service) ListGPGKeys(ctx context.Context, operator *model.User, repositoryID uint64) ([]*GPGKeyView, error) {
	repo, err := s.load(ctx, repositoryID)
	if err != nil {
		return nil, err
	}
	if _, err := s.projects.Get(ctx, operator, repo.ProjectID); err != nil {
		return nil, err
	}
	rows, err := s.gpgKeys.List(ctx, repositoryID)
	if err != nil {
		return nil, wrapDBError(err)
	}
	views := make([]*GPGKeyView, 0, len(rows))
	for _, row := range rows {
		views = append(views, &GPGKeyView{ID: row.ID, RepositoryID: row.RepositoryID,
			Name: row.Name, Fingerprint: row.Fingerprint, CreatedAt: row.CreatedAt})
	}
	return views, nil
}

func (s *Service) DeleteGPGKey(ctx context.Context, operator *model.User, repositoryID, keyID uint64) error {
	repo, err := s.load(ctx, repositoryID)
	if err != nil {
		return err
	}
	if err := s.requireProjectAdmin(ctx, operator, repo.ProjectID); err != nil {
		return err
	}
	key, err := s.gpgKeys.GetByID(ctx, keyID)
	if err != nil || key.RepositoryID != repositoryID {
		return apperrors.NotFound("gpg key not found")
	}
	if err := s.gpgKeys.Delete(ctx, keyID); err != nil {
		return wrapDBError(err)
	}
	return nil
}

// ---- 包删除/隔离 ----

func (s *Service) GetPackage(ctx context.Context, operator *model.User, repositoryID, packageID uint64) (*model.RepositoryPackage, error) {
	repo, err := s.load(ctx, repositoryID)
	if err != nil {
		return nil, err
	}
	if _, err := s.projects.Get(ctx, operator, repo.ProjectID); err != nil {
		return nil, err
	}
	pkg, err := s.pkgs.GetByID(ctx, packageID)
	if err != nil || pkg.RepositoryID != repositoryID {
		return nil, apperrors.NotFound("package not found")
	}
	return pkg, nil
}

func (s *Service) DeletePackage(ctx context.Context, operator *model.User, repositoryID, packageID uint64) (*TaskView, error) {
	repo, err := s.load(ctx, repositoryID)
	if err != nil {
		return nil, err
	}
	if err := s.requireProjectAdmin(ctx, operator, repo.ProjectID); err != nil {
		return nil, err
	}
	pkg, err := s.pkgs.GetByID(ctx, packageID)
	if err != nil || pkg.RepositoryID != repositoryID {
		return nil, apperrors.NotFound("package not found")
	}
	now := time.Now().UTC()
	task := &model.RepositoryTask{RepositoryID: repositoryID, Type: "repository_package_delete",
		Status: model.TaskStatusRunning, Total: 1, CreatedAt: now,
		StartedAt: &now, TriggerSource: model.TaskTriggerManual}
	if err := s.tasks.Create(ctx, task); err != nil {
		return nil, wrapDBError(err)
	}
	if pkg.Location != "" {
		if path, err := s.store.PackagePath(repositoryID, pkg.Location); err == nil {
			_ = os.Remove(path)
		}
	}
	if pkg.MetadataPath != "" {
		_ = os.Remove(pkg.MetadataPath)
	}
	if err := s.pkgs.Delete(ctx, packageID); err != nil {
		return nil, wrapDBError(err)
	}
	task.Status = model.TaskStatusSuccess
	task.Succeeded = 1
	task.Summary = fmt.Sprintf("deleted package %s-%s", pkg.Name, pkg.Version)
	task.FinishedAt = time.Now().UTC()
	_ = s.tasks.Update(ctx, task.ID, map[string]any{"status": task.Status, "summary": task.Summary,
		"succeeded": task.Succeeded, "finished_at": task.FinishedAt})
	s.appendTaskLog(ctx, repositoryID, task.ID, "info", task.Summary)
	return toTaskView(task), nil
}

func (s *Service) SetQuarantine(ctx context.Context, operator *model.User, repositoryID, packageID uint64,
	quarantined bool, reason string,
) error {
	repo, err := s.load(ctx, repositoryID)
	if err != nil {
		return err
	}
	if err := s.requireProjectAdmin(ctx, operator, repo.ProjectID); err != nil {
		return err
	}
	pkg, err := s.pkgs.GetByID(ctx, packageID)
	if err != nil || pkg.RepositoryID != repositoryID {
		return apperrors.NotFound("package not found")
	}
	if err := s.pkgs.SetQuarantine(ctx, packageID, quarantined, reason); err != nil {
		return wrapDBError(err)
	}
	quarantineRepo := dao.NewQuarantineRepository()
	now := time.Now().UTC()
	if quarantined {
		_ = quarantineRepo.Create(ctx, &model.RepositoryQuarantineRecord{
			RepositoryID: repositoryID, PackageID: packageID, Name: pkg.Name, Version: pkg.Version,
			Release: pkg.Release, Arch: pkg.Arch, Reason: reason,
			OperatorID: operator.ID, OperatorName: operator.Username, CreatedAt: now,
		})
	} else {
		_ = quarantineRepo.ReleaseLatest(ctx, repositoryID, packageID, operator.Username, now)
	}
	return nil
}

func (s *Service) ListQuarantine(ctx context.Context, operator *model.User, repositoryID uint64) ([]*model.RepositoryPackage, error) {
	repo, err := s.load(ctx, repositoryID)
	if err != nil {
		return nil, err
	}
	if _, err := s.projects.Get(ctx, operator, repo.ProjectID); err != nil {
		return nil, err
	}
	return s.pkgs.ListQuarantined(ctx, repositoryID)
}

// ExportInventory 导出包索引（JSON 列表由接口层编码）。
func (s *Service) ExportInventory(ctx context.Context, operator *model.User, repositoryID uint64) ([]*model.RepositoryPackage, error) {
	repo, err := s.load(ctx, repositoryID)
	if err != nil {
		return nil, err
	}
	if _, err := s.projects.Get(ctx, operator, repo.ProjectID); err != nil {
		return nil, err
	}
	return s.pkgs.ListAll(ctx, repositoryID)
}

// ---- 仓库包分片上传 ----

type PackageUploadInput struct {
	Filename  string
	Name      string
	Version   string
	Release   string
	Arch      string
	Size      int64
	ChunkSize int64
}

func (s *Service) BeginPackageUpload(ctx context.Context, operator *model.User, repositoryID uint64,
	in PackageUploadInput,
) (*model.RepositoryUpload, error) {
	repo, err := s.load(ctx, repositoryID)
	if err != nil {
		return nil, err
	}
	if err := s.requireProjectAdmin(ctx, operator, repo.ProjectID); err != nil {
		return nil, err
	}
	if !repo.AllowUpload {
		return nil, apperrors.BadRequest("repository does not allow direct package upload")
	}
	filename := filepath.Base(strings.TrimSpace(in.Filename))
	if filename == "" || filename == "." {
		return nil, apperrors.BadRequest("filename is required")
	}
	if in.Size <= 0 || in.Size > s.store.maxPackageBytes {
		return nil, apperrors.BadRequest("invalid package size")
	}
	chunkSize := in.ChunkSize
	if chunkSize <= 0 {
		chunkSize = 8 << 20
	}
	total := int((in.Size + chunkSize - 1) / chunkSize)
	if total <= 0 || total > 100000 {
		return nil, apperrors.BadRequest("invalid chunk count")
	}
	upload := &model.RepositoryUpload{
		RepositoryID: repositoryID, Filename: filename, Name: strings.TrimSpace(in.Name),
		Version: in.Version, Release: in.Release, Arch: in.Arch, Size: in.Size,
		ChunkSize: chunkSize, TotalChunks: total, Status: "open",
		CreatedBy: operator.ID, CreatedName: operator.Username, CreatedAt: time.Now().UTC(),
	}
	if err := dao.NewRepositoryUploadRepository().Create(ctx, upload); err != nil {
		return nil, wrapDBError(err)
	}
	return upload, nil
}

func (s *Service) PutPackageChunk(ctx context.Context, operator *model.User, repositoryID, uploadID uint64,
	index int, data []byte,
) (*model.RepositoryUpload, error) {
	upload, err := s.loadPackageUpload(ctx, operator, repositoryID, uploadID)
	if err != nil {
		return nil, err
	}
	if upload.Status != "open" {
		return nil, apperrors.Conflict("upload is not open")
	}
	if index < 0 || index >= upload.TotalChunks {
		return nil, apperrors.BadRequest("invalid chunk index")
	}
	if int64(len(data)) > upload.ChunkSize {
		return nil, apperrors.BadRequest("chunk exceeds chunk_size")
	}
	dir := s.packageUploadDir(repositoryID, uploadID)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, apperrors.Wrap(apperrors.CodeInternalError, "create upload dir failed", err)
	}
	path := filepath.Join(dir, fmt.Sprintf("%06d.part", index))
	if err := os.WriteFile(path, data, 0o644); err != nil {
		return nil, apperrors.Wrap(apperrors.CodeInternalError, "write chunk failed", err)
	}
	if err := dao.NewRepositoryUploadRepository().PutChunk(ctx, &model.RepositoryUploadChunk{
		UploadID: uploadID, Index: index, Size: int64(len(data)), Path: path,
	}); err != nil {
		return nil, wrapDBError(err)
	}
	return upload, nil
}

func (s *Service) GetPackageUpload(ctx context.Context, operator *model.User, repositoryID, uploadID uint64) (*model.RepositoryUpload, error) {
	return s.loadPackageUpload(ctx, operator, repositoryID, uploadID)
}

func (s *Service) AbortPackageUpload(ctx context.Context, operator *model.User, repositoryID, uploadID uint64) error {
	if _, err := s.loadPackageUpload(ctx, operator, repositoryID, uploadID); err != nil {
		return err
	}
	_ = os.RemoveAll(s.packageUploadDir(repositoryID, uploadID))
	return wrapDBError(dao.NewRepositoryUploadRepository().Delete(ctx, uploadID))
}

func (s *Service) CompletePackageUpload(ctx context.Context, operator *model.User, repositoryID, uploadID uint64,
) (*model.RepositoryPackage, error) {
	repo, err := s.load(ctx, repositoryID)
	if err != nil {
		return nil, err
	}
	upload, err := s.loadPackageUpload(ctx, operator, repositoryID, uploadID)
	if err != nil {
		return nil, err
	}
	if upload.Status != "open" {
		return nil, apperrors.Conflict("upload is already completed")
	}
	chunks, err := dao.NewRepositoryUploadRepository().ListChunks(ctx, uploadID)
	if err != nil {
		return nil, wrapDBError(err)
	}
	if len(chunks) != upload.TotalChunks {
		return nil, apperrors.BadRequest(fmt.Sprintf("missing chunks: %d/%d", len(chunks), upload.TotalChunks))
	}
	tmp, err := os.CreateTemp(s.packageUploadDir(repositoryID, uploadID), "assemble-*")
	if err != nil {
		return nil, apperrors.Wrap(apperrors.CodeInternalError, "create temp file failed", err)
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)
	hash := sha256.New()
	for _, chunk := range chunks {
		file, err := os.Open(chunk.Path)
		if err != nil {
			_ = tmp.Close()
			return nil, apperrors.Wrap(apperrors.CodeInternalError, "open chunk failed", err)
		}
		if _, err := io.Copy(io.MultiWriter(tmp, hash), file); err != nil {
			_ = file.Close()
			_ = tmp.Close()
			return nil, apperrors.Wrap(apperrors.CodeInternalError, "assemble chunk failed", err)
		}
		_ = file.Close()
	}
	if err := tmp.Close(); err != nil {
		return nil, apperrors.Wrap(apperrors.CodeInternalError, "close temp file failed", err)
	}
	checksum := hex.EncodeToString(hash.Sum(nil))
	name, version, release, arch := packageCoordinates(repo.PackageFormat, upload)
	if name == "" {
		return nil, apperrors.BadRequest("cannot derive package coordinates from filename; provide name/version/release/arch")
	}
	location := filepath.ToSlash(filepath.Join("uploads", checksum[:12]+"-"+filepath.Base(upload.Filename)))
	target, err := s.store.PackagePath(repositoryID, location)
	if err != nil {
		return nil, apperrors.BadRequest(err.Error())
	}
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		return nil, apperrors.Wrap(apperrors.CodeInternalError, "create package dir failed", err)
	}
	if err := os.Rename(tmpPath, target); err != nil {
		return nil, apperrors.Wrap(apperrors.CodeInternalError, "move package failed", err)
	}
	metadataPath, err := s.writeUploadMetadata(repo, upload, name, version, release, arch, location,
		upload.Size, checksum)
	if err != nil {
		return nil, err
	}
	pkg := &model.RepositoryPackage{
		RepositoryID: repositoryID, Name: name, Version: version, Release: release, Arch: arch,
		Location: location, ChecksumType: "sha256", Checksum: checksum, Size: upload.Size,
		Summary: "uploaded package", MetadataPath: metadataPath, Origin: "upload",
	}
	if err := s.pkgs.Create(ctx, pkg); err != nil {
		return nil, apperrors.Conflict("package already exists or cannot be saved: " + err.Error())
	}
	_ = os.RemoveAll(s.packageUploadDir(repositoryID, uploadID))
	_ = dao.NewRepositoryUploadRepository().Update(ctx, uploadID, map[string]any{
		"status": "completed", "updated_at": time.Now().UTC(),
	})
	s.appendTaskLog(ctx, repositoryID, 0, "info", "package uploaded: "+name+"-"+version)
	return pkg, nil
}

func (s *Service) loadPackageUpload(ctx context.Context, operator *model.User, repositoryID, uploadID uint64) (*model.RepositoryUpload, error) {
	repo, err := s.load(ctx, repositoryID)
	if err != nil {
		return nil, err
	}
	if err := s.requireProjectAdmin(ctx, operator, repo.ProjectID); err != nil {
		return nil, err
	}
	upload, err := dao.NewRepositoryUploadRepository().Get(ctx, uploadID)
	if err != nil {
		return nil, apperrors.NotFound("upload not found")
	}
	if upload.RepositoryID != repositoryID {
		return nil, apperrors.NotFound("upload not found")
	}
	return upload, nil
}

func (s *Service) packageUploadDir(repositoryID, uploadID uint64) string {
	return filepath.Join(s.store.RepoRoot(repositoryID), "uploads", strconv.FormatUint(uploadID, 10))
}

func packageCoordinates(format string, upload *model.RepositoryUpload) (name, version, release, arch string) {
	name, version, release, arch = upload.Name, upload.Version, upload.Release, upload.Arch
	filename := filepath.Base(upload.Filename)
	if format == model.PackageFormatDEB {
		base := strings.TrimSuffix(filename, ".deb")
		parts := strings.SplitN(base, "_", 3)
		if name == "" && len(parts) >= 1 {
			name = parts[0]
		}
		if version == "" && len(parts) >= 2 {
			version, release = splitDebVersion(parts[1])
		}
		if arch == "" && len(parts) >= 3 {
			arch = parts[2]
		}
		return
	}
	base := strings.TrimSuffix(filename, ".rpm")
	if arch == "" {
		if idx := strings.LastIndex(base, "."); idx > 0 {
			arch = base[idx+1:]
			base = base[:idx]
		}
	}
	if name == "" {
		parts := strings.Split(base, "-")
		if len(parts) >= 3 {
			name = strings.Join(parts[:len(parts)-2], "-")
			if version == "" {
				version = parts[len(parts)-2]
			}
			if release == "" {
				release = parts[len(parts)-1]
			}
		}
	}
	return
}

func splitDebVersion(value string) (version, release string) {
	if idx := strings.LastIndex(value, "-"); idx > 0 {
		return value[:idx], value[idx+1:]
	}
	return value, ""
}

func (s *Service) writeUploadMetadata(repo *model.Repository, upload *model.RepositoryUpload,
	name, version, release, arch, location string, size int64, checksum string,
) (string, error) {
	var data []byte
	ext := ".xml"
	if repo.PackageFormat == model.PackageFormatDEB {
		ext = ".deb822"
		var b strings.Builder
		fullVersion := version
		if release != "" {
			fullVersion += "-" + release
		}
		fmt.Fprintf(&b, "Package: %s\nVersion: %s\nArchitecture: %s\nFilename: %s\nSize: %d\nSHA256: %s\nDescription: uploaded package\n\n",
			name, fullVersion, arch, location, size, checksum)
		data = []byte(b.String())
	} else {
		var b strings.Builder
		b.WriteString(`<package type="rpm"><name>`)
		_ = xml.EscapeText(&b, []byte(name))
		b.WriteString(`</name><arch>`)
		_ = xml.EscapeText(&b, []byte(arch))
		b.WriteString(`</arch><version epoch="0" ver="`)
		_ = xml.EscapeText(&b, []byte(version))
		b.WriteString(`" rel="`)
		_ = xml.EscapeText(&b, []byte(release))
		b.WriteString(`"/><checksum type="sha256" pkgid="YES">`)
		b.WriteString(checksum)
		b.WriteString(`</checksum><summary>uploaded package</summary><description>uploaded package</description><packager></packager><url></url><time file="0" build="0"/><size package="`)
		b.WriteString(strconv.FormatInt(size, 10))
		b.WriteString(`" installed="0" archive="0"/><location href="`)
		_ = xml.EscapeText(&b, []byte(location))
		b.WriteString(`"/></package>`)
		data = []byte(b.String())
	}
	metaName := "upload-" + checksum[:16] + ext
	path, err := s.store.MetadataPath(repo.ID, metaName)
	if err != nil {
		return "", apperrors.BadRequest(err.Error())
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return "", apperrors.Wrap(apperrors.CodeInternalError, "create metadata dir failed", err)
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		return "", apperrors.Wrap(apperrors.CodeInternalError, "write metadata failed", err)
	}
	return path, nil
}

// ---- 库存导入 ----

type InventoryRow struct {
	Name     string `json:"name"`
	Version  string `json:"version"`
	Release  string `json:"release"`
	Arch     string `json:"arch"`
	Summary  string `json:"summary"`
	Size     int64  `json:"size"`
	Checksum string `json:"checksum"`
}

type InventoryImportPreview struct {
	Total   int            `json:"total"`
	Matched int            `json:"matched"`
	Missing []InventoryRow `json:"missing"`
	Updates []InventoryRow `json:"updates"`
}

func (s *Service) PreviewInventoryImport(ctx context.Context, operator *model.User, repositoryID uint64,
	rows []InventoryRow,
) (*InventoryImportPreview, error) {
	if _, err := s.ExportInventory(ctx, operator, repositoryID); err != nil {
		return nil, err
	}
	existing, err := s.pkgs.ListAll(ctx, repositoryID)
	if err != nil {
		return nil, wrapDBError(err)
	}
	byKey := make(map[string]*model.RepositoryPackage, len(existing))
	for _, pkg := range existing {
		byKey[inventoryKey(pkg.Name, pkg.Version, pkg.Release, pkg.Arch)] = pkg
	}
	preview := &InventoryImportPreview{Total: len(rows)}
	for _, row := range rows {
		if _, ok := byKey[inventoryKey(row.Name, row.Version, row.Release, row.Arch)]; ok {
			preview.Matched++
			preview.Updates = append(preview.Updates, row)
		} else {
			preview.Missing = append(preview.Missing, row)
		}
	}
	return preview, nil
}

func (s *Service) ConfirmInventoryImport(ctx context.Context, operator *model.User, repositoryID uint64,
	rows []InventoryRow, mode string,
) (int, int, error) {
	if _, err := s.ExportInventory(ctx, operator, repositoryID); err != nil {
		return 0, 0, err
	}
	existing, err := s.pkgs.ListAll(ctx, repositoryID)
	if err != nil {
		return 0, 0, wrapDBError(err)
	}
	byKey := make(map[string]*model.RepositoryPackage, len(existing))
	for _, pkg := range existing {
		byKey[inventoryKey(pkg.Name, pkg.Version, pkg.Release, pkg.Arch)] = pkg
	}
	updated, missing := 0, 0
	for _, row := range rows {
		pkg, ok := byKey[inventoryKey(row.Name, row.Version, row.Release, row.Arch)]
		if !ok {
			if strings.EqualFold(mode, "upsert") {
				created := &model.RepositoryPackage{
					RepositoryID: repositoryID, Name: row.Name, Version: row.Version,
					Release: row.Release, Arch: row.Arch, Summary: row.Summary, Size: row.Size,
					Checksum: row.Checksum, ChecksumType: "sha256", Origin: "import",
				}
				if err := s.pkgs.Create(ctx, created); err != nil {
					return updated, missing, wrapDBError(err)
				}
				updated++
				continue
			}
			missing++
			continue
		}
		fields := map[string]any{}
		if strings.TrimSpace(row.Summary) != "" {
			fields["summary"] = row.Summary
		}
		if row.Size > 0 {
			fields["size"] = row.Size
		}
		if strings.TrimSpace(row.Checksum) != "" {
			fields["checksum"] = row.Checksum
			fields["checksum_type"] = "sha256"
		}
		if len(fields) == 0 {
			continue
		}
		if err := s.pkgs.Update(ctx, pkg.ID, fields); err != nil {
			return updated, missing, wrapDBError(err)
		}
		updated++
	}
	return updated, missing, nil
}

func inventoryKey(name, version, release, arch string) string {
	return strings.Join([]string{strings.TrimSpace(name), strings.TrimSpace(version),
		strings.TrimSpace(release), strings.TrimSpace(arch)}, "|")
}

// ---- 存储节点 / 预检 / 节点注册 / 安装源 / allowlist / 迁移 ----

type StorageNodeInput struct {
	Name     string `json:"name"`
	Kind     string `json:"kind"`
	BaseURL  string `json:"base_url"`
	RootPath string `json:"root_path"`
}

func (s *Service) CreateStorageNode(ctx context.Context, operator *model.User, projectID uint64,
	in StorageNodeInput,
) (*model.RepositoryStorageNode, error) {
	if err := s.requireProjectAdmin(ctx, operator, projectID); err != nil {
		return nil, err
	}
	kind := strings.ToLower(strings.TrimSpace(in.Kind))
	if kind == "" {
		kind = "local"
	}
	if kind != "local" && kind != "remote" {
		return nil, apperrors.BadRequest("kind must be local or remote")
	}
	name := strings.TrimSpace(in.Name)
	if name == "" {
		return nil, apperrors.BadRequest("name is required")
	}
	secret := ""
	if kind == "remote" {
		buf := make([]byte, 24)
		if _, err := rand.Read(buf); err != nil {
			return nil, apperrors.Wrap(apperrors.CodeInternalError, "generate node token failed", err)
		}
		secret = "rnode_" + base64.RawURLEncoding.EncodeToString(buf)
	}
	node := &model.RepositoryStorageNode{
		ProjectID: projectID, Name: name, Kind: kind, BaseURL: strings.TrimSpace(in.BaseURL),
		RootPath: strings.TrimSpace(in.RootPath), Secret: secret, Status: "unknown",
		CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC(),
	}
	if err := dao.NewStorageNodeRepository().Create(ctx, node); err != nil {
		return nil, wrapDBError(err)
	}
	return node, nil
}

func (s *Service) ListStorageNodes(ctx context.Context, operator *model.User, projectID uint64) ([]*model.RepositoryStorageNode, error) {
	if _, err := s.projects.Get(ctx, operator, projectID); err != nil {
		return nil, err
	}
	return dao.NewStorageNodeRepository().List(ctx, projectID)
}

func (s *Service) UpdateStorageNode(ctx context.Context, operator *model.User, nodeID uint64,
	name, baseURL, rootPath *string,
) (*model.RepositoryStorageNode, error) {
	repo := dao.NewStorageNodeRepository()
	node, err := repo.Get(ctx, nodeID)
	if err != nil {
		return nil, apperrors.NotFound("storage node not found")
	}
	if err := s.requireProjectAdmin(ctx, operator, node.ProjectID); err != nil {
		return nil, err
	}
	fields := map[string]any{"updated_at": time.Now().UTC()}
	if name != nil {
		fields["name"] = strings.TrimSpace(*name)
	}
	if baseURL != nil {
		fields["base_url"] = strings.TrimSpace(*baseURL)
	}
	if rootPath != nil {
		fields["root_path"] = strings.TrimSpace(*rootPath)
	}
	if err := repo.Update(ctx, nodeID, fields); err != nil {
		return nil, wrapDBError(err)
	}
	return repo.Get(ctx, nodeID)
}

func (s *Service) DeleteStorageNode(ctx context.Context, operator *model.User, nodeID uint64) error {
	repo := dao.NewStorageNodeRepository()
	node, err := repo.Get(ctx, nodeID)
	if err != nil {
		return apperrors.NotFound("storage node not found")
	}
	if err := s.requireProjectAdmin(ctx, operator, node.ProjectID); err != nil {
		return err
	}
	return wrapDBError(repo.Delete(ctx, nodeID))
}

// ProbeStorageNode 探测存储节点：local 检查目录可写，remote 发 HTTP 请求。
func (s *Service) ProbeStorageNode(ctx context.Context, operator *model.User, nodeID uint64) (*model.RepositoryStorageNode, error) {
	repo := dao.NewStorageNodeRepository()
	node, err := repo.Get(ctx, nodeID)
	if err != nil {
		return nil, apperrors.NotFound("storage node not found")
	}
	status, message := "success", "ok"
	if node.Kind == "local" {
		if strings.TrimSpace(node.RootPath) == "" {
			status, message = "failed", "root_path is required for local node"
		} else if err := os.MkdirAll(node.RootPath, 0o755); err != nil {
			status, message = "failed", err.Error()
		}
	} else if strings.TrimSpace(node.BaseURL) == "" {
		status, message = "failed", "base_url is required for remote node"
	} else {
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, node.BaseURL, nil)
		client, clientErr := repositoryNodeClient()
		if clientErr != nil {
			status, message = "failed", clientErr.Error()
		} else if resp, err := client.Do(req); err != nil {
			status, message = "failed", err.Error()
		} else {
			_ = resp.Body.Close()
			if resp.StatusCode >= 400 {
				status, message = "failed", "HTTP "+strconv.Itoa(resp.StatusCode)
			}
		}
	}
	now := time.Now().UTC()
	_ = repo.Update(ctx, nodeID, map[string]any{
		"status": status, "message": message, "last_probe_at": now, "updated_at": now,
	})
	return repo.Get(ctx, nodeID)
}

func (s *Service) Preflight(ctx context.Context, operator *model.User, repositoryID, nodeID uint64) (*model.RepositoryPreflightRecord, error) {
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
	probed, err := s.ProbeStorageNode(ctx, operator, nodeID)
	if err != nil {
		return nil, err
	}
	status := "success"
	detail := "node reachable"
	if probed.Status != "success" {
		status = "failed"
		detail = probed.Message
	}
	record := &model.RepositoryPreflightRecord{RepositoryID: repositoryID, NodeID: nodeID,
		Status: status, Detail: detail, CreatedAt: time.Now().UTC()}
	if err := dao.NewPreflightRepository().Create(ctx, record); err != nil {
		return nil, wrapDBError(err)
	}
	return record, nil
}

func (s *Service) ListPreflight(ctx context.Context, operator *model.User, repositoryID uint64) ([]*model.RepositoryPreflightRecord, error) {
	repo, err := s.load(ctx, repositoryID)
	if err != nil {
		return nil, err
	}
	if _, err := s.projects.Get(ctx, operator, repo.ProjectID); err != nil {
		return nil, err
	}
	return dao.NewPreflightRepository().List(ctx, repositoryID)
}

func (s *Service) CreateEnrollment(ctx context.Context, operator *model.User, repositoryID, nodeID uint64,
	ttlHours int,
) (string, *model.RepositoryNodeEnrollment, error) {
	repo, err := s.load(ctx, repositoryID)
	if err != nil {
		return "", nil, err
	}
	if err := s.requireProjectAdmin(ctx, operator, repo.ProjectID); err != nil {
		return "", nil, err
	}
	if ttlHours <= 0 {
		ttlHours = 24
	}
	buf := make([]byte, 24)
	if _, err := rand.Read(buf); err != nil {
		return "", nil, apperrors.Wrap(apperrors.CodeInternalError, "generate enrollment token failed", err)
	}
	plain := "nre_" + base64.RawURLEncoding.EncodeToString(buf)
	sum := sha256.Sum256([]byte(plain))
	row := &model.RepositoryNodeEnrollment{
		RepositoryID: repositoryID, NodeID: nodeID,
		TokenHash: hex.EncodeToString(sum[:]), TokenPrefix: plain[:12],
		ExpiresAt: time.Now().UTC().Add(time.Duration(ttlHours) * time.Hour), CreatedAt: time.Now().UTC(),
	}
	if err := dao.NewEnrollmentRepository().Create(ctx, row); err != nil {
		return "", nil, wrapDBError(err)
	}
	return plain, row, nil
}

func (s *Service) ListEnrollments(ctx context.Context, operator *model.User, repositoryID uint64) ([]*model.RepositoryNodeEnrollment, error) {
	repo, err := s.load(ctx, repositoryID)
	if err != nil {
		return nil, err
	}
	if _, err := s.projects.Get(ctx, operator, repo.ProjectID); err != nil {
		return nil, err
	}
	return dao.NewEnrollmentRepository().List(ctx, repositoryID)
}

func (s *Service) CreateInstallSource(ctx context.Context, operator *model.User, repositoryID uint64,
	name, rawURL string,
) (*model.RepositoryInstallSource, error) {
	repo, err := s.load(ctx, repositoryID)
	if err != nil {
		return nil, err
	}
	if err := s.requireProjectAdmin(ctx, operator, repo.ProjectID); err != nil {
		return nil, err
	}
	rawURL = strings.TrimSpace(rawURL)
	if !strings.HasPrefix(rawURL, "http://") && !strings.HasPrefix(rawURL, "https://") {
		return nil, apperrors.BadRequest("url must be http(s)")
	}
	row := &model.RepositoryInstallSource{RepositoryID: repositoryID, Name: strings.TrimSpace(name),
		URL: rawURL, Enabled: true, CreatedAt: time.Now().UTC()}
	if err := dao.NewInstallSourceRepository().Create(ctx, row); err != nil {
		return nil, wrapDBError(err)
	}
	return row, nil
}

func (s *Service) ListInstallSources(ctx context.Context, operator *model.User, repositoryID uint64) ([]*model.RepositoryInstallSource, error) {
	repo, err := s.load(ctx, repositoryID)
	if err != nil {
		return nil, err
	}
	if _, err := s.projects.Get(ctx, operator, repo.ProjectID); err != nil {
		return nil, err
	}
	return dao.NewInstallSourceRepository().List(ctx, repositoryID)
}

func (s *Service) DeleteInstallSource(ctx context.Context, operator *model.User, repositoryID, sourceID uint64) error {
	repo, err := s.load(ctx, repositoryID)
	if err != nil {
		return err
	}
	if err := s.requireProjectAdmin(ctx, operator, repo.ProjectID); err != nil {
		return err
	}
	return wrapDBError(dao.NewInstallSourceRepository().Delete(ctx, sourceID, repositoryID))
}

func (s *Service) CreateAllowlist(ctx context.Context, operator *model.User, projectID uint64,
	pattern, note string,
) (*model.RepositoryRegistrationAllowlist, error) {
	if err := s.requireProjectAdmin(ctx, operator, projectID); err != nil {
		return nil, err
	}
	pattern = strings.TrimSpace(pattern)
	if pattern == "" {
		return nil, apperrors.BadRequest("pattern is required")
	}
	row := &model.RepositoryRegistrationAllowlist{ProjectID: projectID, Pattern: pattern,
		Note: strings.TrimSpace(note), CreatedAt: time.Now().UTC()}
	if err := dao.NewAllowlistRepository().Create(ctx, row); err != nil {
		return nil, wrapDBError(err)
	}
	return row, nil
}

func (s *Service) ListAllowlist(ctx context.Context, operator *model.User, projectID uint64) ([]*model.RepositoryRegistrationAllowlist, error) {
	if _, err := s.projects.Get(ctx, operator, projectID); err != nil {
		return nil, err
	}
	return dao.NewAllowlistRepository().List(ctx, projectID)
}

func (s *Service) DeleteAllowlist(ctx context.Context, operator *model.User, projectID, id uint64) error {
	if err := s.requireProjectAdmin(ctx, operator, projectID); err != nil {
		return err
	}
	return wrapDBError(dao.NewAllowlistRepository().Delete(ctx, id, projectID))
}

// MigrateRepository 把仓库目录迁移到本地存储节点；远程节点需要仓库 worker。
func (s *Service) MigrateRepository(ctx context.Context, operator *model.User, repositoryID, nodeID uint64) (*TaskView, error) {
	repo, err := s.load(ctx, repositoryID)
	if err != nil {
		return nil, err
	}
	unlock, err := tryRepoLock(repositoryID)
	if err != nil {
		return nil, err
	}
	defer unlock()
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
	if node.Kind == "remote" {
		files, err := s.BuildFileManifest(repositoryID)
		if err != nil {
			return nil, wrapDBError(err)
		}
		return s.EnqueueNodeTask(ctx, operator, repositoryID, nodeID, "migrate",
			NodeTaskPayload{RepositoryID: repositoryID, Files: files})
	}
	now := time.Now().UTC()
	task := &model.RepositoryTask{RepositoryID: repositoryID, Type: "repository_migrate",
		Status: model.TaskStatusRunning, Total: 1, CreatedAt: now}
	if err := s.tasks.Create(ctx, task); err != nil {
		return nil, wrapDBError(err)
	}
	var migrateErr error
	switch node.Kind {
	case "local":
		if strings.TrimSpace(node.RootPath) == "" {
			migrateErr = errors.New("root_path is required for local storage node")
		} else {
			target := filepath.Join(node.RootPath, strconv.FormatUint(repositoryID, 10))
			migrateErr = copyTree(s.store.RepoRoot(repositoryID), target)
		}
	default:
		migrateErr = fmt.Errorf("unsupported storage node kind %q", node.Kind)
	}
	status := model.TaskStatusSuccess
	summary := "repository migrated to " + node.Name
	if migrateErr != nil {
		status = model.TaskStatusFailed
		summary = migrateErr.Error()
	}
	_ = s.tasks.Update(ctx, task.ID, map[string]any{"status": status, "summary": summary,
		"finished_at": time.Now().UTC(), "succeeded": boolToInt(migrateErr == nil),
		"failed": boolToInt(migrateErr != nil)})
	task.Status, task.Summary, task.FinishedAt = status, summary, time.Now().UTC()
	s.appendTaskLog(ctx, repositoryID, task.ID, "info", summary)
	return toTaskView(task), nil
}

func boolToInt(value bool) int32 {
	if value {
		return 1
	}
	return 0
}

// pushRepositoryToNode 把仓库目录逐文件 PUT 到远程仓库节点 worker。
func (s *Service) pushRepositoryToNode(ctx context.Context, node *model.RepositoryStorageNode, repositoryID uint64) error {
	root := s.store.RepoRoot(repositoryID)
	client, err := repositoryNodeClient()
	if err != nil {
		return err
	}
	files := 0
	err = filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if info.IsDir() || !info.Mode().IsRegular() {
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		file, err := os.Open(path)
		if err != nil {
			return err
		}
		defer file.Close()
		endpoint := strings.TrimRight(node.BaseURL, "/") + "/api/v1/repository-node/import?path=" +
			url.QueryEscape(filepath.ToSlash(filepath.Join(strconv.FormatUint(repositoryID, 10), rel)))
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, file)
		if err != nil {
			return err
		}
		req.Header.Set("X-Repository-Node-Token", node.Secret)
		req.Header.Set("Content-Type", "application/octet-stream")
		req.ContentLength = info.Size()
		resp, err := client.Do(req)
		if err != nil {
			return err
		}
		_ = resp.Body.Close()
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return fmt.Errorf("import %s: HTTP %d", rel, resp.StatusCode)
		}
		files++
		return nil
	})
	if err != nil {
		return err
	}
	if files == 0 {
		return errors.New("repository directory is empty; publish before migrating")
	}
	return nil
}

func copyTree(src, dst string) error {
	info, err := os.Stat(src)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("source is not a directory")
	}
	return filepath.Walk(src, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		if info.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		if !info.Mode().IsRegular() {
			return nil
		}
		in, err := os.Open(path)
		if err != nil {
			return err
		}
		defer in.Close()
		out, err := os.Create(target)
		if err != nil {
			return err
		}
		if _, err := io.Copy(out, in); err != nil {
			_ = out.Close()
			return err
		}
		return out.Close()
	})
}

// SyncRemote 让远程 repository-node 执行同步，并把返回的包索引写回控制面。
func (s *Service) SyncRemote(ctx context.Context, operator *model.User, repositoryID, nodeID uint64) (*TaskView, error) {
	repo, err := s.load(ctx, repositoryID)
	if err != nil {
		return nil, err
	}
	unlock, err := tryRepoLock(repositoryID)
	if err != nil {
		return nil, err
	}
	defer unlock()
	if err := s.requireProjectAdmin(ctx, operator, repo.ProjectID); err != nil {
		return nil, err
	}
	node, err := dao.NewStorageNodeRepository().Get(ctx, nodeID)
	if err != nil || node.Kind != "remote" {
		return nil, apperrors.BadRequest("a remote storage node is required")
	}
	if node.ProjectID != repo.ProjectID {
		return nil, apperrors.BadRequest("storage node belongs to another project")
	}
	sources, err := s.sources.ListByRepository(ctx, repositoryID)
	if err != nil {
		return nil, wrapDBError(err)
	}
	urls := make([]string, 0, len(sources))
	for _, source := range sources {
		if source.Enabled {
			urls = append(urls, source.URL)
		}
	}
	if len(urls) == 0 {
		return nil, apperrors.BadRequest("no enabled sources")
	}
	spec := WorkerSpec{RepositoryID: repositoryID, PackageFormat: repo.PackageFormat,
		Arch: repo.Arch, Sources: urls}
	return s.EnqueueNodeTask(ctx, operator, repositoryID, nodeID, "sync",
		NodeTaskPayload{Spec: spec})
}

// PublishRemote 让远程节点生成 repodata/Release；控制面记录 revision。
func (s *Service) PublishRemote(ctx context.Context, operator *model.User, repositoryID, nodeID uint64) (*TaskView, error) {
	repo, err := s.load(ctx, repositoryID)
	if err != nil {
		return nil, err
	}
	unlock, err := tryRepoLock(repositoryID)
	if err != nil {
		return nil, err
	}
	defer unlock()
	if err := s.requireProjectAdmin(ctx, operator, repo.ProjectID); err != nil {
		return nil, err
	}
	node, err := dao.NewStorageNodeRepository().Get(ctx, nodeID)
	if err != nil || node.Kind != "remote" {
		return nil, apperrors.BadRequest("a remote storage node is required")
	}
	if node.ProjectID != repo.ProjectID {
		return nil, apperrors.BadRequest("storage node belongs to another project")
	}
	pkgs, err := s.pkgs.ListAll(ctx, repositoryID)
	if err != nil {
		return nil, wrapDBError(err)
	}
	if len(pkgs) == 0 {
		return nil, apperrors.BadRequest("no packages to publish")
	}
	spec := WorkerSpec{RepositoryID: repositoryID, PackageFormat: repo.PackageFormat, Arch: repo.Arch}
	return s.EnqueueNodeTask(ctx, operator, repositoryID, nodeID, "publish", NodeTaskPayload{
		Spec: spec, Name: repo.Name, Description: repo.Description, Packages: pkgs,
	})
}

// repositoryNodeBreaker 熔断对远程 repository-node 的调用：节点掉线时快速
// 失败（入队/心跳/文件拉取不再逐个等满超时），冷却期满后半开探测恢复。
// 4xx（令牌失效/权限/不存在）属配置错误，不算上游可用性失败。
var repositoryNodeBreaker = breaker.NewBreaker("repository-node",
	breaker.WithCooldown(30*time.Second),
	breaker.WithProbeTimeout(10*time.Second))

// nodeHTTPError 携带节点响应状态码，供熔断 acceptable 区分 4xx/5xx。
type nodeHTTPError struct {
	code int
	body string
}

func (e *nodeHTTPError) Error() string { return fmt.Sprintf("node HTTP %d: %s", e.code, e.body) }

func (s *Service) callRepositoryNode(ctx context.Context, node *model.RepositoryStorageNode,
	path string, body []byte,
) ([]byte, error) {
	if strings.TrimSpace(node.BaseURL) == "" || strings.TrimSpace(node.Secret) == "" {
		return nil, errors.New("remote node has no base_url/token")
	}
	var raw []byte
	err := repositoryNodeBreaker.DoWithAcceptable(ctx, func() error {
		req, reqErr := http.NewRequestWithContext(ctx, http.MethodPost,
			strings.TrimRight(node.BaseURL, "/")+path, bytes.NewReader(body))
		if reqErr != nil {
			return reqErr
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Repository-Node-Token", node.Secret)
		client, clientErr := repositoryNodeClient()
		if clientErr != nil {
			return clientErr
		}
		resp, doErr := client.Do(req)
		if doErr != nil {
			return doErr
		}
		defer resp.Body.Close()
		raw, doErr = io.ReadAll(io.LimitReader(resp.Body, 32<<20))
		if doErr != nil {
			return doErr
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return &nodeHTTPError{code: resp.StatusCode, body: string(raw)}
		}
		return nil
	}, func(callErr error) bool {
		var httpErr *nodeHTTPError
		return errors.As(callErr, &httpErr) && httpErr.code >= 400 && httpErr.code < 500
	})
	if err != nil {
		if errors.Is(err, breaker.ErrCircuitOpen) {
			return nil, fmt.Errorf("repository node %s is unreachable (circuit open); retry shortly", node.BaseURL)
		}
		return nil, err
	}
	return raw, nil
}

func (s *Service) failedRemoteTask(ctx context.Context, repo *model.Repository, kind string,
	cause error,
) (*TaskView, error) {
	now := time.Now().UTC()
	task := &model.RepositoryTask{RepositoryID: repo.ID, Type: "repository_" + kind,
		Status: model.TaskStatusFailed, Total: 1, Failed: 1, Summary: cause.Error(),
		CreatedAt: now, FinishedAt: now}
	if err := s.tasks.Create(ctx, task); err != nil {
		return nil, wrapDBError(err)
	}
	s.appendTaskLog(ctx, repo.ID, task.ID, "error", cause.Error())
	return toTaskView(task), nil
}

// TriggerSyncAsync 后台执行同步；立即返回，任务列表可轮询。
func (s *Service) TriggerSyncAsync(ctx context.Context, operator *model.User, repositoryID uint64) error {
	repo, err := s.load(ctx, repositoryID)
	if err != nil {
		return err
	}
	if err := s.requireProjectAdmin(ctx, operator, repo.ProjectID); err != nil {
		return err
	}
	async.GoSafeLabeled("repo-sync-async", func() {
		if _, err := s.TriggerSync(context.Background(), operator, repositoryID); err != nil {
			_, _ = s.failedRemoteTask(context.Background(), &model.Repository{ID: repositoryID}, "sync", err)
		}
	})
	return nil
}

// PublishAsync 后台执行发布；立即返回。
func (s *Service) PublishAsync(ctx context.Context, operator *model.User, repositoryID uint64) error {
	repo, err := s.load(ctx, repositoryID)
	if err != nil {
		return err
	}
	if err := s.requireProjectAdmin(ctx, operator, repo.ProjectID); err != nil {
		return err
	}
	async.GoSafeLabeled("repo-publish-async", func() {
		if _, err := s.Publish(context.Background(), operator, repositoryID); err != nil {
			_, _ = s.failedRemoteTask(context.Background(), &model.Repository{ID: repositoryID}, "publish", err)
		}
	})
	return nil
}

// ---- 上游 Profile / 包过滤 ----

type ProfileInput struct {
	Name            string   `json:"name"`
	SystemProduct   string   `json:"system_product"`
	ProductVersion  string   `json:"product_version"`
	Channel         string   `json:"channel"`
	URLTemplate     string   `json:"url_template"`
	PackageFormat   string   `json:"package_format"`
	Arch            string   `json:"arch"`
	IncludePackages []string `json:"include_packages"`
	ExcludePackages []string `json:"exclude_packages"`
	Description     string   `json:"description"`
	Enabled         bool     `json:"enabled"`
}

func (s *Service) ListUpstreamProfiles(ctx context.Context, operator *model.User, projectID uint64) ([]*model.RepositoryUpstreamProfile, error) {
	if _, err := s.projects.Get(ctx, operator, projectID); err != nil {
		return nil, err
	}
	return dao.NewUpstreamProfileRepository().List(ctx, projectID)
}

func (s *Service) CreateUpstreamProfile(ctx context.Context, operator *model.User, projectID uint64,
	in ProfileInput,
) (*model.RepositoryUpstreamProfile, error) {
	if err := s.requireProjectAdmin(ctx, operator, projectID); err != nil {
		return nil, err
	}
	if strings.TrimSpace(in.Name) == "" || strings.TrimSpace(in.URLTemplate) == "" {
		return nil, apperrors.BadRequest("name and url_template are required")
	}
	include, _ := json.Marshal(in.IncludePackages)
	exclude, _ := json.Marshal(in.ExcludePackages)
	row := &model.RepositoryUpstreamProfile{
		ProjectID: projectID, Name: strings.TrimSpace(in.Name), SystemProduct: in.SystemProduct,
		ProductVersion: in.ProductVersion, Channel: in.Channel, URLTemplate: in.URLTemplate,
		PackageFormat: in.PackageFormat, Arch: in.Arch, IncludePackages: string(include),
		ExcludePackages: string(exclude), Description: in.Description, Enabled: in.Enabled,
		CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC(),
	}
	if err := dao.NewUpstreamProfileRepository().Create(ctx, row); err != nil {
		return nil, wrapDBError(err)
	}
	return row, nil
}

func (s *Service) GetUpstreamProfile(ctx context.Context, operator *model.User, profileID uint64) (
	*model.RepositoryUpstreamProfile, error,
) {
	row, err := dao.NewUpstreamProfileRepository().Get(ctx, profileID)
	if err != nil {
		return nil, apperrors.NotFound("upstream profile not found")
	}
	if _, err := s.projects.Get(ctx, operator, row.ProjectID); err != nil {
		return nil, err
	}
	return row, nil
}

func (s *Service) UpdateUpstreamProfile(ctx context.Context, operator *model.User, profileID uint64,
	in ProfileInput,
) (*model.RepositoryUpstreamProfile, error) {
	repo := dao.NewUpstreamProfileRepository()
	row, err := repo.Get(ctx, profileID)
	if err != nil {
		return nil, apperrors.NotFound("upstream profile not found")
	}
	if err := s.requireProjectAdmin(ctx, operator, row.ProjectID); err != nil {
		return nil, err
	}
	include, _ := json.Marshal(in.IncludePackages)
	exclude, _ := json.Marshal(in.ExcludePackages)
	fields := map[string]any{
		"name": in.Name, "system_product": in.SystemProduct, "product_version": in.ProductVersion,
		"channel": in.Channel, "url_template": in.URLTemplate, "package_format": in.PackageFormat,
		"arch": in.Arch, "include_packages": string(include), "exclude_packages": string(exclude),
		"description": in.Description, "enabled": in.Enabled, "updated_at": time.Now().UTC(),
	}
	if err := repo.Update(ctx, profileID, fields); err != nil {
		return nil, wrapDBError(err)
	}
	return repo.Get(ctx, profileID)
}

func (s *Service) DeleteUpstreamProfile(ctx context.Context, operator *model.User, profileID uint64) error {
	repo := dao.NewUpstreamProfileRepository()
	row, err := repo.Get(ctx, profileID)
	if err != nil {
		return apperrors.NotFound("upstream profile not found")
	}
	if err := s.requireProjectAdmin(ctx, operator, row.ProjectID); err != nil {
		return err
	}
	return wrapDBError(repo.Delete(ctx, profileID))
}

func (s *Service) SetPackageFilters(ctx context.Context, operator *model.User, repositoryID uint64,
	include, exclude []string,
) error {
	repo, err := s.load(ctx, repositoryID)
	if err != nil {
		return err
	}
	if err := s.requireProjectAdmin(ctx, operator, repo.ProjectID); err != nil {
		return err
	}
	includeJSON, _ := json.Marshal(include)
	excludeJSON, _ := json.Marshal(exclude)
	return wrapDBError(s.repos.Update(ctx, repositoryID, map[string]any{
		"include_packages": string(includeJSON), "exclude_packages": string(excludeJSON),
	}))
}

// BatchApplyItem 批量建仓/更新条目。
type BatchApplyItem struct {
	Name                  string `json:"name"`
	PackageFormat         string `json:"package_format"`
	Arch                  string `json:"arch"`
	MirrorPath            string `json:"mirror_path"`
	Description           string `json:"description"`
	SystemProduct         string `json:"system_product"`
	ProductVersion        string `json:"product_version"`
	RepoType              string `json:"type"`
	GPGPolicy             string `json:"gpg_policy"`
	SyncMode              string `json:"sync_mode"`
	BandwidthLimitBytes   int64  `json:"bandwidth_limit_bytes"`
	MaxParallelDownloads  int    `json:"max_parallel_downloads"`
	MetadataSigningKeyRef string `json:"metadata_signing_key_ref"`
	AllowUpload           *bool  `json:"allow_upload"`
	PrimaryStorageNodeID  string `json:"primary_storage_node_id"`
}

// BatchApply 批量创建或更新仓库；按 mirror_path 匹配已有仓库。
func (s *Service) BatchApply(ctx context.Context, operator *model.User, projectID uint64,
	items []BatchApplyItem,
) ([]*View, []string, error) {
	if err := s.requireProjectAdmin(ctx, operator, projectID); err != nil {
		return nil, nil, err
	}
	if len(items) == 0 || len(items) > 200 {
		return nil, nil, apperrors.BadRequest("items must contain 1..200 entries")
	}
	created := make([]*View, 0, len(items))
	failures := make([]string, 0)
	for _, item := range items {
		existing, err := s.repos.GetByMirrorPath(ctx, projectID, item.MirrorPath)
		if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
			failures = append(failures, item.Name+": "+err.Error())
			continue
		}
		if existing != nil {
			fields := map[string]any{"name": item.Name, "description": item.Description,
				"package_format": item.PackageFormat, "arch": item.Arch, "updated_at": time.Now().UTC(),
				"system_product": item.SystemProduct, "product_version": item.ProductVersion,
				"repo_type": item.RepoType, "gpg_policy": item.GPGPolicy, "sync_mode": item.SyncMode,
				"bandwidth_limit_bytes":    item.BandwidthLimitBytes,
				"max_parallel_downloads":   item.MaxParallelDownloads,
				"metadata_signing_key_ref": item.MetadataSigningKeyRef}
			if err := s.repos.Update(ctx, existing.ID, fields); err != nil {
				failures = append(failures, item.Name+": "+err.Error())
				continue
			}
			view, err := s.Get(ctx, operator, existing.ID)
			if err != nil {
				failures = append(failures, item.Name+": "+err.Error())
				continue
			}
			created = append(created, view)
			continue
		}
		view, err := s.Create(ctx, operator, projectID, CreateInput{
			Name: item.Name, PackageFormat: item.PackageFormat, Arch: item.Arch,
			MirrorPath: item.MirrorPath, Description: item.Description,
			SystemProduct: item.SystemProduct, ProductVersion: item.ProductVersion,
			RepoType: item.RepoType, GPGPolicy: item.GPGPolicy, SyncMode: item.SyncMode,
			BandwidthLimitBytes:   item.BandwidthLimitBytes,
			MaxParallelDownloads:  item.MaxParallelDownloads,
			MetadataSigningKeyRef: item.MetadataSigningKeyRef,
			AllowUpload:           item.AllowUpload, PrimaryStorageNodeID: item.PrimaryStorageNodeID,
		})
		if err != nil {
			failures = append(failures, item.Name+": "+err.Error())
			continue
		}
		created = append(created, view)
	}
	return created, failures, nil
}

// PreviewPackageDelete 返回删除影响，供前端确认。
func (s *Service) PreviewPackageDelete(ctx context.Context, operator *model.User, repositoryID, packageID uint64) (*model.RepositoryPackage, error) {
	return s.GetPackage(ctx, operator, repositoryID, packageID)
}

// InstallPreview 是包安装预检结果。
type InstallPreview struct {
	Command    string   `json:"command"`
	Compatible bool     `json:"compatible"`
	Agents     []uint64 `json:"agents"`
	Warnings   []string `json:"warnings"`
}

func (s *Service) PreviewPackageInstall(ctx context.Context, operator *model.User, repositoryID uint64,
	agentIDs []uint64, packages []string, action string,
) (*InstallPreview, error) {
	repo, err := s.load(ctx, repositoryID)
	if err != nil {
		return nil, err
	}
	if err := s.requireProjectAdmin(ctx, operator, repo.ProjectID); err != nil {
		return nil, err
	}
	if len(packages) == 0 {
		return nil, apperrors.BadRequest("packages is required")
	}
	for _, name := range packages {
		if !packageNamePattern.MatchString(name) {
			return nil, apperrors.BadRequest("invalid package name: " + name)
		}
	}
	preview := &InstallPreview{Agents: agentIDs, Compatible: true}
	manager := "dnf"
	if repo.PackageFormat == model.PackageFormatDEB {
		manager = "apt-get"
	}
	verb := "install"
	if strings.EqualFold(action, "remove") {
		verb = "remove"
	}
	preview.Command = fmt.Sprintf("%s %s -y -- %s", manager, verb, strings.Join(packages, " "))
	for _, agentID := range agentIDs {
		agent, err := s.agents.GetByID(ctx, agentID)
		if err != nil {
			preview.Warnings = append(preview.Warnings, fmt.Sprintf("agent %d not found", agentID))
			preview.Compatible = false
			continue
		}
		if agent.ProjectID != repo.ProjectID {
			preview.Warnings = append(preview.Warnings, fmt.Sprintf("agent %d belongs to another project", agentID))
			preview.Compatible = false
		}
		if repo.PackageFormat == model.PackageFormatRPM &&
			agent.OSFamily != "" && agent.OSFamily != "rhel" && agent.OSFamily != "centos" &&
			agent.OSFamily != "opencloudos" {
			preview.Warnings = append(preview.Warnings,
				fmt.Sprintf("agent %d OS family %s may not support RPM/dnf", agentID, agent.OSFamily))
		}
		if repo.PackageFormat == model.PackageFormatDEB &&
			agent.OSFamily != "" && agent.OSFamily != "debian" && agent.OSFamily != "ubuntu" {
			preview.Warnings = append(preview.Warnings,
				fmt.Sprintf("agent %d OS family %s may not support DEB/apt", agentID, agent.OSFamily))
		}
	}
	return preview, nil
}

// TaskLogsText 返回任务日志纯文本。
func (s *Service) TaskLogsText(ctx context.Context, operator *model.User, repositoryID, taskID uint64) (string, error) {
	detail, err := s.GetTaskDetail(ctx, operator, repositoryID, taskID)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	fmt.Fprintf(&b, "task=%d type=%s status=%s summary=%s\n", detail.Task.ID, detail.Task.Type,
		detail.Task.Status, detail.Task.Summary)
	for _, log := range detail.Logs {
		fmt.Fprintf(&b, "%s [%s] %s\n", log.CreatedAt.Format(time.RFC3339), log.Level, log.Message)
	}
	return b.String(), nil
}

// TaskDiagnosis 返回任务诊断 JSON（任务 + 日志）。
func (s *Service) TaskDiagnosis(ctx context.Context, operator *model.User, repositoryID, taskID uint64) (*TaskDetail, error) {
	return s.GetTaskDetail(ctx, operator, repositoryID, taskID)
}

// GCRevisions 只保留最近 keep 个版本；current 永远保留。
func (s *Service) GCRevisions(ctx context.Context, operator *model.User, repositoryID uint64, keep int) (int, error) {
	repo, err := s.load(ctx, repositoryID)
	if err != nil {
		return 0, err
	}
	if err := s.requireProjectAdmin(ctx, operator, repo.ProjectID); err != nil {
		return 0, err
	}
	return s.gcRevisionsKeep(ctx, repositoryID, keep)
}

// gcRevisionsKeep 是无权限检查的 GC 实现；自动保留策略与手动 GC 共用。
func (s *Service) gcRevisionsKeep(ctx context.Context, repositoryID uint64, keep int) (int, error) {
	if keep <= 0 {
		keep = 10
	}
	revisions, err := s.revisions.ListAllByRepository(ctx, repositoryID)
	if err != nil {
		return 0, wrapDBError(err)
	}
	current := ""
	if dir, err := s.store.CurrentDir(repositoryID); err == nil {
		current = filepath.Base(dir)
	}
	removed := 0
	for index, revision := range revisions {
		if index < keep || revision.RevisionKey == current {
			continue
		}
		if used, err := s.distributions.ExistsByRevision(ctx, revision.ID); err == nil && used {
			continue
		}
		if dir, err := s.store.RevisionDir(repositoryID, revision.RevisionKey); err == nil {
			_ = os.RemoveAll(dir)
		}
		if err := s.revisions.DeleteByID(ctx, revision.ID); err != nil {
			return removed, wrapDBError(err)
		}
		removed++
	}
	return removed, nil
}

// DistributeToNode 把某个发布版本分发到存储节点。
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
			NodeTaskPayload{RepositoryID: repositoryID, Revision: revision.RevisionKey}); err != nil {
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
	if upload.Status != "open" && upload.Status != "paused" {
		return nil, apperrors.Conflict("upload is already completed or aborted")
	}
	status := "open"
	if paused {
		status = "paused"
	}
	if err := dao.NewRepositoryUploadRepository().Update(ctx, uploadID, map[string]any{
		"status": status, "updated_at": time.Now().UTC(),
	}); err != nil {
		return nil, wrapDBError(err)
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
	_ = os.Remove(row.StoragePath)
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
