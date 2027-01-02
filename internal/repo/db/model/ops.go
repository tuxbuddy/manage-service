package model

import "time"

// 运维任务动作，对齐旧 task-manager 的 6 种 Action。
const (
	OpsActionUpgrade        = "upgrade"
	OpsActionConfigPush     = "config_push"
	OpsActionConfigFetch    = "config_fetch"
	OpsActionRestart        = "restart"
	OpsActionRunArtifact    = "run_artifact"
	OpsActionPackageInstall = "package_install"
	// OpsActionPatchApply 补丁管理域的精确版本安装（patch_apply）：与
	// package_install 独立开关与语义，回执包含安装前后版本。
	OpsActionPatchApply = "patch_apply"
	// OpsActionReboot 计划重启（补丁治理用）：节点侧默认关闭（allow_reboot）。
	OpsActionReboot = "reboot"
	// OpsActionFileDistribute 作业文件分发（file 步骤）：下载制品并落盘到目标路径。
	OpsActionFileDistribute = "file_distribute"
	OpsActionFilePull       = "file_pull"
	// OpsActionPlugin 是新增的 agent 侧插件管理契约（旧控制面未暴露）：
	// payload = {plugin, action}，action ∈ list/status/run/stop/enable/disable。
	OpsActionPlugin = "plugin_action"
)

// 任务/目标状态。Target 采用旧版收敛语义，Task 取聚合值。
//
// Unknown（issue #3）：租约/回执超时 ≠ 实际执行失败——节点可能已完成并
// 产生副作用。只有「已下发/执行中」的 target 超时才落 unknown（重试前
// 必须先对账）；「从未被领取」的 pending 超时不可能有副作用，仍落 timeout。
const (
	OpsTaskPending        = "pending"
	OpsTaskRunning        = "running"
	OpsTaskSuccess        = "success"
	OpsTaskPartialSuccess = "partial_success"
	OpsTaskFailed         = "failed"
	OpsTaskCanceled       = "canceled"
	OpsTaskUnknown        = "unknown"
)

const (
	OpsTargetPending  = "pending"
	OpsTargetSent     = "sent"
	OpsTargetRunning  = "running"
	OpsTargetSuccess  = "success"
	OpsTargetFailed   = "failed"
	OpsTargetTimeout  = "timeout"
	OpsTargetCanceled = "canceled"
	// OpsTargetUnknown 已下发/执行中但控制面失去回执（租约超时）。
	// 结果未知：可能已执行成功/失败，也可能没执行；重试前必须先对账。
	OpsTargetUnknown = "unknown"
	// OpsTargetDenied 是 agent 回执里的「节点本地策略拒绝执行」（manage-agent#29）。
	// 同 CommandActionDenied：只作为回执入参，落 failed 并保留 DENIED_BY_* 原因。
	OpsTargetDenied = "denied"
)

// OpsTask 一次运维意图；payload 是动作相关 JSON。
type OpsTask struct {
	Workflow       string     `gorm:"size:16;not null;default:''" json:"workflow,omitempty"`
	WorkflowID     uint64     `gorm:"not null;default:0" json:"workflow_id,omitempty"`
	DispatchBefore *time.Time `json:"dispatch_before,omitempty"`
	ID             uint64     `gorm:"primaryKey" json:"id"`
	ProjectID      uint64     `gorm:"not null;index" json:"project_id"`
	Action         string     `gorm:"size:32;not null;index" json:"action"`
	Status         string     `gorm:"size:24;not null;index;index:idx_ops_task_status_finished,priority:1" json:"status"`
	PayloadJSON    string     `gorm:"type:text" json:"-"`
	Summary        string     `gorm:"size:255" json:"summary"`
	CreatorID      uint64     `gorm:"not null;default:0" json:"creator_id"`
	CreatorName    string     `gorm:"size:64" json:"creator_name"`
	// AttemptID 任务重试代次（1 = 首次下发；Retry 复制出的新任务 +1），
	// 供节点侧按 (task_id, attempt_id) 幂等去重（issue #3 / manage-agent#3）。
	AttemptID  int        `gorm:"not null;default:1" json:"attempt_id"`
	CreatedAt  time.Time  `json:"created_at"`
	FinishedAt *time.Time `gorm:"index:idx_ops_task_status_finished,priority:2" json:"finished_at,omitempty"`
}

func (OpsTask) TableName() string { return "ops_tasks" }

// OpsTaskTarget 单个节点上的执行目标。
type OpsTaskTarget struct {
	// ReportedStatus preserves the exact agent verdict even where the legacy
	// aggregate maps a policy denial to failed. Empty means no agent receipt.
	ReportedStatus string `gorm:"size:16;not null;default:''" json:"reported_status,omitempty"`
	BoundResource  string `gorm:"size:128;not null;default:''" json:"-"`
	ID             uint64 `gorm:"primaryKey" json:"id"`
	TaskID         uint64 `gorm:"not null;index:idx_ops_target_task" json:"task_id"`
	AgentID        uint64 `gorm:"not null;index:idx_ops_target_agent_status" json:"agent_id"`
	Status         string `gorm:"size:24;not null;index:idx_ops_target_agent_status;index:idx_ops_target_status_leased,priority:1" json:"status"`
	Message        string `gorm:"size:512" json:"message"`
	ResultJSON     string `gorm:"column:result;type:text" json:"-"`
	// AttemptID 继承自所属任务的代次（下发给 agent 的 AgentTask.AttemptID）。
	AttemptID  int        `gorm:"not null;default:1" json:"attempt_id"`
	LeasedAt   *time.Time `gorm:"index:idx_ops_target_status_leased,priority:2" json:"leased_at,omitempty"`
	StartedAt  *time.Time `json:"started_at,omitempty"`
	FinishedAt *time.Time `json:"finished_at,omitempty"`
	CreatedAt  time.Time  `json:"created_at"`
	UpdatedAt  time.Time  `json:"updated_at"`
}

func (OpsTaskTarget) TableName() string { return "ops_task_targets" }
