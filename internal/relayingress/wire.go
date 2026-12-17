// Package relayingress 是 manage-service 内置中继入口（manage-service#83）的
// 轻量 relay 线协议实现：与服务侧之外的 relay 插件节点兼容（Hello/HelloAck、
// yamux 会话、OPEN 帧）。
package relayingress

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
)

// ProtocolVersion 是中继线协议版本。
const ProtocolVersion = 1

const maxFrameBytes = 64 << 10

// 错误码（与 manage-agent relay 插件一致）。
const (
	ErrCodeNoRoute     = "no_route"
	ErrCodeDenied      = "denied"
	ErrCodeUnreachable = "unreachable"
	ErrCodeDeadline    = "deadline"
	ErrCodeLoop        = "loop"
	ErrCodeBusy        = "busy"
	ErrCodeBadRequest  = "bad_request"
	OpenResultOK       = "ok"
)

// Hello 是建链握手帧。
type Hello struct {
	V       int    `json:"v"`
	NodeID  string `json:"node_id"`
	Role    string `json:"role,omitempty"`
	Version string `json:"version,omitempty"`
}

// HelloAck 是握手应答帧。
type HelloAck struct {
	V      int    `json:"v"`
	OK     bool   `json:"ok"`
	NodeID string `json:"node_id,omitempty"`
	Error  string `json:"error,omitempty"`
}

// OpenRequest 是一条代理流首部的 OPEN 头。
type OpenRequest struct {
	V        int    `json:"v"`
	Target   string `json:"target"`
	Service  string `json:"service"`
	TraceID  string `json:"trace_id,omitempty"`
	Origin   string `json:"origin,omitempty"`
	Hops     int    `json:"hops,omitempty"`
	Deadline int64  `json:"deadline_ms,omitempty"`
}

// OpenResponse 是 OPEN 应答头。
type OpenResponse struct {
	V       int    `json:"v"`
	OK      bool   `json:"ok"`
	Error   string `json:"error,omitempty"`
	Message string `json:"message,omitempty"`
}

// RelayError 是带错误码的中继错误。
type RelayError struct {
	Code    string
	Message string
}

func (e *RelayError) Error() string {
	if e.Message == "" {
		return "relay: " + e.Code
	}
	return fmt.Sprintf("relay: %s: %s", e.Code, e.Message)
}

// CodeOf 提取错误码（非 RelayError 返回空串）。
func CodeOf(err error) string {
	var re *RelayError
	if errors.As(err, &re) {
		return re.Code
	}
	return ""
}

func writeFrame(w io.Writer, value any) error {
	payload, err := json.Marshal(value)
	if err != nil {
		return err
	}
	if len(payload) > maxFrameBytes {
		return fmt.Errorf("relay frame too large: %d", len(payload))
	}
	var head [4]byte
	binary.BigEndian.PutUint32(head[:], uint32(len(payload)))
	if _, err := w.Write(head[:]); err != nil {
		return err
	}
	_, err = w.Write(payload)
	return err
}

func readFrame(r io.Reader, out any) error {
	var head [4]byte
	if _, err := io.ReadFull(r, head[:]); err != nil {
		return err
	}
	size := binary.BigEndian.Uint32(head[:])
	if size == 0 || size > maxFrameBytes {
		return fmt.Errorf("relay frame size out of range: %d", size)
	}
	payload := make([]byte, size)
	if _, err := io.ReadFull(r, payload); err != nil {
		return err
	}
	return json.Unmarshal(payload, out)
}

// IsPrefix 报告 parent 是否是 child 的前缀（含相等）。
func IsPrefix(parent, child string) bool {
	if parent == child {
		return true
	}
	if parent == "/" {
		return len(child) > 0 && child[0] == '/'
	}
	return len(child) > len(parent) && child[:len(parent)] == parent && child[len(parent)] == '/'
}

func strictAncestor(parent, child string) bool {
	return parent != child && IsPrefix(parent, child)
}
