package model

import "time"

// Cluster 项目下的集群分组，对齐旧 footstone 的 cluster 语义。
type Cluster struct {
	ID          uint64    `gorm:"primaryKey" json:"id"`
	ProjectID   uint64    `gorm:"not null;index;uniqueIndex:uk_project_cluster_name" json:"project_id"`
	Name        string    `gorm:"size:128;not null;index;uniqueIndex:uk_project_cluster_name" json:"name"`
	Description string    `gorm:"size:512" json:"description"`
	CreatedAt   time.Time `json:"created_at"`
	UpdatedAt   time.Time `json:"updated_at"`
}

func (Cluster) TableName() string {
	return "clusters"
}
