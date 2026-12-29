package metric

import (
	"context"
	"errors"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// ReportedQuantile identifies the latency gauges used by the duty views.
// Each point already summarizes a set of observations. Re-aggregating points
// cannot recover the quantile of all requests. Do not infer a schema from
// arbitrary user-defined metric names.
func ReportedQuantile(name string) string {
	switch name {
	case "container_checkout_p95_ms":
		return "p95"
	case "db_write_p99_ms", "db_lock_wait_p99_ms", "db_remote_ack_p99_ms", "sched.runqlat_p99_ms":
		return "p99"
	default:
		return ""
	}
}

// DefaultLabel follows os-monitor's container metrics. The dropped-series
// counter belongs to the host, not to an individual container.
func DefaultLabel(name string) string {
	name = strings.ToLower(name)
	if strings.HasPrefix(name, "container_") && name != "container_series_dropped" {
		return "container_id"
	}
	return ""
}

func SupportedLabel(label string) bool {
	switch label {
	case "container_id", "pod_uid", "name", "device":
		return true
	}
	return false
}

func ValidTarget(value string) bool {
	return value != "" && len(value) <= 192 && utf8.ValidString(value) && strings.TrimSpace(value) == value &&
		!strings.ContainsAny(value, ",=\x00\r\n\t")
}

// TargetValue reads the exact k=v field, irrespective of ordering. Ambiguous
// or duplicate identities are intentionally left unattributed.
func TargetValue(tags, label string) string {
	if label == "" {
		return ""
	}
	found := ""
	for _, pair := range strings.Split(tags, ",") {
		key, value, ok := strings.Cut(pair, "=")
		if key != label {
			continue
		}
		if !ok || found != "" || !ValidTarget(value) {
			return ""
		}
		found = value
	}
	return found
}

// WalkSeries is the untruncated internal reader for alerting and
// verification. Keep the public raw-series API limits out of the decision.
func (s *Service) WalkSeries(ctx context.Context, ids []uint64, name string, from, to time.Time, visit func(*model.MetricSample) error) error {
	if len(ids) == 0 || to.Before(from) {
		return nil
	}
	release, err := acquireMetricRead(ctx)
	if err != nil {
		return err
	}
	defer release()
	name = strings.TrimSpace(name)
	for len(ids) > 0 {
		n := min(len(ids), 500)
		if s.ch != nil {
			err = s.ch.walkSeries(ctx, ids[:n], name, from, to, visit)
		} else {
			err = s.metrics.WalkSeries(ctx, ids[:n], name, from, to, visit)
		}
		if err != nil {
			return err
		}
		ids = ids[n:]
	}
	return nil
}

// WalkAuthorizedSeries is the verification worker's project-bound form.
func (s *Service) WalkAuthorizedSeries(ctx context.Context, user *model.User, q Query, visit func(*model.MetricSample) error) error {
	if q.AgentID == 0 {
		return errors.New("verification requires a specific agent")
	}
	if err := s.authorizeQuery(ctx, user, q); err != nil {
		return err
	}
	return s.WalkSeries(ctx, []uint64{q.AgentID}, q.Metric, q.From, q.To, visit)
}
