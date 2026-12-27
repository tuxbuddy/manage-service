package fuxi

import (
	"context"
	"io"

	tuxbuddy "github.com/tuxbuddy/manage-service/sdk"
)

// Gate binds a reusable observer to trusted environment and project settings.
// Create one per upstream and project. Do not derive its settings from a job.
type Gate struct {
	observer    tuxbuddy.Observer
	environment string
	projectID   int64
	bindings    *Bindings
}

// NewGate accepts a Kitex client or a test double through the Observer interface.
func NewGate(observer tuxbuddy.Observer, environment string, projectID int64) (*Gate, error) {
	if observer == nil || !namePattern.MatchString(environment) || projectID <= 0 {
		return nil, tuxbuddy.ErrInvalidArgument
	}
	return &Gate{observer: observer, environment: environment, projectID: projectID}, nil
}

// NewBoundGate requires runner-owned identity records for every selected host.
// Plan input can add constraints but cannot weaken or override those records.
func NewBoundGate(observer tuxbuddy.Observer, environment string, projectID int64, bindings *Bindings) (*Gate, error) {
	g, err := NewGate(observer, environment, projectID)
	if err != nil {
		return nil, err
	}
	if bindings == nil || bindings.environment != environment || len(bindings.projects[projectID]) == 0 {
		return nil, tuxbuddy.ErrForbidden
	}
	g.bindings = bindings
	return g, nil
}

// Check reads a delivery plan and samples its selected hosts in one call.
// With ErrNotReady the report contains all reasons. Other errors return a
// zero report. An empty unit selects all host units and excludes Kubernetes.
func (g *Gate) Check(ctx context.Context, r io.Reader, unit string) (tuxbuddy.Report, error) {
	if err := ctx.Err(); err != nil {
		return tuxbuddy.Report{}, err
	}
	h, err := ReadHostPlan(r, g.environment, unit)
	if err != nil {
		return tuxbuddy.Report{}, err
	}
	if h.Plan.ProjectID != g.projectID {
		return tuxbuddy.Report{}, tuxbuddy.ErrForbidden
	}
	if g.bindings != nil {
		h, err = g.bindings.Bind(h)
		if err != nil {
			return tuxbuddy.Report{}, err
		}
	}
	return tuxbuddy.Preflight(ctx, g.observer, h.Plan)
}
