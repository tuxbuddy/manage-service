package fuxi

import (
	"context"
	"errors"
	"io"
	"slices"
	"time"

	tuxbuddy "github.com/tuxbuddy/manage-service/sdk"
)

// HostResult omits agent identity, endpoint, version and raw heartbeat data.
type HostResult struct {
	AgentID int64           `json:"agent_id"`
	Reason  tuxbuddy.Reason `json:"reason"`
}

// HostReport is the v1 presentation used by the CLI and service adapters.
// It is for display. Authorize with the original live check and ReadyAt.
type HostReport struct {
	SchemaVersion int          `json:"schema_version"`
	Kind          string       `json:"kind"`
	Ready         bool         `json:"ready"`
	Environment   string       `json:"environment,omitempty"`
	ProjectID     int64        `json:"project_id,omitempty"`
	ObservedAt    int64        `json:"observed_at,omitempty"`
	CheckedAt     int64        `json:"checked_at,omitempty"`
	ValidUntil    int64        `json:"valid_until,omitempty"`
	Results       []HostResult `json:"results,omitempty"`
	Units         []HostUnit   `json:"host_units,omitempty"`
	Skipped       int          `json:"skipped_kubernetes,omitempty"`
}

// Present projects a report onto non-sensitive fields. It rejects expired,
// future, malformed or unknown results rather than reflecting raw text.
func Present(r tuxbuddy.Report, environment string, now time.Time) (HostReport, error) {
	if (environment != "" && !namePattern.MatchString(environment)) || r.ProjectID <= 0 || r.ObservedAt <= 0 || r.CheckedAt < r.ObservedAt || now.Unix() < r.CheckedAt || len(r.Results) == 0 {
		return HostReport{}, tuxbuddy.ErrInvalidResponse
	}
	out := HostReport{SchemaVersion: tuxbuddy.SchemaVersion, Kind: "host_preflight", Environment: environment, ProjectID: r.ProjectID, ObservedAt: r.ObservedAt, CheckedAt: r.CheckedAt, ValidUntil: r.ValidUntil, Results: make([]HostResult, len(r.Results))}
	seen := make(map[int64]bool, len(r.Results))
	blocked := false
	for i, v := range r.Results {
		if v.AgentID <= 0 || seen[v.AgentID] {
			return HostReport{}, tuxbuddy.ErrInvalidResponse
		}
		seen[v.AgentID] = true
		switch v.Reason {
		case tuxbuddy.Ready:
		case tuxbuddy.Missing, tuxbuddy.WrongArch, tuxbuddy.WrongCluster, tuxbuddy.WrongIdentity, tuxbuddy.Blocked,
			tuxbuddy.NotInstalled, tuxbuddy.NoHeartbeat, tuxbuddy.FutureHeartbeat, tuxbuddy.StaleHeartbeat, tuxbuddy.Offline:
			blocked = true
		default:
			return HostReport{}, tuxbuddy.ErrInvalidResponse
		}
		out.Results[i] = HostResult{AgentID: v.AgentID, Reason: v.Reason}
	}
	out.Ready = r.ReadyAt(now)
	if out.Ready == blocked || blocked && r.ValidUntil != 0 {
		return HostReport{}, tuxbuddy.ErrInvalidResponse
	}
	return out, nil
}

// Present pairs the evidence with exactly the checked host plan.
func (h HostPlan) Present(r tuxbuddy.Report, now time.Time) (HostReport, error) {
	if h.Plan.ProjectID != r.ProjectID || len(h.Plan.Targets) != len(r.Results) || h.SkippedKubernetes < 0 {
		return HostReport{}, tuxbuddy.ErrInvalidResponse
	}
	ids := make(map[int64]bool, len(r.Results))
	for i, t := range h.Plan.Targets {
		if t.AgentID != r.Results[i].AgentID {
			return HostReport{}, tuxbuddy.ErrInvalidResponse
		}
		ids[t.AgentID] = true
	}
	for _, u := range h.Units {
		if !ids[u.AgentID] || !namePattern.MatchString(u.Name) || !namePattern.MatchString(u.Service) || (u.Type != "vm" && u.Type != "baremetal") {
			return HostReport{}, tuxbuddy.ErrInvalidResponse
		}
	}
	out, err := Present(r, h.Environment, now)
	if err != nil {
		return HostReport{}, err
	}
	out.Units = slices.Clone(h.Units)
	out.Skipped = h.SkippedKubernetes
	return out, nil
}

// DeliveryReport aggregates redacted per-project evidence. A zero deadline
// indicates at least one blocked host. Never use a report after expiry.
type DeliveryReport struct {
	SchemaVersion int          `json:"schema_version"`
	Kind          string       `json:"kind"`
	Environment   string       `json:"environment"`
	Ready         bool         `json:"ready"`
	CheckedAt     int64        `json:"checked_at"`
	ValidUntil    int64        `json:"valid_until"`
	Projects      []HostReport `json:"projects"`
	Skipped       int          `json:"skipped_kubernetes,omitempty"`
}

// CheckDelivery parses, optionally binds and checks a complete host delivery.
// With ErrNotReady the report contains all results. Every other error returns
// a zero report. No target, key path or discovery endpoint comes from the job
// except for the IDs looked up through the trusted provider.
func CheckDelivery(ctx context.Context, r io.Reader, environment, unit string, bindings *Bindings, provider tuxbuddy.ObserverForProject, opts tuxbuddy.BatchOptions) (DeliveryReport, error) {
	var zero DeliveryReport
	if err := ctx.Err(); err != nil {
		return zero, err
	}
	d, err := ReadDelivery(r, environment, unit)
	if err != nil {
		return zero, err
	}
	if bindings != nil {
		for i, h := range d.Projects {
			d.Projects[i], err = bindings.Bind(h)
			if err != nil {
				return zero, err
			}
		}
	}
	b, err := tuxbuddy.PreflightBatch(ctx, provider, d.Plans(), opts)
	if err != nil && (!errors.Is(err, tuxbuddy.ErrNotReady) || len(b.Projects) == 0) {
		return zero, err
	}
	now := time.Now()
	out := DeliveryReport{SchemaVersion: tuxbuddy.SchemaVersion, Kind: "host_preflight_batch", Environment: environment, Ready: b.ReadyAt(now), CheckedAt: b.CheckedAt, ValidUntil: b.ValidUntil, Skipped: d.SkippedKubernetes, Projects: make([]HostReport, len(d.Projects))}
	if err == nil && !out.Ready {
		return zero, tuxbuddy.ErrInvalidResponse
	}
	for i, p := range b.Projects {
		h, e := d.Projects[i].Present(p, now)
		if e != nil {
			return zero, e
		}
		out.Projects[i] = h
	}
	return out, err
}
