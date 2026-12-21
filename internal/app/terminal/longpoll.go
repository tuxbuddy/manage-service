// longpoll.go 长轮询的进程内唤醒器（issue #95）。
//
// TERMINAL_LONG_POLL_ENABLED 开启时，agent 的 GET /terminal-work 在拉空后
// 挂起等待本进程内「该节点有新工作」的唤醒事件，代替满节奏的空转轮询。
// 事件源只有两处、且都发生在控制面进程内：浏览器创建会话（CreateSession）
// 与提交输入（Input）——两者都会让下一次拉取非空。
//
// 多副本口径：事件是进程内的，其他副本上的创建/输入收不到唤醒；等待循环
// 里每秒兜底重查一次库（longPollRecheckInterval），最坏多等一秒，正确性
// 不依赖唤醒送达。
package terminal

import (
	"sync"
	"time"
)

// agentWakePool 按 agent_id 维护挂起的唤醒通道集合。
type agentWakePool struct {
	mu      sync.Mutex
	waiters map[uint64]map[chan struct{}]struct{}
}

func newAgentWakePool() *agentWakePool {
	return &agentWakePool{waiters: map[uint64]map[chan struct{}]struct{}{}}
}

// register 为 agentID 登记一个唤醒通道（调用方负责 defer deregister）。
func (p *agentWakePool) register(agentID uint64) chan struct{} {
	ch := make(chan struct{}, 1)
	p.mu.Lock()
	if p.waiters == nil {
		p.waiters = map[uint64]map[chan struct{}]struct{}{}
	}
	set, ok := p.waiters[agentID]
	if !ok {
		set = map[chan struct{}]struct{}{}
		p.waiters[agentID] = set
	}
	set[ch] = struct{}{}
	p.mu.Unlock()
	return ch
}

// deregister 撤销登记（长轮询结束时调用）。
func (p *agentWakePool) deregister(agentID uint64, ch chan struct{}) {
	p.mu.Lock()
	set, ok := p.waiters[agentID]
	if ok {
		delete(set, ch)
		if len(set) == 0 {
			delete(p.waiters, agentID)
		}
	}
	p.mu.Unlock()
}

// wake 唤醒该节点当前挂起的所有拉取（无人等待时为空操作）。
func (p *agentWakePool) wake(agentID uint64) {
	p.mu.Lock()
	set, ok := p.waiters[agentID]
	if !ok {
		p.mu.Unlock()
		return
	}
	chans := make([]chan struct{}, 0, len(set))
	for ch := range set {
		chans = append(chans, ch)
	}
	// 不删除登记：等待方被唤醒后可能本轮未取到工作（被并发拉取消费）并继续
	// 等待，必须保留登记才能收到下一次唤醒；摘除由等待方 deregister 负责。
	p.mu.Unlock()
	for _, ch := range chans {
		// 缓冲为 1：唤醒即置位，不阻塞业务写路径。
		select {
		case ch <- struct{}{}:
		default:
		}
	}
}

// touchThrottle 会话活动写入的进程内节流（issue #95）：同一会话 window 内
// 只放行一次 TouchSession；map 超过阈值时顺带清理过期条目（机会式回收，
// 不依赖后台清扫协程）。
type touchThrottle struct {
	mu   sync.Mutex
	last map[uint64]time.Time
}

// touchThrottleMaxEntries 触发机会式清理的条目阈值（打开过的会话数，
// 远小于真实量级；超限时回收 window 之外的旧条目）。
const touchThrottleMaxEntries = 8192

// allow 判断该会话此刻是否放行写入；放行即记录本次时间。
func (t *touchThrottle) allow(sessionID uint64, now time.Time, window time.Duration) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.last == nil {
		t.last = map[uint64]time.Time{}
	}
	if at, ok := t.last[sessionID]; ok && now.Sub(at) < window {
		return false
	}
	if len(t.last) >= touchThrottleMaxEntries {
		t.sweepLocked(now, window)
	}
	t.last[sessionID] = now
	return true
}

// sweepLocked 清理 window 之外的全部旧条目（持有 mu 调用）。
func (t *touchThrottle) sweepLocked(now time.Time, window time.Duration) {
	for id, at := range t.last {
		if now.Sub(at) >= window {
			delete(t.last, id)
		}
	}
}
