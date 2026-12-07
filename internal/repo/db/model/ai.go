package model

import "time"

// AISession 一次智能助手会话。
type AISession struct {
	ID        uint64    `gorm:"primaryKey" json:"id"`
	UserID    uint64    `gorm:"not null;index" json:"user_id"`
	ProjectID uint64    `gorm:"not null;default:0;index" json:"project_id"`
	Title     string    `gorm:"size:255;not null" json:"title"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

func (AISession) TableName() string { return "ai_sessions" }

// AIMessage 会话消息。
type AIMessage struct {
	ID        uint64    `gorm:"primaryKey" json:"id"`
	SessionID uint64    `gorm:"not null;index" json:"session_id"`
	Role      string    `gorm:"size:16;not null" json:"role"`
	Content   string    `gorm:"type:text;not null" json:"content"`
	CreatedAt time.Time `json:"created_at"`
}

func (AIMessage) TableName() string { return "ai_messages" }

// AIAttachment 是会话附件：上传后先挂在会话上，发送消息时绑定到具体消息。
type AIAttachment struct {
	ID          uint64    `gorm:"primaryKey" json:"id"`
	SessionID   uint64    `gorm:"not null;index" json:"session_id"`
	UserID      uint64    `gorm:"not null;index" json:"user_id"`
	MessageID   uint64    `gorm:"not null;default:0;index" json:"message_id"`
	Filename    string    `gorm:"size:255;not null" json:"filename"`
	MIME        string    `gorm:"size:128" json:"mime"`
	Size        int64     `gorm:"not null;default:0" json:"size"`
	SHA256      string    `gorm:"size:64" json:"sha256"`
	StoragePath string    `gorm:"size:512;not null" json:"-"`
	CreatedAt   time.Time `json:"created_at"`
}

func (AIAttachment) TableName() string { return "ai_attachments" }
