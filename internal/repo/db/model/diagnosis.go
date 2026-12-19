package model

import "time"

// 远程内核诊断任务（issue #9）：受限白名单模板、限时运行、自动卸载。
// 与 ops/command 域不同：一次诊断只针对一个节点，单表单行即可承载
// 完整生命周期；状态值直接采用统一状态集（Task Domain，issue #3），
// NormalizeState 原样透传，无需域内映射。

// 诊断模板白名单。禁止下发任意 BPF 字节码或 shell：节点侧按模板名挂载
// 预置探针，控制面不透传任何程序文本。
const (
	// DiagnosisTemplateCPUProfile On-CPU 采样（火焰图制品）。
	DiagnosisTemplateCPUProfile = "cpu_profile"
	// DiagnosisTemplateSchedOffCPU Off-CPU（调度延迟）阻塞栈分析。
	DiagnosisTemplateSchedOffCPU = "sched_offcpu"
	// DiagnosisTemplateBlockIOSlow 慢 IO / 块设备延迟专项追踪。
	DiagnosisTemplateBlockIOSlow = "blockio_slow"
	// DiagnosisTemplateNetPath 网络路径丢包/重传专项追踪。
	DiagnosisTemplateNetPath = "net_path"
)

// 风险级别（审计与控制台展示；节点本地策略可据此二次把关）。
const (
	DiagnosisRiskLow    = "low"
	DiagnosisRiskMedium = "medium"
	DiagnosisRiskHigh   = "high"
)

// 诊断任务状态：与统一状态集一一对应（internal/pkg/taskstate）。
const (
	DiagnosisTaskPending   = "pending"
	DiagnosisTaskLeased    = "leased" // 已被节点领取（探针未挂载）
	DiagnosisTaskRunning   = "running"
	DiagnosisTaskSucceeded = "succeeded"
	DiagnosisTaskFailed    = "failed"
	DiagnosisTaskCanceled  = "canceled"
	DiagnosisTaskUnknown   = "unknown"
)

// 节点回传状态（Report 入参；probe_unload 是取消/超时对账的卸载确认）。
const (
	DiagnosisReportSucceeded   = "succeeded"
	DiagnosisReportFailed      = "failed"
	DiagnosisReportCanceled    = "canceled"
	DiagnosisReportProbeUnload = "probe_unload"
)

// 创建时能力门禁结论（issue #74 期望 2，近似语义）：
//   - DiagnosisCapabilityReported：节点插件清单含 ebpf_sensor（插件级聚合
//     能力已上报；逐探针能力名——ebpf.oncpu 等——只在节点本地 sensor 清单，
//     控制面不可见，由节点本地前置校验兜底，unsupported 时 failed 回传）；
//   - DiagnosisCapabilityUnknown：节点从未上报插件清单（老版本 agent），
//     能力未知，放行创建并在视图标注。
const (
	DiagnosisCapabilityReported = "reported"
	DiagnosisCapabilityUnknown  = "unknown"
)

// DiagnosisTask 一次远程内核诊断任务（单节点单模板）。
//
// 探针生命周期约束：取消 / 租约超时后，节点必须在下次拉取时收到卸载
// 指令并回传 probe_unload 确认；控制面以 UnloadConfirmed 记录「不会留下
// 无限运行的探针」。实际运行时长与卸载确认都在任务行上留痕。
type DiagnosisTask struct {
	ID        uint64 `gorm:"primaryKey" json:"id"`
	ProjectID uint64 `gorm:"not null;index" json:"project_id"`
	AgentID   uint64 `gorm:"not null;index:idx_diagnosis_agent_status" json:"agent_id"`
	// ResourceID 是目标节点的稳定资源标识（issue #6 桥接点）：当前取
	// agent_uuid，IP 变更不影响历史任务/证据的引用。
	ResourceID string `gorm:"size:64;index" json:"resource_id"`
	Template   string `gorm:"size:32;not null;index" json:"template"`
	Status     string `gorm:"size:16;not null;index:idx_diagnosis_agent_status;index:idx_diagnosis_status_leased,priority:1;index:idx_diagnosis_status_updated,priority:1" json:"status"`
	// ParamsJSON 目标过滤条件（pid/cgroup/container/iface）与采样频率等；
	// 只承载参数值，不承载任何可执行内容。
	ParamsJSON string `gorm:"type:text" json:"-"`
	// DurationSec 采样时长上限：节点侧到点必须停止采样并卸载探针。
	DurationSec int `gorm:"not null;default:60" json:"duration_sec"`
	// AttemptID 重试代次（1 起步），节点按 (task_id, attempt_id) 幂等去重。
	AttemptID int `gorm:"not null;default:1" json:"attempt_id"`
	// RiskLevel 模板风险级别（审计与审批展示用）。
	RiskLevel string `gorm:"size:16;not null;default:low" json:"risk_level"`
	// RequiredCapability 节点执行所需能力标记（关联 manage-agent#6）；
	// 节点侧按自身能力本地把关，缺能力时按 failed 回传。
	RequiredCapability string `gorm:"size:64" json:"required_capability"`
	// CapabilityState 创建时能力门禁结论（issue #74，Capability* 常量）；
	// 空串 = 模板无能力要求（历史行同形）。
	CapabilityState string `gorm:"size:16" json:"capability_state"`
	Summary         string `gorm:"size:255" json:"summary"`
	Message         string `gorm:"size:512" json:"message"`
	// ResultJSON 内联结构化证据（延迟分布摘要/Top 阻塞栈/异常事件），
	// 有字节上限（conf.Diagnosis.MaxEvidenceBytes）；大体积火焰图走制品。
	ResultJSON string `gorm:"column:result;type:text" json:"-"`
	// ArtifactID 是大型制品（火焰图/profile）在 artifacts CAS 的引用，
	// 经既有分片上传通道落盘，不受命令 stdout 截断上限约束。
	ArtifactID       uint64 `gorm:"default:0" json:"artifact_id"`
	ArtifactSHA256   string `gorm:"size:64" json:"artifact_sha256"`
	ArtifactBytes    int64  `json:"artifact_bytes"`
	ArtifactTTLHours int    `json:"artifact_ttl_hours"`
	// ActualRuntimeMs 节点侧实际采样时长（与 DurationSec 的差值是超时/取消的证据）。
	ActualRuntimeMs int64 `json:"actual_runtime_ms"`
	// UnloadConfirmed 节点已确认卸载探针（取消/超时对账的收敛标记）。
	UnloadConfirmed bool       `json:"unload_confirmed"`
	UnloadedAt      *time.Time `json:"unloaded_at,omitempty"`
	ApprovedByID    uint64     `gorm:"not null;default:0" json:"approved_by_id"`
	ApprovedByName  string     `gorm:"size:64" json:"approved_by_name"`
	OperatorID      uint64     `gorm:"not null;default:0" json:"operator_id"`
	OperatorName    string     `gorm:"size:64" json:"operator_name"`
	LeasedAt        *time.Time `gorm:"index:idx_diagnosis_status_leased,priority:2" json:"leased_at,omitempty"`
	StartedAt       *time.Time `json:"started_at,omitempty"`
	FinishedAt      *time.Time `json:"finished_at,omitempty"`
	CreatedAt       time.Time  `gorm:"index" json:"created_at"`
	UpdatedAt       time.Time  `gorm:"index:idx_diagnosis_status_updated,priority:2" json:"updated_at"`
}

func (DiagnosisTask) TableName() string { return "diagnosis_tasks" }
