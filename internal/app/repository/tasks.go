package repository

import (
	"context"
	"errors"
	"fmt"
	apperrors "github.com/tuxbuddy/manage-service/internal/pkg/errors"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
	"gorm.io/gorm"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// tasks.go — 仓库任务生命周期：日志/取消/重试、定时同步、任务诊断与 revision GC。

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
	if task.Status == model.TaskStatusCanceled {
		return toTaskView(task), nil
	}
	if task.Status != model.TaskStatusPending && task.Status != model.TaskStatusRunning {
		return nil, apperrors.Conflict("task is already finished")
	}
	if cancel := s.cancelFuncs.Lookup(taskID); cancel != nil {
		cancel()
	}
	now := time.Now().UTC()
	canceled, err := s.tasks.CancelIfActive(ctx, taskID, now)
	if err != nil {
		return nil, wrapDBError(err)
	}
	if !canceled {
		updated, gerr := s.tasks.GetByID(ctx, taskID)
		if gerr != nil {
			return nil, wrapDBError(gerr)
		}
		if updated.Status == model.TaskStatusCanceled {
			return toTaskView(updated), nil
		}
		return nil, apperrors.Conflict("task is already finished")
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
	s.cancelFuncs.Register(taskID, cancel)
}

func (s *Service) unregisterCancel(taskID uint64) {
	s.cancelFuncs.Unregister(taskID)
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
				// 定时同步同样走本地执行池（issue #11 独立限流）：池满本轮
				// 跳过并记日志（下一次调度周期自然重试），不无界堆积。
				if err := s.exec.Submit("repo-schedule-sync", func() {
					system := &model.User{ID: 0, Username: "scheduler", IsSuperAdmin: true}
					if _, err := s.triggerSync(context.Background(), system, scheduledRepoID, model.TaskTriggerSchedule); err != nil {
						logger.Error("scheduled repository sync failed", "repository_id", scheduledRepoID, "error", err)
					}
				}); err != nil {
					logger.Error("scheduled repository sync rejected (executor busy)",
						"repository_id", scheduledRepoID, "error", err)
				}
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
