package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	apperrors "github.com/tuxbuddy/manage-service/internal/pkg/errors"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// Limits output to display values, never upstream metadata or a contact record.
type AssetRef struct {
	AgentID    string `json:"agent_id"`
	ResourceID string `json:"resource_id"`
	ClusterID  string `json:"cluster_id"`
}
type AssetContext struct {
	AssetRef
	State        string     `json:"state"`
	ProjectName  string     `json:"project_name,omitempty"`
	Environment  string     `json:"environment,omitempty"`
	Status       string     `json:"status,omitempty"`
	Synced       *time.Time `json:"last_successful_sync_at,omitempty"`
	Applications []struct {
		Name   string   `json:"name"`
		Owners []string `json:"owners"`
	} `json:"applications,omitempty"`
	HostOwners        []string `json:"host_owners,omitempty"`
	EnvironmentOwners []string `json:"environment_owners,omitempty"`
	Recent            []struct {
		At      time.Time `json:"at"`
		Summary string    `json:"summary"`
	} `json:"recent_changes,omitempty"`
}

type contextQuery struct {
	Source  string     `json:"source"`
	Project string     `json:"project_id"`
	Targets []AssetRef `json:"targets"`
}

var arkClient = &http.Client{
	Timeout:       time.Second,
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

func (s *Service) AssetContexts(ctx context.Context, operator *model.User, project uint64, ids []uint64) ([]AssetContext, error) {
	if project == 0 || len(ids) == 0 || len(ids) > 100 {
		return nil, apperrors.BadRequest("invalid asset context range")
	}
	all, scope, err := s.scopeFor(ctx, operator)
	if err != nil {
		return nil, err
	}
	if !all && !slices.Contains(scope, project) {
		return nil, apperrors.NotFound("instance not found")
	}
	rows, err := s.repo.GetByIDs(ctx, ids)
	if err != nil {
		return nil, wrapDBError(err)
	}
	source, url, token := os.Getenv("ARK_CONTEXT_SOURCE"), os.Getenv("ARK_CONTEXT_URL"), os.Getenv("ARK_CONTEXT_TOKEN")
	req := contextQuery{Source: source, Project: strconv.FormatUint(project, 10)}
	out := make([]AssetContext, 0, len(rows))
	for _, id := range ids {
		a := rows[id]
		if a == nil || a.ProjectID != project {
			continue
		}
		delete(rows, id)
		ref := AssetRef{fmt.Sprint(a.ID), a.AgentUUID, fmt.Sprint(a.ClusterID)}
		state := "unavailable"
		switch {
		case url == "":
			state = "disabled"
		case a.AgentUUID == "":
			state = "unlinked"
		default:
			req.Targets = append(req.Targets, ref)
		}
		out = append(out, AssetContext{AssetRef: ref, State: state})
	}
	if len(req.Targets) == 0 {
		return out, nil
	}
	data, status := lookupAssets(ctx, url, token, req)
	for i, item := range out {
		if item.State != "unavailable" {
			continue
		}
		if row, ok := data[item.AssetRef]; ok {
			out[i] = row
		} else if status == http.StatusForbidden {
			out[i].State = "restricted"
		}
	}
	return out, nil
}

// One bounded server-to-server call per page. No user headers or browser cookies.
func lookupAssets(ctx context.Context, base, token string, query contextQuery) (map[AssetRef]AssetContext, int) {
	u, e := url.Parse(base)
	if e != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.Scheme != "https" && u.Scheme != "http") || len(token) < 32 || query.Source == "" {
		return nil, 0
	}
	body, e := json.Marshal(query)
	if e != nil {
		return nil, 0
	}
	req, e := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(base, "/")+"/internal/v1/asset-context/batch", bytes.NewReader(body))
	if e != nil {
		return nil, 0
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	res, e := arkClient.Do(req)
	if e != nil {
		return nil, 0
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode != http.StatusOK {
		return nil, res.StatusCode
	}
	var result struct {
		Code *int           `json:"code"`
		Data []AssetContext `json:"data"`
	}
	const limit = 1 << 20
	data, e := io.ReadAll(io.LimitReader(res.Body, limit+1))
	if e != nil || len(data) > limit || json.Unmarshal(data, &result) != nil || result.Code == nil || *result.Code != 0 {
		return nil, 0
	}
	records := map[AssetRef]AssetContext{}
	for _, row := range result.Data {
		if _, dup := records[row.AssetRef]; dup {
			return nil, 0
		}
		switch row.State {
		case "linked":
			if row.Synced == nil {
				continue
			}
			records[row.AssetRef] = row
		case "unlinked", "stale", "restricted":
			records[row.AssetRef] = AssetContext{AssetRef: row.AssetRef, State: row.State, Synced: row.Synced}
		}
	}
	return records, res.StatusCode
}

// AlertAssetContext accepts a server-resolved agent, never user-supplied owner
// labels. Only an exact project, cluster and resource match may affect routing.
func AlertAssetContext(ctx context.Context, row *model.Agent) AssetContext {
	if row == nil || row.ProjectID == 0 || row.ID == 0 || row.AgentUUID == "" {
		return AssetContext{State: "unlinked"}
	}
	endpoint := os.Getenv("ARK_CONTEXT_URL")
	if endpoint == "" {
		return AssetContext{State: "disabled"}
	}
	key := assetKey(row)
	if batch, _ := ctx.Value(assetRoundKey{}).(*assetRound); batch != nil {
		return batch.resolve(ctx, endpoint, row.ProjectID, key)
	}
	entries, _ := lookupAssets(ctx, endpoint, os.Getenv("ARK_CONTEXT_TOKEN"), contextQuery{Source: os.Getenv("ARK_CONTEXT_SOURCE"), Project: fmt.Sprint(row.ProjectID), Targets: []AssetRef{key}})
	if entry, ok := entries[key]; ok {
		return entry
	}
	return AssetContext{State: "unavailable"}
}

func assetKey(a *model.Agent) AssetRef {
	return AssetRef{fmt.Sprint(a.ID), a.AgentUUID, fmt.Sprint(a.ClusterID)}
}

type assetRoundKey struct{}
type assetRound struct {
	mu      sync.Mutex
	budget  time.Duration
	entries map[uint64]map[AssetRef]AssetContext
	pending map[uint64][]AssetRef
}

// WithAlertAssetRound scopes the optional Ark latency budget and identity cache
// to one evaluation. A down integration must not add one timeout per alert.
func WithAlertAssetRound(ctx context.Context) context.Context {
	if os.Getenv("ARK_CONTEXT_URL") == "" {
		return ctx
	}
	return context.WithValue(ctx, assetRoundKey{}, &assetRound{budget: 2 * time.Second, entries: map[uint64]map[AssetRef]AssetContext{}, pending: map[uint64][]AssetRef{}})
}

// PrepareAlertAssets queues only breached agents. No network request occurs
// unless a new incident actually needs to be assigned.
func PrepareAlertAssets(ctx context.Context, p uint64, rows []*model.Agent) {
	r, _ := ctx.Value(assetRoundKey{}).(*assetRound)
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	seen := make(map[AssetRef]bool)
	pending := make([]AssetRef, 0, len(rows))
	for _, a := range rows {
		if a == nil || a.ProjectID != p || a.AgentUUID == "" || a.ID == 0 {
			continue
		}
		key := assetKey(a)
		if _, ok := r.entries[p][key]; ok || seen[key] {
			continue
		}
		pending = append(pending, key)
		seen[key] = true
	}
	r.pending[p] = pending
}

func (r *assetRound) resolve(ctx context.Context, endpoint string, p uint64, key AssetRef) AssetContext {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.entries[p] == nil {
		r.entries[p] = make(map[AssetRef]AssetContext)
	}
	if v, ok := r.entries[p][key]; ok {
		return v
	}
	if r.budget <= 0 {
		return AssetContext{State: "unavailable"}
	}
	targets := []AssetRef{key}
	rest := r.pending[p]
	for len(rest) > 0 && len(targets) < 100 {
		k := rest[0]
		rest = rest[1:]
		if k != key {
			targets = append(targets, k)
		}
	}
	r.pending[p] = rest
	start := time.Now()
	call, cancel := context.WithTimeout(ctx, r.budget)
	defer cancel()
	result, _ := lookupAssets(call, endpoint, os.Getenv("ARK_CONTEXT_TOKEN"), contextQuery{Source: os.Getenv("ARK_CONTEXT_SOURCE"), Project: fmt.Sprint(p), Targets: targets})
	r.budget -= time.Since(start)
	if result == nil {
		r.budget = 0
	}
	for _, k := range targets {
		entry, ok := result[k]
		if !ok {
			entry = AssetContext{State: "unavailable"}
		}
		r.entries[p][k] = entry
	}
	return r.entries[p][key]
}
