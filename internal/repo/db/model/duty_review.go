package model

import "time"

// DutyReview is append-only for the lifetime of its subject. It does not change an alert,
// a verification result, ownership, or delivery. Version starts at one.
// Store wire timestamps verbatim in UTC so a subsecond observation survives
// MySQL, PostgreSQL and SQLite precision differences.
type DutyReview struct {
	ProjectID        uint64    `gorm:"primaryKey;autoIncrement:false"`
	Kind             string    `gorm:"primaryKey;size:16"`
	ItemID           uint64    `gorm:"primaryKey;autoIncrement:false"`
	Version          uint64    `gorm:"primaryKey;autoIncrement:false"`
	OccurredAt       string    `gorm:"size:40;not null"`
	Outcome          string    `gorm:"size:24;not null"`
	FirstEvidenceUTC string    `gorm:"size:40;not null"`
	ReviewerID       uint64    `gorm:"not null"`
	CreatedAt        time.Time `gorm:"not null"`
}

// DutyRetentionMark is one date per project. Keep neither alert IDs nor
// personal observations after expiry. Earlier periods may be incomplete
// even if the administrator later extends or disables retention.
type DutyRetentionMark struct {
	ProjectID    uint64 `gorm:"primaryKey;autoIncrement:false"`
	LastFiredDay string `gorm:"size:10;not null"`
}
