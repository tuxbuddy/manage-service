package job

import (
	"context"
	"errors"
	"fmt"
	"time"

	alertsvc "github.com/tuxbuddy/manage-service/internal/app/alert"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
	"gorm.io/gorm"
)

type scheduleAlerts interface {
	IngestExternal(context.Context, []alertsvc.InboundAlert) (alertsvc.IngestSummary, error)
}

func (s *Service) WithScheduleAlerts(a scheduleAlerts) { s.alerts = a }

// Save a transition in the same transaction as the receipt. A later success
// resolves an existing incident without emitting alerts for every healthy run.
func queueAlert(tx *gorm.DB, e *model.JobExecution, status string, now time.Time) error {
	if e.ScheduleID == 0 {
		return nil
	}
	q := tx.Model(&model.JobSchedule{}).Where("id=? AND project_id=? AND notify=? AND alert_execution_id<=?", e.ScheduleID, e.ProjectID, true, e.ID)
	state := "firing"
	switch status {
	case model.JobExecUnknown, model.JobExecFailed, model.JobExecPartial:
	case model.JobExecSucceeded:
		state = "resolved"
		q = q.Where("alert_status=?", "firing")
	default:
		return nil
	}
	return q.Updates(map[string]any{"alert_status": state, "alert_execution_id": e.ID, "alert_next_attempt": now, "alert_revision": gorm.Expr("alert_revision + 1")}).Error
}

// A failed delivery stays due after the lease. The fingerprint is stable
// across retries, including a crash after ingest and before acknowledgement.
func (s *Service) flushAlerts(ctx context.Context, now time.Time) error {
	if s.alerts == nil {
		return nil
	}
	rows, err := s.repo.PendingScheduleAlerts(ctx, now)
	if err != nil {
		return err
	}
	var errs []error
	for i := range rows {
		row := &rows[i]
		ok, err := s.repo.ClaimScheduleAlert(ctx, row, now)
		if err != nil {
			return err
		}
		if !ok {
			continue
		}
		summary := fmt.Sprintf("定时作业 #%d 未能启动，请核对权限、模板和目标范围", row.ID)
		if row.AlertExecutionID != 0 {
			summary = fmt.Sprintf("定时作业 #%d 执行 #%d 未全部成功或结果待核实", row.ID, row.AlertExecutionID)
			if row.AlertStatus == "resolved" {
				summary = fmt.Sprintf("定时作业 #%d 执行 #%d 已全部成功", row.ID, row.AlertExecutionID)
			}
		}
		result, err := s.alerts.IngestExternal(ctx, []alertsvc.InboundAlert{{
			Source: "job", Status: row.AlertStatus, Fingerprint: fmt.Sprintf("job-%d-%d", row.ProjectID, row.ID),
			Labels:      map[string]string{"alertname": "job.schedule", "project_id": fmt.Sprint(row.ProjectID), "schedule": fmt.Sprint(row.ID), "severity": "warning"},
			Annotations: map[string]string{"summary": summary},
		}})
		if err != nil || result.Rejected != 0 {
			errs = append(errs, fmt.Errorf("schedule alert delivery failed for schedule %d", row.ID))
			continue
		}
		if err = s.repo.FinishScheduleAlert(ctx, row); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}
