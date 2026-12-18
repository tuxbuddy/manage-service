package model

import "time"

// EventSubscription 出站事件订阅（issue #18）：把节点在线状态与任务终态
// 推给平台侧（Webhook HMAC 签名），控制台另走 SSE 同一事件总线。
type EventSubscription struct {
	ID   uint64 `gorm:"primaryKey" json:"id"`
	Name string `gorm:"size:128;not null" json:"name"`
	// URL Webhook 目标（POST；HMAC 签名头见 event.SignatureHeader*）。
	URL string `gorm:"size:512;not null" json:"url"`
	// Secret HMAC-SHA256 签名密钥（订阅方校验用；明文存储——接收方需要
	// 同一份密钥，与业界 webhook secret 惯例一致）。创建时一次性展示。
	Secret string `gorm:"size:128;not null" json:"-"`
	// ProjectID 作用域项目（0 = 全部项目）；事件按 ProjectID 严格过滤。
	ProjectID uint64 `gorm:"index" json:"project_id"`
	// EventTypes 逗号分隔的事件类型过滤，支持结尾通配（agent.* / task.terminal.*）。
	EventTypes string    `gorm:"size:255;not null" json:"event_types"`
	Enabled    bool      `gorm:"not null;default:true" json:"enabled"`
	CreatedBy  uint64    `gorm:"not null" json:"created_by"`
	CreatedAt  time.Time `json:"created_at"`
	UpdatedAt  time.Time `json:"updated_at"`
}

// TableName 表名。
func (EventSubscription) TableName() string { return "event_subscriptions" }

// 事件投递状态。
const (
	// EventDeliveryPending 待投递（含退避等待重试）。
	EventDeliveryPending = "pending"
	// EventDeliveryDelivered 已投递（2xx）。
	EventDeliveryDelivered = "delivered"
	// EventDeliveryDead 重试耗尽或订阅失效，终止投递（可观测，可手动重试）。
	EventDeliveryDead = "dead"
)

// EventDelivery 事件投递记录（issue #18 判据 4 可观测）：每个
// (event_id, subscription_id) 一行——event_id 幂等，重放不产生重复行；
// attempts / last_error / last_status 支撑失败列表与重试计数。
type EventDelivery struct {
	ID      uint64 `gorm:"primaryKey" json:"id"`
	EventID string `gorm:"size:64;not null;uniqueIndex:uk_event_delivery_sub" json:"event_id"`
	// SubscriptionID 与 EventID 联合唯一（同事件对多订阅各投一行）。
	SubscriptionID uint64 `gorm:"not null;uniqueIndex:uk_event_delivery_sub;index" json:"subscription_id"`
	EventType      string `gorm:"size:64;not null;index" json:"event_type"`
	ProjectID      uint64 `gorm:"not null;default:0;index" json:"project_id"`
	// Payload 事件 JSON 原文（Webhook 请求体与签名基准，原样保存）。
	Payload string `gorm:"type:text" json:"payload"`
	Status  string `gorm:"size:16;not null;index" json:"status"`
	// Attempts 已尝试次数（含失败）。
	Attempts int `gorm:"not null;default:0" json:"attempts"`
	// NextAttemptAt 下次尝试时间（pending 且到点即被投递 worker 取走）。
	NextAttemptAt time.Time `gorm:"index" json:"next_attempt_at"`
	// LastError 最近一次失败原因（截断存储）。
	LastError string `gorm:"size:512" json:"last_error"`
	// LastStatus 最近一次 HTTP 状态码（2xx 记 200；无响应记 0）。
	LastStatus  int        `gorm:"not null;default:0" json:"last_status"`
	DeliveredAt *time.Time `json:"delivered_at,omitempty"`
	CreatedAt   time.Time  `json:"created_at"`
	UpdatedAt   time.Time  `json:"updated_at"`
}

// TableName 表名。
func (EventDelivery) TableName() string { return "event_deliveries" }

// AgentPresenceState 是节点在线状态的持久化迁移序号（多副本事件去重）。
//
// 在线迁移事件（agent.online/agent.offline）在两个副本上会被各自 watcher
// 同时检测到；seq 通过条件更新原子递增，同一次迁移两副本读到同一 seq，
// 据此生成相同的确定性 event_id，投递表唯一键 (event_id, subscription_id)
// 保证 Webhook 只入队一次，同时各副本仍可向本地 SSE 连接推送同一事件。
type AgentPresenceState struct {
	AgentID   uint64    `gorm:"primaryKey" json:"agent_id"`
	Online    bool      `gorm:"not null" json:"online"`
	Seq       uint64    `gorm:"not null;default:0" json:"seq"`
	UpdatedAt time.Time `json:"updated_at"`
}

func (AgentPresenceState) TableName() string { return "agent_presence_states" }
