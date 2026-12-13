package model

import "time"

// RepositoryControlLease 是仓库控制面任务（sync / publish / migrate）的跨副本租约。
// 进程内互斥在多副本部署下失效，本表用条件插入 + CAS 自增提供存储层互斥：
//   - fencing_token 单调递增，随下游写入（任务行 / revision）落库，
//     旧持有者租约过期被接管后，其迟到写入因 token 失配被拒绝；
//   - expires_at 到期后可被其他副本接管（接管方应对账当前状态再决定重做）；
//   - 释放按 holder + token 条件删除，token 不匹配则拒绝释放。
type RepositoryControlLease struct {
	ID           uint64    `gorm:"primaryKey" json:"id"`
	RepositoryID uint64    `gorm:"not null;uniqueIndex:uk_repo_control_lease" json:"repository_id"`
	Holder       string    `gorm:"size:128;not null" json:"holder"`
	FencingToken uint64    `gorm:"not null;default:0" json:"fencing_token"`
	ExpiresAt    time.Time `gorm:"not null;index" json:"expires_at"`
	CreatedAt    time.Time `json:"created_at"`
	UpdatedAt    time.Time `json:"updated_at"`
}

func (RepositoryControlLease) TableName() string { return "repository_control_leases" }
