package repository

import (
	"sync"

	apperrors "github.com/tuxbuddy/manage-service/internal/pkg/errors"
)

// repoLocks 为每个仓库提供进程内互斥，避免同一仓库并发 sync/publish/migrate
// 互相覆盖 current 或产生重复 revision。
//
// 旧控制面用 repository_mutation_locks 表做跨进程锁；manage-service 默认
// 单实例部署，这里先用进程内锁。多副本部署时仍需要数据库锁/分布式锁。
type repoLockEntry struct {
	mu   sync.Mutex
	refs int
}

var repoLocks = struct {
	sync.Mutex
	entries map[uint64]*repoLockEntry
}{entries: map[uint64]*repoLockEntry{}}

// tryRepoLock 尝试获取仓库锁；已被占用时返回 Conflict。
func tryRepoLock(repositoryID uint64) (func(), error) {
	repoLocks.Lock()
	entry := repoLocks.entries[repositoryID]
	if entry == nil {
		entry = &repoLockEntry{}
		repoLocks.entries[repositoryID] = entry
	}
	entry.refs++
	repoLocks.Unlock()

	if !entry.mu.TryLock() {
		releaseRepoRef(repositoryID, entry)
		return nil, apperrors.Conflict("another repository task is running")
	}
	return func() {
		entry.mu.Unlock()
		releaseRepoRef(repositoryID, entry)
	}, nil
}

func releaseRepoRef(repositoryID uint64, entry *repoLockEntry) {
	repoLocks.Lock()
	entry.refs--
	if entry.refs <= 0 {
		delete(repoLocks.entries, repositoryID)
	}
	repoLocks.Unlock()
}
