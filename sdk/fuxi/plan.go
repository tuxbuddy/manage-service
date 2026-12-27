// Package fuxi projects v1 Fuxi delivery units onto a TuxBuddy host check.
// It does not select an endpoint, handle credentials, execute a deployment,
// check Kubernetes, or turn heartbeats into deployment receipts.
package fuxi

import (
	"fmt"
	"io"
	"regexp"

	tuxbuddy "github.com/tuxbuddy/manage-service/sdk"
	"github.com/tuxbuddy/manage-service/sdk/internal/planjson"
)

var (
	namePattern   = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$`)
	pinPattern    = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.:-]{0,63}$`)
	digestPattern = regexp.MustCompile(`^sha256:[a-f0-9]{64}$`)
)

// HostUnit maps one service to a checked agent. Multiple distinct services
// may share the same host. No deployment state is implied.
type HostUnit struct {
	Name    string `json:"name"`
	AgentID int64  `json:"agent_id"`
	Service string `json:"service"`
	Type    string `json:"type"`
}

// HostPlan keeps the original unit order and deduplicates hosts for a single
// query. Kubernetes units are explicitly excluded from this host check.
type HostPlan struct {
	Environment       string
	Plan              tuxbuddy.Plan
	Units             []HostUnit
	SkippedKubernetes int
}

type target struct {
	ClusterID  *int64  `json:"cluster_id"`
	AgentUUID  *string `json:"agent_uuid"`
	Arch       *string `json:"arch"`
	Type       string  `json:"type"`
	Project    int64   `json:"project"`
	Agent      int64   `json:"agent"`
	Service    string  `json:"service"`
	Cluster    string  `json:"cluster"`
	Namespace  string  `json:"namespace"`
	Deployment string  `json:"deployment"`
	Container  string  `json:"container"`
}

type delivery struct {
	Version     int    `json:"version"`
	Environment string `json:"environment"`
	Units       []struct {
		Name   string   `json:"name"`
		Kind   string   `json:"kind"`
		Digest string   `json:"digest"`
		After  []string `json:"after"`
		Target target   `json:"target"`
	} `json:"units"`
}

// Delivery groups host units by project in first-seen order. The order
// within a project matches the delivery document.
type Delivery struct {
	Environment       string
	Projects          []HostPlan
	SkippedKubernetes int
}

// Plans returns one plan per project for tuxbuddy.PreflightBatch.
func (d Delivery) Plans() []tuxbuddy.Plan {
	plans := make([]tuxbuddy.Plan, len(d.Projects))
	for i, p := range d.Projects {
		plans[i] = p.Plan
	}
	return plans
}

func invalid(reason string) (Delivery, error) {
	return Delivery{}, fmt.Errorf("%w: %s", tuxbuddy.ErrInvalidArgument, reason)
}

func (t target) pins() (tuxbuddy.Target, bool) {
	p := tuxbuddy.Target{AgentID: t.Agent}
	if t.ClusterID != nil {
		if *t.ClusterID <= 0 {
			return p, false
		}
		p.ClusterID = *t.ClusterID
	}
	if t.AgentUUID != nil {
		if !pinPattern.MatchString(*t.AgentUUID) {
			return p, false
		}
		p.AgentUUID = *t.AgentUUID
	}
	if t.Arch != nil {
		if !pinPattern.MatchString(*t.Arch) {
			return p, false
		}
		p.Arch = tuxbuddy.CanonicalArch(*t.Arch)
	}
	return p, true
}

func mergePins(a, b tuxbuddy.Target) (tuxbuddy.Target, bool) {
	if a.AgentID != b.AgentID ||
		(a.ClusterID != 0 && b.ClusterID != 0 && a.ClusterID != b.ClusterID) ||
		(a.AgentUUID != "" && b.AgentUUID != "" && a.AgentUUID != b.AgentUUID) ||
		(a.Arch != "" && b.Arch != "" && tuxbuddy.CanonicalArch(a.Arch) != tuxbuddy.CanonicalArch(b.Arch)) {
		return tuxbuddy.Target{}, false
	}
	if a.ClusterID == 0 {
		a.ClusterID = b.ClusterID
	}
	if a.AgentUUID == "" {
		a.AgentUUID = b.AgentUUID
	}
	if a.Arch == "" {
		a.Arch = b.Arch
	}
	return a, true
}

// ReadHostPlan keeps the v0.1 limit of one project and 100 distinct agents.
// For larger deliveries call ReadDelivery and use project-specific observers.
func ReadHostPlan(r io.Reader, environment, unit string) (HostPlan, error) {
	d, err := ReadDelivery(r, environment, unit)
	if err != nil {
		return HostPlan{}, err
	}
	if len(d.Projects) != 1 {
		return HostPlan{}, fmt.Errorf("%w: select one project per service account", tuxbuddy.ErrInvalidArgument)
	}
	p := d.Projects[0]
	if err := p.Plan.Validate(); err != nil {
		return HostPlan{}, err
	}
	p.SkippedKubernetes = d.SkippedKubernetes
	return p, nil
}

// ReadDelivery accepts a v1 delivery plan up to 1 MiB. Supply the environment
// from trusted runner configuration. An empty unit selects every host.
// Continue to use Fuxi's own planner for execution order and artifact checks.
func ReadDelivery(r io.Reader, environment, unit string) (Delivery, error) {
	var doc delivery
	if err := planjson.Decode(r, &doc); err != nil || doc.Version != 1 || len(doc.Units) == 0 {
		return invalid("expected a v1 delivery plan")
	}
	if !namePattern.MatchString(environment) || doc.Environment != environment {
		return invalid("runner environment mismatch")
	}
	out := Delivery{Environment: environment}
	projects := map[int64]int{}
	names := map[string]bool{}
	type hostRef struct {
		project int64
		pins    tuxbuddy.Target
	}
	hosts := map[int64]hostRef{}
	selected := map[int64]bool{}
	writers := map[target]bool{}
	for _, u := range doc.Units {
		if !namePattern.MatchString(u.Name) || names[u.Name] || (u.Kind != "frontend" && u.Kind != "backend") || !digestPattern.MatchString(u.Digest) {
			return invalid("invalid or duplicate delivery unit")
		}
		names[u.Name] = true
		t := u.Target
		// Fuxi identifies a host writer by agent ID and service, even if
		// another unit used a different host type or project label.
		writer := t
		if t.Type == "vm" || t.Type == "baremetal" {
			writer = target{Agent: t.Agent, Service: t.Service}
		}
		if writers[writer] {
			return invalid("multiple writers for one target")
		}
		writers[writer] = true
		switch t.Type {
		case "k8s":
			if !namePattern.MatchString(t.Cluster) || !namePattern.MatchString(t.Namespace) ||
				!namePattern.MatchString(t.Deployment) || !namePattern.MatchString(t.Container) ||
				t.Project != 0 || t.Agent != 0 || t.Service != "" || t.ClusterID != nil || t.AgentUUID != nil || t.Arch != nil {
				return invalid("invalid Kubernetes target")
			}
			if unit == "" || u.Name == unit {
				out.SkippedKubernetes++
			}
			continue
		case "vm", "baremetal":
			if t.Project <= 0 || t.Agent <= 0 || !namePattern.MatchString(t.Service) ||
				t.Cluster != "" || t.Namespace != "" || t.Deployment != "" || t.Container != "" {
				return invalid("invalid host target")
			}
		default:
			return invalid("unknown target type")
		}
		pins, ok := t.pins()
		if !ok {
			return invalid("invalid host identity constraint")
		}
		if prev, exists := hosts[t.Agent]; exists {
			pins, ok = mergePins(prev.pins, pins)
			if !ok || prev.project != t.Project {
				return invalid("inconsistent host identity")
			}
		}
		hosts[t.Agent] = hostRef{project: t.Project, pins: pins}
		if unit != "" && u.Name != unit {
			continue
		}
		idx, ok := projects[t.Project]
		if !ok {
			idx = len(out.Projects)
			projects[t.Project] = idx
			out.Projects = append(out.Projects, HostPlan{Environment: environment, Plan: tuxbuddy.Plan{ProjectID: t.Project}})
		}
		p := &out.Projects[idx]
		p.Units = append(p.Units, HostUnit{Name: u.Name, Service: t.Service, AgentID: t.Agent, Type: t.Type})
		if !selected[t.Agent] {
			selected[t.Agent] = true
			p.Plan.Targets = append(p.Plan.Targets, pins)
		}
	}
	if len(out.Projects) == 0 {
		return invalid("select at least one VM or bare-metal unit")
	}
	for _, p := range out.Projects {
		for i, t := range p.Plan.Targets {
			p.Plan.Targets[i] = hosts[t.AgentID].pins
		}
	}
	if err := tuxbuddy.ValidateBatch(out.Plans()); err != nil {
		return Delivery{}, err
	}
	return out, nil
}
