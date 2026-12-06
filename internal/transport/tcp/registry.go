package tcp

import (
	"errors"
	"net"
	"sync"
)

type connState struct {
	conn net.Conn
	mu   sync.Mutex
}

type registry struct {
	mu    sync.Mutex
	conns map[uint64]*connState
}

// Active 是旧 TCP agent 连接注册表，供连接状态/踢下线 API 使用。
var Active = &registry{conns: map[uint64]*connState{}}

func (r *registry) Bind(agentID uint64, conn net.Conn) {
	if agentID == 0 {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if existing, ok := r.conns[agentID]; ok && existing.conn == conn {
		return
	}
	r.conns[agentID] = &connState{conn: conn}
}

func (r *registry) Unbind(conn net.Conn) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for agentID, state := range r.conns {
		if state.conn == conn {
			delete(r.conns, agentID)
		}
	}
}

func (r *registry) IDs() []uint64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	ids := make([]uint64, 0, len(r.conns))
	for id := range r.conns {
		ids = append(ids, id)
	}
	return ids
}

func (r *registry) Connected(agentID uint64) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	_, ok := r.conns[agentID]
	return ok
}

func (r *registry) Kick(agentID uint64) error {
	r.mu.Lock()
	state := r.conns[agentID]
	delete(r.conns, agentID)
	r.mu.Unlock()
	if state == nil {
		return errors.New("agent is not connected over legacy TCP")
	}
	return state.conn.Close()
}

func (r *registry) Conn(agentID uint64) (net.Conn, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	state, ok := r.conns[agentID]
	if !ok {
		return nil, false
	}
	return state.conn, true
}
