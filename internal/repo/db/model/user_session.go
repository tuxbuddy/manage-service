// user_session.go 控制台 Cookie 会话的服务端记录（多副本共享存储）。
package model

import "time"

// 会话来源：用于 back-channel 登出按 OIDC 会话精确吊销，保留本地口令会话。
const (
	SessionSourcePassword = "password"
	SessionSourceOIDC     = "oidc"
)

// UserSession 控制台 Cookie 会话（以不透明会话 ID 为主键，DB 共享存储）。
// 记录登录来源与 OIDC 身份元数据（issuer/sub/sid/jti），使登出联动可以按
// sid 只吊销对应设备的 OIDC 会话，而不是按用户全量踢下线。
type UserSession struct {
	ID         string `gorm:"size:64;primaryKey" json:"-"`
	UserID     uint64 `gorm:"not null;index" json:"-"`
	CSRFToken  string `gorm:"size:64;not null" json:"-"`
	Source     string `gorm:"size:16;not null;default:password" json:"-"`
	OIDCIssuer string `gorm:"size:255;column:oidc_issuer;index:idx_user_sessions_oidc_identity,priority:1" json:"-"`
	OIDCSub    string `gorm:"size:255;column:oidc_sub;index:idx_user_sessions_oidc_identity,priority:2" json:"-"`
	OIDCSID    string `gorm:"size:255;column:oidc_sid;index" json:"-"`
	// TokenJTI 该会话登录时签发的 JWT jti（OIDC 登出联动按会话精确吊销）。
	TokenJTI string `gorm:"size:64;column:token_jti" json:"-"`
	// OIDCIDToken 登录时 IdP 签发的 id_token（AES-GCM 密文，仅 Source=oidc）：
	// 用于 RP-Initiated Logout 的 id_token_hint；令牌只留后端，不下发浏览器。
	OIDCIDToken string    `gorm:"type:text;column:oidc_id_token" json:"-"`
	CreatedAt   time.Time `gorm:"not null;index" json:"-"`
	LastSeenAt  time.Time `gorm:"not null;index" json:"-"`
}

func (UserSession) TableName() string {
	return "user_sessions"
}
