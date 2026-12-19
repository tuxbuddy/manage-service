package model

import "time"

// 命令动作状态。pending → running → success / failed / timeout。
//
// Unknown（issue #3）：已领取执行但控制面失去回执（执行超时收割）时落
// unknown——节点可能已完成并产生副作用，迟到回传仍可收敛；
// timeout 保留给「等待下发过久、从未被领取」的记录（无副作用风险）。
const (
	CommandActionPending = "pending"
	CommandActionRunning = "running"
	CommandActionSuccess = "success"
	CommandActionFailed  = "failed"
	CommandActionTimeout = "timeout"
	CommandActionUnknown = "unknown"
	// CommandActionDenied 是 agent 回执里的「节点本地策略拒绝执行」（manage-agent#29）。
	// 它只作为回执入参出现，不落库：节点根本没跑命令、没有副作用，落 failed
	// 并保留 DENIED_BY_* 原因即可；落 unknown 会让控制台误报「可能已执行成功」。
	CommandActionDenied = "denied"
)

// Command 是命令助手的一条命令模板。
//
// project_id = 0 表示平台内置命令（builtin），所有项目只读可见；
// 其余为项目自定义命令，由项目成员创建和维护。
// content 是带 {param} 占位符的 shell 模板，下发前由服务端按 params 渲染并 shell 转义。
type Command struct {
	ID          uint64    `gorm:"primaryKey" json:"id"`
	ProjectID   uint64    `gorm:"not null;default:0;uniqueIndex:uk_command_project_title,priority:1" json:"project_id"`
	Type        string    `gorm:"size:64;not null;index" json:"type"`
	Domain      string    `gorm:"size:64;not null;index" json:"domain"`
	Title       string    `gorm:"size:128;not null;uniqueIndex:uk_command_project_title,priority:2" json:"title"`
	Detail      string    `gorm:"size:512" json:"detail"`
	Language    string    `gorm:"size:32;not null;default:shell" json:"language"`
	Content     string    `gorm:"type:text;not null" json:"content"`
	ParamsJSON  string    `gorm:"column:params;type:text" json:"-"`
	TimeoutSec  int       `gorm:"not null;default:120" json:"timeout_sec"`
	Builtin     bool      `gorm:"not null;default:false;index" json:"builtin"`
	CreatorID   uint64    `gorm:"not null;default:0" json:"creator_id"`
	CreatorName string    `gorm:"size:64" json:"creator_name"`
	CreatedAt   time.Time `json:"created_at"`
	UpdatedAt   time.Time `json:"updated_at"`
}

func (Command) TableName() string {
	return "commands"
}

// CommandAction 是一次命令下发到单个节点的执行记录。
//
// 多节点下发共享同一个 batch_id，便于历史页按批次展示。
// command_line 保存渲染后的命令快照，避免命令模板后续修改影响历史回溯。
type CommandAction struct {
	ID            uint64 `gorm:"primaryKey" json:"id"`
	BatchID       string `gorm:"size:32;not null;index" json:"batch_id"`
	ProjectID     uint64 `gorm:"not null;index:idx_action_project_status,priority:1" json:"project_id"`
	CommandID     uint64 `gorm:"not null;index" json:"command_id"`
	CommandTitle  string `gorm:"size:128;not null" json:"command_title"`
	OperatorID    uint64 `gorm:"not null;default:0" json:"operator_id"`
	OperatorName  string `gorm:"size:64" json:"operator_name"`
	AgentID       uint64 `gorm:"not null;index:idx_action_agent_status,priority:1" json:"agent_id"`
	AgentHostname string `gorm:"size:128" json:"agent_hostname"`
	AgentIP       string `gorm:"size:64" json:"agent_ip"`
	// AgentResourceID 是节点的稳定资源标识（agent uuid 快照，issue #6）：
	// IP 变更不影响历史命令与证据的引用；旧数据为空（桥接见
	// internal/app/resource）。
	AgentResourceID string `gorm:"size:64;index" json:"agent_resource_id"`
	ParamsJSON      string `gorm:"column:params;type:text" json:"-"`
	CommandLine     string `gorm:"type:text;not null" json:"command_line"`
	Status          string `gorm:"size:16;not null;index:idx_action_project_status,priority:2;index:idx_action_agent_status,priority:2;index:idx_action_status_created,priority:1;index:idx_action_status_leased,priority:1;index:idx_action_status_updated,priority:1" json:"status"`
	// AttemptID 重试代次（同 batch 重跑时 +1），供节点侧幂等去重（issue #3）。
	AttemptID       int        `gorm:"not null;default:1" json:"attempt_id"`
	ExitCode        int        `gorm:"not null;default:0" json:"exit_code"`
	Output          string     `gorm:"type:text" json:"-"`
	OutputTruncated bool       `gorm:"not null;default:false" json:"output_truncated"`
	Error           string     `gorm:"type:text" json:"error"`
	TimeoutSec      int        `gorm:"not null;default:120" json:"timeout_sec"`
	LeasedAt        *time.Time `gorm:"index:idx_action_status_leased,priority:2" json:"leased_at,omitempty"`
	StartedAt       *time.Time `json:"started_at,omitempty"`
	FinishedAt      *time.Time `json:"finished_at,omitempty"`
	CreatedAt       time.Time  `gorm:"index;index:idx_action_status_created,priority:2" json:"created_at"`
	UpdatedAt       time.Time  `gorm:"index:idx_action_status_updated,priority:2" json:"updated_at"`
}

func (CommandAction) TableName() string {
	return "command_actions"
}
