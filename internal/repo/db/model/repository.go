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
	ID            uint64    `gorm:"primaryKey" json:"id"`
	ProjectID     uint64    `gorm:"not null;uniqueIndex:uk_project_mirror;uniqueIndex:uk_project_name" json:"project_id"`
	Name          string    `gorm:"size:128;not null;uniqueIndex:uk_project_name" json:"name"`
	PackageFormat string    `gorm:"size:8;not null;index" json:"package_format"`
	Arch          string    `gorm:"size:32;not null" json:"arch"`
	MirrorPath    string    `gorm:"size:255;not null;uniqueIndex:uk_project_mirror" json:"mirror_path"`
	Description   string    `gorm:"size:512" json:"description"`
	Status        string    `gorm:"size:16;not null;default:enabled" json:"status"`
	CreatedAt     time.Time `json:"created_at"`
	UpdatedAt     time.Time `json:"updated_at"`
}

func (Repository) TableName() string {
	return "repositories"
}

// UpstreamSource 仓库的上游源（rpm 仓库的 baseurl / deb 仓库的 deb 行）。
type UpstreamSource struct {
	ID           uint64    `gorm:"primaryKey" json:"id"`
	RepositoryID uint64    `gorm:"not null;index" json:"repository_id"`
	Name         string    `gorm:"size:128;not null" json:"name"`
	URL          string    `gorm:"size:512;not null" json:"url"`
	Enabled      bool      `gorm:"not null;default:true" json:"enabled"`
	CreatedAt    time.Time `json:"created_at"`
}

func (UpstreamSource) TableName() string {
	return "upstream_sources"
}

// 仓库任务类型与状态。
const (
	TaskTypeRepositoryCheck = "repository_check"
	TaskTypeRepositorySync  = "repository_sync"

	TaskStatusSuccess = "success"
	TaskStatusPartial = "partial"
	TaskStatusFailed  = "failed"
)

// RepositoryTask 仓库操作任务记录；sync / publish 后续复用同一结构。
type RepositoryTask struct {
	ID           uint64    `gorm:"primaryKey" json:"id"`
	RepositoryID uint64    `gorm:"not null;index" json:"repository_id"`
	Type         string    `gorm:"size:32;not null;index" json:"type"`
	Status       string    `gorm:"size:16;not null;index" json:"status"`
	Summary      string    `gorm:"size:255" json:"summary"`
	Detail       string    `gorm:"type:text" json:"detail"`
	Total        int32     `gorm:"not null;default:0" json:"total"`
	Succeeded    int32     `gorm:"not null;default:0" json:"succeeded"`
	Failed       int32     `gorm:"not null;default:0" json:"failed"`
	CreatedAt    time.Time `json:"created_at"`
	FinishedAt   time.Time `json:"finished_at"`
}

func (RepositoryTask) TableName() string {
	return "repository_tasks"
}

// RepositoryPackage 同步得到的包索引（目前 RPM 的 primary 元数据）。
type RepositoryPackage struct {
	ID           uint64 `gorm:"primaryKey" json:"id"`
	RepositoryID uint64 `gorm:"not null;uniqueIndex:uk_repo_pkg;index" json:"repository_id"`
	Name         string `gorm:"size:128;not null;uniqueIndex:uk_repo_pkg;index" json:"name"`
	Version      string `gorm:"size:64;not null;uniqueIndex:uk_repo_pkg" json:"version"`
	Release      string `gorm:"size:64;not null;uniqueIndex:uk_repo_pkg" json:"release"`
	Arch         string `gorm:"size:32;not null;uniqueIndex:uk_repo_pkg;index" json:"arch"`
	Location     string `gorm:"size:512" json:"location"`
	ChecksumType string `gorm:"size:16" json:"checksum_type"`
	Checksum     string `gorm:"size:128" json:"checksum"`
	Size         int64  `json:"size"`
	Summary      string `gorm:"size:512" json:"summary"`
}

func (RepositoryPackage) TableName() string {
	return "repository_packages"
}
