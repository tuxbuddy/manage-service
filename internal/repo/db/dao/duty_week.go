package dao

import (
	"context"
	"database/sql"
	"encoding/json"
	"strconv"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// DutyWeekItem contains only the columns needed for counting and linking.
// Keep descriptions, prior evidence, identity fields and private notes out of results.
type DutyWeekItem struct {
	Kind                    string
	ID, IncidentID          uint64
	OccurredAt              time.Time
	State, EvaluationStatus string
	Attempts                map[string]int
	Review                  model.DutyReview
}

const dutyBatch = 128

func weeklySignal(a model.AlertInstance) DutyWeekItem {
	return DutyWeekItem{Kind: "signal", ID: a.ID, IncidentID: a.IncidentID, OccurredAt: a.FiredAt.UTC(),
		State: a.State, EvaluationStatus: a.EvaluationStatus}
}

func weeklyTransfer(e model.IncidentEvent) DutyWeekItem {
	return DutyWeekItem{Kind: "handoff", ID: e.ID, IncidentID: e.IncidentID, OccurredAt: e.CreatedAt.UTC()}
}

// WalkDutyWeek uses one snapshot for the counters, archives and the visible
// page. A retry archives a previous attempt and advances its parent atomically.
// Reading the two in different snapshots can double count or drop an attempt.
func (r *AlertRepository) WalkDutyWeek(ctx context.Context, project uint64, from, until time.Time, visit func(DutyWeekItem) error) (bool, error) {
	opts := &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true}
	if r.db.Name() == "sqlite" {
		opts = &sql.TxOptions{}
	}
	var mark model.DutyRetentionMark
	err := r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Where("project_id = ?", project).Limit(1).Find(&mark).Error; err != nil {
			return err
		}
		for _, kind := range []string{"signal", "handoff"} {
			var cursor uint64
			for {
				if err := ctx.Err(); err != nil {
					return err
				}
				q := tx.Where("project_id = ?", project).Order("id DESC").Limit(dutyBatch)
				if cursor > 0 {
					q = q.Where("id < ?", cursor)
				}
				items := make([]DutyWeekItem, 0, dutyBatch)
				if kind == "signal" {
					var alerts []model.AlertInstance
					if err := q.Select("id", "incident_id", "agent_id", "resource_id", "state", "evaluation_status", "fired_at").
						Where("fired_at >= ? AND fired_at < ?", from, until).Find(&alerts).Error; err != nil {
						return err
					}
					for _, a := range alerts {
						items = append(items, weeklySignal(a))
					}
					if err := weeklyAttempts(tx, project, alerts, items); err != nil {
						return err
					}
				} else {
					var events []model.IncidentEvent
					if err := q.Select("id", "incident_id", "created_at").
						Where("action = ? AND created_at >= ? AND created_at < ?", "handoff", from, until).Find(&events).Error; err != nil {
						return err
					}
					for _, e := range events {
						items = append(items, weeklyTransfer(e))
					}
				}
				if len(items) == 0 {
					break
				}
				if err := attachDutyReviews(tx, project, kind, items); err != nil {
					return err
				}
				for _, item := range items {
					if err := visit(item); err != nil {
						return err
					}
				}
				if len(items) < dutyBatch {
					break
				}
				cursor = items[len(items)-1].ID
			}
		}
		return nil
	}, opts)
	return mark.LastFiredDay >= from.UTC().Format(time.DateOnly), err
}

func attachDutyReviews(tx *gorm.DB, project uint64, kind string, items []DutyWeekItem) error {
	ids := make([]uint64, len(items))
	slots := make(map[uint64]int, len(items))
	for i, it := range items {
		ids[i] = it.ID
		slots[it.ID] = i
	}
	base := tx.Model(&model.DutyReview{}).
		Where("project_id = ? AND kind = ? AND item_id IN ?", project, kind, ids)
	var query *gorm.DB
	if tx.Name() == "postgres" {
		// Before ANALYZE, PostgreSQL can re-run the grouped join once per
		// revision in the project. Read each requested group once instead.
		// The composite primary key makes the newest version unique.
		query = base.Select("DISTINCT ON (item_id) duty_reviews.*").Order("item_id, version DESC")
	} else {
		latest := base.Select("item_id, MAX(version) AS newest").Group("item_id")
		query = tx.Model(&model.DutyReview{}).Select("duty_reviews.*").
			Joins("JOIN (?) AS recent ON recent.item_id = duty_reviews.item_id AND recent.newest = duty_reviews.version", latest).
			Where("duty_reviews.project_id = ? AND duty_reviews.kind = ?", project, kind)
	}
	var reviews []model.DutyReview
	if err := query.Find(&reviews).Error; err != nil {
		return err
	}
	for _, v := range reviews {
		idx, ok := slots[v.ItemID]
		if !ok || v.Kind != kind || v.ProjectID != project || v.Version == 0 ||
			items[idx].OccurredAt.Format(time.RFC3339Nano) != v.OccurredAt {
			return gorm.ErrInvalidData
		}
		items[idx].Review = v
	}
	return nil
}

// Match HistoryForAlert using all four fields, including a case-sensitive
// resource and case reference on databases with case-insensitive collations.
func weeklyAttempts(tx *gorm.DB, project uint64, alerts []model.AlertInstance, items []DutyWeekItem) error {
	if len(alerts) == 0 {
		return nil
	}
	slot := make(map[string]int, len(alerts))
	refs := make([]string, len(alerts))
	for i, a := range alerts {
		refs[i] = "alert:" + strconv.FormatUint(a.ID, 10)
		slot[refs[i]] = i
	}
	for cursor := uint64(0); ; {
		var tasks []model.VerificationTask
		if err := tx.Select("id", "case_ref", "agent_id", "resource_id", "project_id", "attempt_id", "status").
			Where("project_id = ? AND case_ref IN ? AND id > ?", project, refs, cursor).Order("id ASC").
			Limit(dutyBatch).Find(&tasks).Error; err != nil {
			return err
		}
		previous := make(map[uint64]*model.VerificationTask)
		ids := make([]uint64, 0, len(tasks))
		for i := range tasks {
			t := &tasks[i]
			idx, ok := slot[t.CaseRef]
			if !ok || t.ProjectID != project || t.AgentID != alerts[idx].AgentID || t.ResourceID != alerts[idx].ResourceID {
				continue
			}
			if items[idx].Attempts == nil {
				items[idx].Attempts = make(map[string]int)
			}
			counts := items[idx].Attempts
			if t.AttemptID < 1 {
				counts["error"]++
				continue
			}
			counts[t.Status]++
			if t.AttemptID > 1 {
				// Reserve all previous generations up front. Missing or unreadable
				// snapshots stay in the denominator and never become conclusive.
				counts["error"] += t.AttemptID - 1
				previous[t.ID] = t
				ids = append(ids, t.ID)
			}
		}
		if len(ids) > 0 {
			if err := readWeeklyHistory(tx, ids, previous, slot, items); err != nil {
				return err
			}
		}
		if len(tasks) < dutyBatch {
			break
		}
		cursor = tasks[len(tasks)-1].ID
	}
	return nil
}

// Stream snapshots to avoid retaining an entire week's evidence in memory.
func readWeeklyHistory(tx *gorm.DB, ids []uint64, parents map[uint64]*model.VerificationTask, slot map[string]int, items []DutyWeekItem) (err error) {
	rows, err := tx.Model(&model.VerificationAttempt{}).Select("task_id", "attempt_id", "snapshot_json").Where("task_id IN ?", ids).Rows()
	if err != nil {
		return err
	}
	defer func() {
		if closeErr := rows.Close(); err == nil && closeErr != nil {
			err = closeErr
		}
	}()
	for rows.Next() {
		var task uint64
		var generation int
		var raw []byte
		if err := rows.Scan(&task, &generation, &raw); err != nil {
			return err
		}
		t := parents[task]
		if t == nil || generation < 1 || generation >= t.AttemptID {
			return gorm.ErrInvalidData
		}
		var prior model.VerificationTask
		if json.Unmarshal(raw, &prior) != nil || prior.ID != task || prior.AttemptID != generation || prior.ProjectID != t.ProjectID ||
			prior.CaseRef != t.CaseRef || prior.AgentID != t.AgentID || prior.ResourceID != t.ResourceID {
			continue
		}
		counts := items[slot[t.CaseRef]].Attempts
		counts["error"]--
		counts[prior.Status]++
	}
	return rows.Err()
}

// AppendDutyReview serializes changes with the original record. The primary
// key additionally prevents two replicas claiming the same review revision.
func (r *AlertRepository) AppendDutyReview(ctx context.Context, row *model.DutyReview, check func(DutyWeekItem) error) error {
	g := r.db.WithContext(ctx)
	write := func(tx *gorm.DB) error {
		q := tx.Where("id = ? AND project_id = ?", row.ItemID, row.ProjectID)
		if tx.Name() != "sqlite" {
			q = q.Clauses(clause.Locking{Strength: "UPDATE"})
		}
		var item DutyWeekItem
		switch row.Kind {
		case "signal":
			var a model.AlertInstance
			if err := q.Select("id", "incident_id", "fired_at", "state").Take(&a).Error; err != nil {
				return err
			}
			item = weeklySignal(a)
		case "handoff":
			var e model.IncidentEvent
			if err := q.Select("id", "incident_id", "created_at").Where("action = ?", "handoff").Take(&e).Error; err != nil {
				return err
			}
			item = weeklyTransfer(e)
		default:
			return gorm.ErrInvalidData
		}
		if item.OccurredAt.Format(time.RFC3339Nano) != row.OccurredAt {
			return ErrDutyConflict
		}
		if err := check(item); err != nil {
			return err
		}
		var latest model.DutyReview
		if err := tx.Where("project_id = ? AND kind = ? AND item_id = ?", row.ProjectID, row.Kind, row.ItemID).
			Order("version DESC").Limit(1).Find(&latest).Error; err != nil {
			return err
		}
		if row.Version == 0 || row.Version-1 != latest.Version || (latest.Version != 0 && latest.OccurredAt != row.OccurredAt) {
			return ErrDutyConflict
		}
		err := dutyWrite(tx.Create(row))
		if isDuplicateKey(err) {
			return ErrDutyConflict
		}
		return err
	}
	if g.Name() == "sqlite" {
		// An admin edit can race an upload or another reviewer. Retry only
		// after a confirmed rollback, outside the ingest counters.
		return retrySQLiteWrite(ctx, nil, func() (bool, error) { return attemptWriteTransaction(g, write) })
	}
	return g.Transaction(write)
}
