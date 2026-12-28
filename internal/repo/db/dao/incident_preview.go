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

// IncidentPreviews batches a page into at most two extra database round trips.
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

	var queries []string
	var args []any
	for idx := range heads {
		h := &heads[idx]
		h.Peers = []IncidentPeer{}
		out[h.IncidentID] = h
		if !open[h.IncidentID] || h.AgentID == 0 || h.ResourceID == "" || h.FiredAt.IsZero() {
			continue
		}
		// Bound parameters for all data. Derived tables keep each LIMIT local
		// on SQLite, MySQL and PostgreSQL without dialect-specific time math.
		queries = append(queries, `SELECT ? AS anchor, candidate.member FROM (
			SELECT MAX(b.id) AS member FROM alert_instances b
			JOIN incidents i ON i.id=b.incident_id AND i.project_id=b.project_id
			WHERE b.project_id=? AND b.agent_id=? AND b.resource_id=? AND b.incident_id<>?
			AND b.fired_at BETWEEN ? AND ? AND i.status='open'
			GROUP BY b.incident_id ORDER BY MAX(b.fired_at) DESC, MAX(b.id) DESC LIMIT ?
		) candidate`)
		args = append(args, strconv.FormatUint(h.IncidentID, 10), project, h.AgentID, h.ResourceID, h.IncidentID,
			h.FiredAt.Add(-candidateWindow), h.FiredAt.Add(candidateWindow), queuePeerLimit+1)
	}
	if len(queries) == 0 {
		return out, nil
	}
	var peers []IncidentPeer
	err = db.Raw(`SELECT q.anchor, a.incident_id, a.id AS alert_id, a.rule_name, a.kind, a.target_label, a.target_value
		FROM (`+strings.Join(queries, " UNION ALL ")+`) q JOIN alert_instances a ON a.id=q.member
		WHERE a.project_id=? ORDER BY q.anchor, a.fired_at DESC, a.id DESC`, append(args, project)...).Scan(&peers).Error
	if err != nil {
		return nil, err
	}
	for _, peer := range peers {
		h := out[peer.Anchor]
		if h == nil {
			return nil, ErrDutyConflict
		}
		if len(h.Peers) == queuePeerLimit {
			h.More = true
			continue
		}
		h.Peers = append(h.Peers, peer)
	}
	return out, nil
}
