package model

import "time"

// IdempotencyRecord 业务写接口幂等键记录（issue #29）。
//
// 作用域 = 项目 + 端点（路由模板）+ 操作者 + 键（uk_idem_scope 唯一）：
// 平台侧按批次重试同一请求时命中同一行，重复请求回放首次响应；
// 同键不同请求体（request_hash 不同）判 409 冲突，防止键复用掩盖误操作。
//
// 生命周期：
//   - in-progress：请求进入时原子占位（expires_at = now + 租约）；
//     处理进程崩溃后租约过期，下一次同键请求凭 CAS 接管重放执行；
//   - completed：处理完成落响应快照（状态码 + Content-Type + 原始字节），
//     expires_at = now + 保留期（缺省 24h，见 conf.Idempotency.RetentionHours）；
//   - 过期行由周期清理删除，过期后同键视为新请求（TTL 语义）。
type IdempotencyRecord struct {
	ID uint64 `gorm:"primaryKey" json:"id"`
	// ProjectID 作用域的项目维度（非项目路径为 0，如 /ops-tasks/:id/retry）。
	ProjectID uint64 `gorm:"not null;default:0;uniqueIndex:uk_idem_scope,priority:1" json:"project_id"`
	// OperatorID 发起操作的控制台用户（作用域三要素之一：操作者）。
	OperatorID uint64 `gorm:"not null;default:0;uniqueIndex:uk_idem_scope,priority:2" json:"operator_id"`
	// Endpoint 端点路由模板（如 "POST /api/v1/ops-tasks/:task_id/retry"），
	// 不存具体路径：作用域按端点而非资源实例划分，资源差异由 request_hash 兜住。
	Endpoint string `gorm:"size:160;not null;uniqueIndex:uk_idem_scope,priority:3" json:"endpoint"`
	// IdemKey 客户端幂等键（Idempotency-Key 头或请求体 idempotency_key 字段）。
	IdemKey string `gorm:"size:128;not null;uniqueIndex:uk_idem_scope,priority:4" json:"idem_key"`
	// RequestHash 请求指纹（method + path + body 的 sha256）：同键不同请求判冲突。
	RequestHash string `gorm:"size:64;not null" json:"request_hash"`
	// Status in-progress（占位中）/ completed（已落响应快照）。
	Status string `gorm:"size:16;not null;index" json:"status"`
	// ResponseStatus / ResponseBody / ResponseContentType 首次完成的响应快照，
	// 回放时逐字节写出（判据：命中响应与首次一致）。
	ResponseStatus      int    `gorm:"not null;default:0" json:"response_status"`
	ResponseBody        string `gorm:"type:text" json:"-"`
	ResponseContentType string `gorm:"size:128" json:"response_content_type"`
	// ExpiresAt 在途行 = 占位租约到期（崩溃接管依据）；完成行 = 保留期到期。
	ExpiresAt time.Time `gorm:"not null;index" json:"expires_at"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

func (IdempotencyRecord) TableName() string { return "idempotency_records" }

// 幂等记录状态（与 taskstate 无关，纯请求侧语义）。
const (
	IdemStatusInProgress = "in-progress"
	IdemStatusCompleted  = "completed"
)
