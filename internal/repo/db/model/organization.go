package model

import "time"

// BusinessHierarchy 业务层级（项目内）。
type BusinessHierarchy struct {
	ID        uint64    `gorm:"primaryKey" json:"id"`
	ProjectID uint64    `gorm:"not null;index" json:"project_id"`
	ParentID  uint64    `gorm:"not null;default:0;index" json:"parent_id"`
	Level     int       `gorm:"not null;default:1" json:"level"`
	Name      string    `gorm:"size:256;not null" json:"name"`
	Responser string    `gorm:"size:256" json:"responser"`
	ClusterID uint64    `gorm:"not null;default:0;index" json:"cluster_id"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

func (BusinessHierarchy) TableName() string { return "business_hierarchies" }

// Department 组织部门。
type Department struct {
	ID        uint64    `gorm:"primaryKey" json:"id"`
	ParentID  uint64    `gorm:"not null;default:0;index" json:"parent_id"`
	Level     int       `gorm:"not null;default:1" json:"level"`
	Name      string    `gorm:"size:256;not null" json:"name"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

func (Department) TableName() string { return "departments" }
