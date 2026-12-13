package repository

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/oekit/concurrency/async"
	"github.com/oekit/concurrency/syncx"

	"github.com/tuxbuddy/manage-service/internal/conf"
	apperrors "github.com/tuxbuddy/manage-service/internal/pkg/errors"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
)

// 仓库控制面互斥（sync / publish / migrate）实现选择：
//   - database（缺省）：repository_control_leases 表的数据库租约 + fencing token，
//     多副本部署下同一仓库只有一个副本能执行，租约过期可被接管；
//   - standalone：进程内 KeyedMutex，单副本部署省一次 DB 写，行为与旧版一致。
//
// 两者对外的冲突语义一致：占用中 → Conflict（HTTP 409）。
const (
	lockModeDatabase   = "database"
	lockModeStandalone = "standalone"
	// repoLeaseTTL 租约有效期；后台续约周期取其 1/3，长耗时 sync 不会因到期被误接管。
	repoLeaseTTL     = 5 * time.Minute
	repoLeaseRefresh = repoLeaseTTL / 3
)

// repoLocks 进程内互斥（standalone 模式专用）；多副本部署时数据库租约才有效，
// 这里保留为单副本优化路径（旧 tryRepoLock 语义：命中即拒、release 幂等）。
var repoLocks = syncx.NewKeyedMutex[uint64]()

// RepoLease 是一次成功获取的仓库租约。FencingToken 必须随任务行 / revision 落库：
// 旧持有者租约过期被接管后，其迟到写入凭 token 失配被拒绝——这才是完整的 fencing。
type RepoLease struct {
	repo         *dao.RepositoryControlLeaseRepository // nil = standalone 进程内实现
	RepositoryID uint64
	Holder       string
	FencingToken uint64
	lost         atomic.Bool
	stopOnce     sync.Once
	stopRefresh  chan struct{}
	procOnce     sync.Once
	procRelease  func()
}

// Release 释放租约：停止后台续约并条件删除（token 不匹配则拒绝，幂等安全）。
func (l *RepoLease) Release() {
	if l == nil {
		return
	}
	if l.stopRefresh != nil {
		l.stopOnce.Do(func() { close(l.stopRefresh) })
	}
	if l.procRelease != nil {
		l.procOnce.Do(func() { l.procRelease() })
	}
	if l.repo != nil && l.FencingToken > 0 {
		_, _ = l.repo.Release(context.Background(), l.RepositoryID, l.Holder, l.FencingToken)
	}
}

// Validate 续约并校验租约仍归本持有者。长耗时任务的提交点（包索引整体替换 /
// revision 落库 / 迁移收尾）必须先调用：租约被接管后返回 Conflict，
// 旧持有者的写入就此被拒绝。
func (l *RepoLease) Validate(ctx context.Context) error {
	if l == nil || l.repo == nil {
		return nil // standalone 进程内互斥不存在被接管问题
	}
	if l.lost.Load() {
		return errLeaseLost()
	}
	ok, err := l.repo.Heartbeat(ctx, l.RepositoryID, l.Holder, l.FencingToken, repoLeaseTTL)
	if err != nil {
		return wrapDBError(err)
	}
	if !ok {
		l.lost.Store(true)
		return errLeaseLost()
	}
	return nil
}

func errLeaseLost() error {
	return apperrors.Conflict("repository lease lost: another holder has taken over this task")
}

// lockRepo 获取仓库控制面租约；占用中返回 Conflict（对外行为与旧 tryRepoLock 一致）。
func lockRepo(ctx context.Context, repositoryID uint64) (*RepoLease, error) {
	if lockMode() == lockModeStandalone {
		release, ok := repoLocks.Acquire(repositoryID)
		if !ok {
			return nil, apperrors.Conflict("another repository task is running")
		}
		return &RepoLease{RepositoryID: repositoryID, Holder: instanceHolder(),
			procRelease: release}, nil
	}
	return acquireRepoLease(ctx, repositoryID)
}

// acquireRepoLease 获取数据库租约并启动后台续约。
func acquireRepoLease(ctx context.Context, repositoryID uint64) (*RepoLease, error) {
	leaseRepo := dao.NewRepositoryControlLeaseRepository()
	holder := instanceHolder()
	row, err := leaseRepo.Acquire(ctx, repositoryID, holder, repoLeaseTTL)
	if err != nil {
		if errors.Is(err, dao.ErrLeaseHeld) {
			return nil, apperrors.Conflict("another repository task is running")
		}
		return nil, wrapDBError(err)
	}
	lease := &RepoLease{repo: leaseRepo, RepositoryID: repositoryID, Holder: holder,
		FencingToken: row.FencingToken, stopRefresh: make(chan struct{})}
	// 后台续约：续约失败（被接管/清理）只置 lost 标记，由提交点的 Validate 拒绝写入。
	async.GoSafeLabeled("repo-lease-refresh", func() {
		ticker := time.NewTicker(repoLeaseRefresh)
		defer ticker.Stop()
		for {
			select {
			case <-lease.stopRefresh:
				return
			case <-ticker.C:
				ok, hbErr := leaseRepo.Heartbeat(context.Background(), repositoryID, holder,
					lease.FencingToken, repoLeaseTTL)
				if hbErr != nil || !ok {
					lease.lost.Store(true)
					return
				}
			}
		}
	})
	return lease, nil
}

// lockMode 读取 REPOSITORY_LOCK_MODE（yaml repository.lock_mode）；
// 缺省 database（多副本安全），standalone 供单副本部署显式回退。
func lockMode() string {
	if conf.GlobalConfig == nil {
		return lockModeDatabase
	}
	switch strings.ToLower(strings.TrimSpace(conf.GlobalConfig.Repository.LockMode)) {
	case lockModeStandalone:
		return lockModeStandalone
	default:
		return lockModeDatabase
	}
}

// instanceHolder 进程实例标识（hostname-pid-随机后缀）：租约表 holder 列，
// 多副本下区分持有者；进程生命周期内稳定。
var (
	holderOnce  sync.Once
	holderValue string
)

func instanceHolder() string {
	holderOnce.Do(func() {
		host, _ := os.Hostname()
		suffix := make([]byte, 4)
		if _, err := rand.Read(suffix); err != nil {
			suffix = []byte{0, 0, 0, 0}
		}
		holderValue = truncate(fmt.Sprintf("%s-%d-%s", host, os.Getpid(),
			hex.EncodeToString(suffix)), 128)
	})
	return holderValue
}

// RunLeaseReaper 周期清理过期租约（持有者 kill -9 后的残留行），随 ctx 退出。
func (s *Service) RunLeaseReaper(ctx context.Context, logger interface {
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
			count, err := dao.NewRepositoryControlLeaseRepository().DeleteExpired(ctx, time.Now().UTC())
			if err != nil {
				logger.Warn("repository control lease reaper failed", "error", err.Error())
			} else if count > 0 {
				logger.Info("expired repository control leases removed", "count", count)
			}
		}
	}
}
