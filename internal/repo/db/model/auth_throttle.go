package model

import "time"

// AuthLoginThrottle 登录防爆破的跨副本共享状态（issue #111）：
// 分层节流的「失败计数 / 闸门 / 锁定回合」以 DB 行为权威副本，多副本
// 共享同一份记账（此前各副本独立计数，同一账号在不同副本可绕过阈值）。
// 决策逻辑与单副本实现同构（lockout.go），只是状态落到行。
type AuthLoginThrottle struct {
	// Username 是登录用户名（主键；只对已存在用户名记账）。
	Username     string     `gorm:"primaryKey;size:128" json:"username"`
	WindowStart  time.Time  `gorm:"not null" json:"window_start"`
	FailCount    int        `gorm:"not null;default:0" json:"fail_count"`
	NextAllowed  time.Time  `json:"next_allowed"`
	LockedUntil  time.Time  `json:"locked_until"`
	Strikes      int        `gorm:"not null;default:0" json:"strikes"`
	LastStrike   time.Time  `json:"last_strike"`
	UpdatedAt    time.Time  `json:"updated_at"`
}

func (AuthLoginThrottle) TableName() string { return "auth_login_throttle" }

// AuthCacheGeneration 认证用户缓存的跨副本代际（issue #111）：
// InvalidateAuthCache 时 bump（DB 行自增）；各副本 ≤5s 轮询比对，代际变化
// 即整体回源——用户被禁用/改密后其它副本最迟 5 秒感知（此前最长 30s 且
// 只在写入副本生效）。
type AuthCacheGeneration struct {
	ID         uint64    `gorm:"primaryKey" json:"id"`
	Generation int64     `gorm:"not null;default:1" json:"generation"`
	UpdatedAt  time.Time `json:"updated_at"`
}

func (AuthCacheGeneration) TableName() string { return "auth_cache_generations" }
