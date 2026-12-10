package model

import "time"

// 主机资产四类（用户 / 网卡 / 磁盘 / PCI）。
//
// 原版控制台主机详情有这四个页签，新版一直没有，原因是 agent 清单上报只有
// 软件包 / 补丁 / 插件 / 内核参数四类。现在 agent 侧补了采集
// （manage-agent/internal/httpreport/inventory_assets.go），这里按现有
// instance_packages 等表的惯例，每类一张表 + 上报时整表替换。

// InstanceUser 是节点账号资产。
type InstanceUser struct {
	ID          uint64    `gorm:"primaryKey" json:"id"`
	AgentID     uint64    `gorm:"not null;index:idx_instance_user_agent" json:"agent_id"`
	Name        string    `gorm:"size:128;not null" json:"name"`
	UID         string    `gorm:"size:32" json:"uid"`
	GID         string    `gorm:"size:32" json:"gid"`
	GroupName   string    `gorm:"size:128" json:"group"`
	Home        string    `gorm:"size:255" json:"home"`
	Shell       string    `gorm:"size:255" json:"shell"`
	LastLogin   string    `gorm:"size:255" json:"last_login"`
	CollectedAt time.Time `json:"collected_at"`
}

func (InstanceUser) TableName() string { return "instance_users" }

// InstanceNIC 是节点网卡资产。
type InstanceNIC struct {
	ID          uint64    `gorm:"primaryKey" json:"id"`
	AgentID     uint64    `gorm:"not null;index:idx_instance_nic_agent" json:"agent_id"`
	Name        string    `gorm:"size:128;not null" json:"name"`
	MAC         string    `gorm:"size:64" json:"mac"`
	MTU         int       `gorm:"not null;default:0" json:"mtu"`
	State       string    `gorm:"size:16" json:"state"`
	IPs         string    `gorm:"type:text" json:"ips"`
	CollectedAt time.Time `json:"collected_at"`
}

func (InstanceNIC) TableName() string { return "instance_nics" }

// InstanceDisk 是节点挂载点资产（原版磁盘页签：挂载点 / 总大小 / 剩余 / 文件系统）。
type InstanceDisk struct {
	ID          uint64    `gorm:"primaryKey" json:"id"`
	AgentID     uint64    `gorm:"not null;index:idx_instance_disk_agent" json:"agent_id"`
	Device      string    `gorm:"size:255" json:"device"`
	MountPoint  string    `gorm:"size:255;not null" json:"mount_point"`
	Filesystem  string    `gorm:"size:64" json:"filesystem"`
	TotalBytes  uint64    `gorm:"not null;default:0" json:"total_bytes"`
	UsedBytes   uint64    `gorm:"not null;default:0" json:"used_bytes"`
	AvailBytes  uint64    `gorm:"not null;default:0" json:"avail_bytes"`
	CollectedAt time.Time `json:"collected_at"`
}

func (InstanceDisk) TableName() string { return "instance_disks" }

// InstancePCIDevice 是节点 PCI 设备资产。
type InstancePCIDevice struct {
	ID          uint64    `gorm:"primaryKey" json:"id"`
	AgentID     uint64    `gorm:"not null;index:idx_instance_pci_agent" json:"agent_id"`
	Slot        string    `gorm:"size:64" json:"slot"`
	DeviceType  string    `gorm:"size:128" json:"type"`
	Vendor      string    `gorm:"size:255" json:"vendor"`
	CollectedAt time.Time `json:"collected_at"`
}

func (InstancePCIDevice) TableName() string { return "instance_pci" }
