// executor_test.go 本地执行池测试 + worker 队列并发回归（issue #11 验收：
// 仓库域独立限流；远程 sync 的并发回归）。
package repository

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"

	"github.com/tuxbuddy/manage-service/internal/conf"
	apperrors "github.com/tuxbuddy/manage-service/internal/pkg/errors"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// TestLocalExecutorBounded 执行池有界：占满后新任务显式拒绝（429 语义），
// 任务完成后归还配额。
func TestLocalExecutorBounded(t *testing.T) {
	exec := NewLocalExecutor(2)
	release := make(chan struct{})
	started := make(chan struct{}, 4)
	job := func() {
		started <- struct{}{}
		<-release
	}
	if err := exec.Submit("j1", job); err != nil {
		t.Fatalf("submit j1: %v", err)
	}
	if err := exec.Submit("j2", job); err != nil {
		t.Fatalf("submit j2: %v", err)
	}
	<-started
	<-started
	if !exec.Busy() {
		t.Fatal("executor should be busy with 2 running jobs")
	}
	if err := exec.Submit("j3", job); !errors.Is(err, ErrExecutorBusy) {
		t.Fatalf("submit j3 err = %v, want ErrExecutorBusy", err)
	}
	close(release)
	exec.Wait()
	if exec.Busy() {
		t.Fatal("executor should be idle after jobs finish")
	}
	if exec.Capacity() != 2 {
		t.Fatalf("capacity = %d, want 2", exec.Capacity())
	}
}

// TestLocalExecutorPanicIsolation 单任务 panic 不影响进程与后续任务
// （仓库域失败不拖垮控制面）。
func TestLocalExecutorPanicIsolation(t *testing.T) {
	exec := NewLocalExecutor(2)
	if err := exec.Submit("panic-job", func() { panic("boom") }); err != nil {
		t.Fatalf("submit panic job: %v", err)
	}
	completed := make(chan struct{})
	if err := exec.Submit("ok-job", func() { close(completed) }); err != nil {
		t.Fatalf("submit ok job: %v", err)
	}
	exec.Wait()
	select {
	case <-completed:
	default:
		t.Fatal("job after panic did not run")
	}
}

// TestTriggerSyncAsyncExecutorBusy 仓库域独立限流：执行池满时手动同步入口
// 显式 429，不再无界堆积 goroutine（验收：可独立限流、不拖垮控制面）。
func TestTriggerSyncAsyncExecutorBusy(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	repo, err := env.repoSvc.Create(ctx, env.alice, env.projectID, rpmInput())
	if err != nil {
		t.Fatalf("create repo: %v", err)
	}
	// 占满执行池。
	release := make(chan struct{})
	for i := 0; i < env.repoSvc.exec.Capacity(); i++ {
		if err := env.repoSvc.exec.Submit("blocker", func() { <-release }); err != nil {
			t.Fatalf("submit blocker: %v", err)
		}
	}
	err = env.repoSvc.TriggerSyncAsync(ctx, env.alice, repo.ID)
	assertBizCode(t, err, apperrors.CodeTooManyRequests)
	close(release)
	env.repoSvc.exec.Wait()

	// 池空闲后入口恢复可用（异步提交成功，任务进入 running）。
	if err := env.repoSvc.TriggerSyncAsync(ctx, env.alice, repo.ID); err != nil {
		t.Fatalf("submit after drain: %v", err)
	}
	env.repoSvc.exec.Wait()
}

// TestSyncRemoteConcurrentEnqueue worker 队列并发回归（验收第 4 条：远程
// sync 在 Worker 化后的并发回归测试）：N 个并发 SyncRemote 只允许一个入队
// 成功——控制面租约（fencing）与节点任务的 HasActive 去重双保险，其余
// 全部 409 冲突，不产生重复任务行。
func TestSyncRemoteConcurrentEnqueue(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	repo, err := env.repoSvc.Create(ctx, env.alice, env.projectID, rpmInput())
	if err != nil {
		t.Fatalf("create repo: %v", err)
	}
	if _, err := env.repoSvc.CreateSource(ctx, env.alice, repo.ID, "upstream",
		"https://example.com/repo"); err != nil {
		t.Fatal(err)
	}
	node, err := env.repoSvc.CreateStorageNode(ctx, env.alice, env.projectID,
		StorageNodeInput{Name: "node-conc", Kind: "remote",
			BaseURL: "http://127.0.0.1:19090"})
	if err != nil {
		t.Fatalf("create remote node: %v", err)
	}

	// 并发冲突语义用 standalone 互斥锁模式验证（进程内 try-acquire 确定性
	// 强；database 租约模式的冲突/接管语义已由 locks_test.go 覆盖，且内存
	// SQLite 驱动在写并发下直接报 table locked，无法表达干净冲突）。
	conf.GlobalConfig.Repository.LockMode = "standalone"
	const workers = 8
	var mu sync.Mutex
	successes, conflicts, others := 0, 0, []error{}
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			<-start
			_, err := env.repoSvc.SyncRemote(ctx, env.alice, repo.ID, node.ID)
			mu.Lock()
			defer mu.Unlock()
			switch {
			case err == nil:
				successes++
			case isConflict(err):
				conflicts++
			default:
				others = append(others, fmt.Errorf("worker %d: %w", n, err))
			}
		}(i)
	}
	close(start)
	wg.Wait()

	if len(others) > 0 {
		t.Fatalf("unexpected errors: %v", others)
	}
	if successes != 1 {
		t.Fatalf("successes = %d, want exactly 1", successes)
	}
	if successes+conflicts != workers {
		t.Fatalf("successes+conflicts = %d, want %d", successes+conflicts, workers)
	}
	// 队列里只有一条该类型的 pending 节点任务。
	claimed, err := env.repoSvc.ClaimNodeTasks(ctx, node.ID, 20)
	if err != nil {
		t.Fatalf("claim: %v", err)
	}
	if len(claimed) != 1 || claimed[0].Type != model.TaskTypeRepositorySync {
		t.Fatalf("claimed = %+v, want exactly 1 sync task", claimed)
	}
}

// isConflict 判断错误是否 409 语义（租约冲突 / 任务类型去重）。
func isConflict(err error) bool {
	var biz *apperrors.AppError
	if errors.As(err, &biz) {
		return biz.BizCode == apperrors.CodeConflict
	}
	return false
}
