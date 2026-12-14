// Package event 出站变更事件（issue #18）：节点在线状态与任务终态的
// 统一事件总线 + Webhook 投递（HMAC 签名、重试退避、熔断、投递记录）
// + 控制台 SSE 流（GET /api/v1/events/stream 复用同一总线）。
//
// 事件类型（订阅过滤支持结尾通配 agent.* / task.terminal.*）：
//
//	agent.online / agent.offline          节点在线状态迁移（watcher 巡检推导）
//	task.terminal.command                 命令执行终态 success/failed/timeout
//	task.terminal.ops                     运维任务终态
//	task.terminal.diagnosis               内核诊断任务终态
//	task.terminal.repository              仓库任务终态
//
// 幂等：事件带 event_id（任务类为内容哈希、在线迁移类为随机 id），投递
// 表按 (event_id, subscription_id) 唯一——事件重放不会产生重复投递行。
package event

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
	"sync"
	"time"
)

// 事件类型常量。
const (
	TypeAgentOnline  = "agent.online"
	TypeAgentOffline = "agent.offline"

	TypeTerminalCommand    = "task.terminal.command"
	TypeTerminalOps        = "task.terminal.ops"
	TypeTerminalDiagnosis  = "task.terminal.diagnosis"
	TypeTerminalRepository = "task.terminal.repository"
)

// Event 一条出站事件（Webhook 请求体与 SSE data 行同构）。
type Event struct {
	// ID 幂等键：任务类为内容哈希（重放同值），在线迁移类为随机 id。
	ID string `json:"event_id"`
	// Type 事件类型（见包注释清单）。
	Type string `json:"type"`
	// ProjectID 作用域项目（0 = 未分配项目/全局）。
	ProjectID uint64 `json:"project_id,omitempty"`
	// Time 事件发生时间（UTC）。
	Time time.Time `json:"time"`
	// Data 事件负载（状态、任务标识、节点信息等）。
	Data map[string]any `json:"data,omitempty"`
}

// NewEventID 生成随机事件 id（在线迁移这类可反复发生的事件用，
// 保证每次迁移都是新事件）。
func NewEventID() string {
	buf := make([]byte, 16)
	if _, err := rand.Read(buf); err != nil {
		// crypto/rand 失败即进程级异常；退化为时间戳 id 保底（不阻断推送）。
		return fmt.Sprintf("t-%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(buf)
}

// ContentEventID 按内容推导确定性事件 id（任务终态用）：同一
// (type, key, status[, extra]) 重放得到同一 id，投递表幂等去重。
func ContentEventID(kind, key, status string, extra ...any) string {
	h := sha256.New()
	fmt.Fprintf(h, "%s|%s|%s", kind, key, status)
	for _, e := range extra {
		fmt.Fprintf(h, "|%v", e)
	}
	return hex.EncodeToString(h.Sum(nil))[:32]
}

// MatchEventType 判断事件类型是否命中订阅过滤条目：
//   - "*" 命中全部；
//   - 结尾 ".*" 前缀匹配（task.terminal.* 命中 task.terminal.command 等）；
//   - 其余精确匹配。
func MatchEventType(pattern, eventType string) bool {
	pattern = strings.TrimSpace(pattern)
	if pattern == "" {
		return false
	}
	if pattern == "*" {
		return true
	}
	if suffix, ok := strings.CutSuffix(pattern, ".*"); ok {
		return strings.HasPrefix(eventType, suffix+".")
	}
	return pattern == eventType
}

// MatchSubscription 判断事件是否命中订阅（类型过滤 + 项目作用域）。
// 订阅 ProjectID>0 时要求事件同项目（事件 ProjectID=0 的未分配节点事件
// 只进全局订阅）；类型过滤任一条命中即通过。
func MatchSubscription(eventTypes string, subProjectID uint64, ev Event) bool {
	if subProjectID > 0 && ev.ProjectID != subProjectID {
		return false
	}
	for _, p := range strings.Split(eventTypes, ",") {
		if MatchEventType(p, ev.Type) {
			return true
		}
	}
	return false
}

// Handler 事件消费者（dispatcher 入队 / SSE 推流）。
type Handler func(Event)

// Bus 进程内事件总线：订阅扇出，Publish 同步调用各 handler
// （handler 必须非阻塞——SSE 侧经缓冲 channel 中转，dispatcher 侧为
// 幂等插入）。
type Bus struct {
	mu     sync.RWMutex
	nextID uint64
	subs   map[uint64]Handler
}

// NewBus 构造总线。
func NewBus() *Bus {
	return &Bus{subs: map[uint64]Handler{}}
}

// Subscribe 注册消费者，返回 id 与取消函数（幂等取消）。
func (b *Bus) Subscribe(h Handler) (uint64, func()) {
	b.mu.Lock()
	b.nextID++
	id := b.nextID
	b.subs[id] = h
	b.mu.Unlock()
	var once sync.Once
	cancel := func() {
		once.Do(func() {
			b.mu.Lock()
			delete(b.subs, id)
			b.mu.Unlock()
		})
	}
	return id, cancel
}

// Publish 同步扇出事件（调用方负责时序；handler 内不得做慢 IO）。
func (b *Bus) Publish(ev Event) {
	b.mu.RLock()
	handlers := make([]Handler, 0, len(b.subs))
	for _, h := range b.subs {
		handlers = append(handlers, h)
	}
	b.mu.RUnlock()
	for _, h := range handlers {
		h(ev)
	}
}
