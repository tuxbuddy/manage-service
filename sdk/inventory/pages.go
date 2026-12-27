// Package inventory reads the Manage HTTP inventory through a caller-owned
// transport. It keeps the caller's authentication, network policy and DTOs.
// The root SDK package provides the typed HTTPS and Kitex read interfaces.
package inventory

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/url"
	"strconv"
	"strings"
	"unicode/utf8"
)

const (
	MaxPageSize      = 100
	MaxResponseBytes = 4 << 20
	MaxRecords       = 100_000
	maxPages         = 2_000
)

var (
	ErrQuery      = errors.New("inventory: invalid query or configuration")
	ErrInvalid    = errors.New("inventory: invalid response")
	ErrIncomplete = errors.New("inventory: incomplete or changing snapshot")
	ErrLimit      = errors.New("inventory: snapshot limit exceeded")
)

// Fetch receives a GET path beginning with /api/v1/. Only return a complete
// successful HTTP body. Limit reads to MaxResponseBytes+1 before allocation,
// disable redirects and bind requests to ctx. Never log credentials or bodies.
type Fetch func(ctx context.Context, path string) ([]byte, error)

// Identity contains the fields needed to verify containment and uniqueness.
type Identity struct {
	ID        uint64 `json:"id"`
	ProjectID uint64 `json:"project_id"`
	ClusterID uint64 `json:"cluster_id"`
}

// Agents uses Identify to verify the caller's representation of each agent.
type Agents[T any] struct {
	Fetch    Fetch
	Identify func(T) Identity
}

// Query uses one-based pages. Zero project selects all authorized projects.
// PageSize defaults to 50 and clamps at MaxPageSize.
type Query struct {
	ProjectID, ClusterID uint64
	Page, PageSize       int
	Status, Keyword      string
}

type Page[T any] struct {
	List           []T
	Total          int64
	Page, PageSize int
}

type wirePage[T any] struct {
	List      []T    `json:"list"`
	Total     *int64 `json:"total"`
	Page      int    `json:"page"`
	Size      int    `json:"page_size"`
	ClusterID uint64 `json:"cluster_id"`
}

func (q Query) normalize() (Query, error) {
	if q.Page <= 0 {
		q.Page = 1
	}
	if q.PageSize <= 0 {
		q.PageSize = 50
	}
	q.PageSize = min(q.PageSize, MaxPageSize)
	if q.Page > math.MaxInt32 || q.ProjectID > math.MaxInt64 || q.ClusterID > math.MaxInt64 ||
		len(q.Status) > 64 || len(q.Keyword) > 512 || !utf8.ValidString(q.Status) || !utf8.ValidString(q.Keyword) ||
		strings.ContainsAny(q.Status+q.Keyword, "\r\n\x00") {
		return Query{}, ErrQuery
	}
	return q, nil
}

func (q Query) path(resource string) string {
	values := url.Values{"page": {strconv.Itoa(q.Page)}, "page_size": {strconv.Itoa(q.PageSize)}}
	if q.ProjectID != 0 {
		values.Set("project_id", strconv.FormatUint(q.ProjectID, 10))
	}
	if q.ClusterID != 0 {
		values.Set("cluster_id", strconv.FormatUint(q.ClusterID, 10))
	}
	if q.Status != "" {
		values.Set("status", q.Status)
	}
	if q.Keyword != "" {
		values.Set("keyword", q.Keyword)
	}
	return "/api/v1/" + resource + "?" + values.Encode()
}

type source[T any] struct {
	fetch    Fetch
	identify func(T) Identity
	resource string
	unpaged  bool
}

// read validates structural metadata first. Manage v0.7 ignores cluster_id,
// so only trust that filter when v0.8+ confirms it in the response.
func (s source[T]) read(ctx context.Context, q Query, seen map[uint64]struct{}) (Page[T], bool, error) {
	var zero Page[T]
	if s.fetch == nil || s.identify == nil {
		return zero, false, ErrQuery
	}
	if err := ctx.Err(); err != nil {
		return zero, false, err
	}
	body, err := s.fetch(ctx, q.path(s.resource))
	if err != nil {
		return zero, false, err
	}
	if err := ctx.Err(); err != nil {
		return zero, false, err
	}
	if len(body) > MaxResponseBytes {
		return zero, false, ErrLimit
	}
	var response struct {
		Code *int        `json:"code"`
		Data wirePage[T] `json:"data"`
	}
	if json.Unmarshal(body, &response) != nil || response.Code == nil {
		return zero, false, ErrInvalid
	}
	if *response.Code != 0 {
		return zero, false, fmt.Errorf("%w (code=%d)", ErrInvalid, *response.Code)
	}
	w := response.Data
	if w.List == nil || (w.ClusterID != 0 && w.ClusterID != q.ClusterID) {
		return zero, false, ErrInvalid
	}
	if s.unpaged && w.Total == nil && w.Page == 0 && w.Size == 0 && q.Page == 1 {
		total := int64(len(w.List))
		if total > MaxRecords {
			return zero, false, ErrLimit
		}
		w.Total, w.Page, w.Size = &total, 1, max(len(w.List), 1)
	} else if w.Total == nil || *w.Total < 0 || w.Page != q.Page || w.Size <= 0 || w.Size > q.PageSize {
		return zero, false, ErrInvalid
	}
	offset := int64(w.Page-1) * int64(w.Size)
	if int64(len(w.List)) != min(int64(w.Size), max(*w.Total-offset, 0)) {
		return zero, false, ErrIncomplete
	}
	for _, item := range w.List {
		key := s.identify(item)
		if key.ID == 0 || (q.ProjectID != 0 && key.ProjectID != q.ProjectID) ||
			(w.ClusterID != 0 && key.ClusterID != w.ClusterID) {
			return zero, false, ErrInvalid
		}
		if _, exists := seen[key.ID]; exists {
			return zero, false, ErrIncomplete
		}
		seen[key.ID] = struct{}{}
	}
	return Page[T]{List: w.List, Total: *w.Total, Page: w.Page, PageSize: w.Size}, w.ClusterID == q.ClusterID, nil
}

func (s source[T]) all(ctx context.Context, q Query) ([]T, error) {
	seen := make(map[uint64]struct{})
	out := make([]T, 0)
	var total int64
	var confirmed bool
	for q.Page = 1; q.Page <= maxPages; q.Page++ {
		p, ok, err := s.read(ctx, q, seen)
		if err != nil {
			return nil, err
		}
		if q.Page == 1 {
			if p.Total > MaxRecords || p.Total > int64(p.PageSize)*maxPages {
				return nil, ErrLimit
			}
			total, q.PageSize, confirmed = p.Total, p.PageSize, ok
		}
		if total != p.Total || q.PageSize != p.PageSize || confirmed != ok {
			return nil, ErrIncomplete
		}
		for _, v := range p.List {
			if confirmed || s.identify(v).ClusterID == q.ClusterID {
				out = append(out, v)
			}
		}
		if int64(len(seen)) == total {
			return out, nil
		}
	}
	return nil, ErrLimit
}

func (a Agents[T]) source() source[T] {
	return source[T]{fetch: a.Fetch, identify: a.Identify, resource: "agents"}
}

// Get verifies the returned agent ID. Pass a non-zero projectID when the
// caller has an expected project as well as a scoped credential.
func (a Agents[T]) Get(ctx context.Context, projectID, agentID uint64) (T, error) {
	var zero T
	if a.Fetch == nil || a.Identify == nil || agentID == 0 || agentID > math.MaxInt64 || projectID > math.MaxInt64 {
		return zero, ErrQuery
	}
	if err := ctx.Err(); err != nil {
		return zero, err
	}
	raw, err := a.Fetch(ctx, "/api/v1/agents/"+strconv.FormatUint(agentID, 10))
	if err != nil {
		return zero, err
	}
	if err := ctx.Err(); err != nil {
		return zero, err
	}
	if len(raw) > MaxResponseBytes {
		return zero, ErrLimit
	}
	var env struct {
		Code *int `json:"code"`
		Data struct {
			Agent *T `json:"agent"`
		} `json:"data"`
	}
	if json.Unmarshal(raw, &env) != nil || env.Code == nil || *env.Code != 0 || env.Data.Agent == nil {
		return zero, ErrInvalid
	}
	id := a.Identify(*env.Data.Agent)
	if id.ID != agentID || (projectID != 0 && id.ProjectID != projectID) {
		return zero, ErrInvalid
	}
	return *env.Data.Agent, nil
}

// List reads one filtered page. On a pre-v0.8 server, cluster filtering
// falls back to a verified scan of only the requested project.
func (a Agents[T]) List(ctx context.Context, q Query) (Page[T], error) {
	q, err := q.normalize()
	if err != nil {
		return Page[T]{}, err
	}
	p, confirmed, err := a.source().read(ctx, q, make(map[uint64]struct{}))
	if err != nil || confirmed {
		return p, err
	}
	all, err := a.All(ctx, q)
	if err != nil {
		return Page[T]{}, err
	}
	start := int(min(int64(len(all)), int64(q.Page-1)*int64(q.PageSize)))
	end := min(len(all), start+q.PageSize)
	return Page[T]{List: all[start:end:end], Total: int64(len(all)), Page: q.Page, PageSize: q.PageSize}, nil
}

// All ignores Page and PageSize, uses the largest supported size and returns
// no partial rows on failure. Pages do not constitute a database transaction.
func (a Agents[T]) All(ctx context.Context, q Query) ([]T, error) {
	q.Page, q.PageSize = 1, MaxPageSize
	q, err := q.normalize()
	if err != nil {
		return nil, err
	}
	return a.source().all(ctx, q)
}

type Project struct {
	ID   uint64 `json:"id"`
	Name string `json:"name"`
}

type Cluster struct {
	ID        uint64 `json:"id"`
	ProjectID uint64 `json:"project_id"`
	Name      string `json:"name"`
}

// Projects lists the complete authorized directory.
func Projects(ctx context.Context, fetch Fetch) ([]Project, error) {
	s := source[Project]{resource: "projects", fetch: fetch, identify: func(p Project) Identity { return Identity{ID: p.ID} }}
	return s.all(ctx, Query{PageSize: MaxPageSize})
}

// Clusters supports both the unpaged project directory and paginated results.
func Clusters(ctx context.Context, fetch Fetch, projectID uint64) ([]Cluster, error) {
	if projectID == 0 || projectID > math.MaxInt64 {
		return nil, ErrQuery
	}
	s := source[Cluster]{resource: "projects/" + strconv.FormatUint(projectID, 10) + "/clusters", fetch: fetch, unpaged: true,
		identify: func(c Cluster) Identity {
			if c.ProjectID != projectID {
				return Identity{}
			}
			return Identity{ID: c.ID}
		}}
	return s.all(ctx, Query{PageSize: MaxPageSize})
}
