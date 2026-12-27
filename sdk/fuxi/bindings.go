package fuxi

import (
	"io"
	"slices"

	tuxbuddy "github.com/tuxbuddy/manage-service/sdk"
	"github.com/tuxbuddy/manage-service/sdk/internal/planjson"
)

// Bindings is an immutable allowlist owned by the runner. Keep it separate
// from delivery input and credentials. A binding pins all three attributes.
type Bindings struct {
	environment string
	projects    map[int64]map[int64]tuxbuddy.Target
}

// ReadBindings parses a protected JSON document with environment and projects.
// Each project contains project_id and targets (agent_id, agent_uuid,
// cluster_id, arch). Duplicate or incomplete bindings are invalid.
func ReadBindings(r io.Reader, environment string) (*Bindings, error) {
	var doc struct {
		Environment string          `json:"environment"`
		Projects    []tuxbuddy.Plan `json:"projects"`
	}
	if planjson.Decode(r, &doc) != nil || !namePattern.MatchString(environment) || doc.Environment != environment || tuxbuddy.ValidateBatch(doc.Projects) != nil {
		return nil, tuxbuddy.ErrInvalidArgument
	}
	b := &Bindings{environment: environment, projects: make(map[int64]map[int64]tuxbuddy.Target)}
	ids := map[int64]bool{}
	uuids := map[string]bool{}
	for _, p := range doc.Projects {
		targets := make(map[int64]tuxbuddy.Target, len(p.Targets))
		for _, t := range p.Targets {
			if t.ClusterID <= 0 || !pinPattern.MatchString(t.AgentUUID) || !pinPattern.MatchString(t.Arch) || ids[t.AgentID] || uuids[t.AgentUUID] {
				return nil, tuxbuddy.ErrInvalidArgument
			}
			ids[t.AgentID], uuids[t.AgentUUID] = true, true
			t.Arch = tuxbuddy.CanonicalArch(t.Arch)
			targets[t.AgentID] = t
		}
		b.projects[p.ProjectID] = targets
	}
	return b, nil
}

// Bind returns a copy, denying missing bindings, environment mismatch or
// conflicting plan-provided pins before any connection or key lookup.
func (b *Bindings) Bind(h HostPlan) (HostPlan, error) {
	if b == nil || h.Environment != b.environment || len(h.Plan.Targets) == 0 {
		return HostPlan{}, tuxbuddy.ErrForbidden
	}
	targets := b.projects[h.Plan.ProjectID]
	h.Plan.Targets = slices.Clone(h.Plan.Targets)
	for i, pin := range h.Plan.Targets {
		fixed, ok := targets[pin.AgentID]
		if !ok {
			return HostPlan{}, tuxbuddy.ErrForbidden
		}
		if _, ok := mergePins(fixed, pin); !ok {
			return HostPlan{}, tuxbuddy.ErrForbidden
		}
		h.Plan.Targets[i] = fixed
	}
	return h, nil
}
