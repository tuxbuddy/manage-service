package model

import "time"

// ServiceAccount 服务账号（API Key）：平台客户端无人值守调用的机器凭据
// （issue #17）。与人类账号解耦——不存口令、可独立吊销/轮换、按 scope
// 收敛权限，审计以服务身份（svc:<name>）记录。
//
// 密钥只存哈希：明文仅在创建/轮换响应里出现一次（KeyHash = sha256 hex），
// 列表/详情只回 KeyPrefix（沿用注册令牌既有做法）。KeyPrefix 形如
// msk_<8位>，兼作查找索引与展示前缀。
type ServiceAccount struct {
	ID          uint64 `gorm:"primaryKey" json:"id"`
	Name        string `gorm:"size:128;not null" json:"name"`
	Description string `gorm:"size:512" json:"description"`
	// ProjectID 期望的作用域项目（0 = 不限项目/全局）。当前为标注性字段：
	// 鉴权与 scope 在中间件完成，按项目的逐 handler 过滤见 issue #17 缺口说明。
	ProjectID uint64 `gorm:"index" json:"project_id"`
	// KeyPrefix 密钥前缀（msk_ + 8 位随机 base64url，唯一索引）：查找与展示。
	KeyPrefix string `gorm:"size:16;not null;uniqueIndex" json:"key_prefix"`
	// KeyHash 密钥明文的 sha256 hex（64 字符）；永不出库、不可回推。
	KeyHash string `gorm:"size:64;not null" json:"-"`
	// Scopes 逗号分隔的权限范围：read / write / admin（admin ⊇ write ⊇ read）。
	Scopes    string `gorm:"size:64;not null" json:"scopes"`
	CreatedBy uint64 `gorm:"not null;index" json:"created_by"`
	// ExpiresAt 过期时间；nil = 不过期（TTL 可选）。
	ExpiresAt *time.Time `json:"expires_at"`
	// LastUsedAt 最近一次鉴权成功时间（节流更新，见 AuthenticateServiceAccount）。
	LastUsedAt *time.Time `json:"last_used_at"`
	// RevokedAt 吊销时间；非 nil 即失效（不可逆，轮换走 rotate 语义）。
	RevokedAt *time.Time `json:"revoked_at"`
	CreatedAt time.Time  `json:"created_at"`
	UpdatedAt time.Time  `json:"updated_at"`
}

// TableName 表名。
func (ServiceAccount) TableName() string { return "service_accounts" }
