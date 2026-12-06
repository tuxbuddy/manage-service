package model

import "time"

// UserFavorite 用户页面收藏（原 user_favorites）。
type UserFavorite struct {
	ID        uint64    `gorm:"primaryKey" json:"id"`
	UserID    uint64    `gorm:"not null;uniqueIndex:uk_user_favorite_page" json:"user_id"`
	PageKey   string    `gorm:"size:64;not null;uniqueIndex:uk_user_favorite_page" json:"page_key"`
	ValueJSON string    `gorm:"type:text" json:"value"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

func (UserFavorite) TableName() string { return "user_favorites" }
