package alert

import (
	"context"
	"encoding/json"
	"time"

	metricsvc "github.com/tuxbuddy/manage-service/internal/app/metric"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// The same predicate applies to the SQL aggregate and the per-target series.
// A mixed window can suppress a sustained breach, but cannot prove recovery.
func (s *Service) metricVerdict(rule *model.AlertRule, low, high float64, bounds [2]float64, canGrow bool) (float64, string) {
	switch rule.Comparator {
	case model.AlertComparatorGrowth:
		if !canGrow {
			return 0, evalInsufficient
		}
		delta := bounds[1] - bounds[0]
		if delta > rule.Threshold {
			return delta, evalBreached
		}
		return delta, evalHealthy
	case model.AlertComparatorBelow:
		if low >= rule.Threshold {
			return low, evalHealthy
		}
		if s.metricSustained && high >= rule.Threshold {
			return low, evalInsufficient
		}
		return low, evalBreached
	default:
		if high <= rule.Threshold {
			return high, evalHealthy
		}
		if s.metricSustained && low <= rule.Threshold {
			return high, evalInsufficient
		}
		return high, evalBreached
	}
}

type targetWindow struct {
	low, high   float64
	bounds      [2]float64
	count       int
	first, last int64
	samples     []*model.MetricSample
}

func (w *targetWindow) add(row *model.MetricSample) {
	ts := row.TS.Unix()
	if w.count == 0 {
		w.first, w.low, w.high, w.bounds[0] = ts, row.Value, row.Value, row.Value
	}
	w.count++
	w.last, w.bounds[1] = ts, row.Value
	w.low, w.high = min(w.low, row.Value), max(w.high, row.Value)
	if len(w.samples) == 5 {
		copy(w.samples, w.samples[1:])
		w.samples = w.samples[:4]
	}
	w.samples = append(w.samples, row)
}

// evalTargets uses the complete tagged series. Never pool different objects
// or fall back to a host mean if the monitored object stops reporting.
func (s *Service) evalTargets(ctx context.Context, rule *model.AlertRule, ids []uint64, now time.Time, result *ruleResult, cache *metricAggregateWindow) error {
	seconds := rule.DurationSec
	if seconds <= 0 {
		seconds = defaultDurationSec
	}
	window := time.Duration(seconds) * time.Second
	if !cache.matches(rule, window) {
		next := metricAggregateWindow{projectID: rule.ProjectID, kind: rule.Kind, groupBy: rule.GroupBy, window: window,
			groups: make(map[target]*targetWindow)}
		err := s.metrics.svc.WalkSeries(ctx, ids, rule.Kind, now.Add(-window), now, func(row *model.MetricSample) error {
			key := target{row.AgentID, rule.GroupBy, metricsvc.TargetValue(row.Tags, rule.GroupBy)}
			if next.groups[key] == nil {
				next.groups[key] = &targetWindow{}
				next.targets = append(next.targets, key)
			}
			next.groups[key].add(row)
			return nil
		})
		if err != nil {
			return err
		}
		*cache = next
	}
	for _, key := range cache.targets {
		w := cache.groups[key]
		value, status := s.metricVerdict(rule, w.low, w.high, w.bounds, w.first < w.last)
		// An unidentified series can warn about a threshold crossing. It cannot
		// provide before/after evidence for any individual resource.
		if key.value == "" && (status == evalHealthy || rule.Comparator == model.AlertComparatorGrowth) {
			status = evalInsufficient
		}
		result.record(key, status, w.last)
		if status != evalBreached {
			continue
		}
		detail, _ := json.Marshal(map[string]any{
			"metric": rule.Kind, "comparator": rule.Comparator, "threshold": rule.Threshold,
			"window_sec": seconds, "samples": w.count, "max": w.high, "min": w.low,
			"target_label": key.label, "target_value": key.value,
		})
		result.breaches = append(result.breaches, breach{
			agentID: key.agentID, label: key.label, targetValue: key.value, sampleUnix: w.last,
			value: value, severity: ruleSeverity(rule), detail: truncateDetail(detail),
			evidence: truncateDetail(metricEvidence(rule, w.samples, nil)),
		})
	}
	return nil
}

func targetDescription(label, value string) string {
	if label == "" {
		return ""
	}
	if value == "" {
		return "（缺少 " + label + "）"
	}
	return "（" + label + "=" + value + "）"
}
