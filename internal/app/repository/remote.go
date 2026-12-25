package repository

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"github.com/oekit/concurrency/breaker"
	apperrors "github.com/tuxbuddy/manage-service/internal/pkg/errors"
	"github.com/tuxbuddy/manage-service/internal/pkg/upstream"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
	"net/http"
	"strings"
	"time"
)

// remote.go — 远端节点 sync/publish：任务编排与熔断出站调用。

func (s *Service) SyncRemote(ctx context.Context, operator *model.User, repositoryID, nodeID uint64) (*TaskView, error) {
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
		lease.FencingToken, NodeTaskPayload{Spec: spec})
}

// PublishRemote 让远程节点生成 repodata/Release；控制面记录 revision。
func (s *Service) PublishRemote(ctx context.Context, operator *model.User, repositoryID, nodeID uint64) (*TaskView, error) {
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
	return s.EnqueueNodeTask(ctx, operator, repositoryID, nodeID, "publish", lease.FencingToken,
		NodeTaskPayload{
			Spec: spec, Name: repo.Name, Description: repo.Description, Packages: pkgs,
		})
}

// repositoryNodeBreaker 熔断对远程 repository-node 的调用：节点掉线时快速
// 失败（入队/心跳/文件拉取不再逐个等满超时），冷却期满后半开探测恢复。
// 4xx（令牌失效/权限/不存在）属配置错误，不算上游可用性失败。
var repositoryNodeBreaker = breaker.NewBreaker("repository-node",
	breaker.WithCooldown(30*time.Second),
	breaker.WithProbeTimeout(10*time.Second))

// callRepositoryNode 熔断封套单源 internal/pkg/upstream.Call
// （骨架此前与 clickhouse 逐字同构：typed 状态错误 → 4xx 可接受 → 熔断文案）。
func (s *Service) callRepositoryNode(ctx context.Context, node *model.RepositoryStorageNode,
	path string, body []byte,
) ([]byte, error) {
	if strings.TrimSpace(node.BaseURL) == "" || strings.TrimSpace(node.Secret) == "" {
		return nil, errors.New("remote node has no base_url/token")
	}
	client, clientErr := repositoryNodeClient()
	if clientErr != nil {
		return nil, clientErr
	}
	raw, err := upstream.Call(ctx, repositoryNodeBreaker, client, 32<<20,
		"node", func() (*http.Request, error) {
			req, err := http.NewRequestWithContext(ctx, http.MethodPost,
				strings.TrimRight(node.BaseURL, "/")+path, bytes.NewReader(body))
			if err != nil {
				return nil, err
			}
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("X-Repository-Node-Token", node.Secret)
			return req, nil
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
	// 异步入口都来自用户手动点按（接口/页面），所以触发来源记为 manual。
	task := &model.RepositoryTask{RepositoryID: repo.ID, Type: "repository_" + kind,
		Status: model.TaskStatusFailed, Total: 1, Failed: 1, Summary: cause.Error(),
		CreatedAt: now, StartedAt: &now, FinishedAt: &now, TriggerSource: model.TaskTriggerManual}
	if err := s.tasks.Create(ctx, task); err != nil {
		return nil, wrapDBError(err)
	}
	s.appendTaskLog(ctx, repo.ID, task.ID, "error", cause.Error())
	return toTaskView(task), nil
}

// TriggerSyncAsync 后台执行同步；立即返回，任务列表可轮询。
// 执行经本地执行池（issue #11）：仓库域独立限流，池满显式 429——本仓库
// 仍由 API 进程执行（本地存储模式）；远程存储节点的同步走 SyncRemote 的
// repository_node_tasks 队列，由 repository-node worker 进程执行。
func (s *Service) TriggerSyncAsync(ctx context.Context, operator *model.User, repositoryID uint64) error {
	repo, err := s.load(ctx, repositoryID)
	if err != nil {
		return err
	}
	if err := s.requireProjectAdmin(ctx, operator, repo.ProjectID); err != nil {
		return err
	}
	if err := s.exec.Submit("repo-sync-async", func() {
		if _, err := s.TriggerSync(context.Background(), operator, repositoryID); err != nil {
			_, _ = s.failedRemoteTask(context.Background(), &model.Repository{ID: repositoryID}, "sync", err)
		}
	}); err != nil {
		if errors.Is(err, ErrExecutorBusy) {
			return apperrors.TooManyRequests(
				"repository sync executor is busy; wait for running syncs to finish")
		}
		return err
	}
	return nil
}

// PublishAsync 后台执行发布；立即返回（限流语义同 TriggerSyncAsync）。
func (s *Service) PublishAsync(ctx context.Context, operator *model.User, repositoryID uint64) error {
	repo, err := s.load(ctx, repositoryID)
	if err != nil {
		return err
	}
	if err := s.requireProjectAdmin(ctx, operator, repo.ProjectID); err != nil {
		return err
	}
	if err := s.exec.Submit("repo-publish-async", func() {
		if _, err := s.Publish(context.Background(), operator, repositoryID); err != nil {
			_, _ = s.failedRemoteTask(context.Background(), &model.Repository{ID: repositoryID}, "publish", err)
		}
	}); err != nil {
		if errors.Is(err, ErrExecutorBusy) {
			return apperrors.TooManyRequests(
				"repository publish executor is busy; wait for running publishes to finish")
		}
		return err
	}
	return nil
}
