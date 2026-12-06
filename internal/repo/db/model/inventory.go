package model

import "time"

// InstancePackage 是节点上报的软件包清单（rpm / deb）。
type InstancePackage struct {
	ID          uint64    `gorm:"primaryKey" json:"id"`
	AgentID     uint64    `gorm:"not null;index:idx_instance_pkg_agent" json:"agent_id"`
	Name        string    `gorm:"size:255;not null;index" json:"name"`
	Version     string    `gorm:"size:128" json:"version"`
	Release     string    `gorm:"size:128" json:"release"`
	Arch        string    `gorm:"size:32" json:"arch"`
	Source      string    `gorm:"size:16" json:"source"`
	CollectedAt time.Time `json:"collected_at"`
}

func (InstancePackage) TableName() string { return "instance_packages" }

// InstancePatch 是节点上报的补丁/热补丁清单。
type InstancePatch struct {
	ID          uint64    `gorm:"primaryKey" json:"id"`
	AgentID     uint64    `gorm:"not null;index" json:"agent_id"`
	Kernel      string    `gorm:"size:128" json:"kernel"`
	Name        string    `gorm:"size:255;not null" json:"name"`
	Status      string    `gorm:"size:32" json:"status"`
	CollectedAt time.Time `json:"collected_at"`
}

func (InstancePatch) TableName() string { return "instance_patches" }

// InstancePlugin 是节点上的 agent 插件清单。
type InstancePlugin struct {
	ID          uint64    `gorm:"primaryKey" json:"id"`
	AgentID     uint64    `gorm:"not null;index" json:"agent_id"`
	Name        string    `gorm:"size:128;not null" json:"name"`
	Version     string    `gorm:"size:64" json:"version"`
	Status      string    `gorm:"size:32" json:"status"`
	CollectedAt time.Time `json:"collected_at"`
}

func (InstancePlugin) TableName() string { return "instance_plugins" }

// InstanceSystemArg 是节点内核/启动参数。
type InstanceSystemArg struct {
	ID          uint64    `gorm:"primaryKey" json:"id"`
	AgentID     uint64    `gorm:"not null;index" json:"agent_id"`
	Name        string    `gorm:"size:128;not null" json:"name"`
	Value       string    `gorm:"type:text" json:"value"`
	CollectedAt time.Time `json:"collected_at"`
}

func (InstanceSystemArg) TableName() string { return "instance_system_args" }
