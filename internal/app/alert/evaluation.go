package alert

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"time"

	"gorm.io/gorm"

	agentsvc "github.com/tuxbuddy/manage-service/internal/app/agent"
	metricsvc "github.com/tuxbuddy/manage-service/internal/app/metric"
	taskpkg "github.com/tuxbuddy/manage-service/internal/app/task"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

const (
	evalBreached             = "breached"
	evalHealthy              = "healthy"
	evalMissing              = "no_data"
	evalStale                = "stale"
	evalInsufficient         = "insufficient"
	evalSkipped              = "not_evaluated"
	evalError                = "error"
	autoResolveHealthyRounds = 2
)

type target struct {
	agentID      uint64
	label, value string
}

type observation struct {
	status     string
	sampleUnix int64
}

type ruleResult struct {
	observations map[target]observation
	breaches     []breach
}

func (r *ruleResult) record(t target, status string, ts int64) {
	if r.observations == nil {
		r.observations = make(map[target]observation)
	}
	r.observations[t] = observation{status, ts}
}

func (s *Service) assess(ctx context.Context, rule *model.AlertRule, agents []*model.Agent, round *evaluationRound) (ruleResult, error) {
	now := round.pageStart
	var r ruleResult
	ids := make([]uint64, 0, len(agents))
	for _, a := range agents {
		ids = append(ids, a.ID)
	}
	var err error
	switch rule.Source {
	case model.AlertSourceEvent:
		err = s.evalEventRule(ctx, rule, ids, now, &r)
	case model.AlertSourceHistogram:
		err = s.evalHistogramRule(ctx, rule, ids, now, &r)
	case model.AlertSourceMetric:
		if rule.GroupBy == "" {
			rule.GroupBy = metricsvc.DefaultLabel(rule.Kind)
		}
		if rule.GroupBy != "" {
			err = s.evalTargets(ctx, rule, ids, now, &r, &round.lastMetric)
		} else {
			err = s.evalMetricRule(ctx, rule, ids, now, &r, &round.lastMetric)
		}
	default:
		err = fmt.Errorf("unknown rule source %q", rule.Source)
	}
	return r, err
}

type evaluationRound struct {
	pageStart                                     time.Time
	lastMetric                                    metricAggregateWindow
	previous, next                                map[uint64]int64
	expected, attempted, failed, noAgents, noData int
}

func (s *Service) EvaluateOnce(ctx context.Context) (int, error) {
	return s.evaluateOnce(ctx, nil)
}

// A round snapshots the upper IDs and pages by primary key, never by OFFSET.
// Hold only open alert identities across rules. A missing page or failed read
// must never be interpreted as a successful evaluation.
func (s *Service) evaluateOnce(ctx context.Context, logger Logger) (int, error) {
	s.evalMu.Lock()
	defer s.evalMu.Unlock()
	start := time.Now()
	ctx = agentsvc.WithAlertAssetRound(ctx)
	round := &evaluationRound{previous: s.lastVotes, next: make(map[uint64]int64)}
	s.lastVotes = nil
	defer func() {
		if logger != nil {
			log := logger.Info
			if time.Since(start) > evalInterval(s.cfg()) || round.expected != round.attempted || round.failed > 0 {
				log = logger.Warn
			}
			log("alert evaluation coverage", "expected", round.expected, "attempted", round.attempted,
				"evaluated", round.attempted-round.failed-round.noData-round.noAgents,
				"failed", round.failed, "no_data", round.noData, "no_agents", round.noAgents,
				"skipped", max(0, round.expected-round.attempted), "elapsed_ms", time.Since(start).Milliseconds())
		}
	}()
	ruleMax, alertMax, expected, err := s.rules.EvaluationBounds(ctx)
	round.expected = expected
	if err != nil {
		return 0, err
	}
	pending := make(map[uint64][]*model.AlertInstance)
	if err = s.syncDiagnosingAlerts(ctx, alertMax, pending); err != nil {
		return 0, err
	}
	for cursor := uint64(0); cursor < alertMax; {
		rows, err := s.rules.InstancesAfter(ctx, model.AlertStateFiring, cursor, alertMax, 500)
		if err != nil {
			return 0, err
		}
		if len(rows) == 0 {
			break
		}
		for _, a := range rows {
			pending[a.RuleID] = append(pending[a.RuleID], a)
		}
		cursor = rows[len(rows)-1].ID
	}
	var fired int
	var firstErr error
	for cursor := uint64(0); cursor < ruleMax; {
		rules, err := s.rules.EnabledRulesAfter(ctx, cursor, ruleMax, 500)
		if err != nil {
			return fired, fmt.Errorf("list alert rules: %w", err)
		}
		if len(rules) == 0 {
			break
		}
		cursor = rules[len(rules)-1].ID
		projects := make(map[uint64][]*model.Agent)
		var ids []uint64
		for _, rule := range rules {
			if _, ok := projects[rule.ProjectID]; !ok {
				projects[rule.ProjectID] = nil
				ids = append(ids, rule.ProjectID)
			}
		}
		agents, err := s.agents.ListBriefByProjects(ctx, ids)
		if err != nil {
			return fired, fmt.Errorf("list project agents: %w", err)
		}
		byID := make(map[uint64]*model.Agent, len(agents))
		for _, a := range agents {
			projects[a.ProjectID] = append(projects[a.ProjectID], a)
			byID[a.ID] = a
		}
		type reportKey struct {
			status  string
			version uint64
		}
		reports := make(map[reportKey][]uint64)
		// Agents and the time window are stable within this page only.
		round.pageStart = s.now()
		round.lastMetric = metricAggregateWindow{}
		for _, rule := range rules {
			if ctx.Err() != nil {
				return fired, ctx.Err()
			}
			nodes := projects[rule.ProjectID]
			n, report, err := s.evaluateRule(ctx, rule, nodes, byID, pending[rule.ID], round)
			round.attempted++
			switch report {
			case evalError:
				round.failed++
			case evalMissing:
				round.noData++
			case "no_agents":
				round.noAgents++
			}
			delete(pending, rule.ID)
			fired += n
			if err != nil && firstErr == nil {
				firstErr = fmt.Errorf("evaluate rule %d: %w", rule.ID, err)
			}
			key := reportKey{report, rule.ConditionVersion}
			reports[key] = append(reports[key], rule.ID)
		}
		for key, ids := range reports {
			if err := s.rules.RecordEvaluation(ctx, ids, key.version, key.status, round.pageStart); err != nil {
				return fired, err
			}
		}
	}
	// Deleted or disabled rules cannot provide evidence of recovery.
	for _, rows := range pending {
		for _, a := range rows {
			if err := s.observe(ctx, a, observation{status: evalSkipped}, round); err != nil {
				return fired, err
			}
		}
	}
	s.lastVotes = round.next
	return fired, firstErr
}

func (s *Service) evaluateRule(ctx context.Context, rule *model.AlertRule, nodes []*model.Agent, byID map[uint64]*model.Agent, open []*model.AlertInstance, round *evaluationRound) (int, string, error) {
	var result ruleResult
	var firstErr error
	report := "evaluated"
	if len(nodes) == 0 {
		report = "no_agents"
	} else {
		result, firstErr = s.assess(ctx, rule, nodes, round)
		if firstErr != nil {
			report = evalError
		} else if len(result.observations) == 0 {
			report = evalMissing
		}
	}
	fired := 0
	if firstErr == nil {
		var notices []*model.AlertInstance
		if len(result.breaches) > 1 {
			hit := make([]*model.Agent, 0, len(result.breaches))
			for _, b := range result.breaches {
				hit = append(hit, byID[b.agentID])
			}
			agentsvc.PrepareAlertAssets(ctx, rule.ProjectID, hit)
		}
		for _, b := range result.breaches {
			a := byID[b.agentID]
			if a == nil || a.ProjectID != rule.ProjectID {
				continue
			}
			created, err := s.fire(ctx, rule, a, b)
			if err != nil && firstErr == nil {
				firstErr = err
			}
			if created != nil {
				fired++
				if s.notifyAsync && s.notifyAggregate {
					notices = append(notices, created)
				}
			}
		}
		if len(notices) > 0 {
			s.flushAggregatedAlerts(ctx, notices)
		}
	}
	for _, row := range open {
		obs, ok := result.observations[target{row.AgentID, row.TargetLabel, row.TargetValue}]
		node := byID[row.AgentID]
		switch {
		case report == evalError:
			obs = observation{status: evalError}
		case node == nil || node.ProjectID != row.ProjectID || node.AgentUUID != row.ResourceID ||
			rule.ConditionVersion != row.ConditionVersion || rule.Kind != row.Kind || rule.Source != row.Source || rule.GroupBy != row.TargetLabel || rule.Threshold != row.Threshold:
			obs = observation{status: evalSkipped}
		case !ok:
			obs = observation{status: evalMissing}
		case obs.status == evalBreached:
			continue // fire refreshed this exact open target.
		}
		if err := s.observe(ctx, row, obs, round); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	if firstErr != nil {
		report = evalError
	}
	return fired, report, firstErr
}

// A clean vote requires a new observation after the alert, not just a second
// read of the same sample in an overlapping window. Never inherit old misses.
func (s *Service) observe(ctx context.Context, row *model.AlertInstance, obs observation, round *evaluationRound) error {
	now := s.now()
	// Use the same freshness horizon as rule coverage. Neither a delayed
	// backfill nor a vote from before a stalled worker proves health now.
	cutoff := now.Add(-2 * evalInterval(s.cfg())).Unix()
	if obs.status == evalHealthy && (obs.sampleUnix <= row.LastSampleUnix || obs.sampleUnix <= row.FiredAt.Unix() ||
		obs.sampleUnix < cutoff || obs.sampleUnix > now.Unix()) {
		obs.status = evalStale
	}
	rounds := 0
	if s.autoResolve && obs.status == evalHealthy && row.State == model.AlertStateFiring {
		rounds = 1
		if row.EvaluationStatus == evalHealthy && row.LastSampleUnix > 0 && row.LastSampleUnix >= cutoff && round.previous[row.ID] == row.LastSampleUnix {
			rounds += row.MissRounds
		}
	}
	latest := max(row.LastSampleUnix, obs.sampleUnix)
	// Keep the established summary marker for clients predating the structured
	// evaluation status (#150). Do not carry it into a later recovery notice.
	summary := row.Summary
	if row.Source == model.AlertSourceMetric {
		if obs.status == evalMissing {
			summary = withDataMissing(row.Summary)
		} else {
			summary = stripDataMissing(row.Summary)
		}
	}
	if row.MissRounds == rounds && row.EvaluationStatus == obs.status && row.LastSampleUnix == latest && row.Summary == summary {
		return nil
	}
	fields := map[string]any{"miss_rounds": rounds, "evaluation_status": obs.status, "last_sample_unix": latest, "updated_at": now}
	if row.Summary != summary {
		row.Summary = summary
		fields["summary"] = summary
	}
	if rounds < autoResolveHealthyRounds {
		ok, err := s.rules.Transition(ctx, row, fields)
		if ok && rounds == 1 {
			round.next[row.ID] = latest
		}
		return err
	}
	fields["state"] = model.AlertStateResolved
	fields["resolution_reason"] = "observed"
	fields["resolved_at"] = now
	fields["miss_rounds"] = 0
	row.Summary = truncateSummary(row.Summary + "；连续 " + strconv.Itoa(autoResolveHealthyRounds) + " 轮新样本正常，自动恢复")
	fields["summary"] = row.Summary
	ok, err := s.rules.Transition(ctx, row, fields)
	if err != nil || !ok {
		return err
	}
	row.State = model.AlertStateResolved
	row.ResolutionReason = "observed"
	row.EvaluationStatus = evalHealthy
	row.LastSampleUnix = latest
	row.ResolvedAt = &now
	s.notifyAlert(ctx, row)
	s.auditAlert(ctx, nil, "resolve", row, 200)
	return nil
}

// Diagnosis execution is orthogonal to signal health. Finishing a task
// returns the signal to firing. Only fresh evidence can subsequently clear it.
func (s *Service) syncDiagnosingAlerts(ctx context.Context, through uint64, pending map[uint64][]*model.AlertInstance) error {
	for cursor := uint64(0); cursor < through; {
		rows, err := s.rules.InstancesAfter(ctx, model.AlertStateDiagnosing, cursor, through, 100)
		if err != nil {
			return err
		}
		if len(rows) == 0 {
			break
		}
		for _, row := range rows {
			cursor = row.ID
			snap := TaskSnapshot{Status: "missing"}
			if row.DiagnosisTaskID != 0 {
				snap, err = s.link.TaskSnapshot(ctx, row.DiagnosisTaskID)
				if errors.Is(err, gorm.ErrRecordNotFound) {
					snap.Status = "missing"
				} else if err != nil {
					snap.Status = "unavailable"
				}
			}
			switch snap.Status {
			case taskpkg.StateSucceeded, taskpkg.StateFailed, taskpkg.StateCanceled, "missing":
				_, err = s.rules.Transition(ctx, row, map[string]any{"state": model.AlertStateFiring,
					"diagnosis_status": snap.Status, "miss_rounds": 0, "updated_at": s.now()})
				if err != nil {
					return err
				}
			default:
				if snap.Status != row.DiagnosisStatus {
					if _, err := s.rules.Transition(ctx, row, map[string]any{"diagnosis_status": snap.Status}); err != nil {
						return err
					}
				}
				if row.Source != model.AlertSourceExternal {
					pending[row.RuleID] = append(pending[row.RuleID], row)
				}
			}
		}
	}
	return nil
}
