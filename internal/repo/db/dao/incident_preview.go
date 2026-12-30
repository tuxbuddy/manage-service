package dao

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

const (
	candidateWindow = 10 * time.Minute
	queuePeerLimit  = 3
)

// IncidentPreview deliberately omits both stored JSON blobs and notification data.
// The latest attached alert is the same anchor used when opening a case without
// an explicit alert_id. Counts describe all attached alerts, not just that one.
type IncidentPreview struct {
	IncidentID  uint64         `json:"-"`
	ResourceID  string         `json:"-"`
	AgentID     uint64         `json:"agent_id"`
	AlertID     uint64         `json:"alert_id"`
	AlertCount  int            `json:"alert_count"`
	ActiveCount int            `json:"active_count"`
	Kind        string         `json:"kind"`
	Severity    string         `json:"severity"`
	State       string         `json:"state"`
	FiredAt     time.Time      `json:"fired_at"`
	TargetLabel string         `json:"target_label,omitempty"`
	TargetValue string         `json:"target_value,omitempty"`
	Peers       []IncidentPeer `gorm:"-" json:"peers"`
	More        bool           `gorm:"-" json:"more"`
}

type IncidentPeer struct {
	Anchor      uint64 `json:"-"`
	IncidentID  uint64 `json:"incident_id"`
	AlertID     uint64 `json:"alert_id"`
	RuleName    string `json:"rule_name"`
	Kind        string `json:"kind"`
	TargetLabel string `json:"target_label,omitempty"`
	TargetValue string `json:"target_value,omitempty"`
}

// IncidentPreviews batches the heads and peers in two queries, with one bounded
// retry for differing windows that could hide earlier matches.
// Searching only the displayed rows would conceal peers on a different page
// or under a different owner. Cap every anchor independently, including when
// a single noisy node accounts for most of the alerts in the project.
func (r *AlertRepository) IncidentPreviews(ctx context.Context, project uint64, rows []model.Incident) (map[uint64]*IncidentPreview, error) {
	out := make(map[uint64]*IncidentPreview, len(rows))
	if len(rows) == 0 {
		return out, nil
	}
	if len(rows) > 100 {
		return nil, fmt.Errorf("incident preview page exceeds 100 rows")
	}
	ids := make([]uint64, 0, len(rows))
	open := make(map[uint64]bool, len(rows))
	for _, row := range rows {
		if row.ProjectID != project {
			return nil, ErrDutyConflict
		}
		ids = append(ids, row.ID)
		open[row.ID] = row.Status == "open"
	}
	db := r.db.WithContext(ctx)
	var heads []IncidentPreview
	err := db.Raw(`SELECT a.id AS alert_id, a.incident_id, a.agent_id, a.resource_id, a.kind,
		a.severity, a.state, a.fired_at, a.target_label, a.target_value, counts.alert_count, counts.active_count
		FROM alert_instances a JOIN (
			SELECT incident_id, MAX(id) AS newest, COUNT(*) AS alert_count,
			SUM(CASE WHEN state IN (?, ?) THEN 1 ELSE 0 END) AS active_count
			FROM alert_instances WHERE project_id=? AND incident_id IN (?) GROUP BY incident_id
		) counts ON counts.newest=a.id AND counts.incident_id=a.incident_id
		WHERE a.project_id=?`, model.AlertStateFiring, model.AlertStateDiagnosing, project, ids, project).Scan(&heads).Error
	if err != nil {
		return nil, err
	}

	// One rule evaluation can open a full page of cases on the same node.
	// Fetch that resource's shared prefix once, retaining each alert's exact
	// timestamp boundaries. Keep disjoint periods in separate bounded queries.
	type scope struct {
		agent    uint64
		resource string
		period   time.Time
	}
	positions := make(map[scope]int)
	var groups []peerGroup
	for idx := range heads {
		h := &heads[idx]
		h.Peers = []IncidentPeer{}
		out[h.IncidentID] = h
		if !open[h.IncidentID] || h.AgentID == 0 || h.ResourceID == "" || h.FiredAt.IsZero() {
			continue
		}
		key := scope{h.AgentID, h.ResourceID, h.FiredAt.UTC().Truncate(candidateWindow)}
		pos, ok := positions[key]
		if !ok {
			pos = len(groups)
			positions[key] = pos
			groups = append(groups, peerGroup{})
		}
		groups[pos] = append(groups[pos], h)
	}
	retry, err := r.fillPeers(ctx, project, groups)
	if err != nil {
		return nil, err
	}
	if len(retry) > 0 {
		// At most one extra batch. Each of these groups now has a single
		// anchor, so its SQL bounds are the exact requested interval.
		if _, err = r.fillPeers(ctx, project, retry); err != nil {
			return nil, err
		}
	}
	return out, nil
}

type peerGroup []*IncidentPreview

type timedPeer struct {
	IncidentPeer
	FiredAt time.Time
}

func (r *AlertRepository) fillPeers(ctx context.Context, project uint64, groups []peerGroup) ([]peerGroup, error) {
	if len(groups) == 0 {
		return nil, nil
	}
	var queries []string
	var args []any
	for _, group := range groups {
		h := group[0]
		low, high := h.FiredAt, h.FiredAt
		for _, a := range group[1:] {
			if a.FiredAt.Before(low) {
				low = a.FiredAt
			}
			if a.FiredAt.After(high) {
				high = a.FiredAt
			}
		}
		low = low.Add(-candidateWindow)
		high = high.Add(candidateWindow)
		// Four distinct other incidents prove "more". Include one extra
		// slot for the anchor itself, which varies between siblings.
		queries = append(queries, "SELECT ? AS anchor, candidate.member FROM ("+candidateMembers+") candidate")
		args = append(args, strconv.FormatUint(h.IncidentID, 10), project, h.AgentID, h.ResourceID, 0, low, high, high, queuePeerLimit+2)
	}
	var peers []timedPeer
	err := r.db.WithContext(ctx).Raw(`SELECT q.anchor,a.incident_id,a.id AS alert_id,a.rule_name,a.kind,a.target_label,a.target_value,a.fired_at
    FROM (`+strings.Join(queries, " UNION ALL ")+`) q JOIN alert_instances a ON a.id=q.member
    WHERE a.project_id=? ORDER BY q.anchor,a.fired_at DESC,a.id DESC`, append(args, project)...).Scan(&peers).Error
	if err != nil {
		return nil, err
	}
	byGroup := make(map[uint64][]timedPeer, len(groups))
	for _, p := range peers {
		byGroup[p.Anchor] = append(byGroup[p.Anchor], p)
	}
	var retry []peerGroup
	for _, group := range groups {
		matches := byGroup[group[0].IncidentID]
		for _, h := range group {
			// A row newer than this anchor's upper edge could have displaced
			// a valid peer, even another alert of the same incident. Never trim
			// that prefix in memory. Re-read the anchor with its own bounds.
			if len(group) > 1 && len(matches) > 0 && matches[0].FiredAt.After(h.FiredAt.Add(candidateWindow)) {
				retry = append(retry, peerGroup{h})
				continue
			}
			for _, p := range matches {
				if p.FiredAt.Before(h.FiredAt.Add(-candidateWindow)) {
					break
				}
				if p.IncidentID == h.IncidentID {
					continue
				}
				if len(h.Peers) == queuePeerLimit {
					h.More = true
					break
				}
				p.Anchor = h.IncidentID
				h.Peers = append(h.Peers, p.IncidentPeer)
			}
		}
	}
	return retry, nil
}
