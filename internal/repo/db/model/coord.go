package model

import "time"

// LeaderLease 周期任务的领导租约（issue #22）。
//
// 全仓协调盘点后引入的通用领导门存储：按 name（ticker 名）唯一，
// 形态与 RepositoryControlLease 一致（条件接管 + fencing_token 单调递增）：
//   - 无行 / 已过期 → CAS 接管（token+1），本副本成为 leader；
//   - 未过期且持有者不同 → 非 leader，本轮 ticker 跳过；
//   - 持有者崩溃 → 过期后由其他副本接管（failover）。
//
// 仅「创建副作用」的 ticker（告警评估 / 定时同步 / 节点任务 requeue）
// 走领导门；幂等清扫类 ticker 显式声明 run-everywhere（见 docs/MULTI_REPLICA.md）。
type LeaderLease struct {
	ID uint64 `gorm:"primaryKey" json:"id"`
	// Name ticker 标识（alert-evaluator / repo-scheduler / …），唯一。
	Name string `gorm:"size:128;not null;uniqueIndex:uk_leader_lease_name" json:"name"`
	// Holder 持有者实例标识（hostname-pid-随机后缀）。
	Holder string `gorm:"size:128;not null" json:"holder"`
	// FencingToken 接管代次：每次易主 +1，续约/释放按 token 校验。
	FencingToken uint64    `gorm:"not null;default:0" json:"fencing_token"`
	ExpiresAt    time.Time `gorm:"not null;index" json:"expires_at"`
	CreatedAt    time.Time `json:"created_at"`
	UpdatedAt    time.Time `json:"updated_at"`
}

func (LeaderLease) TableName() string { return "leader_leases" }
