// Package taskcancel 进程内任务取消注册表。
// 同一形态此前在 repository（异步任务）与 ai（流式回答）各手写一份
// mutex+map，登记/注销/取消的并发语义各自维护——收成单源泛型件。
package taskcancel

import (
	"context"
	"sync"
)

// Registry 按 K（任务/会话 ID）登记 context.CancelFunc 的进程内注册表。
type Registry[K comparable] struct {
	mu      sync.Mutex
	cancels map[K]context.CancelFunc
}

// New 构造空注册表。
func New[K comparable]() *Registry[K] {
	return &Registry[K]{cancels: map[K]context.CancelFunc{}}
}

// Register 登记任务的取消函数（同 id 覆盖旧值）。
func (r *Registry[K]) Register(id K, cancel context.CancelFunc) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.cancels[id] = cancel
}

// Unregister 注销（任务自然结束或已取消后调用，防 map 无界增长）。
func (r *Registry[K]) Unregister(id K) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.cancels, id)
}

// Lookup 取（不清除）指定任务的取消函数；不存在返回 nil。
func (r *Registry[K]) Lookup(id K) context.CancelFunc {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.cancels[id]
}

// Cancel 取消指定任务并返回是否存在。
func (r *Registry[K]) Cancel(id K) bool {
	cancel := r.Lookup(id)
	if cancel == nil {
		return false
	}
	cancel()
	return true
}
