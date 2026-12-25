package repository

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/oekit/pkg/encoding"

	apperrors "github.com/tuxbuddy/manage-service/internal/pkg/errors"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

const nodeTaskLease = 10 * time.Minute

// NodeTaskPayload 是控制面下发给远程 repository-node 的任务载荷。
// 不同 type 使用不同字段；worker 只依赖公开的 JSON 结构。
type NodeTaskPayload struct {
	Spec         WorkerSpec                 `json:"spec"`
	Name         string                     `json:"name,omitempty"`
	Description  string                     `json:"description,omitempty"`
	Packages     []*model.RepositoryPackage `json:"packages,omitempty"`
	RepositoryID uint64                     `json:"repository_id,omitempty"`
	Revision     string                     `json:"revision,omitempty"`
	Files        []NodeFileSpec             `json:"files,omitempty"`
}

// NodeFileSpec 是 migrate 任务要拉取的文件清单。
type NodeFileSpec struct {
	Path   string `json:"path"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}

// NodeTaskView 返回给 worker 的任务。
type NodeTaskView struct {
	ID       uint64          `json:"id"`
	TaskID   uint64          `json:"task_id"`
	Type     string          `json:"type"`
	Payload  json.RawMessage `json:"payload"`
	Progress int             `json:"progress"`
}

// NodeTaskResult 是 worker 回传的执行结果。
type NodeTaskResult struct {
	Packages       []*model.RepositoryPackage `json:"packages,omitempty"`
	Count          int                        `json:"count,omitempty"`
	Revision       string                     `json:"revision,omitempty"`
	PackageCount   int32                      `json:"package_count,omitempty"`
	Signed         bool                       `json:"signed,omitempty"`
	SigningKeyID   string                     `json:"signing_key_id,omitempty"`
	SigningKeyName string                     `json:"signing_key_name,omitempty"`
	OK             bool                       `json:"ok,omitempty"`
}

// EnqueueNodeTask 为远程节点创建异步任务。fencingToken 是触发方持有的仓库
// 控制面租约 fencing token（未走租约传 0），随任务行落库以便追溯写入归属。
func (s *Service) EnqueueNodeTask(ctx context.Context, operator *model.User, repositoryID, nodeID uint64,
	kind string, fencingToken uint64, payload NodeTaskPayload,
) (*TaskView, error) {
	repo, err := s.load(ctx, repositoryID)
	if err != nil {
		return nil, err
	}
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
	taskType := "repository_" + kind
	active, err := s.nodeTasks.HasActive(ctx, nodeID, repositoryID, taskType)
	if err != nil {
		return nil, wrapDBError(err)
	}
	if active {
		return nil, apperrors.Conflict("a task of this type is already queued or running on the node")
	}

	now := time.Now().UTC()
	payloadJSON, err := json.Marshal(payload)
	if err != nil {
		return nil, apperrors.BadRequest("invalid task payload")
	}
	// pending：真正开始时间等节点领取时再写 started_at
	task := &model.RepositoryTask{RepositoryID: repositoryID, Type: taskType,
		Status: model.TaskStatusPending, Total: 1, Summary: "queued on node " + node.Name,
		CreatedAt: now, TriggerSource: model.TaskTriggerManual, FencingToken: fencingToken}
	if err := s.tasks.Create(ctx, task); err != nil {
		return nil, wrapDBError(err)
	}
	nodeTask := &model.RepositoryNodeTask{NodeID: nodeID, RepositoryID: repositoryID, TaskID: task.ID,
		Type: taskType, PayloadJSON: string(payloadJSON), Status: model.NodeTaskPending,
		Message: "queued", CreatedAt: now}
	if err := s.nodeTasks.Create(ctx, nodeTask); err != nil {
		return nil, wrapDBError(err)
	}
	s.appendTaskLog(ctx, repositoryID, task.ID, "info",
		fmt.Sprintf("task queued on remote node %s", node.Name))
	return toTaskView(task), nil
}

// GetStorageNodeForWorker 供节点接入端点校验 token。
func (s *Service) GetStorageNodeForWorker(ctx context.Context, nodeID uint64) (*model.RepositoryStorageNode, error) {
	node, err := dao.NewStorageNodeRepository().Get(ctx, nodeID)
	if err != nil {
		return nil, err
	}
	if node.Kind != "remote" {
		return nil, apperrors.NotFound("remote storage node not found")
	}
	return node, nil
}

// BuildFileManifest 生成仓库目录的文件清单，供远程节点按清单拉取。
func (s *Service) BuildFileManifest(repositoryID uint64) ([]NodeFileSpec, error) {
	root := s.store.RepoRoot(repositoryID)
	var files []NodeFileSpec
	err := filepath.Walk(root, func(path string, info os.FileInfo, walkErr error) error {
		if walkErr != nil {
			return walkErr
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
		hash := sha256.New()
		_, copyErr := io.Copy(hash, file)
		_ = file.Close()
		if copyErr != nil {
			return copyErr
		}
		files = append(files, NodeFileSpec{
			Path: filepath.ToSlash(rel), Size: info.Size(),
			SHA256: hex.EncodeToString(hash.Sum(nil)),
		})
		return nil
	})
	return files, err
}

// RepositoryFilePathForNode 返回仓库目录内某个文件的绝对路径，并校验节点/项目归属。
func (s *Service) RepositoryFilePathForNode(ctx context.Context, nodeID, repositoryID uint64, rel string) (
	string, error,
) {
	node, err := s.GetStorageNodeForWorker(ctx, nodeID)
	if err != nil {
		return "", err
	}
	repo, err := s.load(ctx, repositoryID)
	if err != nil {
		return "", err
	}
	if node.ProjectID != repo.ProjectID {
		return "", apperrors.Forbidden("node does not belong to the repository project")
	}
	clean := filepath.Clean(filepath.FromSlash(strings.TrimPrefix(rel, "/")))
	if clean == "." || strings.HasPrefix(clean, "..") || filepath.IsAbs(clean) {
		return "", apperrors.BadRequest("invalid file path")
	}
	root := s.store.RepoRoot(repositoryID)
	target := filepath.Join(root, clean)
	if !strings.HasPrefix(target, filepath.Clean(root)+string(os.PathSeparator)) {
		return "", apperrors.BadRequest("invalid file path")
	}
	info, err := os.Stat(target)
	if err != nil || !info.Mode().IsRegular() {
		return "", apperrors.NotFound("file not found")
	}
	return target, nil
}

// EnrollmentResult 是节点自动注册返回的一次性凭据。
type EnrollmentResult struct {
	NodeID    uint64 `json:"node_id"`
	NodeToken string `json:"node_token"`
	Name      string `json:"name"`
	ProjectID uint64 `json:"project_id"`
}

// ExchangeEnrollment 用一次性注册令牌换取节点 token。
func (s *Service) ExchangeEnrollment(ctx context.Context, token, version string) (*EnrollmentResult, error) {
	token = strings.TrimSpace(token)
	if token == "" {
		return nil, apperrors.Unauthorized("enrollment token required")
	}
	hash := encoding.Sha256Hex([]byte(token))
	row, err := dao.NewEnrollmentRepository().GetByHash(ctx, hash)
	if err != nil || row.UsedAt != nil || time.Now().UTC().After(row.ExpiresAt) {
		return nil, apperrors.Unauthorized("invalid or expired enrollment token")
	}
	consumed, err := dao.NewEnrollmentRepository().Consume(ctx, row.ID, time.Now().UTC())
	if err != nil || !consumed {
		return nil, apperrors.Unauthorized("enrollment token already used")
	}
	node, err := dao.NewStorageNodeRepository().Get(ctx, row.NodeID)
	if err != nil || node.Kind != "remote" {
		return nil, apperrors.NotFound("remote storage node not found")
	}
	_ = dao.NewStorageNodeRepository().Update(ctx, node.ID, map[string]any{
		"worker_version": version, "status": "online", "message": "worker enrolled",
	})
	return &EnrollmentResult{NodeID: node.ID, NodeToken: node.Secret, Name: node.Name,
		ProjectID: node.ProjectID}, nil
}

// ClaimNodeTasks 由远程节点 worker 拉取任务。
func (s *Service) ClaimNodeTasks(ctx context.Context, nodeID uint64, limit int) ([]*NodeTaskView, error) {
	node, err := dao.NewStorageNodeRepository().Get(ctx, nodeID)
	if err != nil || node.Kind != "remote" {
		return nil, apperrors.NotFound("remote storage node not found")
	}
	rows, err := s.nodeTasks.Claim(ctx, nodeID, limit, nodeTaskLease)
	if err != nil {
		return nil, wrapDBError(err)
	}
	out := make([]*NodeTaskView, 0, len(rows))
	for _, row := range rows {
		out = append(out, &NodeTaskView{ID: row.ID, TaskID: row.TaskID, Type: row.Type,
			Payload: json.RawMessage(row.PayloadJSON), Progress: row.Progress})
	}
	return out, nil
}

// HeartbeatNodeTask 刷新任务租约/进度。
func (s *Service) HeartbeatNodeTask(ctx context.Context, nodeID, taskID uint64, progress int) error {
	if err := s.nodeTasks.Heartbeat(ctx, nodeID, taskID, progress, nodeTaskLease); err != nil {
		return wrapDBError(err)
	}
	return nil
}

// CommitNodeTask 由 worker 回传结果；控制面负责把结果落库。
func (s *Service) CommitNodeTask(ctx context.Context, nodeID, taskID uint64, status, message, resultJSON string) (
	*TaskView, error,
) {
	status = strings.ToLower(strings.TrimSpace(status))
	if status != model.NodeTaskSuccess && status != model.NodeTaskFailed &&
		status != model.NodeTaskCanceled {
		return nil, apperrors.BadRequest("status must be success, failed or canceled")
	}
	row, err := s.nodeTasks.Finish(ctx, nodeID, taskID, status, message, resultJSON)
	if err != nil {
		return nil, wrapDBError(err)
	}
	repoTask, err := s.tasks.GetByID(ctx, row.TaskID)
	if err != nil {
		return nil, wrapDBError(err)
	}
	if repoTask.Status == model.TaskStatusCanceled {
		// 用户已取消（或与本次上报并发取消）：不以 worker 结果覆盖取消态，
		// 节点任务也收敛为 canceled，保持父子状态一致。
		_ = s.nodeTasks.MarkCanceled(ctx, nodeID, taskID, "canceled by user")
		return toTaskView(repoTask), nil
	}
	repoTask.Status = status
	if status != model.NodeTaskSuccess {
		repoTask.Failed = 1
	} else {
		repoTask.Succeeded = 1
	}
	now := time.Now().UTC()
	repoTask.FinishedAt = &now
	if repoTask.Status == model.TaskStatusCanceled {
		repoTask.Status = model.TaskStatusCanceled
	}
	if status == model.NodeTaskSuccess {
		if err := s.applyNodeTaskResult(ctx, row, repoTask, resultJSON); err != nil {
			repoTask.Status = model.TaskStatusFailed
			repoTask.Failed, repoTask.Succeeded = 1, 0
			repoTask.Summary = err.Error()
			finished, ferr := s.tasks.FinishIfActive(ctx, repoTask.ID, map[string]any{
				"status": repoTask.Status, "summary": repoTask.Summary, "failed": 1,
				"finished_at": repoTask.FinishedAt,
			})
			if ferr != nil {
				return nil, wrapDBError(ferr)
			}
			_ = s.nodeTasks.MarkFailedAfterApply(ctx, nodeID, taskID, err.Error(), resultJSON)
			if !finished {
				current, gerr := s.tasks.GetByID(ctx, repoTask.ID)
				if gerr != nil {
					return nil, wrapDBError(gerr)
				}
				return toTaskView(current), nil
			}
			s.appendTaskLog(ctx, repoTask.RepositoryID, repoTask.ID, "error", err.Error())
			return toTaskView(repoTask), nil
		}
	}
	if repoTask.Summary == "" {
		repoTask.Summary = message
	}
	applied, err := s.tasks.FinishIfActive(ctx, repoTask.ID, map[string]any{
		"status": repoTask.Status, "summary": repoTask.Summary,
		"succeeded": repoTask.Succeeded, "failed": repoTask.Failed,
		"finished_at": repoTask.FinishedAt,
	})
	if err != nil {
		return nil, wrapDBError(err)
	}
	if !applied {
		// 完成上报与用户取消并发：父任务已被取消则保持取消态，节点任务一并收敛。
		current, gerr := s.tasks.GetByID(ctx, repoTask.ID)
		if gerr != nil {
			return nil, wrapDBError(gerr)
		}
		if current.Status == model.TaskStatusCanceled {
			_ = s.nodeTasks.MarkCanceled(ctx, nodeID, taskID, "canceled by user")
		}
		return toTaskView(current), nil
	}
	level := "info"
	if repoTask.Status != model.TaskStatusSuccess {
		level = "error"
	}
	s.appendTaskLog(ctx, repoTask.RepositoryID, repoTask.ID, level, repoTask.Summary)
	return toTaskView(repoTask), nil
}

func (s *Service) applyNodeTaskResult(ctx context.Context, row *model.RepositoryNodeTask,
	repoTask *model.RepositoryTask, resultJSON string,
) error {
	var result NodeTaskResult
	if strings.TrimSpace(resultJSON) != "" {
		if err := json.Unmarshal([]byte(resultJSON), &result); err != nil {
			return fmt.Errorf("invalid result JSON: %w", err)
		}
	}
	switch row.Type {
	case model.TaskTypeRepositorySync:
		for _, pkg := range result.Packages {
			pkg.ID = 0
			pkg.RepositoryID = row.RepositoryID
			pkg.Origin = "sync"
		}
		if err := s.pkgs.Replace(ctx, row.RepositoryID, result.Packages); err != nil {
			return err
		}
		repoTask.Summary = fmt.Sprintf("%d packages synced by remote node", len(result.Packages))
	case model.TaskTypeRepositoryPublish:
		now := time.Now().UTC()
		if result.Revision == "" {
			return fmt.Errorf("worker returned empty revision")
		}
		if err := s.revisions.Create(ctx, &model.RepositoryRevision{
			RepositoryID: row.RepositoryID, RevisionKey: result.Revision,
			Status: model.RevisionStatusPublished, PackageCount: result.PackageCount,
			Signed: result.Signed, SigningKeyID: result.SigningKeyID,
			SigningKeyName: result.SigningKeyName, CreatedAt: now,
		}); err != nil {
			return err
		}
		s.autoGCRevisions(ctx, row.RepositoryID)
		if result.SigningKeyID != "" {
			now := time.Now().UTC()
			_ = dao.NewStorageNodeRepository().Update(ctx, row.NodeID, map[string]any{
				"signing_key_id": result.SigningKeyID, "signing_key_name": result.SigningKeyName,
				"signing_observed_at": now,
			})
		}
		repoTask.Summary = fmt.Sprintf("published %d packages on remote node (%s)",
			result.PackageCount, result.Revision)
	case model.TaskTypeRepositoryDistribute:
		var payload NodeTaskPayload
		_ = json.Unmarshal([]byte(row.PayloadJSON), &payload)
		if payload.Revision != "" {
			revision, err := s.revisions.GetByKey(ctx, row.RepositoryID, payload.Revision)
			if err == nil {
				now := time.Now().UTC()
				_ = dao.NewStorageDistributionRepository().Upsert(ctx, &model.RepositoryStorageDistribution{
					RepositoryID: row.RepositoryID, NodeID: row.NodeID, RevisionID: revision.ID,
					Status: model.DistributionApplied, Message: "distributed by remote node",
					CreatedAt: now, UpdatedAt: now,
				})
			}
		}
		repoTask.Summary = "distributed latest revision to remote node"
	case model.TaskTypeRepositoryMigrate:
		repoTask.Summary = fmt.Sprintf("migrated %d files to remote node", result.Count)
	}
	return nil
}

// ListNodeTasks 返回仓库的远程节点任务（控制台展示）。
func (s *Service) ListNodeTasks(ctx context.Context, operator *model.User, repositoryID uint64, limit int) (
	[]*model.RepositoryNodeTask, error,
) {
	repo, err := s.load(ctx, repositoryID)
	if err != nil {
		return nil, err
	}
	if _, err := s.projects.Get(ctx, operator, repo.ProjectID); err != nil {
		return nil, err
	}
	rows, err := s.nodeTasks.ListByRepository(ctx, repositoryID, limit)
	if err != nil {
		return nil, wrapDBError(err)
	}
	return rows, nil
}

// HeartbeatNode 更新远程节点心跳。
func (s *Service) HeartbeatNode(ctx context.Context, nodeID uint64, version string) error {
	now := time.Now().UTC()
	return dao.NewStorageNodeRepository().Update(ctx, nodeID, map[string]any{
		"status": "online", "message": "worker heartbeat", "last_heartbeat_at": now,
		"worker_version": version,
	})
}

// RunNodeTaskReaper 周期把租约过期的任务放回队列。
func (s *Service) RunNodeTaskReaper(ctx context.Context, logger interface {
	Info(msg string, args ...any)
	Warn(msg string, args ...any)
}) {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			count, err := s.nodeTasks.RequeueExpired(ctx)
			if err != nil {
				logger.Warn("repository node task requeue failed", "error", err.Error())
			} else if count > 0 {
				logger.Info("repository node tasks requeued", "count", count)
			}
			if offline, err := dao.NewStorageNodeRepository().MarkStaleOffline(ctx,
				time.Now().UTC().Add(-5*time.Minute)); err != nil {
				logger.Warn("repository node offline sweep failed", "error", err.Error())
			} else if offline > 0 {
				logger.Info("repository nodes marked offline", "count", offline)
			}
		}
	}
}
