package dao

import (
	"context"
	"errors"
	"slices"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// ErrDutyConflict is also returned for stale cross-record operations. Callers
// must re-read both versions rather than overwriting a concurrent handoff.
var ErrDutyConflict = errors.New("incident or project configuration changed")

func (r *AlertRepository) Policy(ctx context.Context, project uint64) (*model.DutyPolicy, error) {
	var p model.DutyPolicy
	res := r.db.WithContext(ctx).Where("project_id = ?", project).Limit(1).Find(&p)
	if res.Error != nil {
		return nil, res.Error
	}
	if res.RowsAffected == 0 {
		return nil, nil
	}
	return &p, nil
}

func (r *AlertRepository) SavePolicy(ctx context.Context, p *model.DutyPolicy, adjust func(*model.Incident, *model.DutyPolicy) *model.IncidentEvent) error {
	version := p.Version
	p.Version++
	return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var prev model.DutyPolicy
		if version == 0 {
			if err := dutyWrite(tx.Clauses(clause.OnConflict{DoNothing: true}).Create(p)); err != nil {
				return err
			}
		} else {
			if err := tx.Where("project_id = ? AND version = ?", p.ProjectID, version).Take(&prev).Error; errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrDutyConflict
			} else if err != nil {
				return err
			}
			if err := dutyWrite(tx.Model(&model.DutyPolicy{}).Where("project_id = ? AND version = ?", p.ProjectID, version).Select("*").Omit("project_id").Updates(p)); err != nil {
				return err
			}
		}
		// Reconcile live cases with the new policy without resurrecting a
		// closed case or overwriting a concurrent claim, transfer or note.
		for cursor := uint64(0); ; {
			var open []model.Incident
			if err := tx.Where("project_id = ? AND status = ? AND id > ?", p.ProjectID, "open", cursor).Order("id").Limit(100).Find(&open).Error; err != nil {
				return err
			}
			var events []model.IncidentEvent
			for k := range open {
				i := &open[k]
				cursor = i.ID
				if event := adjust(i, &prev); event != nil {
					if err := reserveIncident(tx, i); err != nil {
						return err
					}
					events = append(events, *event)
				}
			}
			if len(events) > 0 {
				if err := tx.CreateInBatches(events, 50).Error; err != nil {
					return err
				}
			}
			if len(open) < 100 {
				return nil
			}
		}
	})
}

func dutyWrite(res *gorm.DB) error {
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected != 1 {
		return ErrDutyConflict
	}
	return nil
}

func (r *AlertRepository) AddSilence(ctx context.Context, row *model.AlertSilence) error {
	return r.db.WithContext(ctx).Create(row).Error
}

func (r *AlertRepository) CancelSilence(ctx context.Context, project, id, user uint64, now time.Time) error {
	return dutyWrite(r.db.WithContext(ctx).Model(&model.AlertSilence{}).Where("project_id = ? AND id = ? AND canceled_at IS NULL AND ends_at > ?", project, id, now).Updates(map[string]any{"canceled_at": now, "canceled_by_id": user}))
}

func (r *AlertRepository) Silences(ctx context.Context, project uint64, now time.Time, current bool) ([]model.AlertSilence, error) {
	q := r.db.WithContext(ctx).Where("project_id = ? AND canceled_at IS NULL AND ends_at > ?", project, now)
	if current {
		q = q.Where("starts_at <= ?", now)
	}
	var rows []model.AlertSilence
	err := q.Order("starts_at, id").Find(&rows).Error
	return rows, err
}

// SilencesAt includes subsequently expired or cancelled windows only if
// they really existed at the time the outbox event was recorded.
func (r *AlertRepository) SilencesAt(ctx context.Context, project uint64, at time.Time) ([]model.AlertSilence, error) {
	var rows []model.AlertSilence
	err := r.db.WithContext(ctx).Where("project_id = ? AND created_at <= ? AND starts_at <= ? AND ends_at > ? AND (canceled_at IS NULL OR canceled_at > ?)", project, at, at, at, at).Order("starts_at, id").Find(&rows).Error
	return rows, err
}

func (r *AlertRepository) DutyMember(ctx context.Context, project, id uint64) (*model.User, error) {
	var row model.User
	err := r.db.WithContext(ctx).Table("users").Select("users.id, users.username, users.display_name").
		Joins("JOIN project_members m ON m.user_id = users.id").Where("users.id = ? AND m.project_id = ? AND users.status = ?", id, project, model.UserStatusActive).Take(&row).Error
	return &row, err
}

// An incident and its origin event are committed with the alert. A legacy alert
// is adopted via compare-and-swap; two responders cannot open two records.
func (r *AlertRepository) OpenIncident(ctx context.Context, a *model.AlertInstance, i *model.Incident, e *model.IncidentEvent) error {
	return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Create(i).Error; err != nil {
			return err
		}
		a.IncidentID = i.ID
		if a.ID == 0 {
			retry := e.CreatedAt.Add(30 * time.Second)
			e.RouteAt = &retry
			if err := tx.Create(a).Error; err != nil {
				return err
			}
		} else {
			if err := dutyWrite(tx.Model(&model.AlertInstance{}).Where("id = ? AND project_id = ? AND incident_id = 0", a.ID, i.ProjectID).UpdateColumns(map[string]any{"incident_id": i.ID, "environment": a.Environment})); err != nil {
				return err
			}
		}
		e.IncidentID = i.ID
		e.AlertID = a.ID
		return tx.Create(e).Error
	})
}

func (r *AlertRepository) Incident(ctx context.Context, project, id uint64) (*model.Incident, error) {
	var row model.Incident
	err := r.db.WithContext(ctx).Where("id = ? AND project_id = ?", id, project).Take(&row).Error
	return &row, err
}

func (r *AlertRepository) Incidents(ctx context.Context, project, owner uint64, status string, limit, offset int) ([]model.Incident, int64, error) {
	q := r.db.WithContext(ctx).Model(&model.Incident{}).Where("project_id = ? AND status <> ?", project, "merged")
	switch status {
	case "unclaimed":
		q = q.Where("status = ? AND owner_id = 0", "open")
	case "mine":
		q = q.Where("status = ? AND owner_id = ?", "open", owner)
	case "open", "closed":
		q = q.Where("status = ?", status)
	}
	var total int64
	if err := q.Count(&total).Error; err != nil {
		return nil, 0, err
	}
	var rows []model.Incident
	err := q.Order("updated_at DESC, id DESC").Limit(limit).Offset(offset).Find(&rows).Error
	return rows, total, err
}

func (r *AlertRepository) IncidentAlerts(ctx context.Context, project, id uint64) ([]model.AlertInstance, error) {
	var rows []model.AlertInstance
	err := r.db.WithContext(ctx).Omit("DetailJSON", "EvidenceJSON").Where("project_id = ? AND incident_id = ?", project, id).Order("id DESC").Find(&rows).Error
	return rows, err
}

func (r *AlertRepository) IncidentEvents(ctx context.Context, project, id, before uint64, limit int) ([]model.IncidentEvent, error) {
	var rows []model.IncidentEvent
	q := r.db.WithContext(ctx).Where("project_id = ? AND incident_id = ?", project, id)
	if before != 0 {
		q = q.Where("id < ?", before)
	}
	err := q.Order("id DESC").Limit(limit).Find(&rows).Error
	return rows, err
}

// Select exactly one matching alert per open incident before applying a limit.
// A late arrival may have a higher id and an earlier firing time. The id is only
// a tie breaker. Keep the upper bound on the inner lookup: a newer event outside
// this window must not hide an older matching event.
const candidateMembers = `
 SELECT b.id AS member
 FROM alert_instances b JOIN incidents i ON i.id=b.incident_id AND i.project_id=b.project_id
 WHERE b.project_id=? AND b.agent_id=? AND b.resource_id=? AND b.incident_id<>?
 AND b.fired_at BETWEEN ? AND ? AND i.status='open'
 AND NOT EXISTS (
   SELECT 1 FROM alert_instances newer
   WHERE newer.incident_id=b.incident_id AND newer.project_id=b.project_id
     AND newer.agent_id=b.agent_id AND newer.resource_id=b.resource_id
     AND newer.fired_at<=?
     AND (newer.fired_at>b.fired_at OR (newer.fired_at=b.fired_at AND newer.id>b.id))
 )
 ORDER BY b.fired_at DESC, b.id DESC LIMIT ?`

func (r *AlertRepository) Candidates(ctx context.Context, ref *model.AlertInstance) ([]model.AlertInstance, error) {
	if ref.IncidentID == 0 || ref.AgentID == 0 || ref.ResourceID == "" || ref.FiredAt.IsZero() {
		return []model.AlertInstance{}, nil
	}
	low, high := ref.FiredAt.Add(-candidateWindow), ref.FiredAt.Add(candidateWindow)
	var rows []model.AlertInstance
	err := r.db.WithContext(ctx).Omit("DetailJSON", "EvidenceJSON").
		Joins("JOIN ("+candidateMembers+") matches ON matches.member=alert_instances.id",
			ref.ProjectID, ref.AgentID, ref.ResourceID, ref.IncidentID, low, high, high, 30).
		Where("alert_instances.project_id=?", ref.ProjectID).
		Order("alert_instances.fired_at DESC, alert_instances.id DESC").Find(&rows).Error
	return rows, err
}

// reserveIncident is a compare-and-swap on both the project and revision.
// All event appends and membership moves use the same transaction.
func reserveIncident(tx *gorm.DB, i *model.Incident) error {
	prev := i.Version
	i.Version++
	return dutyWrite(tx.Model(&model.Incident{}).Where("id = ? AND project_id = ? AND version = ?", i.ID, i.ProjectID, prev).
		Select("*").Omit("id", "project_id", "created_at").Updates(i))
}

var dutyRouteActions = []string{"claim", "assign", "transfer", "escalate", "reopen", "close"}

func (r *AlertRepository) UpdateIncident(ctx context.Context, i *model.Incident, e *model.IncidentEvent) error {
	return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := reserveIncident(tx, i); err != nil {
			return err
		}
		if slices.Contains(dutyRouteActions, e.Action) {
			retry := e.CreatedAt.Add(30 * time.Second)
			e.RouteAt = &retry
		}
		if e.Action == "assign" {
			var count int64
			if err := tx.Table("project_members m").Joins("JOIN users u ON u.id = m.user_id").Where("m.user_id = ? AND m.project_id = ? AND u.status = ?", i.OwnerID, i.ProjectID, model.UserStatusActive).Count(&count).Error; err != nil {
				return err
			}
			if count != 1 {
				return ErrDutyConflict
			}
		}
		return tx.Create(e).Error
	})
}

const MaxIncidentAlerts = 100

func (r *AlertRepository) MergeIncidents(ctx context.Context, into, from *model.Incident, event *model.IncidentEvent) error {
	if into.ID == from.ID || into.ProjectID != from.ProjectID {
		return ErrDutyConflict
	}
	return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		first, second := into, from
		if first.ID > second.ID {
			first, second = second, first
		}
		if err := reserveIncident(tx, first); err != nil {
			return err
		}
		if err := reserveIncident(tx, second); err != nil {
			return err
		}
		moved := tx.Model(&model.AlertInstance{}).Where("project_id = ? AND incident_id = ?", into.ProjectID, from.ID).UpdateColumn("incident_id", into.ID)
		if moved.Error != nil {
			return moved.Error
		}
		if moved.RowsAffected == 0 {
			return ErrDutyConflict
		}
		var count int64
		if err := tx.Model(&model.AlertInstance{}).Where("project_id = ? AND incident_id = ?", into.ProjectID, into.ID).Count(&count).Error; err != nil {
			return err
		}
		if count > MaxIncidentAlerts {
			return ErrDutyConflict
		}
		other := *event
		other.Action = "merged_into"
		other.RelatedID = into.ID
		other.IncidentID = from.ID
		other.OwnerName, other.OwnerID, other.GroupName = from.OwnerName, from.OwnerID, from.GroupName
		return tx.Create(&[]model.IncidentEvent{*event, other}).Error
	})
}

func (r *AlertRepository) SplitIncident(ctx context.Context, src, dst *model.Incident, event *model.IncidentEvent) error {
	if src.ProjectID != dst.ProjectID {
		return ErrDutyConflict
	}
	return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := reserveIncident(tx, src); err != nil {
			return err
		}
		var count int64
		if err := tx.Model(&model.AlertInstance{}).Where("project_id = ? AND incident_id = ?", src.ProjectID, src.ID).Count(&count).Error; err != nil {
			return err
		}
		if count < 2 {
			return ErrDutyConflict
		}
		if err := tx.Create(dst).Error; err != nil {
			return err
		}
		if err := dutyWrite(tx.Model(&model.AlertInstance{}).Where("id = ? AND project_id = ? AND incident_id = ?", event.AlertID, src.ProjectID, src.ID).UpdateColumn("incident_id", dst.ID)); err != nil {
			return err
		}
		event.RelatedID = dst.ID
		other := *event
		other.Action = "split_from"
		other.IncidentID = dst.ID
		other.RelatedID = src.ID
		other.OwnerID, other.OwnerName, other.GroupName = dst.OwnerID, dst.OwnerName, dst.GroupName
		return tx.Create(&[]model.IncidentEvent{*event, other}).Error
	})
}

func (r *AlertRepository) UnclaimedDue(ctx context.Context, now time.Time, after uint64, limit int) ([]model.Incident, error) {
	var rows []model.Incident
	err := r.db.WithContext(ctx).Where("id > ? AND status = ? AND owner_id = 0 AND escalated_at IS NULL AND claim_by <= ?", after, "open", now).
		Order("id").Limit(limit).Find(&rows).Error
	return rows, err
}

func (r *AlertRepository) ProjectChannels(ctx context.Context, project uint64) ([]*model.AlertChannel, error) {
	var rows []*model.AlertChannel
	err := r.db.WithContext(ctx).Where("project_id = ? AND enabled = ?", project, true).Order("id").Find(&rows).Error
	return rows, err
}

// Only signal changes and acknowledgement need a timeline entry. Keep
// high-frequency sample refreshes on the single UPDATE path.
func (r *AlertRepository) updateWithEvent(ctx context.Context, a *model.AlertInstance, fields map[string]any, apply func(*gorm.DB) *gorm.DB) (bool, error) {
	db := r.db.WithContext(ctx)
	action, _ := fields["state"].(string)
	if _, ok := fields["acked_at"]; ok {
		action = "ack"
	}
	if action != "ack" && action != model.AlertStateResolved && action != model.AlertStateClosed {
		res := apply(db)
		return res.RowsAffected == 1, res.Error
	}
	updated := false
	err := db.Transaction(func(tx *gorm.DB) error {
		res := apply(tx)
		if res.Error != nil || res.RowsAffected != 1 {
			return res.Error
		}
		var current model.AlertInstance
		if err := tx.Select("id", "project_id", "incident_id").Where("id = ?", a.ID).Take(&current).Error; err != nil {
			return err
		}
		a.IncidentID = current.IncidentID
		updated = true
		now, _ := fields["updated_at"].(time.Time)
		if now.IsZero() {
			now = time.Now().UTC()
		}
		e := model.IncidentEvent{IncidentID: current.IncidentID, ProjectID: current.ProjectID, AlertID: a.ID, Action: action, CreatedAt: now}
		if action == "ack" {
			if current.IncidentID == 0 {
				return nil
			}
			e.ActorID, _ = fields["acked_by_id"].(uint64)
			e.ActorName, _ = fields["acked_by_name"].(string)
		} else {
			e.ActorID, _ = fields["closed_by_id"].(uint64)
			e.ActorName, _ = fields["closed_by_name"].(string)
			e.Note, _ = fields["close_reason"].(string)
			if e.Note == "" {
				e.Note, _ = fields["resolution_reason"].(string)
			}
			retry := now.Add(30 * time.Second)
			e.RouteAt = &retry
		}
		return tx.Create(&e).Error
	})
	return updated && err == nil, err
}

func (r *AlertRepository) Acknowledge(ctx context.Context, a *model.AlertInstance, fields map[string]any) (bool, error) {
	return r.updateWithEvent(ctx, a, fields, func(tx *gorm.DB) *gorm.DB {
		return tx.Model(&model.AlertInstance{}).Where("id = ? AND project_id = ? AND acked_at IS NULL", a.ID, a.ProjectID).Updates(fields)
	})
}

func (r *AlertRepository) DueRoutes(ctx context.Context, now time.Time, after uint64) ([]model.IncidentEvent, error) {
	var out []model.IncidentEvent
	err := r.db.WithContext(ctx).Where("route_at <= ? AND id > ?", now, after).Order("id").Limit(100).Find(&out).Error
	return out, err
}

func (r *AlertRepository) FinishRoute(ctx context.Context, id uint64) error {
	return r.db.WithContext(ctx).Model(&model.IncidentEvent{}).Where("id = ? AND route_at IS NOT NULL", id).UpdateColumn("route_at", nil).Error
}

func (r *AlertRepository) HasProject(ctx context.Context, id uint64) (bool, error) {
	var n int64
	err := r.db.WithContext(ctx).Model(&model.Project{}).Where("id = ?", id).Count(&n).Error
	return n == 1, err
}
