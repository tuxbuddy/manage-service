// lockout.go 登录防爆破分层节流（issue #71）。
//
// 旧实现（ratelimit.Lockout）是「阈值即硬锁」：锁定在密码验证之前拦截一切
// 尝试——连续 4 次输错就能把目标账号（如 admin）锁死 15 分钟，且正确密码
// 也进不去，属于低成本的账号锁定型 DoS；提示为英文、无 Retry-After。
//
// issue #71 改为分层策略：
//
//  1. 递增延迟：窗口内每次失败把下一次尝试推迟 1s/2s/4s…（封顶 30s）。
//     闸门期内任何尝试（含正确密码）先吃 429 + Retry-After——不进入密码
//     验证，爆破吞吐被压到「每闸门一次」；等待时长可见（Retry-After）且短。
//  2. 短时锁定：窗口内失败达阈值进入锁定回合，时长按回合数阶梯升级
//     60s → 5 分钟 → 15 分钟——15 分钟长档只留给 24 小时内反复触发的异常
//     账号。锁定回合**不拦截正确密码**：密码验证照常进行，正确即登录成功
//     并清零（账号锁定型 DoS 面消失），错误则返回 429 + 锁定剩余时间。
//  3. 成功登录清零失败计数、闸门与锁定，并按需审计「解锁」；进入新锁定
//     回合时审计「账号被锁」（判据 4，便于发现被针对的账号）。
//
// 只对**已存在**的用户名计失败（随机用户名不产生条目，防条目表被打爆——
// 与旧实现一致）。
package auth

import (
	"context"
	"sync"
	"time"

	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

const (
	// defaultLockoutThreshold 窗口内失败阈值（issue #71 由 5 提高到 10：
	// 4 次输错在密码管理器切换时很常见，不该触发锁定；且锁定前已有递增
	// 延迟逐次拖慢爆破）。
	defaultLockoutThreshold = 10
	// defaultLockoutWindow 失败计数滑动窗口。
	defaultLockoutWindow = 10 * time.Minute
	// defaultLockoutDuration 首次锁定时长（issue #71：旧缺省 15 分钟过重，
	// 首回合 60 秒）。
	defaultLockoutDuration = time.Minute
	// defaultDelayBase / defaultDelayCap 递增延迟基数与上限：第 n 次失败后
	// 下次尝试需等待 base<<（n-1），封顶 cap（1s/2s/4s/8s/16s/30s/30s…）。
	defaultDelayBase = time.Second
	defaultDelayCap  = 30 * time.Second
	// lockoutLevelMultiplier 第 2 回合锁定时长倍数：min(5×d, maxLockoutDuration)。
	lockoutLevelMultiplier = 5
	// maxLockoutDuration 锁定阶梯上限——「15 分钟只留给异常来源（屡犯账号）」。
	maxLockoutDuration = 15 * time.Minute
	// lockoutStrikeTTL 锁定回合记忆窗口：超过此时长没有新锁定则 strikes
	// 清零——正常用户的偶发失败不会一路累积到 15 分钟档。
	lockoutStrikeTTL = 24 * time.Hour
	// maxLockoutEntries 容量护栏：表满时丢弃新失败样本（fail-open——不因
	// 内部容量问题把合法用户拒绝在门外）。
	maxLockoutEntries = 10_000
	// lockoutSweepEvery 每 N 次 recordFailure 顺带清扫一次可回收条目。
	lockoutSweepEvery = 256
	// throttleDBOpTimeout 跨副本 DB 节流单次读/写预算：存储变慢时 fail-open，
	// 不把登录请求无限期挂起。
	throttleDBOpTimeout = 3 * time.Second
)

// lockoutEntry 单个用户名的节流状态（全部字段由 loginThrottle.mu 串行化）。
type lockoutEntry struct {
	fails       []time.Time // 窗口内失败样本（时间递增）
	nextAllowed time.Time   // 递增延迟闸门：此前不进入密码验证
	lockedUntil time.Time   // 当前锁定回合到期时刻（零值 = 未锁定）
	strikes     int         // 记忆窗口内进入锁定回合的次数（阶梯升级依据）
	lastStrike  time.Time   // 最近一次进入锁定回合的时刻
}

// lockoutOutcome 是一次失败的处置结果。
type lockoutOutcome struct {
	// locked 失败后处于锁定回合（调用方返回 429 + Retry-After）。
	locked bool
	// triggered 本次失败**新进入**一个锁定回合（含阶梯升级）——审计用；
	// 锁定回合内的重复失败不重复触发，避免审计行被刷屏。
	triggered bool
	// remain 锁定剩余时长（locked=true 时有效）。
	remain time.Duration
	// level 本回合锁定层级（1/2/3，对应 60s/5m/15m 档）。
	level int
}

// lockoutReset 是成功登录清零时被移除的状态（解锁审计判据）。
type lockoutReset struct {
	// locked 清零前处于锁定回合。
	locked bool
	// gated 清零前处于递增延迟闸门。
	gated bool
}

// loginThrottle 登录防爆破分层节流（进程内；多副本部署下各副本独立计数，
// 与会话存储同款的单副本语义——见 session.go 包头的多副本注意）。
type loginThrottle struct {
	mu      sync.Mutex
	entries map[string]*lockoutEntry
	// store 非空 = 跨副本 DB 共享模式（issue #111）：状态以 auth_login_throttle
	// 行为权威副本；nil = 进程内 map（单副本/测试形态，既有行为不变）。
	store     throttleStore
	threshold int
	window    time.Duration
	lockDur   time.Duration
	delayBase time.Duration
	delayCap  time.Duration
	// now 时钟注入（nil = time.Now）：测试用假时钟确定性推进闸门/锁定。
	now func() time.Time
	// ops recordFailure 计数，按节奏顺带清扫。
	ops int
}

// throttleStore 是跨副本模式的持久化面（DB 实现见 dao.AuthThrottleRepository）。
// Update 必须在事务内把「读当前行 → 修改 → 写回」串行化。
type throttleStore interface {
	Get(ctx context.Context, username string) (*authThrottleState, error)
	Update(ctx context.Context, username string, fn func(*authThrottleState) error) error
	Delete(ctx context.Context, username string) error
}

// authThrottleState 是一行节流状态的包内视图（字段与 DB 模型一一对应）。
type authThrottleState struct {
	Username    string
	WindowStart time.Time
	FailCount   int
	NextAllowed time.Time
	LockedUntil time.Time
	Strikes     int
	LastStrike  time.Time
}

// newLoginThrottle 构造分层节流；非法参数回落缺省（阈值至少 1、窗口与
// 首回合锁定时长必须为正）。store 非 nil 时启用跨副本 DB 共享模式。
func newLoginThrottle(threshold int, window, lockDuration time.Duration) *loginThrottle {
	if threshold < 1 {
		threshold = defaultLockoutThreshold
	}
	if window <= 0 {
		window = defaultLockoutWindow
	}
	if lockDuration <= 0 {
		lockDuration = defaultLockoutDuration
	}
	return &loginThrottle{
		entries:   make(map[string]*lockoutEntry),
		threshold: threshold,
		window:    window,
		lockDur:   lockDuration,
		delayBase: defaultDelayBase,
		delayCap:  defaultDelayCap,
		now:       time.Now,
	}
}

// clock 返回当前时钟（测试注入的假时钟）。
func (t *loginThrottle) clock() time.Time {
	if t.now == nil {
		return time.Now()
	}
	return t.now()
}

// gate 报告该用户名是否处于递增延迟闸门内；true 时调用方应直接返回
// 429 + Retry-After（不进入密码验证）。闸门是唯一在验证前拦截的层——
// 锁定回合不在此拦截，正确密码由此在锁定期内照常登录成功（issue #71 判据 2）。
func (t *loginThrottle) gate(key string) (time.Duration, bool) {
	if t.store != nil {
		return t.gateDB(key)
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	e, ok := t.entries[key]
	if !ok {
		return 0, false
	}
	now := t.clock()
	if remain := e.nextAllowed.Sub(now); remain > 0 {
		return remain, true
	}
	// 闸门已过：顺手回收已无任何生效状态的条目（读路径清理，防表膨胀）。
	if t.reclaimableLocked(e, now) {
		delete(t.entries, key)
	}
	return 0, false
}

// recordFailure 记一次密码错误：刷新递增延迟闸门；达阈值进入（或续在）
// 锁定回合。只对已存在的用户名调用（登录路径已确认用户存在）。
func (t *loginThrottle) recordFailure(key string) lockoutOutcome {
	if t.store != nil {
		return t.recordFailureDB(key)
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	now := t.clock()
	t.ops++
	if t.ops%lockoutSweepEvery == 0 {
		t.sweepLocked(now)
	}
	e := t.entries[key]
	if e == nil {
		if len(t.entries) >= maxLockoutEntries {
			// 容量护栏 fail-open：丢弃样本，不因内部容量问题放大成对合法
			// 用户的拒绝服务（与 oekit Lockout 同款约定）。
			return lockoutOutcome{}
		}
		e = &lockoutEntry{}
		t.entries[key] = e
	}
	// 滑动窗口修剪：只保留窗口内的样本（原地收缩，样本量 = 阈值量级）。
	cutoff := now.Add(-t.window)
	for len(e.fails) > 0 && !e.fails[0].After(cutoff) {
		e.fails = e.fails[1:]
	}
	e.fails = append(e.fails, now)

	n := len(e.fails)
	if n >= t.threshold || now.Before(e.lockedUntil) {
		outcome := lockoutOutcome{locked: true, remain: e.lockedUntil.Sub(now), level: e.strikes}
		if !now.Before(e.lockedUntil) {
			// 新锁定回合：记忆窗口内 strikes 累积 → 阶梯升级；超窗清零。
			if e.lastStrike.IsZero() || now.Sub(e.lastStrike) > lockoutStrikeTTL {
				e.strikes = 0
			}
			e.strikes++
			e.lastStrike = now
			e.lockedUntil = now.Add(t.lockDurationFor(e.strikes))
			outcome.triggered = true
			outcome.remain = e.lockedUntil.Sub(now)
			outcome.level = e.strikes
		}
		// 锁定回合内失败只入窗口记账（不延长、不升级，对齐 fail2ban
		// 「锁定期间新失败不延长锁定」），但闸门照常前移压低尝试频率。
		e.nextAllowed = now.Add(t.delayCap)
		return outcome
	}
	e.nextAllowed = now.Add(t.delay(n))
	return lockoutOutcome{}
}

// reset 成功登录清零：删除条目并报告此前是否处于锁定/闸门（解锁审计判据）。
func (t *loginThrottle) reset(key string) lockoutReset {
	if t.store != nil {
		return t.resetDB(key)
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	e, ok := t.entries[key]
	if !ok {
		return lockoutReset{}
	}
	now := t.clock()
	res := lockoutReset{
		locked: now.Before(e.lockedUntil),
		gated:  now.Before(e.nextAllowed),
	}
	delete(t.entries, key)
	return res
}

// lockDurationFor 锁定阶梯：第 1 回合 d，第 2 回合 min(5d, 15m)，其后 15m。
func (t *loginThrottle) lockDurationFor(strikes int) time.Duration {
	switch {
	case strikes <= 1:
		return t.lockDur
	case strikes == 2:
		upgraded := t.lockDur * lockoutLevelMultiplier
		if upgraded > maxLockoutDuration {
			return maxLockoutDuration
		}
		return upgraded
	default:
		return maxLockoutDuration
	}
}

// delay 第 n 次失败后的递增延迟：base<<（n-1），封顶 cap。
func (t *loginThrottle) delay(n int) time.Duration {
	if n < 1 {
		return 0
	}
	shift := n - 1
	if shift > 62 {
		return t.delayCap
	}
	d := t.delayBase << shift
	if d <= 0 || d > t.delayCap {
		return t.delayCap
	}
	return d
}

// reclaimableLocked 判断条目是否可回收（调用方须已持 t.mu）：窗口内已无
// 失败样本、闸门与锁定均已过期——任一生效即保留。
func (t *loginThrottle) reclaimableLocked(e *lockoutEntry, now time.Time) bool {
	if len(e.fails) > 0 && e.fails[len(e.fails)-1].After(now.Add(-t.window)) {
		return false
	}
	return !now.Before(e.nextAllowed) && !now.Before(e.lockedUntil)
}

// sweepLocked 清扫可回收条目（持锁调用，由 recordFailure 按节奏触发）。
func (t *loginThrottle) sweepLocked(now time.Time) {
	for key, e := range t.entries {
		if t.reclaimableLocked(e, now) {
			delete(t.entries, key)
		}
	}
}

// ---- 跨副本 DB 共享模式（issue #111）----
//
// 决策阶梯与本地模式完全同构（递增延迟→阈值锁定→回合升级→成功清零），
// 差异只在状态存放：本地是进程内 map，DB 模式是 auth_login_throttle 行
// （多副本共享同一份记账，绕开单副本阈值不再可能）。滑动窗口用
// 「窗口起点 + 计数」表达（窗口过期即计数清零重来），与本地样本列表的
// 计数语义等价。

func (t *loginThrottle) gateDB(key string) (time.Duration, bool) {
	ctx, cancel := context.WithTimeout(context.Background(), throttleDBOpTimeout)
	defer cancel()
	st, err := t.store.Get(ctx, key)
	if err != nil || st == nil {
		return 0, false
	}
	now := t.clock()
	if remain := st.NextAllowed.Sub(now); remain > 0 {
		return remain, true
	}
	return 0, false
}

func (t *loginThrottle) recordFailureDB(key string) lockoutOutcome {
	ctx, cancel := context.WithTimeout(context.Background(), throttleDBOpTimeout)
	defer cancel()
	now := t.clock()
	outcome := lockoutOutcome{}
	err := t.store.Update(ctx, key, func(st *authThrottleState) error {
		// 滑动窗口：过期即计数清零重来。
		if st.WindowStart.IsZero() || now.Sub(st.WindowStart) > t.window {
			st.WindowStart = now
			st.FailCount = 0
		}
		if st.WindowStart.IsZero() {
			st.WindowStart = now
		}
		st.FailCount++
		n := st.FailCount
		if n >= t.threshold || now.Before(st.LockedUntil) {
			outcome.locked = true
			outcome.remain = st.LockedUntil.Sub(now)
			outcome.level = st.Strikes
			if !now.Before(st.LockedUntil) {
				if st.LastStrike.IsZero() || now.Sub(st.LastStrike) > lockoutStrikeTTL {
					st.Strikes = 0
				}
				st.Strikes++
				st.LastStrike = now
				st.LockedUntil = now.Add(t.lockDurationFor(st.Strikes))
				outcome.triggered = true
				outcome.remain = st.LockedUntil.Sub(now)
				outcome.level = st.Strikes
			}
			st.NextAllowed = now.Add(t.delayCap)
		} else {
			st.NextAllowed = now.Add(t.delay(n))
		}
		st.WindowStart = st.WindowStart.UTC()
		st.NextAllowed = st.NextAllowed.UTC()
		st.LockedUntil = st.LockedUntil.UTC()
		st.LastStrike = st.LastStrike.UTC()
		return nil
	})
	if err != nil {
		// 存储故障 fail-open（本次放行），与本地容量护栏同约定。
		return lockoutOutcome{}
	}
	return outcome
}

func (t *loginThrottle) resetDB(key string) lockoutReset {
	ctx, cancel := context.WithTimeout(context.Background(), throttleDBOpTimeout)
	defer cancel()
	st, err := t.store.Get(ctx, key)
	res := lockoutReset{}
	if err == nil && st != nil {
		now := t.clock()
		res.locked = now.Before(st.LockedUntil)
		res.gated = now.Before(st.NextAllowed)
	}
	_ = t.store.Delete(ctx, key)
	return res
}

// throttleDB 是 throttleStore 的 DB 适配（dao 行模型 ↔ 包内视图解耦，
// 避免包内决策逻辑直接依赖 gorm 模型字段）。
type throttleDB struct{ repo *dao.AuthThrottleRepository }

func throttleStateFromModel(row *model.AuthLoginThrottle) *authThrottleState {
	if row == nil {
		return nil
	}
	return &authThrottleState{
		Username: row.Username, WindowStart: row.WindowStart, FailCount: row.FailCount,
		NextAllowed: row.NextAllowed, LockedUntil: row.LockedUntil,
		Strikes: row.Strikes, LastStrike: row.LastStrike,
	}
}

func applyThrottleStateToModel(row *model.AuthLoginThrottle, st *authThrottleState) {
	row.Username = st.Username
	row.WindowStart = st.WindowStart
	row.FailCount = st.FailCount
	row.NextAllowed = st.NextAllowed
	row.LockedUntil = st.LockedUntil
	row.Strikes = st.Strikes
	row.LastStrike = st.LastStrike
}

func (a throttleDB) Get(ctx context.Context, username string) (*authThrottleState, error) {
	row, err := a.repo.Get(ctx, username)
	if err != nil || row == nil {
		return nil, err
	}
	return throttleStateFromModel(row), nil
}

func (a throttleDB) Update(ctx context.Context, username string,
	fn func(*authThrottleState) error,
) error {
	return a.repo.Mutate(ctx, username, func(row *model.AuthLoginThrottle) error {
		st := throttleStateFromModel(row)
		if st.Username == "" {
			st.Username = username
		}
		if err := fn(st); err != nil {
			return err
		}
		applyThrottleStateToModel(row, st)
		return nil
	})
}

func (a throttleDB) Delete(ctx context.Context, username string) error {
	return a.repo.Delete(ctx, username)
}
