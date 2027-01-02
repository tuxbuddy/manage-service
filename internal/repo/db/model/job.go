package model

import "time"

// 作业中心（Job Center）状态与常量。
const (
	JobScriptStatusPublished  = "published"
	JobScriptStatusDeprecated = "deprecated"

	JobRiskL0 = "L0"
	JobRiskL1 = "L1"
	JobRiskL2 = "L2"
	JobRiskL3 = "L3"

	JobTypeScript   = "script"
	JobTypePlaybook = "playbook"

	JobStepScript = "script"
	JobStepFile   = "file"
	JobStepCheck  = "check"

	JobTriggerManual   = "manual"
	JobTriggerSchedule = "schedule"
	JobTriggerAPI      = "api"

	// JobExecution 聚合状态：复用 Task Domain 语义词。
	JobExecPending   = "pending"
	JobExecRunning   = "running"
	JobExecSucceeded = "succeeded"
	JobExecPartial   = "partial"
	JobExecFailed    = "failed"
	JobExecCanceled  = "canceled"
	JobExecUnknown   = "unknown"

	// JobTarget 状态：pending/running/succeeded/failed/denied/canceled/unknown。
	JobTargetPending   = "pending"
	JobTargetRunning   = "running"
	JobTargetSucceeded = "succeeded"
	JobTargetFailed    = "failed"
	JobTargetDenied    = "denied"
	JobTargetCanceled  = "canceled"
	JobTargetUnknown   = "unknown"

	JobRuleKindCommand = "command"
	JobRuleKindPath    = "path"
	JobRuleKindRegex   = "regex"

	JobRuleActionDeny            = "deny"
	JobRuleActionRequireApproval = "require_approval"

	JobConcurrencySkip          = "skip"
	JobConcurrencyQueue         = "queue"
	JobConcurrencyCancelRunning = "cancel_running"
)

// JobScript 可版本化脚本（作业中心）。脚本正文与参数 schema 存在
// JobScriptVersion 中，脚本元信息（名称/描述/解释器）随版本演进。
type JobScript struct {
	ID             uint64    `gorm:"primaryKey" json:"id"`
	ProjectID      uint64    `gorm:"not null;index" json:"project_id"`
	Name           string    `gorm:"size:128;not null" json:"name"`
	Description    string    `gorm:"size:512" json:"description"`
	Interpreter    string    `gorm:"size:16;not null;default:bash" json:"interpreter"`
	RiskLevel      string    `gorm:"size:4;not null;default:L0" json:"risk_level"`
	Status         string    `gorm:"size:16;not null;default:published" json:"status"`
	CurrentVersion int       `gorm:"not null;default:0" json:"current_version"`
	CreatedBy      uint64    `gorm:"not null;default:0" json:"created_by"`
	CreatedName    string    `gorm:"size:64" json:"created_name"`
	CreatedAt      time.Time `json:"created_at"`
	UpdatedAt      time.Time `json:"updated_at"`
}

func (JobScript) TableName() string { return "job_scripts" }

// JobScriptVersion 不可变脚本版本：内容 + 参数 schema + 默认超时。
type JobScriptVersion struct {
	Interpreter       string    `gorm:"size:16;not null;default:bash" json:"interpreter"`
	RiskLevel         string    `gorm:"size:4;not null;default:L0" json:"risk_level"`
	ID                uint64    `gorm:"primaryKey" json:"id"`
	ScriptID          uint64    `gorm:"not null;uniqueIndex:uk_job_script_version" json:"script_id"`
	Version           int       `gorm:"not null;uniqueIndex:uk_job_script_version" json:"version"`
	Content           string    `gorm:"type:longtext;not null" json:"content"`
	ContentHash       string    `gorm:"size:64;not null" json:"content_hash"`
	ParamSchemaJSON   string    `gorm:"type:text" json:"-"`
	DefaultTimeoutSec int       `gorm:"not null;default:300" json:"default_timeout_sec"`
	PublishedAt       time.Time `json:"published_at"`
}

func (JobScriptVersion) TableName() string { return "job_script_versions" }

// JobPlaybook 线性步骤作业模板。
type JobPlaybook struct {
	ID             uint64    `gorm:"primaryKey" json:"id"`
	ProjectID      uint64    `gorm:"not null;index" json:"project_id"`
	Name           string    `gorm:"size:128;not null" json:"name"`
	Description    string    `gorm:"size:512" json:"description"`
	RiskLevel      string    `gorm:"size:4;not null;default:L0" json:"risk_level"`
	Status         string    `gorm:"size:16;not null;default:published" json:"status"`
	CurrentVersion int       `gorm:"not null;default:0" json:"current_version"`
	CreatedBy      uint64    `gorm:"not null;default:0" json:"created_by"`
	CreatedName    string    `gorm:"size:64" json:"created_name"`
	CreatedAt      time.Time `json:"created_at"`
	UpdatedAt      time.Time `json:"updated_at"`
}

func (JobPlaybook) TableName() string { return "job_playbooks" }

// JobPlaybookVersion 不可变模板版本。
type JobPlaybookVersion struct {
	ID          uint64    `gorm:"primaryKey" json:"id"`
	PlaybookID  uint64    `gorm:"not null;uniqueIndex:uk_job_playbook_version" json:"playbook_id"`
	Version     int       `gorm:"not null;uniqueIndex:uk_job_playbook_version" json:"version"`
	Description string    `gorm:"size:512" json:"description"`
	ContentHash string    `gorm:"size:64;not null" json:"content_hash"`
	PublishedAt time.Time `json:"published_at"`
}

func (JobPlaybookVersion) TableName() string { return "job_playbook_versions" }

// JobPlaybookStep 模板步骤（线性，按 ordinal 顺序执行）。
type JobPlaybookStep struct {
	ID                 uint64 `gorm:"primaryKey" json:"id"`
	VersionID          uint64 `gorm:"not null;index" json:"version_id"`
	Ordinal            int    `gorm:"not null" json:"ordinal"`
	Name               string `gorm:"size:128;not null" json:"name"`
	StepType           string `gorm:"size:16;not null;default:script" json:"step_type"`
	ScriptID           uint64 `gorm:"not null;default:0" json:"script_id"`
	ScriptVersion      int    `gorm:"not null;default:0" json:"script_version"`
	ArtifactID         uint64 `gorm:"not null;default:0" json:"artifact_id"`
	ParamsTemplateJSON string `gorm:"type:text" json:"-"`
	TargetPath         string `gorm:"size:512" json:"target_path"`
	TimeoutSec         int    `gorm:"not null;default:0" json:"timeout_sec"`
	ContinueOnError    bool   `gorm:"not null;default:false" json:"continue_on_error"`
}

func (JobPlaybookStep) TableName() string { return "job_playbook_steps" }

// JobTargetSelector 命名目标选择器（解析时生成快照）。
type JobTargetSelector struct {
	ID                uint64    `gorm:"primaryKey" json:"id"`
	ProjectID         uint64    `gorm:"not null;index" json:"project_id"`
	Name              string    `gorm:"size:128;not null" json:"name"`
	SelectorJSON      string    `gorm:"type:text;not null" json:"-"`
	LastResolvedCount int       `gorm:"not null;default:0" json:"last_resolved_count"`
	CreatedAt         time.Time `json:"created_at"`
	UpdatedAt         time.Time `json:"updated_at"`
}

func (JobTargetSelector) TableName() string { return "job_target_selectors" }

// JobSchedule 定时作业（Cron 或一次性）。
type JobSchedule struct {
	Notify            bool       `gorm:"not null;default:false" json:"notify"`
	AlertStatus       string     `gorm:"size:16;not null;default:''" json:"alert_status,omitempty"`
	AlertExecutionID  uint64     `gorm:"not null;default:0" json:"alert_execution_id,omitempty"`
	AlertRevision     uint64     `gorm:"not null;default:0" json:"-"`
	AlertNextAttempt  *time.Time `gorm:"index" json:"alert_next_attempt,omitempty"`
	LastResult        string     `gorm:"size:512" json:"last_result"`
	Queued            bool       `gorm:"not null;default:false" json:"queued"`
	ID                uint64     `gorm:"primaryKey" json:"id"`
	ProjectID         uint64     `gorm:"not null;index" json:"project_id"`
	Name              string     `gorm:"size:128;not null" json:"name"`
	PlaybookID        uint64     `gorm:"not null;index" json:"playbook_id"`
	PlaybookVersion   int        `gorm:"not null;default:0" json:"playbook_version"`
	TargetSelectorID  uint64     `gorm:"not null;default:0" json:"target_selector_id"`
	Cron              string     `gorm:"size:64;not null" json:"cron"`
	Timezone          string     `gorm:"size:64;not null;default:UTC" json:"timezone"`
	Enabled           bool       `gorm:"not null;default:false" json:"enabled"`
	ConcurrencyPolicy string     `gorm:"size:16;not null;default:skip" json:"concurrency_policy"`
	WindowStart       string     `gorm:"size:8" json:"window_start"`
	WindowEnd         string     `gorm:"size:8" json:"window_end"`
	LastRunAt         *time.Time `json:"last_run_at,omitempty"`
	NextRunAt         *time.Time `json:"next_run_at,omitempty"`
	CreatedBy         uint64     `gorm:"not null;default:0" json:"created_by"`
	CreatedName       string     `gorm:"size:64" json:"created_name"`
	CreatedAt         time.Time  `json:"created_at"`
	UpdatedAt         time.Time  `json:"updated_at"`
}

func (JobSchedule) TableName() string { return "job_schedules" }

// JobPolicy bounds each wave. Zero thresholds stop on the first failure.
type JobPolicy struct {
	BatchSize      int `json:"batch_size"`
	Concurrency    int `json:"concurrency"`
	MaxFailures    int `json:"max_failures"`
	FailurePercent int `json:"failure_percent"`
}

// JobExecution 一次作业执行意图的聚合。
type JobExecution struct {
	RetriedBy       uint64     `gorm:"not null;default:0" json:"retried_by,omitempty"`
	Policy          JobPolicy  `gorm:"embedded;embeddedPrefix:policy_" json:"policy"`
	Revision        uint64     `gorm:"not null;default:0" json:"-"`
	BindingHash     string     `gorm:"size:64" json:"binding_hash"`
	RetryOf         uint64     `gorm:"not null;default:0;index" json:"retry_of,omitempty"`
	Attempt         int        `gorm:"not null;default:1" json:"attempt"`
	CancelRequested bool       `gorm:"not null;default:false" json:"cancel_requested"`
	DispatchBefore  *time.Time `json:"dispatch_before,omitempty"`
	ApprovalID      uint64     `json:"approval_id,omitempty"`
	ReviewerID      uint64     `json:"reviewer_id,omitempty"`
	ID              uint64     `gorm:"primaryKey" json:"id"`
	ProjectID       uint64     `gorm:"not null;index" json:"project_id"`
	JobType         string     `gorm:"size:16;not null" json:"job_type"`
	RefID           uint64     `gorm:"not null;index" json:"ref_id"`
	RefVersion      int        `gorm:"not null;default:0" json:"ref_version"`
	TriggerSource   string     `gorm:"size:16;not null;default:manual" json:"trigger_source"`
	// ScheduleID 定时触发来源的调度 ID（0 = 手动/API）。
	ScheduleID     uint64     `gorm:"not null;default:0;index" json:"schedule_id,omitempty"`
	OperatorID     uint64     `gorm:"not null;default:0" json:"operator_id"`
	OperatorName   string     `gorm:"size:64" json:"operator_name"`
	RiskLevel      string     `gorm:"size:4;not null;default:L0" json:"risk_level"`
	ParamsJSON     string     `gorm:"type:text" json:"-"`
	SelectorJSON   string     `gorm:"type:text" json:"-"`
	TargetHash     string     `gorm:"size:64" json:"target_hash"`
	ApprovalHash   string     `gorm:"size:64" json:"approval_hash,omitempty"`
	Status         string     `gorm:"size:16;not null;default:pending;index" json:"status"`
	TargetTotal    int        `gorm:"not null;default:0" json:"target_total"`
	TargetSuccess  int        `gorm:"not null;default:0" json:"target_success"`
	TargetFailed   int        `gorm:"not null;default:0" json:"target_failed"`
	TargetUnknown  int        `gorm:"not null;default:0" json:"target_unknown"`
	TargetCanceled int        `gorm:"not null;default:0" json:"target_canceled"`
	CurrentStep    int        `gorm:"not null;default:0" json:"current_step"`
	Message        string     `gorm:"size:512" json:"message"`
	StartedAt      *time.Time `json:"started_at,omitempty"`
	FinishedAt     *time.Time `json:"finished_at,omitempty"`
	CreatedAt      time.Time  `json:"created_at"`
	UpdatedAt      time.Time  `json:"updated_at"`
}

func (JobExecution) TableName() string { return "job_executions" }

// JobExecutionTarget 执行在单节点上的结果投影。
type JobExecutionTarget struct {
	Wave        int        `json:"wave"`
	ID          uint64     `gorm:"primaryKey" json:"id"`
	ExecutionID uint64     `gorm:"not null;index" json:"execution_id"`
	AgentID     uint64     `gorm:"not null;index" json:"agent_id"`
	ResourceID  string     `gorm:"size:64" json:"resource_id"`
	Hostname    string     `gorm:"size:128" json:"hostname"`
	IP          string     `gorm:"size:64" json:"ip"`
	TaskID      uint64     `gorm:"not null;default:0" json:"task_id"`
	OpsTargetID uint64     `gorm:"not null;default:0" json:"ops_target_id"`
	State       string     `gorm:"size:16;not null;default:pending" json:"state"`
	ExitCode    int        `gorm:"not null;default:-1" json:"exit_code"`
	Message     string     `gorm:"size:512" json:"message"`
	ResultJSON  string     `gorm:"type:text" json:"-"`
	StartedAt   *time.Time `json:"started_at,omitempty"`
	FinishedAt  *time.Time `json:"finished_at,omitempty"`
	UpdatedAt   time.Time  `json:"updated_at"`
}

func (JobExecutionTarget) TableName() string { return "job_execution_targets" }

// JobExecutionStep 仅 Playbook 执行使用的步骤记录。
type JobExecutionStep struct {
	TaskIDsJSON     string     `gorm:"type:text" json:"-"`
	TaskIDs         []uint64   `gorm:"-" json:"task_ids,omitempty"`
	ContinueOnError bool       `json:"continue_on_error"`
	ID              uint64     `gorm:"primaryKey" json:"id"`
	ExecutionID     uint64     `gorm:"not null;index" json:"execution_id"`
	Ordinal         int        `gorm:"not null" json:"ordinal"`
	Name            string     `gorm:"size:128" json:"name"`
	StepType        string     `gorm:"size:16" json:"step_type"`
	TaskID          uint64     `gorm:"not null;default:0" json:"task_id"`
	Status          string     `gorm:"size:16;not null;default:pending" json:"status"`
	Message         string     `gorm:"size:512" json:"message"`
	StartedAt       *time.Time `json:"started_at,omitempty"`
	FinishedAt      *time.Time `json:"finished_at,omitempty"`
}

func (JobExecutionStep) TableName() string { return "job_execution_steps" }

// JobDangerRule 项目自定义危险规则（内置规则在代码中维护，不落库）。
type JobDangerRule struct {
	ID        uint64    `gorm:"primaryKey" json:"id"`
	ProjectID uint64    `gorm:"not null;index" json:"project_id"`
	Name      string    `gorm:"size:128;not null" json:"name"`
	Kind      string    `gorm:"size:16;not null;default:regex" json:"kind"`
	Pattern   string    `gorm:"size:512;not null" json:"pattern"`
	Level     string    `gorm:"size:4;not null;default:L3" json:"level"`
	Action    string    `gorm:"size:20;not null;default:require_approval" json:"action"`
	Enabled   bool      `gorm:"not null;default:true" json:"enabled"`
	CreatedBy uint64    `gorm:"not null;default:0" json:"created_by"`
	CreatedAt time.Time `json:"created_at"`
}

func (JobDangerRule) TableName() string { return "job_danger_rules" }
