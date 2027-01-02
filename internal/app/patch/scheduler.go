package patch

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/oekit/logx"

	"github.com/tuxbuddy/manage-service/internal/pkg/cronx"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// RunScheduler runs under the same leader lease as the other control-plane workers.
func (s *Service) RunScheduler(ctx context.Context, logger logx.Logger) {
	tick := time.NewTicker(5 * time.Second)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			if err := s.AdvanceActive(ctx); err != nil {
				logger.Error("patch progression failed", logx.ErrKey, err)
			}
			if _, err := s.RunDueAssessments(ctx, s.nowFn().UTC()); err != nil {
				logger.Error("patch assessment failed", logx.ErrKey, err)
			}
		}
	}
}

func (s *Service) AdvanceActive(ctx context.Context) error {
	plans, err := s.repo.ActivePlans(ctx)
	if err != nil {
		return err
	}
	var errs []error
	for _, p := range plans {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err := s.advance(ctx, p.ID); err != nil {
			errs = append(errs, fmt.Errorf("plan %d: %w", p.ID, err))
		}
	}
	return errors.Join(errs...)
}

func (s *Service) runSchedule(ctx context.Context, sched *model.PatchSchedule, now time.Time) (bool, error) {
	spec, err := cronx.Parse(sched.Cron)
	if err != nil {
		return false, err
	}
	loc, err := time.LoadLocation(sched.Timezone)
	if err != nil {
		return false, err
	}
	if sched.NextRunAt != nil && sched.NextRunAt.After(now) {
		return false, nil
	}
	next := spec.Next(now.In(loc)).UTC()
	if next.IsZero() {
		return false, errors.New("no upcoming schedule")
	}
	claimed, err := s.repo.ClaimSchedule(ctx, sched, now, next)
	if err != nil || !claimed {
		return false, err
	}
	runCtx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	actor, err := s.activeAdmin(runCtx, sched.ProjectID, sched.CreatedBy)
	var run *model.PatchAssessmentRun
	if err == nil {
		run, err = s.Assess(runCtx, actor, sched.ProjectID, sched.BaselineID, "schedule")
	}
	result := ""
	if err != nil {
		result = truncate(err.Error(), 500)
	} else {
		result = fmt.Sprintf("run %d: %s, %d noncompliant, %d unknown", run.ID, run.Status, run.AgentsNonCompliant, run.AgentsFailed)
	}
	if sched.Notify && s.notify != nil {
		if nerr := s.notify(ctx, sched, run, err); nerr != nil {
			result = truncate(result+" (notification failed)", 500)
			err = errors.Join(err, nerr)
		}
	}
	updateErr := s.repo.UpdateSchedule(ctx, sched.ID, map[string]any{"last_result": result})
	return err == nil, errors.Join(err, updateErr)
}

func (s *Service) verifyPlan(ctx context.Context, p *model.PatchPlan) error {
	operator, trigger := p.OperatorID, "post_apply"
	if p.RebootApprovalID != 0 {
		operator, trigger = p.RebootOperatorID, "post_reboot"
	}
	actor, err := s.activeAdmin(ctx, p.ProjectID, operator)
	if err != nil {
		return err
	}
	targets, err := s.repo.ListPlanTargets(ctx, p.ID)
	if err != nil {
		return err
	}
	_, err = s.assess(ctx, actor, p.ProjectID, p.BaselineID, trigger, p.ID, targets)
	return err
}

func (s *Service) RunDueAssessments(ctx context.Context, now time.Time) (int, error) {
	rows, err := s.repo.ListAllEnabledSchedules(ctx)
	if err != nil {
		return 0, err
	}
	var errs []error
	started := 0
	for _, sched := range rows {
		ok, err := s.runSchedule(ctx, sched, now.UTC())
		if err != nil {
			errs = append(errs, fmt.Errorf("schedule %d: %w", sched.ID, err))
		}
		if ok {
			started++
		}
	}
	plans, err := s.repo.ListVerifyPendingPlans(ctx)
	if err != nil {
		return started, errors.Join(append(errs, err)...)
	}
	for _, p := range plans {
		if err := s.verifyPlan(ctx, p); err != nil {
			errs = append(errs, fmt.Errorf("plan %d: %w", p.ID, err))
			continue
		}
		started++
	}
	if err := s.publishCases(ctx, now.UTC()); err != nil {
		errs = append(errs, err)
	}
	return started, errors.Join(errs...)
}
