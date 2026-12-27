package tuxbuddy

import (
	"context"
	"math"
	"strings"
	"unicode/utf8"
)

// Agent contains inventory fields for general readers. Delivery gates should
// use ObserveAgents, which does not need the broader inventory permission.
type Agent struct {
	Observation
	Hostname string `json:"hostname"`
	IP       string `json:"ip"`
	OSFamily string `json:"os_family"`
}

// Validate rejects a response for a different host or project.
func (a Agent) Validate(projectID, agentID int64) error {
	if a.ID <= 0 || a.ProjectID <= 0 || a.ID != agentID || a.ProjectID != projectID || a.ClusterID < 0 || a.LastSeenAt < 0 ||
		(a.Status != "allowed" && a.Status != "blocked") {
		return ErrInvalidResponse
	}
	return nil
}

// Page contains a descending-ID page. Total is evaluated after filtering.
type Page[T any] struct {
	Items    []T   `json:"list"`
	Total    int64 `json:"total"`
	Page     int32 `json:"page"`
	PageSize int32 `json:"page_size"`
}

// HasNext reports if more rows were present at query time.
func (p Page[T]) HasNext() bool {
	return p.Page > 0 && p.PageSize > 0 && int64(p.Page)*int64(p.PageSize) < p.Total
}

func normalizePage(n, size int32) (int32, int32, error) {
	if n == 0 {
		n = 1
	}
	if size == 0 {
		size = 20
	}
	if n < 1 || size < 1 || size > 100 || n > math.MaxInt32/size {
		return 0, 0, ErrInvalidArgument
	}
	return n, size, nil
}

func (p Page[T]) validate(n, size int32) error {
	if p.Page != n || p.PageSize != size || p.Total < 0 || p.Items == nil || int64(len(p.Items)) > int64(size) {
		return ErrInvalidResponse
	}
	offset := int64(n-1) * int64(size)
	if int64(len(p.Items)) != max(int64(0), min(int64(size), p.Total-offset)) {
		return ErrListChanged
	}
	return nil
}

// AgentQuery is project scoped. Status may be "allowed", "blocked" or empty.
// Pagination is one-based and defaults to 20 items (maximum 100).
type AgentQuery struct {
	ClusterID       int64 // optional, requires Manage v0.8+
	ProjectID       int64
	Page, PageSize  int32
	Keyword, Status string
	OnlineOnly      bool
}

// Normalize validates filters and applies page defaults.
func (q AgentQuery) Normalize() (AgentQuery, error) {
	q.Keyword = strings.TrimSpace(q.Keyword)
	if q.ProjectID <= 0 || q.ClusterID < 0 || (q.Status != "" && q.Status != "allowed" && q.Status != "blocked") ||
		len(q.Keyword) > 512 || !utf8.ValidString(q.Keyword) || strings.ContainsAny(q.Keyword, "\r\n\x00") {
		return AgentQuery{}, ErrInvalidArgument
	}
	var err error
	q.Page, q.PageSize, err = normalizePage(q.Page, q.PageSize)
	return q, err
}

// ValidatePage checks identity, order, filters and pagination on a response.
func (q AgentQuery) ValidatePage(p Page[Agent]) error {
	q, err := q.Normalize()
	if err != nil {
		return err
	}
	if err := p.validate(q.Page, q.PageSize); err != nil {
		return err
	}
	for i, a := range p.Items {
		if a.Validate(q.ProjectID, a.ID) != nil || (q.ClusterID != 0 && a.ClusterID != q.ClusterID) || (q.OnlineOnly && !a.Online) || (q.Status != "" && a.Status != q.Status) ||
			(i > 0 && a.ID >= p.Items[i-1].ID) {
			return ErrInvalidResponse
		}
	}
	return nil
}

// AgentLister is the single capability used by WalkAgents.
type AgentLister interface {
	ListAgents(context.Context, AgentQuery) (Page[Agent], error)
}

// WalkAgents visits agents one at a time starting at q.Page. It stops on an
// error, a changed total, or repeated/out-of-order IDs. Pages are not a single
// database snapshot. Callbacks should tolerate a partial or restarted scan.
func WalkAgents(ctx context.Context, lister AgentLister, q AgentQuery, visit func(Agent) error) error {
	if lister == nil || visit == nil {
		return ErrInvalidArgument
	}
	q, err := q.Normalize()
	if err != nil {
		return err
	}
	var total, last int64
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		p, err := lister.ListAgents(ctx, q)
		if err != nil {
			return err
		}
		if err := q.ValidatePage(p); err != nil {
			return err
		}
		if last != 0 && (p.Total != total || len(p.Items) == 0 || p.Items[0].ID >= last) {
			return ErrListChanged
		}
		total = p.Total
		for _, a := range p.Items {
			if err := ctx.Err(); err != nil {
				return err
			}
			if err := visit(a); err != nil {
				return err
			}
			last = a.ID
		}
		if !p.HasNext() {
			return ctx.Err()
		}
		q.Page++
	}
}

// Repository contains publication metadata, without credentials or upstream URLs.
type Repository struct {
	ID                int64  `json:"id"`
	ProjectID         int64  `json:"project_id"`
	Name              string `json:"name"`
	MirrorPath        string `json:"mirror_path"`
	PackageFormat     string `json:"package_format"`
	Enabled           bool   `json:"enabled"`
	PublishedRevision string `json:"published_revision"`
	PackageCount      int64  `json:"package_count"`
	LastSyncAt        int64  `json:"last_sync_at"`
}

// Validate checks repository identity and invariants.
func (r Repository) Validate(projectID, repositoryID int64) error {
	if r.ID <= 0 || r.ProjectID <= 0 || r.ID != repositoryID || r.ProjectID != projectID || r.PackageCount < 0 || r.LastSyncAt < 0 ||
		(r.PackageFormat != "rpm" && r.PackageFormat != "deb") {
		return ErrInvalidResponse
	}
	return nil
}

// RepositoryTask is a summary of one repository operation. FinishedAt is
// Unix seconds or zero while the operation is unfinished.
type RepositoryTask struct {
	ID           int64  `json:"id"`
	RepositoryID int64  `json:"repository_id"`
	Type         string `json:"type"`
	Status       string `json:"status"`
	Summary      string `json:"summary"`
	CreatedAt    int64  `json:"created_at"`
	FinishedAt   int64  `json:"finished_at"`
}

// TaskQuery requires the expected project and repository. TaskType may be
// empty or a server type such as "repository_publish" or "repository_sync".
type TaskQuery struct {
	ProjectID, RepositoryID int64
	Page, PageSize          int32
	TaskType                string
}

// Normalize validates the repository filter and applies page defaults.
func (q TaskQuery) Normalize() (TaskQuery, error) {
	if q.ProjectID <= 0 || q.RepositoryID <= 0 || len(q.TaskType) > 32 {
		return TaskQuery{}, ErrInvalidArgument
	}
	for _, ch := range q.TaskType {
		valid := ch >= 'a' && ch <= 'z' || ch == '_' || ch >= '0' && ch <= '9'
		if !valid {
			return TaskQuery{}, ErrInvalidArgument
		}
	}
	var err error
	q.Page, q.PageSize, err = normalizePage(q.Page, q.PageSize)
	return q, err
}

// ValidatePage verifies the server checked repository membership and applied
// the requested type filter before pagination.
func (q TaskQuery) ValidatePage(projectID int64, p Page[RepositoryTask]) error {
	q, err := q.Normalize()
	if err != nil {
		return err
	}
	if q.ProjectID != projectID {
		return ErrInvalidResponse
	}
	if err := p.validate(q.Page, q.PageSize); err != nil {
		return err
	}
	for i, t := range p.Items {
		if t.ID <= 0 || t.RepositoryID != q.RepositoryID || t.Type == "" || t.Status == "" || t.CreatedAt <= 0 || t.FinishedAt < 0 ||
			(q.TaskType != "" && q.TaskType != t.Type) || (i > 0 && t.ID >= p.Items[i-1].ID) {
			return ErrInvalidResponse
		}
	}
	return nil
}
