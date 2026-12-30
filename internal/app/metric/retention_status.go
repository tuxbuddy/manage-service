package metric

import (
	"sync/atomic"
	"time"

	"github.com/tuxbuddy/manage-service/internal/conf"
)

type RetentionRun struct {
	EndedAt         time.Time `json:"ended_at"`
	Cutoff          time.Time `json:"cutoff"`
	DurationMS      int64     `json:"duration_ms"`
	Purged          int64     `json:"purged"`
	HeldBack        bool      `json:"held_back"`
	WaitingForSteps []int     `json:"waiting_for_steps,omitempty"`
	Failed          bool      `json:"failed"`
}
type StoreStatus struct {
	Storage        string        `json:"storage"`
	RetentionHours int           `json:"retention_hours"`
	RawHours       int           `json:"raw_hours"`
	Mode           string        `json:"mode"`
	Rollup5mHours  int           `json:"rollup_5m_hours"`
	Rollup1hHours  int           `json:"rollup_1h_hours"`
	Last           *RetentionRun `json:"last,omitempty"`
}

var latestPurge atomic.Pointer[RetentionRun]

func (s *Service) StoreStatus(admin bool) StoreStatus {
	cfg := conf.GlobalConfig
	if cfg == nil {
		return StoreStatus{Storage: "unknown", Mode: "unknown"}
	}
	v := StoreStatus{Storage: cfg.Database.Driver, RetentionHours: cfg.Metric.RetentionHours, RawHours: cfg.Metric.RetentionHours, Mode: "disabled"}
	if s.ch != nil {
		v.Storage = "clickhouse"
		if v.RetentionHours > 0 {
			v.Mode = "ttl"
		}
		return v
	}
	if admin {
		v.Last = latestPurge.Load()
	}
	if v.RetentionHours > 0 {
		v.Mode = "scheduled"
	}
	if raw := int(rawRetentionSeconds() / 3600); raw > 0 {
		if v.RetentionHours > 0 && rawPurgeEnabled() {
			v.RawHours = min(v.RetentionHours, raw)
			v.Mode = "rollup_guarded"
		}
		v.Rollup5mHours = rollup5mRetentionHours
		v.Rollup1hHours = v.RetentionHours
		if v.Rollup1hHours <= 0 {
			v.Rollup1hHours = 720
		}
	}
	return v
}

func (s *Service) recordPurge(start time.Time, plan retentionPlan, n int64, err error) {
	latestPurge.Store(&RetentionRun{EndedAt: time.Now().UTC(), DurationMS: time.Since(start).Milliseconds(), Cutoff: plan.cutoff, Purged: n, HeldBack: len(plan.waiting) > 0, WaitingForSteps: plan.waiting, Failed: err != nil})
}
