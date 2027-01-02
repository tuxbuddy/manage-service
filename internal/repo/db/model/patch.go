package model

import (
	"encoding/json"
	"time"
)

// 补丁管理（Patch Center）状态与常量。
const (
	PatchKindSecurity    = "security"
	PatchKindBugfix      = "bugfix"
	PatchKindEnhancement = "enhancement"

	PatchSeverityCritical = "CRITICAL"
	PatchSeverityHigh     = "HIGH"
	PatchSeverityMedium   = "MEDIUM"
	PatchSeverityLow      = "LOW"
	PatchSeverityUnknown  = "UNKNOWN"

	PatchSourceVuln   = "vuln"
	PatchSourceManual = "manual"

	PatchAssessmentCompliant    = "compliant"
	PatchAssessmentNonCompliant = "noncompliant"
	PatchAssessmentUnknown      = "unknown"

	PatchItemMissing   = "missing"
	PatchItemSatisfied = "satisfied"
	PatchItemUnknown   = "unknown"

	PatchRunRunning   = "running"
	PatchRunSucceeded = "succeeded"
	PatchRunPartial   = "partial"
	PatchRunFailed    = "failed"

	PatchPlanRebootPending = "pending_reboot"
	PatchPlanDraft         = "draft"
	PatchPlanRunning       = "running"
	PatchPlanSucceeded     = "succeeded"
	PatchPlanPartial       = "partial"
	PatchPlanFailed        = "failed"
	PatchPlanCanceled      = "canceled"
	PatchPlanUnknown       = "unknown"

	PatchStageWaiting       = "waiting"
	PatchStageInstalling    = "installing"
	PatchStageVerifying     = "verifying"
	PatchStageRebootPending = "reboot_pending"
	PatchStageDone          = "done"
	PatchStageFailed        = "failed"
	PatchStageCanceled      = "canceled"
	PatchStageUnknown       = "unknown"
)

// PatchCatalog 补丁目录：由仓库 revision 元数据 + 漏洞数据生成，或手工登记。
type PatchCatalog struct {
	ID             uint64     `gorm:"primaryKey" json:"id"`
	ProjectID      uint64     `gorm:"not null;uniqueIndex:uk_patch_catalog;index" json:"project_id"`
	AdvisoryID     string     `gorm:"size:128;not null;default:'';uniqueIndex:uk_patch_catalog" json:"advisory_id"`
	Title          string     `gorm:"size:512" json:"title"`
	Kind           string     `gorm:"size:16;not null;default:security" json:"kind"`
	Severity       string     `gorm:"size:16;not null;default:UNKNOWN;index" json:"severity"`
	CVEIDsJSON     string     `gorm:"type:text" json:"-"`
	PackageName    string     `gorm:"size:128;not null;uniqueIndex:uk_patch_catalog;index" json:"package_name"`
	FixedVersion   string     `gorm:"size:128;not null;uniqueIndex:uk_patch_catalog" json:"fixed_version"`
	Arch           string     `gorm:"size:32;not null;default:'';uniqueIndex:uk_patch_catalog" json:"arch"`
	Distro         string     `gorm:"size:64;not null;default:'';uniqueIndex:uk_patch_catalog" json:"distro"`
	OSVersionRange string     `gorm:"size:128" json:"os_version_range"`
	RepoID         uint64     `gorm:"not null;default:0" json:"repo_id"`
	RepoRevisionID uint64     `gorm:"not null;default:0" json:"repo_revision_id"`
	RebootRequired bool       `gorm:"not null;default:false" json:"reboot_required"`
	Source         string     `gorm:"size:16;not null;default:vuln" json:"source"`
	ReleasedAt     *time.Time `json:"released_at,omitempty"`
	CreatedAt      time.Time  `json:"created_at"`
	UpdatedAt      time.Time  `json:"updated_at"`
}

func (PatchCatalog) TableName() string { return "patch_catalog" }

// PatchBaseline 补丁基线：规则集合 + 目标范围。
type PatchBaseline struct {
	Selector           json.RawMessage `gorm:"-" json:"selector,omitempty"`
	Rules              json.RawMessage `gorm:"-" json:"rules,omitempty"`
	ID                 uint64          `gorm:"primaryKey" json:"id"`
	ProjectID          uint64          `gorm:"not null;index" json:"project_id"`
	Name               string          `gorm:"size:128;not null" json:"name"`
	Description        string          `gorm:"size:512" json:"description"`
	TargetSelectorJSON string          `gorm:"type:text" json:"-"`
	RulesJSON          string          `gorm:"type:text" json:"-"`
	CreatedBy          uint64          `gorm:"not null;default:0" json:"created_by"`
	CreatedName        string          `gorm:"size:64" json:"created_name"`
	CreatedAt          time.Time       `json:"created_at"`
	UpdatedAt          time.Time       `json:"updated_at"`
}

func (PatchBaseline) TableName() string { return "patch_baselines" }

// PatchAssessmentRun 一次补丁基线评估批次。
type PatchAssessmentRun struct {
	PlanID             uint64     `gorm:"index;not null;default:0" json:"plan_id,omitempty"`
	ID                 uint64     `gorm:"primaryKey" json:"id"`
	ProjectID          uint64     `gorm:"not null;index" json:"project_id"`
	BaselineID         uint64     `gorm:"not null;index" json:"baseline_id"`
	Trigger            string     `gorm:"size:16;not null;default:manual" json:"trigger"`
	Status             string     `gorm:"size:16;not null;default:running" json:"status"`
	AgentsTotal        int        `gorm:"not null;default:0" json:"agents_total"`
	AgentsScanned      int        `gorm:"not null;default:0" json:"agents_scanned"`
	AgentsFailed       int        `gorm:"not null;default:0" json:"agents_failed"`
	AgentsNonCompliant int        `gorm:"not null;default:0" json:"agents_noncompliant"`
	EvidenceID         string     `gorm:"size:64" json:"evidence_id"`
	Message            string     `gorm:"size:512" json:"message"`
	StartedAt          time.Time  `json:"started_at"`
	FinishedAt         *time.Time `json:"finished_at,omitempty"`
}

func (PatchAssessmentRun) TableName() string { return "patch_assessment_runs" }

// PatchAssessment 单主机合规结论。
type PatchAssessment struct {
	ID                 uint64 `gorm:"primaryKey" json:"id"`
	RunID              uint64 `gorm:"not null;uniqueIndex:uk_patch_assessment;index" json:"run_id"`
	ProjectID          uint64 `gorm:"not null;index" json:"project_id"`
	BaselineID         uint64 `gorm:"not null;index" json:"baseline_id"`
	AgentID            uint64 `gorm:"not null;uniqueIndex:uk_patch_assessment;index" json:"agent_id"`
	ResourceID         string `gorm:"size:64" json:"resource_id"`
	Hostname           string `gorm:"size:128" json:"hostname"`
	ComplianceStatus   string `gorm:"size:16;not null;index" json:"compliance_status"`
	MissingCount       int    `gorm:"not null;default:0" json:"missing_count"`
	CriticalCount      int    `gorm:"not null;default:0" json:"critical_count"`
	PendingRebootCount int    `gorm:"not null;default:0" json:"pending_reboot_count"`
	EvidenceID         string `gorm:"size:64" json:"evidence_id"`
	// EvidenceKind / Quality / Reason / JSON 对齐 Evidence Contract（v0）：
	// kind=patch.compliance；quality ∈ valid/stale；非 valid 必须带 reason。
	EvidenceKind    string    `gorm:"size:64" json:"evidence_kind,omitempty"`
	EvidenceQuality string    `gorm:"size:16" json:"evidence_quality,omitempty"`
	EvidenceReason  string    `gorm:"size:512" json:"evidence_reason,omitempty"`
	EvidenceJSON    string    `gorm:"type:text" json:"-"`
	EvaluatedAt     time.Time `json:"evaluated_at"`
}

func (PatchAssessment) TableName() string { return "patch_assessments" }

// PatchAssessmentItem 逐补丁合规明细。
type PatchAssessmentItem struct {
	ID               uint64 `gorm:"primaryKey" json:"id"`
	AssessmentID     uint64 `gorm:"not null;index" json:"assessment_id"`
	PatchID          uint64 `gorm:"not null;default:0" json:"patch_id"`
	AdvisoryID       string `gorm:"size:128" json:"advisory_id"`
	PackageName      string `gorm:"size:128;not null" json:"package_name"`
	InstalledVersion string `gorm:"size:128" json:"installed_version"`
	RequiredVersion  string `gorm:"size:128" json:"required_version"`
	Satisfied        bool   `gorm:"not null;default:false" json:"satisfied"`
	Status           string `gorm:"size:16;not null;index" json:"status"`
	Reason           string `gorm:"size:512" json:"reason"`
}

func (PatchAssessmentItem) TableName() string { return "patch_assessment_items" }

// PatchPlan 补丁治理计划。
type PatchPlan struct {
	RetryOf            uint64     `gorm:"index;not null;default:0" json:"retry_of,omitempty"`
	CaseID             string     `gorm:"size:64;not null;default:''" json:"case_id,omitempty"`
	CaseNextAttempt    *time.Time `gorm:"index" json:"case_next_attempt,omitempty"`
	CaseAttempts       int        `gorm:"not null;default:0" json:"case_attempts,omitempty"`
	Revision           uint64     `gorm:"not null;default:0" json:"revision"`
	CancelRequested    bool       `gorm:"not null;default:false" json:"cancel_requested"`
	DispatchBefore     *time.Time `json:"dispatch_before,omitempty"`
	OperatorID         uint64     `gorm:"not null;default:0" json:"operator_id"`
	ReviewerID         uint64     `gorm:"not null;default:0" json:"reviewer_id"`
	ApprovalID         uint64     `gorm:"not null;default:0" json:"approval_id"`
	RebootOperatorID   uint64     `gorm:"not null;default:0" json:"reboot_operator_id,omitempty"`
	RebootReviewerID   uint64     `gorm:"not null;default:0" json:"reboot_reviewer_id,omitempty"`
	RebootApprovalID   uint64     `gorm:"not null;default:0" json:"reboot_approval_id,omitempty"`
	RebootHash         string     `gorm:"size:64" json:"reboot_hash,omitempty"`
	VerificationRunID  uint64     `gorm:"not null;default:0" json:"verification_run_id,omitempty"`
	ID                 uint64     `gorm:"primaryKey" json:"id"`
	ProjectID          uint64     `gorm:"not null;index" json:"project_id"`
	Name               string     `gorm:"size:128;not null" json:"name"`
	BaselineID         uint64     `gorm:"not null;index" json:"baseline_id"`
	TargetSelectorJSON string     `gorm:"type:text" json:"-"`
	PolicyJSON         string     `gorm:"type:text" json:"-"`
	Status             string     `gorm:"size:16;not null;default:draft;index" json:"status"`
	TargetHash         string     `gorm:"size:64" json:"target_hash"`
	PatchesHash        string     `gorm:"size:64" json:"patches_hash"`
	ApprovalHash       string     `gorm:"size:64" json:"approval_hash,omitempty"`
	RiskSnapshotJSON   string     `gorm:"type:text" json:"-"`
	Message            string     `gorm:"size:512" json:"message"`
	// VerifyPending 重启完成后需要调度器自动复评基线（patch-scheduler 消费）。
	VerifyPending bool `gorm:"not null;default:false" json:"verify_pending"`
	// Origin 计划来源：manual（人工）/ remediation（待修复清单或诊断联动）。
	Origin string `gorm:"size:16;not null;default:manual" json:"origin"`
	// EvidenceRefsJSON 关联证据引用（evidence_id 数组 JSON，TuxBuddy Evidence Contract）。
	EvidenceRefsJSON string     `gorm:"type:text" json:"-"`
	CreatedBy        uint64     `gorm:"not null;default:0" json:"created_by"`
	CreatedName      string     `gorm:"size:64" json:"created_name"`
	StartedAt        *time.Time `json:"started_at,omitempty"`
	FinishedAt       *time.Time `json:"finished_at,omitempty"`
	CreatedAt        time.Time  `json:"created_at"`
	UpdatedAt        time.Time  `json:"updated_at"`
}

func (PatchPlan) TableName() string { return "patch_plans" }

// PatchPlanTarget 计划在单主机上的执行与缺失快照。
type PatchPlanTarget struct {
	FailedReceiptAt *time.Time           `gorm:"-" json:"failed_receipt_at,omitempty"`
	Capabilities    WorkflowCapabilities `gorm:"-" json:"capabilities"`
	Family          string               `gorm:"size:32" json:"family"`
	Arch            string               `gorm:"size:32" json:"arch"`
	Packages        json.RawMessage      `gorm:"-" json:"packages,omitempty"`
	Proof           json.RawMessage      `gorm:"-" json:"proof,omitempty"`
	Wave            int                  `gorm:"not null;default:0" json:"wave"`
	NeedsReboot     bool                 `gorm:"not null;default:false" json:"needs_reboot"`
	InstalledAt     *time.Time           `json:"installed_at,omitempty"`
	VerifiedAt      *time.Time           `json:"verified_at,omitempty"`
	VerificationID  string               `gorm:"size:64" json:"verification_id,omitempty"`
	ID              uint64               `gorm:"primaryKey" json:"id"`
	PlanID          uint64               `gorm:"not null;index" json:"plan_id"`
	AgentID         uint64               `gorm:"not null;index" json:"agent_id"`
	ResourceID      string               `gorm:"size:64" json:"resource_id"`
	Hostname        string               `gorm:"size:128" json:"hostname"`
	PackagesJSON    string               `gorm:"type:text" json:"-"`
	Stage           string               `gorm:"size:24;not null;default:waiting;index" json:"stage"`
	OpsTaskID       uint64               `gorm:"not null;default:0" json:"ops_task_id"`
	// RebootStatus 补丁完成后的重启状态：none/requested/done/failed/canceled/unknown。
	RebootStatus    string     `gorm:"size:16;not null;default:none" json:"reboot_status"`
	RebootOpsTaskID uint64     `gorm:"not null;default:0" json:"reboot_ops_task_id"`
	RebootedAt      *time.Time `json:"rebooted_at,omitempty"`
	Message         string     `gorm:"size:512" json:"message"`
	ResultJSON      string     `gorm:"type:text" json:"-"`
	StartedAt       *time.Time `json:"started_at,omitempty"`
	FinishedAt      *time.Time `json:"finished_at,omitempty"`
	UpdatedAt       time.Time  `json:"updated_at"`
}

func (PatchPlanTarget) TableName() string { return "patch_plan_targets" }

// PatchSchedule 周期评估设置。
type PatchSchedule struct {
	CreatedBy  uint64     `gorm:"not null;default:0" json:"created_by"`
	LastResult string     `gorm:"size:512" json:"last_result"`
	ID         uint64     `gorm:"primaryKey" json:"id"`
	ProjectID  uint64     `gorm:"not null;index" json:"project_id"`
	BaselineID uint64     `gorm:"not null;index" json:"baseline_id"`
	Cron       string     `gorm:"size:64;not null" json:"cron"`
	Timezone   string     `gorm:"size:64;not null;default:UTC" json:"timezone"`
	Enabled    bool       `gorm:"not null;default:true" json:"enabled"`
	Notify     bool       `gorm:"not null;default:false" json:"notify"`
	LastRunAt  *time.Time `json:"last_run_at,omitempty"`
	NextRunAt  *time.Time `json:"next_run_at,omitempty"`
	CreatedAt  time.Time  `json:"created_at"`
	UpdatedAt  time.Time  `json:"updated_at"`
}

func (PatchSchedule) TableName() string { return "patch_schedules" }
