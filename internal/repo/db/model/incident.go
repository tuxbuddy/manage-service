package model

import "time"

// Incident tracks the human investigation separately from alert and AI state.
// A merged case is kept so previously shared links and notes still work.
type Incident struct {
	ID               uint64     `gorm:"primaryKey" json:"id"`
	ProjectID        uint64     `gorm:"not null;index:idx_duty_inbox,priority:1" json:"project_id"`
	Status           string     `gorm:"size:16;not null;index:idx_duty_inbox,priority:2" json:"status"`
	Version          uint64     `gorm:"not null;default:1" json:"version"`
	Title            string     `gorm:"size:256;not null" json:"title"`
	Impact           string     `gorm:"size:512" json:"impact"`
	NextStep         string     `gorm:"size:512" json:"next_step"`
	GroupName        string     `gorm:"size:128;not null" json:"group_name"`
	OwnerID          uint64     `gorm:"index" json:"owner_id"`
	OwnerName        string     `gorm:"size:128" json:"owner_name"`
	AssignmentSource string     `gorm:"size:32" json:"assignment_source"`
	ClaimBy          *time.Time `gorm:"index" json:"claim_by,omitempty"`
	EscalatedAt      *time.Time `json:"escalated_at,omitempty"`
	ClosedAt         *time.Time `json:"closed_at,omitempty"`
	MergedInto       uint64     `gorm:"index" json:"merged_into,omitempty"`
	CreatedAt        time.Time  `json:"created_at"`
	UpdatedAt        time.Time  `gorm:"index:idx_duty_inbox,priority:3" json:"updated_at"`
}

// IncidentEvent is append-only. System transitions use ActorID 0.
type IncidentEvent struct {
	// RouteAt is the recovery deadline if the process stops before routing.
	RouteAt    *time.Time `gorm:"index" json:"-"`
	ID         uint64     `gorm:"primaryKey" json:"id"`
	ProjectID  uint64     `gorm:"not null;index" json:"project_id"`
	IncidentID uint64     `gorm:"not null;index:idx_duty_timeline,priority:1" json:"incident_id"`
	AlertID    uint64     `gorm:"index" json:"alert_id,omitempty"`
	RelatedID  uint64     `json:"related_id,omitempty"`
	ActorID    uint64     `json:"actor_id"`
	ActorName  string     `gorm:"size:128" json:"actor_name"`
	Action     string     `gorm:"size:32;not null" json:"action"`
	Note       string     `gorm:"size:1024" json:"note"`
	OwnerID    uint64     `json:"owner_id,omitempty"`
	OwnerName  string     `gorm:"size:128" json:"owner_name,omitempty"`
	GroupName  string     `gorm:"size:128" json:"group_name"`
	CreatedAt  time.Time  `gorm:"index:idx_duty_timeline,priority:2" json:"created_at"`
}

// DutyPolicy is configured by project administrators. Only a system
// administrator can bind an actual notification endpoint to the project.
type DutyPolicy struct {
	ProjectID       uint64    `gorm:"primaryKey;autoIncrement:false" json:"project_id"`
	DefaultGroup    string    `gorm:"size:128;not null" json:"default_group"`
	EscalationGroup string    `gorm:"size:128" json:"escalation_group"`
	ClaimTimeoutSec int       `json:"claim_timeout_sec"`
	ExternalOnly    bool      `json:"external_only"`
	Version         uint64    `gorm:"not null;default:1" json:"version"`
	UpdatedByID     uint64    `json:"updated_by_id"`
	UpdatedAt       time.Time `json:"updated_at"`
}

// ChannelScope has no credentials. ProjectID zero is quarantined, never a wildcard.
type ChannelScope struct {
	ProjectID   uint64 `gorm:"not null;default:0;index" json:"project_id"`
	GroupName   string `gorm:"size:128" json:"group_name"`
	Environment string `gorm:"size:128" json:"environment"`
	MinSeverity string `gorm:"size:16" json:"min_severity"`
	StatusOnly  bool   `gorm:"not null;default:false" json:"status_only"`
}

type AlertSilence struct {
	ID            uint64     `gorm:"primaryKey" json:"id"`
	ProjectID     uint64     `gorm:"not null;index:idx_duty_mute,priority:1" json:"project_id"`
	GroupName     string     `gorm:"size:128" json:"group_name"`
	Kind          string     `gorm:"size:64" json:"kind"`
	AgentID       uint64     `json:"agent_id"`
	Severity      string     `gorm:"size:16" json:"severity"`
	Reason        string     `gorm:"size:512;not null" json:"reason"`
	StartsAt      time.Time  `gorm:"not null" json:"starts_at"`
	EndsAt        time.Time  `gorm:"not null;index:idx_duty_mute,priority:2" json:"ends_at"`
	CanceledAt    *time.Time `json:"canceled_at,omitempty"`
	CanceledByID  uint64     `json:"canceled_by_id,omitempty"`
	CreatedByID   uint64     `json:"created_by_id"`
	CreatedByName string     `gorm:"size:128" json:"created_by_name"`
	CreatedAt     time.Time  `json:"created_at"`
}

// AlertDelivery is both the bounded retry work item and the project-visible
// receipt. No URL, channel config, request or response body is exposed.
type AlertDelivery struct {
	ID          uint64     `gorm:"primaryKey" json:"id"`
	ProjectID   uint64     `gorm:"not null;index" json:"project_id"`
	IncidentID  uint64     `gorm:"not null;index" json:"incident_id"`
	AlertID     uint64     `gorm:"not null;index;uniqueIndex:uk_duty_delivery,priority:1" json:"alert_id"`
	EventKey    string     `gorm:"size:64;not null;uniqueIndex:uk_duty_delivery,priority:2" json:"-"`
	Event       string     `gorm:"size:32" json:"event"`
	ChannelID   uint64     `gorm:"not null;uniqueIndex:uk_duty_delivery,priority:3" json:"channel_id"`
	ChannelName string     `gorm:"size:128" json:"channel_name"`
	GroupName   string     `gorm:"size:128" json:"group_name"`
	Environment string     `gorm:"size:128" json:"environment"`
	StatusOnly  bool       `json:"status_only"`
	SilenceID   uint64     `json:"silence_id,omitempty"`
	Status      string     `gorm:"size:24;index:idx_duty_due,priority:1" json:"status"`
	Reason      string     `gorm:"size:128" json:"reason"`
	Attempts    int        `gorm:"not null;default:0" json:"attempts"`
	NextAt      *time.Time `gorm:"index:idx_duty_due,priority:2" json:"next_at,omitempty"`
	PayloadJSON string     `gorm:"type:text" json:"-"`
	CreatedAt   time.Time  `json:"created_at"`
	UpdatedAt   time.Time  `json:"updated_at"`
}
