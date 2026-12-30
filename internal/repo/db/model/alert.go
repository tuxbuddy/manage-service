package model

import "time"

// 内核异常告警与 L1→L2 自动诊断联动（issue #10）：
//
//   - AlertRule 描述「什么算异常」：触发源（内核事件 / eBPF 直方图分位数）、
//     阈值、持续窗口、严重级与 kind 过滤，以及命中后的联动动作；
//   - AlertInstance 是一次真实触发的告警记录（状态机：firing → diagnosing
//     → firing → resolved / closed），同一规则 + 同一节点 + 同一目标在告警存续期内只保留一条
//     开口记录（去重），冷却期由评估引擎把关。
//
// 自动联动（L1 → L2）的安全边界：规则只能引用诊断白名单模板
// （diagnosis_tasks 的模板注册表），高危模板一律不允许自动下发；
// 全局开关 ALERT_AUTODIAG_ENABLED 缺省关闭，规则显式 AutoDiagnose=true
// 且全局开关打开时才会自动创建限时诊断任务。

// 告警规则触发源。
const (
	// AlertSourceEvent 内核事件（bpf_kernel_events，如 memory.oom）。
	AlertSourceEvent = "event"
	// AlertSourceHistogram eBPF 直方图分位数（bpf_histogram_buckets，如 sched.runqlat）。
	AlertSourceHistogram = "histogram"
	// AlertSourceMetric 指标序列阈值（metric_samples，如 disk_health.smart.offline_uncorrectable，
	// issue #37）：窗口内按 Comparator 判定（above/below/growth），用于坏盘
	// SMART 超阈、Pending 增长、kmsg IO error 突增、温度越界等规则。
	AlertSourceMetric = "metric"
	// AlertSourceExternal 外部平台入站告警（issue #38，Alertmanager / Prometheus
	// 推送）：只作为告警实例的来源标注，不是规则触发源（规则校验仍只接受
	// event/histogram/metric）。
	AlertSourceExternal = "external"
)

// 指标规则比较符（source=metric 专用；其余触发源必须留空）。
const (
	// AlertComparatorAbove 窗口最大值 > 阈值（超阈；如 SMART 不可纠正扇区、温度上限）。
	AlertComparatorAbove = "above"
	// AlertComparatorBelow 窗口最小值 < 阈值（跌破下界；如温度下限）。
	AlertComparatorBelow = "below"
	// AlertComparatorGrowth 窗口内（末样本 − 首样本）> 阈值（增长量；如 Pending 增长）。
	AlertComparatorGrowth = "growth"
)

// 告警实例状态（对齐 issue #10 状态机；notified 不是独立状态，
// 通知结果记录在 NotifiedAt / NotifyError 字段上）。
const (
	AlertStateFiring     = "firing"     // 命中，未联动或联动未发起
	AlertStateDiagnosing = "diagnosing" // 已自动下发限时诊断任务
	AlertStateResolved   = "resolved"   // 新样本或上游确认恢复
	AlertStateClosed     = "closed"     // 人工关闭，不代表恢复
	AlertStateFailed     = "failed"     // 兼容旧版终态
)

// AlertRule 一条内核异常告警规则（项目维度管理，评估按项目内 agent 圈定）。
type AlertRule struct {
	ID        uint64 `gorm:"primaryKey" json:"id"`
	ProjectID uint64 `gorm:"not null;index" json:"project_id"`
	Name      string `gorm:"size:128;not null" json:"name"`
	// Only a change to the actual detection condition starts a new version.
	ConditionVersion uint64 `gorm:"not null;default:0" json:"-"`
	// GroupBy 是指标资源标签。容器指标默认按 container_id 独立判定。
	GroupBy         string     `gorm:"size:32;not null;default:''" json:"group_by"`
	LastEvaluatedAt *time.Time `json:"last_evaluated_at,omitempty"`
	LastEvaluation  string     `gorm:"size:24" json:"last_evaluation,omitempty"`
	// Source 触发源：event（内核事件）| histogram（直方图分位数）。
	Source string `gorm:"size:16;not null" json:"source"`
	// Kind 触发对象：事件 kind（memory.oom / net.skb_drop）或直方图 kind
	// （sched.runqlat / blockio.latency），与 bpf-event/v1 遥测 kind 一致。
	Kind string `gorm:"size:64;not null;index" json:"kind"`
	// Severity 事件源最低严重级（info < warning < critical；空 = 不过滤）。
	Severity string `gorm:"size:16" json:"severity,omitempty"`
	// Quantile 直方图源参与比较的分位数（p50/p95/p99；空 = p99）。
	Quantile string `gorm:"size:8" json:"quantile,omitempty"`
	// Comparator 指标源比较符（issue #37：above | below | growth；空 = above）。
	// above = 窗口最大值 ≥ 阈值；below = 窗口最小值 ≤ 阈值；
	// growth = 窗口内（末样本 − 首样本）≥ 阈值（净增长量）。仅 metric 源使用。
	Comparator string `gorm:"size:8" json:"comparator,omitempty"`
	// EvidenceKind 指标源命中时回溯的证据事件 kind（issue #37，仅 metric 源；
	// 空 = 不挂接证据）。必须在共享 bpf-event kind 表内（如 disk.smart /
	// blockio.error / memory.edac）；命中时把窗口内该 kind 的内核事件
	// event_id + artifact_ref 写入告警实例的 evidence 字段供控制台回溯。
	EvidenceKind string `gorm:"size:64" json:"evidence_kind,omitempty"`
	// Threshold 阈值：直方图 = 分位数阈值（单位与遥测 kind 一致）；
	// 事件 = 聚合窗口内的事件计数下限（缺省 1，即「出现即触发」）；
	// 指标 = 比较阈值（必须 > 0，语义见 Comparator：达到即命中）。
	Threshold float64 `gorm:"not null;default:1" json:"threshold"`
	// DurationSec 持续窗口（秒）：直方图 = 阈值需在该窗口内持续成立；
	// 事件 = 计数聚合窗口。0 = 缺省 300。
	DurationSec int `gorm:"not null;default:0" json:"duration_sec"`
	// AutoDiagnose 命中后自动创建限时诊断任务（L1→L2 联动）。仍受全局
	// ALERT_AUTODIAG_ENABLED 门控（缺省 false）；高危模板在规则创建时即拒绝。
	AutoDiagnose bool `gorm:"not null;default:false" json:"auto_diagnose"`
	// Template 联动诊断模板（白名单校验；空 = 按异常类别缺省映射）。
	Template string `gorm:"size:32" json:"template,omitempty"`
	// DiagnosisDurationSec 联动诊断任务的采样时长上限（0 = 60；
	// 诊断域按模板/全局上限二次封顶）。
	DiagnosisDurationSec int `gorm:"not null;default:0" json:"diagnosis_duration_sec"`
	// CooldownSec 同一节点的冷却窗口（秒）；0 = 取全局缺省（1800）。
	// 冷却期内同一规则 + 节点重复异常不重复创建告警 / 不重复下发诊断。
	CooldownSec   int       `gorm:"not null;default:0" json:"cooldown_sec"`
	Enabled       bool      `gorm:"not null;default:true;index" json:"enabled"`
	CreatedByID   uint64    `gorm:"not null;default:0" json:"created_by_id"`
	CreatedByName string    `gorm:"size:64" json:"created_by_name"`
	CreatedAt     time.Time `json:"created_at"`
	UpdatedAt     time.Time `json:"updated_at"`
}

func (AlertRule) TableName() string { return "alert_rules" }

// AlertInstance 一次真实触发的告警（去重粒度：规则 + 节点 + 目标）。
type AlertInstance struct {
	IncidentID  uint64 `gorm:"not null;default:0;index" json:"incident_id,omitempty"`
	Environment string `gorm:"size:128" json:"environment,omitempty"`
	ID          uint64 `gorm:"primaryKey" json:"id"`
	RuleID      uint64 `gorm:"not null;index:idx_alert_dedup,priority:1" json:"rule_id"`
	RuleName    string `gorm:"size:128" json:"rule_name"`
	ProjectID   uint64 `gorm:"not null;index" json:"project_id"`
	AgentID     uint64 `gorm:"not null;index:idx_alert_dedup,priority:2" json:"agent_id"`
	// ResourceID 稳定资源标识（agent uuid，issue #6 桥接点）。
	ResourceID string `gorm:"size:64;index" json:"resource_id"`
	Kind       string `gorm:"size:64;not null" json:"kind"`
	Source     string `gorm:"size:16;not null" json:"source"`
	Severity   string `gorm:"size:16" json:"severity,omitempty"`
	// Value 触发时的观测值（事件计数 / 分位数，单位同遥测）。
	Value            float64 `json:"value"`
	Threshold        float64 `json:"threshold"`
	ConditionVersion uint64  `gorm:"not null;default:0" json:"-"`
	// 标签值按原值精确绑定，旧行缺省为空，仅代表节点。
	TargetLabel        string     `gorm:"size:32;not null;default:''" json:"target_label"`
	TargetValue        string     `gorm:"size:192;not null;default:''" json:"target_value"`
	EvaluationStatus   string     `gorm:"size:24;not null;default:''" json:"evaluation_status"`
	LastSampleUnix     int64      `gorm:"not null;default:0" json:"last_sample_unix,omitempty"`
	DiagnosisStatus    string     `gorm:"size:24" json:"diagnosis_status,omitempty"`
	ResolutionReason   string     `gorm:"size:24" json:"resolution_reason,omitempty"`
	ClosedAt           *time.Time `json:"closed_at,omitempty"`
	ClosedByID         uint64     `gorm:"not null;default:0" json:"closed_by_id,omitempty"`
	CloseReason        string     `gorm:"size:256" json:"close_reason,omitempty"`
	ClosedByName       string     `gorm:"size:64" json:"closed_by_name,omitempty"`
	VerificationTaskID uint64     `gorm:"-" json:"verification_task_id,omitempty"`
	// State firing | diagnosing | resolved | closed | failed。
	// 去重查询按 (rule_id, agent_id, state) 命中 idx_alert_dedup。
	State string `gorm:"size:16;not null;index:idx_alert_dedup,priority:3;index" json:"state"`
	// DiagnosisTaskID 联动诊断任务（0 = 未联动；人工告警不关联任务）。
	DiagnosisTaskID uint64 `gorm:"index" json:"diagnosis_task_id"`
	// SuppressedReason 命中后未自动下发诊断的原因
	// （auto_diagnosis_disabled / high_risk_requires_manual /
	// node_concurrency_limit / global_concurrency_limit /
	// agent_not_dispatchable / diagnosis_create_failed 等）。
	SuppressedReason string `gorm:"size:128" json:"suppressed_reason,omitempty"`
	Summary          string `gorm:"type:text" json:"summary"`
	// DetailJSON 触发证据快照（分位数时间片 / 事件样本 id），有界存储。
	DetailJSON string `gorm:"type:text" json:"-"`
	// EvidenceJSON 结构化证据回溯引用（issue #37 判据 1）：命中时关联的
	// evidence 记录（bpf_kernel_events 的 event_id + artifact_ref）与触发
	// 该告警的指标样本（metric + value + ts），控制台详情按此回溯取证。
	EvidenceJSON string `gorm:"type:text" json:"evidence,omitempty"`
	// Fingerprint 外部告警幂等指纹（issue #38）：Alertmanager / Prometheus
	// 推送按此去重——同指纹开口告警只更新不重建；内部规则告警恒为空。
	Fingerprint string `gorm:"size:64;index" json:"fingerprint,omitempty"`
	// NotifiedAt / NotifyError Webhook 通知结果（通知失败不吞告警，
	// 错误留痕供排查；控制台告警列表始终可见）。
	NotifiedAt  *time.Time `json:"notified_at,omitempty"`
	NotifyError string     `gorm:"size:255" json:"notify_error,omitempty"`
	AckedByID   uint64     `gorm:"not null;default:0" json:"acked_by_id"`
	AckedByName string     `gorm:"size:64" json:"acked_by_name,omitempty"`
	AckedAt     *time.Time `json:"acked_at,omitempty"`
	// MissRounds 自动恢复判定（#97，ALERT_AUTO_RESOLVE 开启时使用）：连续
	// N 轮有不同的新鲜正常样本才可恢复。缺测、错误和异常均打断计数。
	MissRounds int `gorm:"not null;default:0" json:"-"`
	// FiredAt 触发时间（冷却窗口与去重的时间基准）。
	FiredAt    time.Time  `gorm:"not null;index" json:"fired_at"`
	ResolvedAt *time.Time `json:"resolved_at,omitempty"`
	CreatedAt  time.Time  `json:"created_at"`
	UpdatedAt  time.Time  `json:"updated_at"`
}

func (AlertInstance) TableName() string { return "alert_instances" }

// AlertChannel 告警通知渠道（全局配置，仅超级管理员管理）：
// Type 取 webhook / email / dingtalk / wecom / feishu；ConfigJSON 存渠道
// 配置（含密钥/密码等敏感字段，API 输出一律脱敏）。
type AlertChannel struct {
	ChannelScope
	ID            uint64    `gorm:"primaryKey" json:"id"`
	Name          string    `gorm:"size:128;not null" json:"name"`
	Type          string    `gorm:"size:16;not null" json:"type"`
	Enabled       bool      `gorm:"not null;default:true" json:"enabled"`
	ConfigJSON    string    `gorm:"type:text" json:"-"`
	CreatedByID   uint64    `gorm:"not null;default:0" json:"created_by_id"`
	CreatedByName string    `gorm:"size:64" json:"created_by_name,omitempty"`
	CreatedAt     time.Time `json:"created_at"`
	UpdatedAt     time.Time `json:"updated_at"`
}

func (AlertChannel) TableName() string { return "alert_channels" }
