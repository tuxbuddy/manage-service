package tuxbuddy

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"
)

// Target pins a host. A nonzero ClusterID and nonempty AgentUUID or Arch
// must match the observation. Pin all three for immutable delivery plans.
type Target struct {
	AgentID   int64  `json:"agent_id"`
	ClusterID int64  `json:"cluster_id,omitempty"`
	AgentUUID string `json:"agent_uuid,omitempty"`
	Arch      string `json:"arch,omitempty"`
}

// Plan describes one project-scoped check. Zero durations select the
// defaults. Limits are whole seconds because the protocol uses Unix seconds.
type Plan struct {
	ProjectID       int64         `json:"project_id"`
	Targets         []Target      `json:"targets"`
	MaxHeartbeatAge time.Duration `json:"-"` // default 180s
	MaxSnapshotAge  time.Duration `json:"-"` // default 15s
}

// Validate checks project, target pins, cardinality, and duration units locally.
func (p Plan) Validate() error {
	_, err := p.query()
	return err
}

func (p Plan) query() (Query, error) {
	if len(p.Targets) > MaxAgents {
		return Query{}, ErrInvalidArgument
	}
	for _, d := range []time.Duration{p.MaxHeartbeatAge, p.MaxSnapshotAge} {
		if d < 0 || d%time.Second != 0 {
			return Query{}, fmt.Errorf("%w: age must be nonnegative whole seconds", ErrInvalidArgument)
		}
	}
	q := Query{ProjectID: p.ProjectID, AgentIDs: make([]int64, len(p.Targets))}
	for i, t := range p.Targets {
		if t.ClusterID < 0 || len(t.AgentUUID) > 64 || len(t.Arch) > 64 || strings.ContainsAny(t.AgentUUID+t.Arch, "\r\n\x00") || strings.TrimSpace(t.AgentUUID) != t.AgentUUID || strings.TrimSpace(t.Arch) != t.Arch {
			return Query{}, fmt.Errorf("%w: malformed target at index %d", ErrInvalidArgument, i)
		}
		q.AgentIDs[i] = t.AgentID
	}
	return q, q.Validate()
}

// Reason is a stable machine-readable preflight result. Missing also covers
// agents outside the requested project, without disclosing their location.
type Reason string

const (
	Ready           Reason = "ready"
	Missing         Reason = "missing"
	WrongCluster    Reason = "cluster_mismatch"
	WrongIdentity   Reason = "identity_mismatch"
	WrongArch       Reason = "arch_mismatch"
	Blocked         Reason = "blocked"
	NotInstalled    Reason = "not_installed"
	NoHeartbeat     Reason = "missing_heartbeat"
	FutureHeartbeat Reason = "future_heartbeat"
	StaleHeartbeat  Reason = "stale_heartbeat"
	Offline         Reason = "offline"
)

// Result describes one requested host. Observed is nil only when missing.
type Result struct {
	AgentID  int64        `json:"agent_id"`
	Reason   Reason       `json:"reason"`
	Observed *Observation `json:"observed,omitempty"`
}

// Report contains exactly one result per target in input order. ValidUntil
// is the last Unix second at which all evidence is fresh, or zero if blocked.
type Report struct {
	ProjectID  int64    `json:"project_id"`
	ObservedAt int64    `json:"observed_at"`
	CheckedAt  int64    `json:"checked_at"`
	ValidUntil int64    `json:"valid_until"`
	Results    []Result `json:"results"`
}

// ReadyAt rechecks expiry before consuming a previously successful report.
// A zero, future, expired or blocked report cannot pass.
func (r Report) ReadyAt(now time.Time) bool {
	if r.ProjectID <= 0 || r.ObservedAt <= 0 || r.CheckedAt < r.ObservedAt || len(r.Results) == 0 ||
		now.Unix() < r.CheckedAt || now.Unix() > r.ValidUntil {
		return false
	}
	for _, v := range r.Results {
		if v.Reason != Ready || v.Observed == nil || v.Observed.ID != v.AgentID || v.Observed.ProjectID != r.ProjectID {
			return false
		}
	}
	return true
}

// Preflight takes one live sample. A blocked target yields a report AND
// ErrNotReady. Transport and response-integrity failures return no partial
// report. Use errors.Is for classification.
func Preflight(ctx context.Context, observer Observer, plan Plan) (Report, error) {
	if observer == nil {
		return Report{}, ErrInvalidArgument
	}
	q, err := plan.query()
	if err != nil {
		return Report{}, err
	}
	if err := ctx.Err(); err != nil {
		return Report{}, err
	}
	s, err := observer.ObserveAgents(ctx, q)
	if err != nil {
		return Report{}, err
	}
	if err := ctx.Err(); err != nil {
		return Report{}, err
	}
	return Evaluate(plan, s, time.Now())
}

// Evaluate applies a local policy to a snapshot. Use the consumer's clock,
// never the time supplied by the upstream, to check freshness.
func Evaluate(plan Plan, s Snapshot, now time.Time) (Report, error) {
	q, err := plan.query()
	if err != nil {
		return Report{}, err
	}
	byID, err := s.index(q)
	if err != nil {
		return Report{}, err
	}
	if plan.MaxSnapshotAge == 0 {
		plan.MaxSnapshotAge = 15 * time.Second
	}
	if plan.MaxHeartbeatAge == 0 {
		plan.MaxHeartbeatAge = 180 * time.Second
	}
	snapshotLimit := int64(plan.MaxSnapshotAge / time.Second)
	heartbeatLimit := int64(plan.MaxHeartbeatAge / time.Second)
	if s.ObservedAt > now.Unix() || now.Unix()-s.ObservedAt > snapshotLimit {
		return Report{}, fmt.Errorf("%w: stale or future snapshot", ErrInvalidResponse)
	}
	// Own one copy of the sample without a separate allocation per target.
	items := slices.Clone(s.Items)
	report := Report{ProjectID: plan.ProjectID, ObservedAt: s.ObservedAt, CheckedAt: now.Unix(),
		ValidUntil: s.ObservedAt + snapshotLimit, Results: make([]Result, 0, len(plan.Targets))}
	for _, t := range plan.Targets {
		r := Result{AgentID: t.AgentID, Reason: Missing}
		if pos := byID[t.AgentID]; pos != 0 {
			a := &items[pos-1]
			r.Observed = a
			r.Reason = assess(t, *a, s.ObservedAt, now.Unix(), heartbeatLimit)
			report.ValidUntil = min(report.ValidUntil, a.LastSeenAt+heartbeatLimit)
		}
		if r.Reason != Ready {
			report.ValidUntil = 0
		}
		report.Results = append(report.Results, r)
	}
	if !report.ReadyAt(now) {
		report.ValidUntil = 0
		return report, ErrNotReady
	}
	return report, nil
}

func assess(t Target, a Observation, observedAt, now, maxAge int64) Reason {
	switch {
	case t.ClusterID != 0 && t.ClusterID != a.ClusterID:
		return WrongCluster
	case t.AgentUUID != "" && t.AgentUUID != a.AgentUUID:
		return WrongIdentity
	case a.Status != "allowed":
		return Blocked
	case !a.AgentInstalled:
		return NotInstalled
	case t.Arch != "" && CanonicalArch(t.Arch) != CanonicalArch(a.Arch):
		return WrongArch
	case a.LastSeenAt == 0:
		return NoHeartbeat
	case a.LastSeenAt > observedAt:
		return FutureHeartbeat
	case now-a.LastSeenAt > maxAge:
		return StaleHeartbeat
	case !a.Online:
		return Offline
	default:
		return Ready
	}
}

// CanonicalArch normalizes the common Linux and Go names for the same CPU architecture.
func CanonicalArch(v string) string {
	switch strings.ToLower(v) {
	case "amd64", "x86_64":
		return "amd64"
	case "arm64", "aarch64":
		return "arm64"
	}
	return strings.ToLower(v)
}
