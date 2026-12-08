package repository

import (
	"github.com/oekit/concurrency/syncx"

	apperrors "github.com/tuxbuddy/manage-service/internal/pkg/errors"
)

// repoLocks 为每个仓库提供进程内互斥，避免同一仓库并发 sync/publish/migrate
// 互相覆盖 current 或产生重复 revision。
//
// 旧控制面用 repository_mutation_locks 表做跨进程锁；manage-service 默认
// 单实例部署，这里先用进程内锁。多副本部署时仍需要数据库锁/分布式锁。
// 互斥原语收编为 concurrency/syncx.KeyedMutex（命中即拒、release 幂等）。
var repoLocks = syncx.NewKeyedMutex[uint64]()

// tryRepoLock 尝试获取仓库锁；已被占用时返回 Conflict。
func tryRepoLock(repositoryID uint64) (func(), error) {
	release, ok := repoLocks.Acquire(repositoryID)
	if !ok {
		return nil, apperrors.Conflict("another repository task is running")
	}
	return release, nil
}
