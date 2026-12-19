package model

import "time"

// 终端会话状态。
const (
	TerminalStateActive = "active"
	TerminalStateClosed = "closed"
)

// TerminalSession 远程终端会话（会话式 shell，行级输入/输出轮询）：
// agent 侧进程在内存中维护一个持久 shell，服务端只做会话与输入/输出落库。
type TerminalSession struct {
	ID           uint64     `gorm:"primaryKey" json:"id"`
	ProjectID    uint64     `gorm:"not null;default:0;index" json:"project_id"`
	AgentID      uint64     `gorm:"not null;index" json:"agent_id"`
	OperatorID   uint64     `gorm:"not null;default:0" json:"operator_id"`
	OperatorName string     `gorm:"size:64" json:"operator_name,omitempty"`
	State        string     `gorm:"size:16;not null;index;index:idx_terminal_state_updated,priority:1" json:"state"`
	CreatedAt    time.Time  `json:"created_at"`
	UpdatedAt    time.Time  `gorm:"index:idx_terminal_state_updated,priority:2" json:"updated_at"`
	ClosedAt     *time.Time `json:"closed_at,omitempty"`
	// LastBrowserPollAt 浏览器最后一次输出轮询时刻（issue #96 空闲口径）：
	// agent 持续回传输出（如长命令刷屏）不再作为活性依据——浏览器轮询
	// 停更超过 TERMINAL_IDLE_TIMEOUT_MIN 即判定浏览器已离开，兜底关闭。
	// NULL = 从未轮询过（旧数据 / 创建后即弃），按 created_at 兜底。
	LastBrowserPollAt *time.Time `gorm:"column:last_browser_poll_at" json:"last_browser_poll_at,omitempty"`
}

func (TerminalSession) TableName() string { return "terminal_sessions" }

// TerminalInput 浏览器提交给某会话的一行输入。
//
// 投递语义（issue #96，取代旧的「领取即 delivered=true、响应丢失即丢命令」）：
// agent 拉取时对输入发 15 秒投递租约（LeaseUntil），处理完成后经
// terminal-output 回传 ack_input_ids 确认（AckedAt）。租约过期未确认的输入
// 重新可投递——命令至多重复执行一次，绝不静默丢失；已确认的永不再投。
type TerminalInput struct {
	ID        uint64 `gorm:"primaryKey" json:"id"`
	SessionID uint64 `gorm:"not null;index" json:"session_id"`
	Data      string `gorm:"type:text" json:"data"`
	// DeliveredAt 首次发放投递租约的时刻（审计口径，COALESCE 只写一次）。
	DeliveredAt *time.Time `gorm:"column:delivered_at" json:"delivered_at,omitempty"`
	// LeaseUntil 当前投递租约到期时刻：非空且在未来 = 某次拉取已领走、
	// 等待 agent 确认；过期（或 NULL = 从未投出）即可再次投递。
	LeaseUntil *time.Time `gorm:"column:lease_until" json:"lease_until,omitempty"`
	// AckedAt agent 确认已处理的时刻；非空 = 终态，永不再投递。
	AckedAt   *time.Time `gorm:"column:acked_at" json:"acked_at,omitempty"`
	CreatedAt time.Time  `gorm:"index" json:"created_at"`
}

func (TerminalInput) TableName() string { return "terminal_inputs" }

// TerminalOutput 终端输出片段（行 ID 作为浏览器游标，按会话顺序追加）。
type TerminalOutput struct {
	ID        uint64    `gorm:"primaryKey" json:"id"`
	SessionID uint64    `gorm:"not null;index" json:"session_id"`
	Data      string    `gorm:"type:text" json:"data"`
	CreatedAt time.Time `gorm:"index" json:"created_at"`
}

func (TerminalOutput) TableName() string { return "terminal_outputs" }
