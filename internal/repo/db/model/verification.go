package model

import "time"

// 验证任务状态（issue #31 闭环第 8 阶段「验证」）。
const (
	// VerifyStatusPending 待采基线：worker 下一轮采修复前指标窗口。
	VerifyStatusPending = "pending"
	// VerifyStatusRunning 基线已采、等待/已到验证窗口采修复后对比。
	VerifyStatusRunning = "running"
	// VerifyStatusSucceeded 全部阈值达标（修复有效）。
	VerifyStatusSucceeded = "succeeded"
	// VerifyStatusFailed 有指标未达阈值（修复无效/回退）。
	VerifyStatusFailed = "failed"
	// VerifyStatusInconclusive 数据缺失无法判定（基线或验证窗口无样本），
	// 可再次触发取证（闭环第 3 阶段）。
	VerifyStatusInconclusive = "inconclusive"
	// VerifyStatusCanceled 人工取消。
	VerifyStatusCanceled = "canceled"
)

// VerificationTask 修复效果验证任务（issue #31）：
// 绑定「验证窗口 + 对比指标集」，修复完成后自动复采对比，产出结构化
// Evidence（前后指标摘要 + 逐指标 delta 判定），回填诊断链供 AI 效果确认。
//
// 与 incident case（ai-service）的关联仅存 case_ref 字符串（跨仓不建外键）；
// 与诊断任务的关联为 diagnosis_task_id。
type VerificationTask struct {
	ID uint64 `gorm:"primaryKey" json:"id"`
	// ProjectID / AgentID / ResourceID 目标节点（resource_id = agent uuid，
	// issue #6 稳定资源标识）。
	ProjectID  uint64 `gorm:"not null;index" json:"project_id"`
	AgentID    uint64 `gorm:"not null;index:idx_verify_agent_status,priority:1" json:"agent_id"`
	ResourceID string `gorm:"size:64;index" json:"resource_id"`
	// CaseRef 关联的事故案例引用（ai-service incident_cases 的 id/编号，
	// 跨仓仅存字符串，不建外键）。
	CaseRef string `gorm:"size:128;index" json:"case_ref"`
	// DiagnosisTaskID 关联的诊断/修复任务（一次修复任务可关联一个验证任务）。
	DiagnosisTaskID uint64 `gorm:"not null;default:0;index" json:"diagnosis_task_id"`
	// Status 见 VerifyStatus* 常量。
	Status string `gorm:"size:16;not null;index:idx_verify_agent_status,priority:2" json:"status"`
	// BaselineWindowSec 修复前基线采样窗口（秒，回看窗口）。
	BaselineWindowSec int `gorm:"not null;default:600" json:"baseline_window_sec"`
	// VerifyWindowSec 修复后验证采样窗口（秒，回看窗口）。
	VerifyWindowSec int `gorm:"not null;default:600" json:"verify_window_sec"`
	// VerifyAfterSec 基线采样后延迟多久采验证窗口（秒）——留给「修复落地」
	// 的时间；缺省 300。
	VerifyAfterSec int `gorm:"not null;default:300" json:"verify_after_sec"`
	// SelectorsJSON 对比指标集（[]verify.Selector：source=metric|bpf、
	// name、agg=avg/max/min/p50/p95/p99）。
	SelectorsJSON string `gorm:"type:text" json:"-"`
	// ThresholdsJSON 逐指标阈值（[]verify.Threshold：direction=decrease/
	// increase、min_pct=最小改善百分比，如 p99 降低 ≥20%）。
	ThresholdsJSON string `gorm:"type:text" json:"-"`
	// BaselineAt 基线采样时刻；VerifyAt 计划的验证采样时刻。
	BaselineAt *time.Time `json:"baseline_at,omitempty"`
	VerifyAt   *time.Time `json:"verify_at,omitempty"`
	// BaselineJSON 基线窗口聚合摘要（map[selector_key]verify.Summary）。
	BaselineJSON string `gorm:"type:text" json:"-"`
	// EvidenceID 结构化证据引用（判据 2：验证结论 100% 引用 evidence_id）。
	EvidenceID string `gorm:"size:64;index" json:"evidence_id"`
	// EvidenceJSON 结构化证据：evidence_id + 前后摘要 + 逐指标 delta 判定。
	EvidenceJSON string `gorm:"type:text" json:"-"`
	Message      string `gorm:"size:512" json:"message"`
	// AttemptStartedAt is nil on legacy rows. Never infer a lost retry's start.
	AttemptStartedAt *time.Time `json:"attempt_started_at,omitempty"`
	Action           string     `gorm:"size:512" json:"action,omitempty"`
	CanceledByID     uint64     `gorm:"not null;default:0" json:"canceled_by_id,omitempty"`
	CanceledByName   string     `gorm:"size:128" json:"canceled_by_name,omitempty"`
	// AttemptID 重试代次（失败/不确定后再次触发取证递增）。
	AttemptID    int        `gorm:"not null;default:1" json:"attempt_id"`
	OperatorID   uint64     `gorm:"not null;default:0" json:"operator_id"`
	OperatorName string     `gorm:"size:64" json:"operator_name"`
	CreatedAt    time.Time  `gorm:"index" json:"created_at"`
	UpdatedAt    time.Time  `json:"updated_at"`
	FinishedAt   *time.Time `json:"finished_at,omitempty"`
}

// VerificationAttempt archives a completed attempt atomically with its retry.
// The parent is the only authority for scope. A snapshot cannot be read by guessing an ID.
type VerificationAttempt struct {
	TaskID       uint64    `gorm:"primaryKey;autoIncrement:false"`
	AttemptID    int       `gorm:"primaryKey;autoIncrement:false"`
	StartedAt    time.Time `gorm:"not null"`
	SnapshotJSON string    `gorm:"type:text;not null"`
}

func (VerificationTask) TableName() string { return "verification_tasks" }
