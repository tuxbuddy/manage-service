package model

import "time"

// 基线发现状态（与漏洞发现同语义）。
const (
	BaselineStatusOpen     = "open"
	BaselineStatusResolved = "resolved"
)

// 基线扫描引擎白名单（与插件侧 engine 字段一致，ingest 层校验）。
const (
	BaselineEngineOscap = "oscap"
	BaselineEngineLynis = "lynis"
)

// BaselineFinding 一次基线扫描得到的节点级不合规项（安全防护 epic 一期，
// TuxBuddy#35 / manage-service#116）。
//
// 数据来源：baseline-scanner 插件（manage-agent#126）经 data_type=45 上报
// 的全量发现（只含 fail/warning/suggestion，不报通过项）。唯一键
// (agent_id, baseline_id, engine) 幂等：同节点同引擎反复扫描只保留一行，
// 靠 first/last_seen 记录存续；engine 入键——oscap 与 Lynis 的规则体系
// 互不覆盖，各自独立对账。
type BaselineFinding struct {
	ID uint64 `gorm:"primaryKey" json:"id"`
	// ProjectID 冗余自 agent 归属，列表/统计按项目过滤免 join。
	ProjectID uint64 `gorm:"not null;index" json:"project_id"`
	AgentID   uint64 `gorm:"not null;uniqueIndex:uk_baseline_finding;index" json:"agent_id"`
	// BaselineID 是规则稳定标识（oscap = 规则 id；lynis = 测试编号如
	// AUTH-9283）。oscap 侧已裁掉 xccdf_org.ssgproject.content_rule_ 前缀。
	BaselineID string `gorm:"size:128;not null;uniqueIndex:uk_baseline_finding;index" json:"baseline_id"`
	// Title 是人类可读描述（oscap 规则 title / lynis warning|suggestion 文本）。
	Title string `gorm:"size:512;not null" json:"title"`
	// Severity 归一为 HIGH/MEDIUM/LOW/UNKNOWN（基线扫描不产生 CRITICAL）。
	Severity string `gorm:"size:16;not null;default:UNKNOWN;index" json:"severity"`
	// Engine oscap|lynis；同机不同引擎的发现独立对账。
	Engine string `gorm:"size:16;not null;uniqueIndex:uk_baseline_finding;index" json:"engine"`
	// Remediation 修复建议（oscap 规则 rationale / lynis 文本即建议）。
	Remediation string `gorm:"type:text" json:"remediation,omitempty"`
	Category    string `gorm:"size:32;index" json:"category"`
	Source      string `gorm:"size:16;not null;default:plugin-baseline" json:"source"`
	Status      string `gorm:"size:16;not null;default:open;index" json:"status"`
	// FirstSeenAt 首次发现；LastSeenAt 最近一次扫描仍在不合规；ResolvedAt
	// 最近一次扫描未再出现（已整改或规则不再覆盖）的时间。
	FirstSeenAt time.Time  `json:"first_seen_at"`
	LastSeenAt  time.Time  `json:"last_seen_at"`
	ResolvedAt  *time.Time `json:"resolved_at,omitempty"`
	CreatedAt   time.Time  `json:"created_at"`
	UpdatedAt   time.Time  `json:"updated_at"`
}

func (BaselineFinding) TableName() string { return "baseline_findings" }

// 基线扫描任务状态（与漏洞扫描同语义）。
const (
	BaselineScanRunning = "running"
	BaselineScanSuccess = "success"
	BaselineScanPartial = "partial"
	BaselineScanFailed  = "failed"
)

// BaselineScanRun 一次基线扫描的执行记录（手动触发或定时调度）。
//
// 与漏洞扫描不同：基线扫描在节点侧执行（插件 cron 或控制面触发的 ops
// plugin_action），控制面只下发触发与对账发现，因此扫描记录的终态由
// ops 任务回执推导（OpsTaskID 关联）；发现差量计数不入 run——发现经
// data_type=45 异步到账，与任务回执解耦。
type BaselineScanRun struct {
	ID uint64 `gorm:"primaryKey" json:"id"`
	// ProjectID 作用域。
	ProjectID uint64 `gorm:"not null;index" json:"project_id"`
	// Trigger 记录触发方式：manual / schedule。
	Trigger string `gorm:"size:16;not null;default:manual" json:"trigger"`
	Status  string `gorm:"size:16;not null;default:running;index" json:"status"`
	// OpsTaskID 是触发的 ops plugin_action 任务 ID（schedule 触发同样走
	// ops 通道，多任务时取首个；0 = 无关联任务）。
	OpsTaskID uint64 `gorm:"index" json:"ops_task_id"`
	// AgentsTotal 参与触发的节点数；AgentsScanned 回执成功的节点数；
	// AgentsFailed 失败/超时数。
	AgentsTotal   int32     `gorm:"not null;default:0" json:"agents_total"`
	AgentsScanned int32     `gorm:"not null;default:0" json:"agents_scanned"`
	AgentsFailed  int32     `gorm:"not null;default:0" json:"agents_failed"`
	Message       string    `gorm:"size:512" json:"message"`
	StartedAt     time.Time `json:"started_at"`
	FinishedAt    time.Time `json:"finished_at"`
	CreatedAt     time.Time `json:"created_at"`
}

func (BaselineScanRun) TableName() string { return "baseline_scan_runs" }
