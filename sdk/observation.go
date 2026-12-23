package tuxbuddy

import (
	"context"
	"fmt"
)

const (
	// MaxAgents is the per-snapshot request limit.
	MaxAgents = 100
	// SchemaVersion is the supported observation wire schema.
	SchemaVersion = 1
)

// Observer is the narrow read capability needed by a delivery service.
type Observer interface {
	ObserveAgents(context.Context, Query) (Snapshot, error)
}

// Query names exactly one project and 1..100 distinct, positive agent IDs.
type Query struct {
	ProjectID int64
	AgentIDs  []int64
}

// Validate rejects invalid queries before dialing or reading credentials.
func (q Query) Validate() error {
	_, err := q.index()
	return err
}

// A zero index marks a requested ID with no observation. A positive value
// points one past the item's offset, so a duplicate row is detectable.
func (q Query) index() (map[int64]int, error) {
	if q.ProjectID <= 0 || len(q.AgentIDs) == 0 || len(q.AgentIDs) > MaxAgents {
		return nil, fmt.Errorf("%w: project and 1..%d agent IDs required", ErrInvalidArgument, MaxAgents)
	}
	seen := make(map[int64]int, len(q.AgentIDs))
	for _, id := range q.AgentIDs {
		if _, ok := seen[id]; id <= 0 || ok {
			return nil, fmt.Errorf("%w: expected distinct positive agent IDs", ErrInvalidArgument)
		}
		seen[id] = 0
	}
	return seen, nil
}

// Observation is the server's minimal host view. All timestamps are Unix
// seconds. LastSeenAt=0 means no heartbeat. ClusterID=0 means unassigned.
type Observation struct {
	ID             int64  `json:"id"`
	ProjectID      int64  `json:"project_id"`
	ClusterID      int64  `json:"cluster_id"`
	AgentUUID      string `json:"agent_uuid"`
	Arch           string `json:"arch"`
	AgentVersion   string `json:"agent_version"`
	Status         string `json:"status"`
	AgentInstalled bool   `json:"agent_installed"`
	Online         bool   `json:"online"`
	LastSeenAt     int64  `json:"last_seen_at"`
}

// Snapshot includes only visible targets. Missing rows are never considered
// ready. Use Preflight to turn a snapshot into an ordered decision per target.
type Snapshot struct {
	SchemaVersion int32         `json:"schema_version"`
	ProjectID     int64         `json:"project_id"`
	ObservedAt    int64         `json:"observed_at"`
	Items         []Observation `json:"items"`
}

// Validate checks the response against its request. Extra, duplicate, and
// cross-project rows invalidate the whole sample, even if other rows match.
func (s Snapshot) Validate(q Query) error {
	_, err := s.index(q)
	return err
}

func (s Snapshot) index(q Query) (map[int64]int, error) {
	idx, err := q.index()
	if err != nil {
		return nil, err
	}
	if s.SchemaVersion != SchemaVersion || s.ProjectID != q.ProjectID || s.ObservedAt <= 0 || s.Items == nil || len(s.Items) > len(q.AgentIDs) {
		return nil, ErrInvalidResponse
	}
	for i, item := range s.Items {
		pos, requested := idx[item.ID]
		if !requested || pos != 0 || item.ProjectID != q.ProjectID || item.ClusterID < 0 || item.LastSeenAt < 0 ||
			(item.Status != "allowed" && item.Status != "blocked") {
			return nil, ErrInvalidResponse
		}
		idx[item.ID] = i + 1
	}
	return idx, nil
}
