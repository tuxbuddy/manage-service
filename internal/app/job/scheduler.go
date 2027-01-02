package job

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/oekit/logx"
	"gorm.io/gorm"

	"github.com/tuxbuddy/manage-service/internal/pkg/cronx"
	apperrors "github.com/tuxbuddy/manage-service/internal/pkg/errors"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

const jobSchedulerTick = 30 * time.Second

func (s *Service) RunScheduler(ctx context.Context, logger logx.Logger) {
	sched := time.NewTicker(jobSchedulerTick)
	worker := time.NewTicker(3 * time.Second)
	defer sched.Stop()
	defer worker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-worker.C:
			if err := s.AdvanceActive(ctx); err != nil {
				logger.Error("job progression failed", logx.ErrKey, err)
			}
		case <-sched.C:
			if err := s.flushAlerts(ctx, s.nowFn().UTC()); err != nil {
				logger.Error("job notification failed", logx.ErrKey, err)
			}
			if _, err := s.RunDueSchedules(ctx, s.nowFn()); err != nil {
				logger.Error("job schedule failed", logx.ErrKey, err)
			}
		}
	}
}

func validateWindow(start, end string) error {
	if start == "" && end == "" {
		return nil
	}
	a, e1 := time.Parse("15:04", start)
	b, e2 := time.Parse("15:04", end)
	if e1 != nil || e2 != nil || a.Equal(b) || a.Format("15:04") != start || b.Format("15:04") != end {
		return apperrors.BadRequest("use two distinct UTC HH:MM values for the window")
	}
	return nil
}
func scheduleWindowOpen(start, end string, now time.Time) bool {
	if validateWindow(start, end) != nil {
		return false
	}
	if start == "" {
		return true
	}
	clock := now.UTC().Format("15:04")
	if start < end {
		return clock >= start && clock < end
	}
	return clock >= start || clock < end
}
func windowDeadline(end string, now time.Time) *time.Time {
	if end == "" {
		return nil
	}
	n := now.UTC()
	t, err := time.Parse("15:04", end)
	if err != nil {
		return &n
	}
	deadline := time.Date(n.Year(), n.Month(), n.Day(), t.Hour(), t.Minute(), 0, 0, time.UTC)
	if !deadline.After(n) {
		deadline = deadline.Add(24 * time.Hour)
	}
	return &deadline
}

// The due time is claimed with a compare-and-set before sending work. Queue
// coalesces missed occurrences into one pending run. It never overlaps runs.
func (s *Service) RunDueSchedules(ctx context.Context, now time.Time) (int, error) {
	now = now.UTC()
	rows, err := s.repo.ListEnabledSchedules(ctx)
	if err != nil {
		return 0, err
	}
	started := 0
	for _, sched := range rows {
		spec, err := cronx.Parse(sched.Cron)
		if err != nil {
			continue
		}
		loc, err := time.LoadLocation(sched.Timezone)
		if err != nil || sched.Timezone == "Local" {
			continue
		}
		if sched.NextRunAt == nil {
			next := spec.Next(now.In(loc)).UTC()
			if next.IsZero() {
				continue
			}
			if _, err := s.repo.ClaimSchedule(ctx, sched, map[string]any{"next_run_at": next, "updated_at": now}); err != nil {
				return started, err
			}
			continue
		}
		due := !sched.NextRunAt.After(now)
		if !due && !sched.Queued {
			continue
		}
		running, err := s.repo.ListRunningExecutionsBySchedule(ctx, sched.ID)
		if err != nil {
			return started, err
		}
		if !due && len(running) > 0 {
			continue
		}
		next := *sched.NextRunAt
		if due {
			next = spec.Next(now.In(loc)).UTC()
		}
		claimed, err := s.repo.ClaimSchedule(ctx, sched, map[string]any{"queued": false, "last_run_at": now, "next_run_at": next, "last_result": "claimed", "updated_at": now})
		if err != nil {
			return started, err
		}
		if !claimed {
			continue
		}
		result := "skipped: outside UTC window"
		queued := false
		if scheduleWindowOpen(sched.WindowStart, sched.WindowEnd, now) {
			result, queued, err = s.triggerSchedule(ctx, sched, now, running)
			if err != nil {
				result = "skipped: " + truncate(err.Error(), 440)
			}
			if strings.HasPrefix(result, "started") {
				started++
			}
		}
		if due && now.Sub(*sched.NextRunAt) >= time.Minute {
			result += " (missed runs coalesced)"
		}
		fields := map[string]any{"last_result": result, "queued": queued, "updated_at": now}
		if sched.Notify && (err != nil || strings.HasPrefix(result, "skipped: selector unavailable") || strings.HasPrefix(result, "skipped: invalid selector")) {
			fields["alert_status"] = "firing"
			fields["alert_execution_id"] = uint64(0)
			fields["alert_next_attempt"] = now
			fields["alert_revision"] = gorm.Expr("alert_revision + 1")
		}
		if err := s.repo.UpdateSchedule(ctx, sched.ID, fields); err != nil {
			return started, err
		}
	}
	return started, nil
}

func (s *Service) triggerSchedule(ctx context.Context, sched *model.JobSchedule, now time.Time, running []*model.JobExecution) (string, bool, error) {
	owner, err := s.activeAdmin(ctx, sched.ProjectID, sched.CreatedBy)
	if err != nil {
		return "", false, err
	}
	if len(running) > 0 {
		switch sched.ConcurrencyPolicy {
		case model.JobConcurrencyCancelRunning:
			for _, e := range running {
				view, err := s.CancelExecution(ctx, owner, sched.ProjectID, e.ID)
				if err != nil {
					return "", false, err
				}
				if view.TargetUnknown != 0 || view.Status == model.JobExecUnknown {
					return "skipped: waiting for reconciliation", false, nil
				}
			}
		case model.JobConcurrencyQueue:
			return "queued: previous run is active", true, nil
		default:
			return "skipped: previous run is active", false, nil
		}
	}
	row, err := s.repo.GetSelector(ctx, sched.TargetSelectorID)
	if err != nil || row.ProjectID != sched.ProjectID {
		return "skipped: selector unavailable", false, nil
	}
	var sel TargetSelector
	if json.Unmarshal([]byte(row.SelectorJSON), &sel) != nil || !explicit(sel) {
		return "skipped: invalid selector", false, nil
	}
	run, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	v, err := s.CreateExecution(run, owner, sched.ProjectID, ExecutionInput{JobType: model.JobTypePlaybook, PlaybookID: sched.PlaybookID, Version: sched.PlaybookVersion, Selector: sel, TriggerSource: model.JobTriggerSchedule, ScheduleID: sched.ID, DispatchBefore: windowDeadline(sched.WindowEnd, now)})
	if err != nil {
		return "", false, err
	}
	return fmt.Sprintf("started: #%d", v.ID), false, nil
}
