// Package coord 提供周期入口（ticker）的多副本协调原语（issue #22）。
//
// 背景：全仓 15+ 个周期入口此前只有仓库控制面租约一处有协调，多副本
// 部署下「创建副作用」的 ticker（告警评估 / 定时同步 / 节点任务 requeue）
// 会重复执行。本包给出统一的领导门（LeaderGate）：
//
//   - 存储层 leader_leases（name 唯一 + fencing_token 接管代次），
//     CAS 语义与仓库控制面租约（RepositoryControlLease）一致；
//   - ShouldRun 每 tick 调用：持有中 → 续约；未持有 → 尝试接管；
//     非 leader 返回 false，本轮 ticker 跳过；
//   - coordination.enabled=false（缺省 true）时恒放行，回退单副本语义。
//
// 幂等清扫类 ticker（保留期删除 / 超时收割）显式声明 run-everywhere，
// 不走领导门——台账见 docs/MULTI_REPLICA.md。
package coord

import (
	"context"
	"fmt"
	"os"
	"sync"
	"time"

	"github.com/oekit/authx/uidgen"
	"github.com/oekit/logx"
	"github.com/oekit/pkg/timex"

	"github.com/tuxbuddy/manage-service/internal/conf"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
)

// JitterRatio 抖动幅度（±15%）：打散多副本同周期 ticker 的对齐点，
// 避免重启后所有副本同拍冲击数据库。全仓唯一抖动口径（normalize）。
const JitterRatio = 0.15

// Jitter 返回 d 的 ±JitterRatio 随机扰动值（下限 d*(1-ratio)，上限 d*(1+ratio)）。
func Jitter(d time.Duration) time.Duration {
	if d <= 0 {
		return d
	}
	base := time.Duration(float64(d) * (1 - JitterRatio))
	span := int64(float64(d) * 2 * JitterRatio)
	return timex.AddJitter(base, span)
}

// enabled 读取 coordination.enabled（缺省 true；conf 未装配时视为关闭，
// 保持单副本/测试环境的旧行为）。
func enabled() bool {
	if conf.GlobalConfig == nil {
		return false
	}
	return conf.GlobalConfig.Coordination.Enabled
}

// Option Gate 构造选项。
type Option func(*Gate)

// WithClock 注入时钟（测试用假时钟驱动过期与接管判定）。
func WithClock(now func() time.Time) Option {
	return func(g *Gate) { g.now = now }
}

// WithHolder 注入持有者标识（测试模拟多副本）。
func WithHolder(holder string) Option {
	return func(g *Gate) { g.holder = holder }
}

// Gate 领导门：同一 name 的多个实例（跨副本）竞争同一份领导租约。
// 零值不可用，必须 New 构造。
type Gate struct {
	name string
	ttl  time.Duration

	mu      sync.Mutex
	holder  string
	token   uint64
	holding bool

	now  func() time.Time
	repo *dao.LeaderLeaseRepository
}

// New 构造领导门。ttl 为租约时长：应显著大于 ticker 周期（建议 3×），
// 使 leader 崩溃后 failover 在一个周期量级内完成；每 tick ShouldRun 续约。
func New(name string, ttl time.Duration, opts ...Option) *Gate {
	g := &Gate{
		name:   name,
		ttl:    ttl,
		holder: newInstanceID(),
		now:    func() time.Time { return time.Now().UTC() },
		repo:   dao.NewLeaderLeaseRepository(),
	}
	for _, opt := range opts {
		opt(g)
	}
	return g
}

// Name 返回 ticker 标识。
func (g *Gate) Name() string { return g.name }

// ShouldRun 判断本副本本轮是否执行：是则同时完成 获取/续约。
//
// 语义：
//   - coordination 关闭 ⇒ 恒 true（单副本回退）；
//   - 持有中 ⇒ Heartbeat 续约，续约失败（被接管/清理）⇒ 丢领导权并尝试重新接管；
//   - 未持有 ⇒ Acquire（无行/过期才成功），他者持有 ⇒ false。
func (g *Gate) ShouldRun(ctx context.Context) (bool, error) {
	if !enabled() {
		return true, nil
	}
	g.mu.Lock()
	defer g.mu.Unlock()

	now := g.now()
	if g.holding {
		ok, err := g.repo.Heartbeat(ctx, g.name, g.holder, g.token, g.ttl, now)
		if err != nil {
			return false, err
		}
		if ok {
			return true, nil
		}
		// 续约失败：租约已被接管或清理，丢领导权后走接管路径。
		g.holding = false
		g.token = 0
	}
	row, acquired, err := g.repo.Acquire(ctx, g.name, g.holder, g.ttl, now)
	if err != nil {
		return false, err
	}
	if !acquired {
		return false, nil
	}
	g.holding = true
	g.token = row.FencingToken
	return true, nil
}

// Release 主动释放领导权（进程退出/测试用）；非持有者为 no-op。
func (g *Gate) Release(ctx context.Context) error {
	if !enabled() {
		return nil
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.holding {
		return nil
	}
	_, err := g.repo.Release(ctx, g.name, g.holder, g.token)
	g.holding = false
	g.token = 0
	return err
}

// IsLeader 返回本进程内最近一次 ShouldRun 的持有状态（诊断用，不访问 DB）。
func (g *Gate) IsLeader() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.holding
}

// LeaderTTL 由 ticker 周期推导租约时长（3×周期）：续约周期 = TTL/3 =
// ticker 周期，leader 崩溃后 failover ≤ TTL + retry ≈ 4×周期。
func LeaderTTL(interval time.Duration) time.Duration {
	if interval <= 0 {
		return time.Minute
	}
	return 3 * interval
}

// Supervise 以领导门守护一个长跑周期函数（issue #22 的标准装配形态）：
//   - 获得领导权才启动 run（传入可取消 ctx，Run* 循环随它退出）；
//   - 持有期间按 TTL/3 续约；续约失败（被接管/过期易主）⇒ 取消 run 并退避重竞争；
//   - run panic 在内层 goroutine 收编（否则未恢复 panic 会杀死进程），
//     记录后退避重启动，不热循环；
//   - 随外层 ctx 优雅退出并释放租约（让位下一副本）。
//
// 非 leader 副本以 Jitter(retry) 退避轮询接管——retry 建议取该 ticker
// 自身周期，failover 上界 ≈ TTL + retry（LeaderTTL 下 ≈ 4×周期）。
func Supervise(ctx context.Context, g *Gate, retry time.Duration, run func(context.Context)) {
	defer func() { _ = g.Release(context.Background()) }()
	for ctx.Err() == nil {
		ok, err := g.ShouldRun(ctx)
		if err != nil {
			logx.Warn("leader gate acquire failed", "gate", g.Name(), "error", err.Error())
			ok = false
		}
		if !ok {
			select {
			case <-ctx.Done():
				return
			case <-time.After(Jitter(retry)):
			}
			continue
		}
		runLeaderSegment(ctx, g, retry, run)
	}
	// 外层 ctx 结束：defer 已释放租约。
}

// runLeaderSegment 一段「持有领导权」的执行：启动 run、周期续约，
// 失权或 run 结束后返回（由 Supervise 决定重竞争或退出）。
func runLeaderSegment(ctx context.Context, g *Gate, retry time.Duration, run func(context.Context)) {
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer func() {
			if r := recover(); r != nil {
				// 内层 goroutine 的 panic 必须收编：未恢复会直接杀死进程。
				logx.Error("gated run panicked", "gate", g.Name(), "panic", r)
			}
		}()
		run(runCtx)
	}()

	renew := time.NewTicker(g.ttl / 3)
	defer renew.Stop()
	for {
		select {
		case <-done:
			// run 自行退出（不应发生：Run* 循环只随 ctx 退出）或已 panic。
			return
		case <-renew.C:
			ok, err := g.ShouldRun(ctx)
			if err != nil || !ok {
				if err != nil {
					logx.Warn("leader renewal failed", "gate", g.Name(), "error", err.Error())
				} else {
					logx.Info("leadership lost, stopping gated run", "gate", g.Name())
				}
				cancel() // 失权：取消 run 的 ctx，让它退出
				<-done
				return
			}
		case <-ctx.Done():
			cancel()
			<-done
			return
		}
	}
}

var (
	instanceOnce sync.Once
	instanceID   string
)

// newInstanceID 进程实例标识（hostname-pid-随机后缀），与仓库租约的
// instanceHolder 同形态，保证多副本下持有者可区分。
func newInstanceID() string {
	instanceOnce.Do(func() {
		host, err := os.Hostname()
		if err != nil || host == "" {
			host = "unknown"
		}
		raw := fmt.Sprintf("%s-%d-%s", host, os.Getpid(), uidgen.RandomHex(4))
		if len(raw) > 128 {
			raw = raw[:128]
		}
		instanceID = raw
	})
	return instanceID
}
