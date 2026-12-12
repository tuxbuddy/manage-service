package model

import "time"

// RepositoryLease 是仓库级跨副本互斥租约，替代进程内 KeyedMutex
// （issue #1：多副本部署下同一仓库的 sync/publish/migrate 不再互相覆盖）。
//
// 语义：
//   - (resource_type, resource_id) 唯一：同一资源同一时刻至多一行租约；
//   - holder_id 是控制面实例标识（主机名-PID-随机后缀），用于续约与释放的持有者校验；
//   - fencing_token 按 (resource_type, resource_id) 单调递增：首次授予为 1，
//     每次过期接管 +1；续约保持不变。关键写之前用「token 仍是当前值」做 fencing 校验，
//     旧持有者长耗时后返回时因 token 过期被拒绝；
//   - lease_until 到期未续约即视为放弃，其他实例可接管。
type RepositoryLease struct {
	ID           uint64    `gorm:"primaryKey" json:"id"`
	ResourceType string    `gorm:"size:32;not null;uniqueIndex:uniq_repo_lease_resource" json:"resource_type"`
	ResourceID   uint64    `gorm:"not null;uniqueIndex:uniq_repo_lease_resource" json:"resource_id"`
	HolderID     string    `gorm:"size:128;not null" json:"holder_id"`
	FencingToken uint64    `gorm:"not null" json:"fencing_token"`
	LeaseUntil   time.Time `gorm:"not null;index" json:"lease_until"`
	UpdatedAt    time.Time `gorm:"not null" json:"updated_at"`
}

// TableName 固定表名，避免 GORM 复数化规则变化。
func (RepositoryLease) TableName() string {
	return "repository_leases"
}

// 仓库租约的资源类型；当前只有仓库一个维度，保留字段便于未来扩展到节点等资源。
const RepositoryLeaseResourceRepo = "repository"
