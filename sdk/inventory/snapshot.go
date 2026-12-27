package inventory

import (
	"context"
	"math"
	"strings"
)

// Scope selects an independently authenticated transport. Use a nonzero
// project ID for each project key. One scope with ID zero preserves an
// existing credential's full authorized inventory, including unassigned hosts.
type Scope struct {
	ProjectID uint64
	Fetch     Fetch
}

// Snapshot is complete only after validation of every page and directory.
// The cross-references are checked, but reads are not a server transaction.
type Snapshot[T any] struct {
	Projects []Project
	Clusters []Cluster
	Agents   []T
}

// Collect verifies projects, clusters, and host references before returning a
// snapshot suitable for a single transactional import. Any failure returns a
// zero snapshot. Project scopes are read in configured order with no fallback.
func Collect[T any](ctx context.Context, scopes []Scope, identify func(T) Identity) (Snapshot[T], error) {
	var out, zero Snapshot[T]
	if len(scopes) == 0 || len(scopes) > 128 || identify == nil {
		return zero, ErrQuery
	}
	requested := make(map[uint64]bool, len(scopes))
	for _, s := range scopes {
		if s.Fetch == nil || s.ProjectID > math.MaxInt64 || (s.ProjectID == 0 && len(scopes) != 1) || requested[s.ProjectID] {
			return zero, ErrQuery
		}
		requested[s.ProjectID] = true
	}
	projects := map[uint64]bool{}
	clusters := map[uint64]uint64{}
	hosts := map[uint64]bool{}
	for _, s := range scopes {
		ps, err := Projects(ctx, s.Fetch)
		if err != nil {
			return zero, err
		}
		if s.ProjectID != 0 && (len(ps) != 1 || ps[0].ID != s.ProjectID) {
			return zero, ErrInvalid
		}
		if len(ps) > MaxRecords-len(projects) {
			return zero, ErrLimit
		}
		for _, p := range ps {
			if strings.TrimSpace(p.Name) == "" || projects[p.ID] {
				return zero, ErrInvalid
			}
			projects[p.ID] = true
			rows, err := Clusters(ctx, s.Fetch, p.ID)
			if err != nil {
				return zero, err
			}
			if len(rows) > MaxRecords-len(clusters) {
				return zero, ErrLimit
			}
			for _, c := range rows {
				if strings.TrimSpace(c.Name) == "" || clusters[c.ID] != 0 {
					return zero, ErrInvalid
				}
				clusters[c.ID] = p.ID
			}
			out.Clusters = append(out.Clusters, rows...)
		}
		out.Projects = append(out.Projects, ps...)
		items, err := (Agents[T]{Fetch: s.Fetch, Identify: identify}).All(ctx, Query{ProjectID: s.ProjectID})
		if err != nil {
			return zero, err
		}
		if len(items) > MaxRecords-len(hosts) {
			return zero, ErrLimit
		}
		for _, item := range items {
			key := identify(item)
			if hosts[key.ID] || (key.ProjectID != 0 && !projects[key.ProjectID]) ||
				(key.ClusterID != 0 && (key.ProjectID == 0 || clusters[key.ClusterID] != key.ProjectID)) {
				return zero, ErrInvalid
			}
			hosts[key.ID] = true
		}
		out.Agents = append(out.Agents, items...)
	}
	if err := ctx.Err(); err != nil {
		return zero, err
	}
	return out, nil
}
