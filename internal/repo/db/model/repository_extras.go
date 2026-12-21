package model

import "time"

// RepositoryTaskLog 仓库任务的追加日志。
type RepositoryTaskLog struct {
	ID           uint64    `gorm:"primaryKey" json:"id"`
	TaskID       uint64    `gorm:"not null;index" json:"task_id"`
	RepositoryID uint64    `gorm:"not null;index" json:"repository_id"`
	Level        string    `gorm:"size:16;not null;default:info" json:"level"`
	Message      string    `gorm:"type:text;not null" json:"message"`
	CreatedAt    time.Time `json:"created_at"`
}

func (RepositoryTaskLog) TableName() string { return "repository_task_logs" }

// RepositorySyncSchedule 仓库定时同步配置。
type RepositorySyncSchedule struct {
	ID           uint64     `gorm:"primaryKey" json:"id"`
	RepositoryID uint64     `gorm:"not null;uniqueIndex" json:"repository_id"`
	IntervalSec  int        `gorm:"not null" json:"interval_sec"`
	Enabled      bool       `gorm:"not null;default:true;index" json:"enabled"`
	LastRunAt    *time.Time `json:"last_run_at,omitempty"`
	NextRunAt    time.Time  `gorm:"not null;index" json:"next_run_at"`
	CreatedAt    time.Time  `json:"created_at"`
	UpdatedAt    time.Time  `json:"updated_at"`
}

func (RepositorySyncSchedule) TableName() string { return "repository_sync_schedules" }

// RepositoryGPGKey 仓库授权公钥库存。
type RepositoryGPGKey struct {
	ID           uint64    `gorm:"primaryKey" json:"id"`
	RepositoryID uint64    `gorm:"not null;index;uniqueIndex:uk_repo_gpg_fingerprint" json:"repository_id"`
	Name         string    `gorm:"size:128;not null" json:"name"`
	Fingerprint  string    `gorm:"size:64;not null;uniqueIndex:uk_repo_gpg_fingerprint" json:"fingerprint"`
	PublicKey    string    `gorm:"type:text;not null" json:"public_key"`
	CreatedAt    time.Time `json:"created_at"`
}

func (RepositoryGPGKey) TableName() string { return "repository_gpg_keys" }

// 仓库包分片上传会话状态（open/paused 可写入分片；completing 为合并中）。
const (
	RepositoryUploadStatusOpen       = "open"
	RepositoryUploadStatusPaused     = "paused"
	RepositoryUploadStatusCompleting = "completing"
	RepositoryUploadStatusCompleted  = "completed"
)

// RepositoryUpload 仓库包分片上传会话。
type RepositoryUpload struct {
	ID           uint64    `gorm:"primaryKey" json:"id"`
	RepositoryID uint64    `gorm:"not null;index" json:"repository_id"`
	Filename     string    `gorm:"size:255;not null" json:"filename"`
	Name         string    `gorm:"size:128" json:"name"`
	Version      string    `gorm:"size:64" json:"version"`
	Release      string    `gorm:"size:64" json:"release"`
	Arch         string    `gorm:"size:32" json:"arch"`
	Size         int64     `gorm:"not null" json:"size"`
	ChunkSize    int64     `gorm:"not null" json:"chunk_size"`
	TotalChunks  int       `gorm:"not null" json:"total_chunks"`
	Status       string    `gorm:"size:16;not null;index" json:"status"`
	CreatedBy    uint64    `gorm:"not null;default:0" json:"created_by"`
	CreatedName  string    `gorm:"size:64" json:"created_name"`
	CreatedAt    time.Time `json:"created_at"`
	UpdatedAt    time.Time `json:"updated_at"`
}

func (RepositoryUpload) TableName() string { return "repository_uploads" }

// RepositoryUploadChunk 已接收的仓库包分片。
type RepositoryUploadChunk struct {
	ID       uint64 `gorm:"primaryKey" json:"id"`
	UploadID uint64 `gorm:"not null;uniqueIndex:uk_repo_upload_chunk" json:"upload_id"`
	Index    int    `gorm:"not null;uniqueIndex:uk_repo_upload_chunk" json:"index"`
	Size     int64  `gorm:"not null" json:"size"`
	Path     string `gorm:"size:512;not null" json:"-"`
}

func (RepositoryUploadChunk) TableName() string { return "repository_upload_chunks" }

// RepositoryStorageNode 仓库存储/镜像节点。
type RepositoryStorageNode struct {
	ID        uint64 `gorm:"primaryKey" json:"id"`
	ProjectID uint64 `gorm:"not null;index" json:"project_id"`
	Name      string `gorm:"size:128;not null" json:"name"`
	Kind      string `gorm:"size:16;not null;default:local" json:"kind"` // local / remote
	BaseURL   string `gorm:"size:512" json:"base_url"`
	RootPath  string `gorm:"size:512" json:"root_path"`
	// Secret 是远程仓库节点 worker 的接入令牌；只在创建时返回一次。
	Secret      string     `gorm:"size:64" json:"-"`
	Status      string     `gorm:"size:24;not null;default:unknown" json:"status"`
	Message     string     `gorm:"size:512" json:"message"`
	LastProbeAt *time.Time `json:"last_probe_at,omitempty"`
	// LastHeartbeatAt / WorkerVersion 由远程 repository-node 心跳更新。
	LastHeartbeatAt *time.Time `json:"last_heartbeat_at,omitempty"`
	WorkerVersion   string     `gorm:"size:64" json:"worker_version"`
	// 最近一次远程 publish 使用的签名密钥（节点侧库存）。
	SigningKeyID      string     `gorm:"size:64" json:"signing_key_id"`
	SigningKeyName    string     `gorm:"size:64" json:"signing_key_name"`
	SigningObservedAt *time.Time `json:"signing_observed_at,omitempty"`
	CreatedAt         time.Time  `json:"created_at"`
	UpdatedAt         time.Time  `json:"updated_at"`
}

func (RepositoryStorageNode) TableName() string { return "repository_storage_nodes" }

// RepositoryPreflightRecord 仓库节点预检记录。
type RepositoryPreflightRecord struct {
	ID           uint64    `gorm:"primaryKey" json:"id"`
	RepositoryID uint64    `gorm:"not null;index" json:"repository_id"`
	NodeID       uint64    `gorm:"not null;index" json:"node_id"`
	Status       string    `gorm:"size:16;not null" json:"status"`
	Detail       string    `gorm:"type:text" json:"detail"`
	CreatedAt    time.Time `json:"created_at"`
}

func (RepositoryPreflightRecord) TableName() string { return "repository_preflight_records" }

// RepositoryNodeEnrollment 仓库节点注册令牌。
type RepositoryNodeEnrollment struct {
	ID           uint64     `gorm:"primaryKey" json:"id"`
	RepositoryID uint64     `gorm:"not null;index" json:"repository_id"`
	NodeID       uint64     `gorm:"not null;index" json:"node_id"`
	TokenHash    string     `gorm:"size:64;not null;uniqueIndex" json:"-"`
	TokenPrefix  string     `gorm:"size:16;not null" json:"token_prefix"`
	ExpiresAt    time.Time  `gorm:"not null" json:"expires_at"`
	UsedAt       *time.Time `json:"used_at,omitempty"`
	CreatedAt    time.Time  `json:"created_at"`
}

func (RepositoryNodeEnrollment) TableName() string { return "repository_node_enrollments" }

// RepositoryInstallSource 节点安装源。
type RepositoryInstallSource struct {
	ID           uint64    `gorm:"primaryKey" json:"id"`
	RepositoryID uint64    `gorm:"not null;index" json:"repository_id"`
	Name         string    `gorm:"size:128;not null" json:"name"`
	URL          string    `gorm:"size:1024;not null" json:"url"`
	Enabled      bool      `gorm:"not null;default:true" json:"enabled"`
	CreatedAt    time.Time `json:"created_at"`
}

func (RepositoryInstallSource) TableName() string { return "repository_node_install_sources" }

// RepositoryRegistrationAllowlist 节点注册允许列表（项目级，pattern 支持 * 通配）。
type RepositoryRegistrationAllowlist struct {
	ID        uint64    `gorm:"primaryKey" json:"id"`
	ProjectID uint64    `gorm:"not null;index" json:"project_id"`
	Pattern   string    `gorm:"size:255;not null" json:"pattern"`
	Note      string    `gorm:"size:255" json:"note"`
	CreatedAt time.Time `json:"created_at"`
}

func (RepositoryRegistrationAllowlist) TableName() string {
	return "repository_node_registration_allowlists"
}

// RepositoryUpstreamProfile 仓库上游模板（product/version/channel/url 模板/过滤）。
// project_id = 0 表示平台内置模板（builtin），所有项目只读可见；
// 内置模板由启动种子写入，覆盖 OpenCloudOS/CentOS/Rocky/Alma/Ubuntu/Debian 等发行版。
type RepositoryUpstreamProfile struct {
	ID              uint64 `gorm:"primaryKey" json:"id"`
	ProjectID       uint64 `gorm:"not null;index" json:"project_id"`
	Name            string `gorm:"size:128;not null;uniqueIndex:uk_project_profile_name" json:"name"`
	SystemProduct   string `gorm:"size:128" json:"system_product"`
	ProductVersion  string `gorm:"size:64" json:"product_version"`
	Channel         string `gorm:"size:64" json:"channel"`
	URLTemplate     string `gorm:"size:2048;not null" json:"url_template"`
	PackageFormat   string `gorm:"size:8" json:"package_format"`
	Arch            string `gorm:"size:32" json:"arch"`
	IncludePackages string `gorm:"type:text" json:"include_packages,omitempty"`
	ExcludePackages string `gorm:"type:text" json:"exclude_packages,omitempty"`
	// SupportedVersions/SupportedArchitectures 是 JSON 数组：空数组表示不限制；
	// deb 模板（apt dists 目录）URL 与架构无关，architecture 留空即可。
	SupportedVersions      string    `gorm:"type:text" json:"supported_versions,omitempty"`
	SupportedArchitectures string    `gorm:"type:text" json:"supported_architectures,omitempty"`
	Description            string    `gorm:"size:1024" json:"description"`
	Builtin                bool      `gorm:"not null;default:false;index" json:"builtin"`
	Enabled                bool      `gorm:"not null;default:true" json:"enabled"`
	CreatedAt              time.Time `json:"created_at"`
	UpdatedAt              time.Time `json:"updated_at"`
}

func (RepositoryUpstreamProfile) TableName() string { return "repository_upstream_profiles" }

// RepositoryStorageDistribution 把发布版本分发到存储节点。
type RepositoryStorageDistribution struct {
	ID           uint64    `gorm:"primaryKey" json:"id"`
	RepositoryID uint64    `gorm:"not null;index;uniqueIndex:uk_repo_node_revision" json:"repository_id"`
	NodeID       uint64    `gorm:"not null;index;uniqueIndex:uk_repo_node_revision" json:"node_id"`
	RevisionID   uint64    `gorm:"not null;uniqueIndex:uk_repo_node_revision" json:"revision_id"`
	Status       string    `gorm:"size:16;not null;default:applied" json:"status"`
	Message      string    `gorm:"size:512" json:"message"`
	CreatedAt    time.Time `json:"created_at"`
	UpdatedAt    time.Time `json:"updated_at"`
}

func (RepositoryStorageDistribution) TableName() string {
	return "repository_storage_distributions"
}
