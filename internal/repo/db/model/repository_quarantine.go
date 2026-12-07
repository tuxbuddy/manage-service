package model

import "time"

// RepositoryQuarantineRecord 记录仓库包隔离/解除的历史。
// 旧的 repository_quarantine_items 带任务/上传来源；新控制面保留
// 包快照、原因、操作人和解除时间，便于审计与追溯。
type RepositoryQuarantineRecord struct {
	ID                  uint64     `gorm:"primaryKey" json:"id"`
	RepositoryID        uint64     `gorm:"not null;index" json:"repository_id"`
	PackageID           uint64     `gorm:"not null;index" json:"package_id"`
	Name                string     `gorm:"size:255;not null" json:"name"`
	Version             string     `gorm:"size:64" json:"version"`
	Release             string     `gorm:"size:64" json:"release"`
	Arch                string     `gorm:"size:32" json:"arch"`
	Reason              string     `gorm:"size:512" json:"reason"`
	OperatorID          uint64     `gorm:"not null;default:0" json:"operator_id"`
	OperatorName        string     `gorm:"size:64" json:"operator_name"`
	CreatedAt           time.Time  `json:"created_at"`
	ReleasedAt          *time.Time `json:"released_at,omitempty"`
	ReleaseOperatorName string     `gorm:"size:64" json:"release_operator_name"`
}

func (RepositoryQuarantineRecord) TableName() string { return "repository_quarantine_records" }
