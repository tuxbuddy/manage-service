package dao

import (
	"context"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// Commit the receipts and release the originating event in one transaction.
func (r *AlertRepository) StageDeliveries(ctx context.Context, rows []model.AlertDelivery, change *model.IncidentEvent) error {
	if len(rows) == 0 {
		return nil
	}
	return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Clauses(clause.OnConflict{DoNothing: true}).CreateInBatches(rows, 50).Error; err != nil {
			return err
		}
		q := tx.Model(&model.IncidentEvent{}).Where("project_id = ? AND route_at IS NOT NULL", rows[0].ProjectID)
		if change != nil {
			return q.Where("id = ?", change.ID).UpdateColumn("route_at", nil).Error
		}
		ids := map[string][]uint64{}
		for _, row := range rows {
			action := row.Event
			if action == model.AlertStateFiring || action == model.AlertStateDiagnosing {
				action = "opened"
			}
			ids[action] = append(ids[action], row.AlertID)
		}
		for action, entries := range ids {
			for j := 0; j < len(entries); j += 200 {
				if err := q.Session(&gorm.Session{}).Where("action = ? AND alert_id IN ?", action, entries[j:min(len(entries), j+200)]).UpdateColumn("route_at", nil).Error; err != nil {
					return err
				}
			}
		}
		return nil
	})
}

func (r *AlertRepository) DueDeliveries(ctx context.Context, now time.Time, alerts []uint64, limit int) ([]model.AlertDelivery, error) {
	var rows []model.AlertDelivery
	q := r.db.WithContext(ctx).Where("status IN ? AND next_at <= ?", []string{"pending", "retry", "sending"}, now)
	if len(alerts) > 0 {
		q = q.Where("alert_id IN ?", alerts)
	}
	err := q.Order("next_at, id").Limit(limit).Find(&rows).Error
	return rows, err
}

// An in-flight status must finish or expire before another status for the
// same destination and case starts. The lock exists only while reserving a
// lease. No database connection is held during HTTP. SQLite starts an
// immediate write transaction instead of using FOR UPDATE.
func statusChannelBusy(tx *gorm.DB, row *model.AlertDelivery, now time.Time) (bool, error) {
	query := tx.Model(&model.AlertDelivery{}).
		Where("project_id = ? AND channel_id = ? AND status_only = ? AND status = ? AND next_at > ? AND id <> ?",
			row.ProjectID, row.ChannelID, true, "sending", now, row.ID)
	lock := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Select("id")
	var locked *gorm.DB
	if row.IncidentID != 0 {
		locked = lock.Where("project_id = ? AND id = ?", row.ProjectID, row.IncidentID).Find(&model.Incident{})
		query = query.Where("incident_id = ?", row.IncidentID)
	} else {
		locked = lock.Where("project_id = ? AND id = ?", row.ProjectID, row.AlertID).Find(&model.AlertInstance{})
		query = query.Where("alert_id = ?", row.AlertID)
	}
	if locked.Error != nil {
		return false, locked.Error
	}
	var other []uint64
	err := query.Limit(1).Pluck("id", &other).Error
	return len(other) > 0, err
}

// A lease outlives a channel's bounded send timeout. An interrupted process
// can be taken over, while a late result is fenced by the attempt number.
func (r *AlertRepository) ClaimDelivery(ctx context.Context, row *model.AlertDelivery, now time.Time) (bool, error) {
	db := r.db.WithContext(ctx)
	claimed := false
	take := func(tx *gorm.DB) error {
		if row.StatusOnly {
			if busy, err := statusChannelBusy(tx, row, now); err != nil || busy {
				return err
			}
		}
		res := tx.Model(&model.AlertDelivery{}).
			Where("id = ? AND status = ? AND attempts = ? AND next_at <= ?", row.ID, row.Status, row.Attempts, now).
			UpdateColumns(map[string]any{"status": "sending", "attempts": row.Attempts + 1, "next_at": now.Add(2 * time.Minute), "updated_at": now})
		claimed = res.RowsAffected == 1
		return res.Error
	}
	var err error
	if row.StatusOnly {
		err = db.Transaction(take)
	} else {
		err = take(db)
	}
	if err != nil || !claimed {
		return false, err
	}
	row.Attempts++
	return true, nil
}

// NewerDutyRoute uses the transaction's event ID, not wall time or the case
// version. Notes, edits to the handoff and unrelated member alerts never
// invalidate a delivery. Reassigning to the same group is still a transition.
func (r *AlertRepository) NewerDutyRoute(ctx context.Context, row *model.AlertDelivery, eventID uint64) (bool, error) {
	var newer []uint64
	err := r.db.WithContext(ctx).Model(&model.IncidentEvent{}).
		Where("project_id = ? AND incident_id = ? AND id > ?", row.ProjectID, row.IncidentID, eventID).
		Where("(action IN ? OR (alert_id = ? AND action IN ?))", dutyRouteActions, row.AlertID, []string{model.AlertStateResolved, model.AlertStateClosed}).
		Limit(1).Pluck("id", &newer).Error
	return len(newer) != 0, err
}

func (r *AlertRepository) EndDelivery(ctx context.Context, row *model.AlertDelivery, now time.Time) error {
	return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		fields := map[string]any{"status": row.Status, "reason": row.Reason, "next_at": row.NextAt, "silence_id": row.SilenceID, "updated_at": now}
		// A lease is fenced with the incremented attempt number even if the
		// final route check prevented an outbound call. Do not count that
		// reservation as a send in the finished receipt or retry budget.
		if row.Status == "skipped" || row.Status == "silenced" || row.Status == "pending" {
			fields["attempts"] = row.Attempts - 1
		}
		if row.NextAt == nil {
			fields["payload_json"] = ""
		}
		res := tx.Model(&model.AlertDelivery{}).Where("id = ? AND status = ? AND attempts = ?", row.ID, "sending", row.Attempts).UpdateColumns(fields)
		if res.Error != nil || res.RowsAffected != 1 {
			return res.Error
		}
		a := tx.Model(&model.AlertInstance{}).Where("id = ? AND project_id = ?", row.AlertID, row.ProjectID)
		switch row.Status {
		case "sent":
			if err := a.UpdateColumn("notified_at", now).Error; err != nil {
				return err
			}
			return tx.Model(&model.AlertInstance{}).Where("id = ? AND project_id = ?", row.AlertID, row.ProjectID).
				Where("NOT EXISTS (SELECT 1 FROM alert_deliveries WHERE alert_id = ? AND event_key = ? AND status IN ?)", row.AlertID, row.EventKey, []string{"failed", "retry"}).
				UpdateColumn("notify_error", "").Error
		case "retry", "failed":
			return a.UpdateColumn("notify_error", row.Reason).Error
		}
		return nil
	})
}

func (r *AlertRepository) Deliveries(ctx context.Context, project, incident, alertID, before uint64, limit int) ([]model.AlertDelivery, error) {
	q := r.db.WithContext(ctx).Where("project_id = ?", project)
	if incident > 0 {
		q = q.Where("incident_id = ?", incident)
	}
	if alertID > 0 {
		q = q.Where("alert_id = ?", alertID)
	}
	if before > 0 {
		q = q.Where("id < ?", before)
	}
	var rows []model.AlertDelivery
	err := q.Omit("PayloadJSON").Order("id DESC").Limit(limit).Find(&rows).Error
	return rows, err
}

func (r *AlertRepository) PruneDeliveries(ctx context.Context, before time.Time) error {
	var ids []uint64
	if err := r.db.WithContext(ctx).Model(&model.AlertDelivery{}).Where("next_at IS NULL AND created_at < ?", before).Order("id").Limit(500).Pluck("id", &ids).Error; err != nil {
		return err
	}
	if len(ids) == 0 {
		return nil
	}
	return r.db.WithContext(ctx).Where("id IN ? AND next_at IS NULL", ids).Delete(&model.AlertDelivery{}).Error
}
