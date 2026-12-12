package repository

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"
	"sync"
	"sync/atomic"
	"time"

	apperrors "github.com/tuxbuddy/manage-service/internal/pkg/errors"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// lease.go — 仓库级跨副本互斥租约 + Fencing Token（issue #1）。
//
// 取代旧进程内 syncx.KeyedMutex（locks.go，已删除）：单实例内互斥对
// SQLite / MySQL / PostgreSQL 都不成立时（多副本 / 滚动升级），租约把
// 互斥下沉到数据库——(resource_type, resource_id) 唯一约束 + 过期接管
// 条件更新保证同一仓库的 sync/publish/migrate 全局只有一个执行者。
//
// 正确性链条：
//  1. acquireRepoLease：原子获取，命中即拒（Conflict），拿到单调 fencing token；
//  2. 心跳续约：长任务每 renewInterval 续一次，进程被 kill -9 后租约在
//     leaseTTL 内自然过期，其他实例可接管（token +1）；
//  3. 关键写之前 repoLease.VerifyFencing：token 不再是当前值即拒绝，
//     旧持有者恢复后无法覆盖新持有者的结果；
//  4. Release 按 holder+token 条件删除，旧持有者无法误删新持有者的租约。

const (
	// leaseTTL 租约时长；心跳按 leaseTTL/3 周期续约，进程崩溃后最多
	// leaseTTL 即可被其他副本接管。测试可调小以加速过期场景。
	leaseTTL = 30 * time.Second
	// renewInterval 续约周期（leaseTTL/3，给失败重试留两次余量）。
	renewInterval = leaseTTL / 3
	// releaseTimeout 释放 / 续约用的独立超时，避免随请求 ctx 被取消。
	releaseTimeout = 5 * time.Second
)

// leaseHolderID 是本控制面实例的租约持有者标识：主机名-PID-随机后缀，
// 同机多实例也不冲突。包级初始化一次，进程生命周期内稳定。
var leaseHolderID = newLeaseHolderID()

func newLeaseHolderID() string {
	host, err := os.Hostname()
	if err != nil || host == "" {
		host = "unknown"
	}
	buf := make([]byte, 4)
	_, _ = rand.Read(buf)
	return fmt.Sprintf("%s-%d-%s", host, os.Getpid(), hex.EncodeToString(buf))
}

// acquireRepoLease 获取仓库租约；已被其他实例持有（未过期）时返回 Conflict。
// 获取成功后自动启动心跳续约 goroutine，Release 时停止。
func acquireRepoLease(ctx context.Context, repositoryID uint64) (*repoLease, error) {
	token, ok, err := dao.NewRepositoryLeaseRepository().Acquire(ctx,
		model.RepositoryLeaseResourceRepo, repositoryID, leaseHolderID, leaseTTL, time.Now().UTC())
	if err != nil {
		return nil, wrapDBError(err)
	}
	if !ok {
		return nil, apperrors.Conflict("another repository task is running")
	}
	l := &repoLease{
		resourceType: model.RepositoryLeaseResourceRepo,
		resourceID:   repositoryID,
		holder:       leaseHolderID,
		token:        token,
		stop:         make(chan struct{}),
	}
	l.startHeartbeat()
	return l, nil
}

// repoLease 是一次成功的租约获取：携带 fencing token 与续约生命周期。
type repoLease struct {
	resourceType string
	resourceID   uint64
	holder       string
	token        uint64

	stop     chan struct{}
	stopOnce sync.Once
	// lost 由心跳置位：续约失败说明租约可能已被接管；最终仍以
	// VerifyFencing 的数据库校验为准，这里只是快速失败信号。
	lost atomic.Bool
}

// startHeartbeat 周期续约长任务持有的租约。续约失败不立刻中断任务
// （网络抖动可重试），只置 lost 位；关键写前的 fencing 校验兜底。
func (l *repoLease) startHeartbeat() {
	go func() {
		ticker := time.NewTicker(renewInterval)
		defer ticker.Stop()
		for {
			select {
			case <-l.stop:
				return
			case <-ticker.C:
				ctx, cancel := context.WithTimeout(context.Background(), releaseTimeout)
				ok, err := dao.NewRepositoryLeaseRepository().Renew(ctx,
					l.resourceType, l.resourceID, l.holder, l.token, leaseTTL, time.Now().UTC())
				cancel()
				if err != nil || !ok {
					l.lost.Store(true)
				}
			}
		}
	}()
}

// VerifyFencing 是关键写前的强制校验：租约仍归本实例、token 未被推进、
// 未过期。任一不满足即拒绝写入，旧持有者不能覆盖新持有者的结果。
func (l *repoLease) VerifyFencing(ctx context.Context) error {
	if l.lost.Load() {
		return apperrors.Conflict("repository lease lost: renewal failed (another instance may have taken over)")
	}
	ok, err := dao.NewRepositoryLeaseRepository().VerifyFencing(ctx,
		l.resourceType, l.resourceID, l.holder, l.token, time.Now().UTC())
	if err != nil {
		return wrapDBError(err)
	}
	if !ok {
		return apperrors.Conflict("repository lease lost: fencing token is stale (another task took over)")
	}
	return nil
}

// Release 停止心跳并按 holder+token 条件删除租约；token 不匹配时数据库
// 层拒绝释放（新持有者的租约不会被旧持有者误删）。幂等。
func (l *repoLease) Release() {
	l.stopOnce.Do(func() { close(l.stop) })
	ctx, cancel := context.WithTimeout(context.Background(), releaseTimeout)
	defer cancel()
	_, _ = dao.NewRepositoryLeaseRepository().Release(ctx,
		l.resourceType, l.resourceID, l.holder, l.token)
}
