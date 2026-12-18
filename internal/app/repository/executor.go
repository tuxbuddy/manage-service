// executor.go 仓库域本地长任务执行池（issue #11：领域层 + 执行层拆分）。
//
// 执行拓扑（docs/REPOSITORY_DOMAIN.md 详述）：
//   - 远程存储节点的 sync/publish/distribute/migrate 经 repository_node_tasks
//     持久化队列由 repository-node worker 独立进程执行（token 鉴权 + 租约 +
//     心跳续租 + reaper 回队），不在 API 进程内；
//   - 本地存储的仓库（控制面本机磁盘模式）仍在 API 进程内执行，但此前直接
//     async.GoSafe 无界并发：大面积定时同步会同时拉起任意多个 goroutine 与
//     上游并发下载，与 API 请求争抢资源，仓库域的失败/慢任务直接拖垮控制面。
//
// LocalExecutor 给本地长任务一个**独立并发上限**（仓库域独立限流，不占 API
// 请求预算）与 **panic 隔离**（单任务崩溃不影响进程）；池满时显式拒绝
// （ErrExecutorBusy → REST 429），而不是无界堆积 goroutine。
package repository

import (
	"errors"
	"sync"
	"sync/atomic"

	"github.com/oekit/concurrency/async"
	"github.com/oekit/concurrency/syncx"

	"github.com/tuxbuddy/manage-service/internal/conf"
)

// ErrExecutorBusy 执行池满（调用方映射为 TooManyRequests）。
var ErrExecutorBusy = errors.New("repository local executor is busy; retry shortly")

// defaultLocalWorkers 本地执行池并发上限缺省值（conf.Repository.LocalWorkers
// 未配置时的兜底；与 DownloadWorkers 独立——前者限「同时在跑的长任务数」，
// 后者限单个 sync 内的并发下载）。
const defaultLocalWorkers = 2

// LocalExecutor 有界本地执行池。
type LocalExecutor struct {
	gate     *syncx.Gate
	capacity int
	inFlight atomic.Int32
	wg       sync.WaitGroup
}

// NewLocalExecutor 构造执行池；workers<=0 用缺省 2。
func NewLocalExecutor(workers int) *LocalExecutor {
	if workers <= 0 {
		workers = defaultLocalWorkers
	}
	return &LocalExecutor{gate: syncx.NewGate(workers), capacity: workers}
}

// Submit 提交一个长任务：非阻塞占位，池满返回 ErrExecutorBusy。
// fn 在独立 goroutine 中运行，panic 被恢复并记日志（进程不受影响）。
// fn 自带 ctx 生命周期管理（仓库任务不受请求 ctx 取消影响，与旧行为一致）。
func (e *LocalExecutor) Submit(label string, fn func()) error {
	release, ok := e.gate.TryAcquire()
	if !ok {
		return ErrExecutorBusy
	}
	e.inFlight.Add(1)
	e.wg.Add(1)
	async.GoSafeLabeled("repository.local.executor."+label, func() {
		defer e.wg.Done()
		defer e.inFlight.Add(-1)
		defer release()
		fn()
	})
	return nil
}

// Busy 报告池是否已满（监控/测试用）。
func (e *LocalExecutor) Busy() bool {
	return int(e.inFlight.Load()) >= e.capacity
}

// Capacity 执行池并发上限。
func (e *LocalExecutor) Capacity() int {
	return e.capacity
}

// Wait 等待全部在途任务完成（测试用；进程运行期不调用）。
func (e *LocalExecutor) Wait() {
	e.wg.Wait()
}

// localWorkersFromConf 读取本地执行池配置（测试注入 conf 前构造也安全）。
func localWorkersFromConf() int {
	if conf.GlobalConfig != nil && conf.GlobalConfig.Repository.LocalWorkers > 0 {
		return conf.GlobalConfig.Repository.LocalWorkers
	}
	return defaultLocalWorkers
}
