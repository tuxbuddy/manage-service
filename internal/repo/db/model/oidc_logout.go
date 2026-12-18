// oidc_logout.go back-channel logout token 的 jti 去重账本（跨副本共享）。
package model

import "time"

// OIDCLogoutJTI 记录已处理的 logout token jti（TTL = token 过期时刻）。
// 重复投递（IdP 重试）命中主键即视为幂等成功，不再执行吊销副作用。
type OIDCLogoutJTI struct {
	JTI       string    `gorm:"size:128;primaryKey"`
	ExpiresAt time.Time `gorm:"not null;index"`
}

func (OIDCLogoutJTI) TableName() string {
	return "oidc_logout_jtis"
}
