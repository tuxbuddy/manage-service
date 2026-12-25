package model

import "time"

// 软件包格式：从第一天就显式区分，后续同步/发布/节点安装按格式分流。
const (
	PackageFormatRPM = "rpm"
	PackageFormatDEB = "deb"
)

// 仓库状态。
const (
	RepositoryStatusEnabled  = "enabled"
	RepositoryStatusDisabled = "disabled"
)

// Repository 项目下的私有软件仓库。
type Repository struct {
	ID              uint64 `gorm:"primaryKey" json:"id"`
	ProjectID       uint64 `gorm:"not null;uniqueIndex:uk_project_mirror;uniqueIndex:uk_project_name" json:"project_id"`
	Name            string `gorm:"size:128;not null;uniqueIndex:uk_project_name" json:"name"`
	PackageFormat   string `gorm:"size:8;not null;index" json:"package_format"`
	Arch            string `gorm:"size:32;not null" json:"arch"`
	MirrorPath      string `gorm:"size:255;not null;uniqueIndex:uk_project_mirror" json:"mirror_path"`
	Description     string `gorm:"size:512" json:"description"`
	Status          string `gorm:"size:16;not null;default:enabled" json:"status"`
	IncludePackages string `gorm:"type:text" json:"include_packages,omitempty"`
	ExcludePackages string `gorm:"type:text" json:"exclude_packages,omitempty"`
	// 旧控制面仓库元数据；新系统保留这些列以兼容旧契约和展示。
	SystemProduct         string    `gorm:"size:128" json:"system_product"`
	ProductVersion        string    `gorm:"size:64" json:"product_version"`
	RepoType              string    `gorm:"size:32" json:"type"`
	GPGPolicy             string    `gorm:"size:32" json:"gpg_policy"`
	SyncMode              string    `gorm:"size:32" json:"sync_mode"`
	BandwidthLimitBytes   int64     `gorm:"not null;default:0" json:"bandwidth_limit_bytes"`
	MaxParallelDownloads  int       `gorm:"not null;default:0" json:"max_parallel_downloads"`
	MetadataSigningKeyRef string    `gorm:"size:128" json:"metadata_signing_key_ref"`
	AllowUpload           bool      `gorm:"not null" json:"allow_upload"`
	PrimaryStorageNodeID  string    `gorm:"size:64" json:"primary_storage_node_id"`
	CreatedAt             time.Time `json:"created_at"`
	UpdatedAt             time.Time `json:"updated_at"`
}

func (Repository) TableName() string {
	return "repositories"
}

// UpstreamSource 仓库的上游源（rpm 仓库的 baseurl / deb 仓库的 deb 行）。
type UpstreamSource struct {
	ID            uint64    `gorm:"primaryKey" json:"id"`
	RepositoryID  uint64    `gorm:"not null;index" json:"repository_id"`
	Name          string    `gorm:"size:128;not null" json:"name"`
	URL           string    `gorm:"size:512;not null" json:"url"`
	PackageFormat string    `gorm:"size:8" json:"package_format"`
	Arch          string    `gorm:"size:32" json:"arch"`
	Description   string    `gorm:"size:512" json:"description"`
	Enabled       bool      `gorm:"not null;default:true" json:"enabled"`
	CreatedAt     time.Time `json:"created_at"`
	UpdatedAt     time.Time `json:"updated_at"`
}

func (UpstreamSource) TableName() string {
	return "upstream_sources"
}

// 仓库任务类型与状态。
const (
	TaskTypeRepositoryCheck      = "repository_check"
	TaskTypeRepositorySync       = "repository_sync"
	TaskTypeRepositoryPublish    = "repository_publish"
	TaskTypeRepositoryDistribute = "repository_distribute"
	TaskTypeRepositoryMigrate    = "repository_migrate"

	TaskStatusPending  = "pending"
	TaskStatusRunning  = "running"
	TaskStatusSuccess  = "success"
	TaskStatusPartial  = "partial"
	TaskStatusFailed   = "failed"
	TaskStatusCanceled = "canceled"
)

// RepositoryTask 仓库操作任务记录；sync / publish 后续复用同一结构。
// 任务触发方式（原版任务总览的「触发方式」列）。
const (
	TaskTriggerManual   = "manual"
	TaskTriggerSchedule = "schedule"
	TaskTriggerNode     = "node"
)

type RepositoryTask struct {
	ID           uint64 `gorm:"primaryKey" json:"id"`
	RepositoryID uint64 `gorm:"not null;index" json:"repository_id"`
	// ProjectID/StorageNodeID 支持旧项目级节点任务（repository_id=0）。
	ProjectID     uint64 `gorm:"not null;default:0;index" json:"project_id"`
	StorageNodeID uint64 `gorm:"not null;default:0;index" json:"storage_node_id"`
	Type          string `gorm:"size:32;not null;index" json:"type"`
	Status        string `gorm:"size:16;not null;index;index:idx_repo_task_status_finished,priority:1" json:"status"`
	Summary       string `gorm:"size:255" json:"summary"`
	Detail        string `gorm:"type:text" json:"detail"`
	Total         int32  `gorm:"not null;default:0" json:"total"`
	Succeeded     int32  `gorm:"not null;default:0" json:"succeeded"`
	Failed        int32  `gorm:"not null;default:0" json:"failed"`
	// StartedAt 是任务真正开始执行的时间（pending 任务在节点领取后才写入）；
	// TriggerSource 记录触发方式：manual / schedule / node。
	// 列名用 trigger_source：trigger 是 SQL 保留字（SQLite/PG 都会撞）。
	StartedAt     *time.Time `json:"started_at,omitempty"`
	TriggerSource string     `gorm:"size:16" json:"trigger,omitempty"`
	// FencingToken 是执行时持有的仓库控制面租约 fencing token（0 = 未走租约）；
	// 旧持有者租约被接管后，凭 token 可识别并拒绝其迟到写入。
	FencingToken uint64    `gorm:"not null;default:0" json:"fencing_token,omitempty"`
	CreatedAt    time.Time `json:"created_at"`
	// FinishedAt 指针化（ms#118）：任务创建时未完成，非指针零值会被
	// GORM 写成 '0000-00-00 00:00:00'，被 MySQL 8.4 严格模式拒绝
	//（Error 1292）；SQLite 宽容导致该问题只在 MySQL 口径暴露。
	// 与 repository_node_task.go 的 *time.Time 模式一致。
	FinishedAt *time.Time `gorm:"index:idx_repo_task_status_finished,priority:2" json:"finished_at"`
}

func (RepositoryTask) TableName() string {
	return "repository_tasks"
}

// RepositoryPackage 同步得到的包索引（目前 RPM 的 primary 元数据）。
// metadata_path 指向镜像目录中保存的上游原始包元数据（rpm primary 段落 / deb822 段落），
// 发布时据此重新生成 repomd / Packages，避免丢失 provides/requires 等信息。
type RepositoryPackage struct {
	ID               uint64 `gorm:"primaryKey" json:"id"`
	RepositoryID     uint64 `gorm:"not null;uniqueIndex:uk_repo_pkg;index" json:"repository_id"`
	Name             string `gorm:"size:128;not null;uniqueIndex:uk_repo_pkg;index" json:"name"`
	Version          string `gorm:"size:64;not null;uniqueIndex:uk_repo_pkg" json:"version"`
	Release          string `gorm:"size:64;not null;uniqueIndex:uk_repo_pkg" json:"release"`
	Epoch            string `gorm:"size:16" json:"epoch"`
	Arch             string `gorm:"size:32;not null;uniqueIndex:uk_repo_pkg;index" json:"arch"`
	Location         string `gorm:"size:512" json:"location"`
	UpstreamURL      string `gorm:"size:1024" json:"upstream_url"`
	ChecksumType     string `gorm:"size:16" json:"checksum_type"`
	Checksum         string `gorm:"size:128" json:"checksum"`
	Size             int64  `json:"size"`
	Summary          string `gorm:"size:512" json:"summary"`
	MetadataPath     string `gorm:"size:512" json:"metadata_path"`
	Origin           string `gorm:"size:16;not null;default:sync;index" json:"origin"`
	Suite            string `gorm:"size:64;index" json:"suite"`
	Component        string `gorm:"size:64;index" json:"component"`
	Quarantined      bool   `gorm:"not null;default:false;index" json:"quarantined"`
	QuarantineReason string `gorm:"size:512" json:"quarantine_reason"`
	// CreatedAt 入库时间（原版仓库详情的「入库时间」列）。
	// 历史数据没有这个值，AutoMigrate 后为零值，界面显示 '-'，不伪造时间。
	CreatedAt time.Time `json:"created_at"`
}

func (RepositoryPackage) TableName() string {
	return "repository_packages"
}

// 发布版本状态。
const (
	RevisionStatusPublished = "published"
	// RevisionStatusLegacy 是从旧控制面迁移来的历史版本：只保留元数据，文件需重新同步。
	RevisionStatusLegacy = "legacy"
)

// RepositoryRevision 是不可变的发布版本：一次 publish 生成一套 repomd / Release。
type RepositoryRevision struct {
	ID             uint64 `gorm:"primaryKey" json:"id"`
	RepositoryID   uint64 `gorm:"not null;uniqueIndex:uk_repo_revision" json:"repository_id"`
	RevisionKey    string `gorm:"size:64;not null;uniqueIndex:uk_repo_revision" json:"revision_key"`
	Status         string `gorm:"size:16;not null;default:published" json:"status"`
	PackageFormat  string `gorm:"size:8;not null" json:"package_format"`
	PackageCount   int32  `gorm:"not null;default:0" json:"package_count"`
	Signed         bool   `gorm:"not null;default:false" json:"signed"`
	SigningKeyID   string `gorm:"size:64" json:"signing_key_id"`
	SigningKeyName string `gorm:"size:64" json:"signing_key_name"`
	MetadataSHA256 string `gorm:"size:64" json:"metadata_sha256"`
	ManifestSHA256 string `gorm:"size:64" json:"manifest_sha256"`
	// FencingToken 记录发布时持有的仓库租约 fencing token（0 = 未走租约）。
	FencingToken uint64    `gorm:"not null;default:0" json:"fencing_token,omitempty"`
	CreatedAt    time.Time `json:"created_at"`
}

func (RepositoryRevision) TableName() string {
	return "repository_revisions"
}

// 节点分发状态。
const (
	DistributionPending = "pending"
	DistributionApplied = "applied"
	DistributionFailed  = "failed"
	// DistributionLegacy 是旧控制面历史分发记录，不参与 agent 拉取。
	DistributionLegacy = "legacy"
)

// RepositoryDistribution 表示“把某个发布版本下发给某个节点”的期望状态；
// agent 通过 HTTP 拉取并 ack 后更新状态。
type RepositoryDistribution struct {
	ID           uint64    `gorm:"primaryKey" json:"id"`
	RepositoryID uint64    `gorm:"not null;index;uniqueIndex:uk_distribution_target" json:"repository_id"`
	RevisionID   uint64    `gorm:"not null;uniqueIndex:uk_distribution_target" json:"revision_id"`
	AgentID      uint64    `gorm:"not null;index;uniqueIndex:uk_distribution_target" json:"agent_id"`
	Status       string    `gorm:"size:16;not null;default:pending;index" json:"status"`
	Message      string    `gorm:"size:512" json:"message"`
	CreatedAt    time.Time `json:"created_at"`
	UpdatedAt    time.Time `json:"updated_at"`
}

func (RepositoryDistribution) TableName() string {
	return "repository_distributions"
}
