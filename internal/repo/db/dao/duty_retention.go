package dao

import (
	"context"
	"slices"
	"time"

	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// DeleteInstancesBefore keeps the existing terminal-state and incident rules.
// Use short transactions so reviews and their source expire together, even
// while other replicas are processing different projects.
func (r *AlertRepository) DeleteInstancesBefore(ctx context.Context, cutoff time.Time) (int64, error) {
	var total int64
	var cursor uint64
	for {
		var rows []model.AlertInstance
		err := r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			// Apply the same eligibility checks to the locked batch and the
			// delete. Keep the write directly on this transaction.
			expired := func(db *gorm.DB) *gorm.DB {
				return db.Model(&model.AlertInstance{}).
					Where("incident_id = 0 OR incident_id IN (SELECT id FROM incidents WHERE status = ?)", "closed").
					Where("state IN ? AND created_at < ?", []string{model.AlertStateResolved, model.AlertStateClosed, model.AlertStateFailed}, cutoff)
			}
			q := tx.Scopes(expired).Select("id", "project_id", "fired_at").Where("id > ?", cursor).Order("id").Limit(dutyBatch)
			if tx.Name() != "sqlite" {
				q = q.Clauses(clause.Locking{Strength: "UPDATE"})
			}
			if err := q.Find(&rows).Error; err != nil || len(rows) == 0 {
				return err
			}
			ids := make([]uint64, len(rows))
			type group struct {
				items   []uint64
				lastDay string
			}
			var projects []uint64
			groups := make(map[uint64]*group)
			for i, a := range rows {
				ids[i] = a.ID
				b := groups[a.ProjectID]
				if b == nil {
					b = &group{}
					groups[a.ProjectID] = b
					projects = append(projects, a.ProjectID)
				}
				b.items = append(b.items, a.ID)
				b.lastDay = max(b.lastDay, a.FiredAt.UTC().Format(time.DateOnly))
			}
			res := tx.Scopes(expired).Where("id IN ?", ids).Delete(&model.AlertInstance{})
			if res.Error != nil {
				return res.Error
			}
			if res.RowsAffected != int64(len(ids)) {
				return gorm.ErrInvalidData
			}
			// Stable ordering avoids taking project marker locks in opposite orders.
			slices.Sort(projects)
			for _, project := range projects {
				b := groups[project]
				if err := expireSignalReviews(tx, project, b.items, b.lastDay); err != nil {
					return err
				}
			}
			return nil
		})
		if err != nil {
			return total, err
		}
		total += int64(len(rows))
		if len(rows) < dutyBatch {
			return total, nil
		}
		cursor = rows[len(rows)-1].ID
	}
}

func expireSignalReviews(tx *gorm.DB, project uint64, ids []uint64, lastDay string) error {
	const where = "project_id = ? AND kind = ? AND item_id IN ?"
	if err := tx.Where(where, project, "signal", ids).Delete(&model.DutyReview{}).Error; err != nil {
		return err
	}
	// A trigger may quietly ignore a deletion. No signal review may dangle.
	var left int64
	if err := tx.Model(&model.DutyReview{}).Where(where, project, "signal", ids).Count(&left).Error; err != nil {
		return err
	}
	if left != 0 {
		return gorm.ErrInvalidData
	}

	mark := model.DutyRetentionMark{ProjectID: project, LastFiredDay: lastDay}
	update := gorm.Expr("CASE WHEN duty_retention_marks.last_fired_day < ? THEN ? ELSE duty_retention_marks.last_fired_day END", lastDay, lastDay)
	if err := tx.Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "project_id"}},
		DoUpdates: clause.Assignments(map[string]any{"last_fired_day": update}),
	}).Create(&mark).Error; err != nil {
		return err
	}
	var saved model.DutyRetentionMark
	if err := tx.Where("project_id = ?", project).Take(&saved).Error; err != nil {
		return err
	}
	if saved.LastFiredDay < lastDay {
		return gorm.ErrInvalidData
	}
	return nil
}
