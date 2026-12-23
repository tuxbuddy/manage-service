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
	Type       string `json:"type"`
	Project    int64  `json:"project"`
	Agent      int64  `json:"agent"`
	Service    string `json:"service"`
	Cluster    string `json:"cluster"`
	Namespace  string `json:"namespace"`
	Deployment string `json:"deployment"`
	Container  string `json:"container"`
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

func invalid(reason string) (HostPlan, error) {
	return HostPlan{}, fmt.Errorf("%w: %s", tuxbuddy.ErrInvalidArgument, reason)
}

// ReadHostPlan accepts a v1 delivery plan up to 1 MiB. Supply the environment
// from trusted runner configuration. An empty unit selects every host in one
// project. For a multi-project delivery, select one unit per scoped credential.
// Continue to use Fuxi's own planner for execution order and artifact checks.
func ReadHostPlan(r io.Reader, environment, unit string) (HostPlan, error) {
	var doc delivery
	if err := planjson.Decode(r, &doc); err != nil || doc.Version != 1 || len(doc.Units) == 0 {
		return invalid("expected a v1 delivery plan")
	}
	if !namePattern.MatchString(environment) || doc.Environment != environment {
		return invalid("runner environment mismatch")
	}
	out := HostPlan{Environment: environment}
	names := map[string]bool{}
	hosts := map[int64]bool{}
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
				t.Project != 0 || t.Agent != 0 || t.Service != "" {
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
		if unit != "" && u.Name != unit {
			continue
		}
		if out.Plan.ProjectID != 0 && out.Plan.ProjectID != t.Project {
			return invalid("select one project per service account")
		}
		out.Plan.ProjectID = t.Project
		out.Units = append(out.Units, HostUnit{Name: u.Name, Service: t.Service, AgentID: t.Agent, Type: t.Type})
		if !hosts[t.Agent] {
			hosts[t.Agent] = true
			out.Plan.Targets = append(out.Plan.Targets, tuxbuddy.Target{AgentID: t.Agent})
		}
	}
	if len(out.Units) == 0 {
		return invalid("select at least one VM or bare-metal unit")
	}
	if err := out.Plan.Validate(); err != nil {
		return HostPlan{}, err
	}
	return out, nil
}
