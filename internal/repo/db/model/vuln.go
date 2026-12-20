package model

import "time"

// 漏洞发现状态。
const (
	VulnStatusOpen     = "open"
	VulnStatusResolved = "resolved"
)

// VulnerabilityFinding 一次漏洞扫描得到的节点级漏洞条目。
//
// 数据来源：agent 已上报的 instance_packages 包清单在 service 端集中匹配
// 漏洞库（第一期 = OSV.dev querybatch），漏洞库本身从不下发 agent。
// 唯一键 (agent_id, vulnerability_id, package_name, installed_version) 幂等：
// 反复扫描对同一节点同一漏洞只保留一行，靠 first/last_seen 记录存续。
type VulnerabilityFinding struct {
	ID uint64 `gorm:"primaryKey" json:"id"`
	// ProjectID 冗余自 agent 归属，列表/统计按项目过滤免 join。
	ProjectID uint64 `gorm:"not null;index" json:"project_id"`
	AgentID   uint64 `gorm:"not null;uniqueIndex:uk_vuln_finding;index" json:"agent_id"`
	// VulnerabilityID 是漏洞库主键（OSV id，形如 GHSA-…/ALAS2-…/DLA-…）。
	VulnerabilityID string `gorm:"size:64;not null;uniqueIndex:uk_vuln_finding;index" json:"vulnerability_id"`
	// CVEID 取 aliases 里首个 CVE-* 别名（展示/检索用，可能为空）。
	CVEID string `gorm:"size:64;index" json:"cve_id"`
	// AliasesJSON 保留全部别名（JSON 数组），修复面按 CVE 关联公告时用。
	AliasesJSON string `gorm:"type:text" json:"aliases_json,omitempty"`
	Summary     string `gorm:"size:512" json:"summary"`
	// Severity 归一为 CRITICAL/HIGH/MEDIUM/LOW/UNKNOWN；OSV 的
	// database_specific.severity 缺失时落 UNKNOWN（不本地算分，口径见 #112）。
	Severity string `gorm:"size:16;not null;default:UNKNOWN;index" json:"severity"`
	// PackageName / InstalledVersion / Arch 是命中包的清单原值；
	// InstalledVersion 为 version-release 拼接（epoch 丢弃，口径见 issue #112）。
	PackageName      string `gorm:"size:128;not null;uniqueIndex:uk_vuln_finding" json:"package_name"`
	InstalledVersion string `gorm:"size:128;not null;uniqueIndex:uk_vuln_finding" json:"installed_version"`
	FixedVersion     string `gorm:"size:128" json:"fixed_version"`
	Arch             string `gorm:"size:32" json:"arch"`
	// Ecosystem 是匹配时的 OSV 生态名（Ubuntu:24.04 / Debian:12 / …），
	// 审计口径：同一漏洞在不同发行版生态各算一条。
	Ecosystem string `gorm:"size:32;index" json:"ecosystem"`
	Source    string `gorm:"size:16;not null;default:osv" json:"source"`
	Status    string `gorm:"size:16;not null;default:open;index" json:"status"`
	// FirstSeenAt 首次发现；LastSeenAt 最近一次扫描仍在；ResolvedAt 节点包
	// 清单升级后该 (漏洞,包) 组合消失的时间。
	FirstSeenAt time.Time  `json:"first_seen_at"`
	LastSeenAt  time.Time  `json:"last_seen_at"`
	ResolvedAt  *time.Time `json:"resolved_at,omitempty"`
	CreatedAt   time.Time  `json:"created_at"`
	UpdatedAt   time.Time  `json:"updated_at"`
}

func (VulnerabilityFinding) TableName() string { return "vulnerability_findings" }

// 漏洞扫描任务状态。
const (
	VulnScanRunning = "running"
	VulnScanSuccess = "success"
	VulnScanPartial = "partial"
	VulnScanFailed  = "failed"
)

// VulnScanRun 一次扫描的执行记录（手动触发或定时调度）。
type VulnScanRun struct {
	ID uint64 `gorm:"primaryKey" json:"id"`
	// ProjectID 作用域（0 = 全项目扫描，预留给调度器全局模式）。
	ProjectID uint64 `gorm:"not null;index" json:"project_id"`
	// Trigger 记录触发方式：manual / schedule（与仓库任务 trigger 同语义）。
	Trigger string `gorm:"size:16;not null;default:manual" json:"trigger"`
	Status  string `gorm:"size:16;not null;default:running;index" json:"status"`
	// AgentsTotal 参与扫描的节点数；AgentsScanned 成功完成匹配的节点数；
	// AgentsFailed 失败数（OSV 调用错误/读清单失败）。SkippedNote 汇总
	// 不参与匹配的节点及原因（生态不支持等），有界截断。
	AgentsTotal   int32 `gorm:"not null;default:0" json:"agents_total"`
	AgentsScanned int32 `gorm:"not null;default:0" json:"agents_scanned"`
	AgentsFailed  int32 `gorm:"not null;default:0" json:"agents_failed"`
	// FindingsNew/Updated/Resolved 是本次对账的差量计数。
	FindingsNew      int32     `gorm:"not null;default:0" json:"findings_new"`
	FindingsUpdated  int32     `gorm:"not null;default:0" json:"findings_updated"`
	FindingsResolved int32     `gorm:"not null;default:0" json:"findings_resolved"`
	Message          string    `gorm:"size:512" json:"message"`
	StartedAt        time.Time `json:"started_at"`
	FinishedAt       time.Time `json:"finished_at"`
	CreatedAt        time.Time `json:"created_at"`
}

func (VulnScanRun) TableName() string { return "vuln_scan_runs" }

// VulnAdvisory 是 OCSA 公告解析后的本地匹配行（issue #113）。
//
// 来源 = OpenCloudOS 安全中心 CSAF v2 API；一条 CSAF 公告按
// (产品, 包, 架构, 修复版本) 展开成多行，扫描时对 opencloudos 节点做
// 本地匹配（rpmvercmp），匹配阶段不外呼。
// 唯一键 (sa_id, product_id, package_name, arch, fixed_version, fixed_release)
// 幂等；同一 sa_id 重复入库按「先删后插」刷新，公告修订自动收敛。
type VulnAdvisory struct {
	ID uint64 `gorm:"primaryKey" json:"id"`
	// SAID 是公告编号（OCSA-2024:1112），作为 finding 的漏洞主键。
	SAID     string `gorm:"size:32;not null;uniqueIndex:uk_vuln_advisory;index" json:"sa_id"`
	CVEID    string `gorm:"size:64;not null;index" json:"cve_id"`
	Summary  string `gorm:"size:512" json:"summary"`
	Severity string `gorm:"size:16;not null;default:UNKNOWN" json:"severity"`
	// ProductID 是产品版本标识（OC8-8.10 / OC9-9.6）；匹配按主版本号。
	ProductID    string    `gorm:"size:32;not null;uniqueIndex:uk_vuln_advisory" json:"product_id"`
	PackageName  string    `gorm:"size:128;not null;uniqueIndex:uk_vuln_advisory;index" json:"package_name"`
	FixedVersion string    `gorm:"size:128;not null;uniqueIndex:uk_vuln_advisory" json:"fixed_version"`
	FixedRelease string    `gorm:"size:128;not null;uniqueIndex:uk_vuln_advisory" json:"fixed_release"`
	Arch         string    `gorm:"size:32;not null;uniqueIndex:uk_vuln_advisory" json:"arch"`
	Epoch        string    `gorm:"size:16" json:"epoch"`
	PublishedAt  time.Time `json:"published_at"`
	IngestedAt   time.Time `json:"ingested_at"`
}

func (VulnAdvisory) TableName() string { return "vuln_advisories" }
