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
}

func (TerminalSession) TableName() string { return "terminal_sessions" }

// TerminalInput 浏览器提交给某会话的一行输入（agent 拉取后标记 delivered）。
type TerminalInput struct {
	ID        uint64    `gorm:"primaryKey" json:"id"`
	SessionID uint64    `gorm:"not null;index" json:"session_id"`
	Data      string    `gorm:"type:text" json:"data"`
	Delivered bool      `gorm:"not null;default:false;index" json:"delivered"`
	CreatedAt time.Time `gorm:"index" json:"created_at"`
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
