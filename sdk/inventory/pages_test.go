package inventory

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"testing"
)

func src(f Fetch) Agents[Identity] {
	return Agents[Identity]{Fetch: f, Identify: func(i Identity) Identity { return i }}
}

func fixture(s string) Fetch {
	return func(context.Context, string) ([]byte, error) { return []byte(s), nil }
}

func TestListOnlyFilteredPage(t *testing.T) {
	calls := 0
	a := src(func(_ context.Context, path string) ([]byte, error) {
		calls++
		u, err := url.Parse(path)
		if err != nil || u.Path != "/api/v1/agents" || u.Query().Get("project_id") != "1" || u.Query().Get("cluster_id") != "2" ||
			u.Query().Get("keyword") != "two & #号" || u.Query().Get("status") != "allowed" || u.Query().Get("page_size") != "100" || u.Query().Get("page") != "2" {
			t.Fatal(path)
		}
		return []byte(`{"code":0,"data":{"page":2,"page_size":100,"total":101,"cluster_id":2,"list":[{"id":3,"cluster_id":2,"project_id":1}]}}`), nil
	})
	p, err := a.List(t.Context(), Query{ProjectID: 1, ClusterID: 2, Keyword: "two & #号", Status: "allowed", Page: 2, PageSize: 200})
	if err != nil || p.PageSize != 100 || p.Total != 101 || len(p.List) != 1 || calls != 1 {
		t.Fatal(p, err, calls)
	}
}

func TestSmallerPagesAndOldClusterFallback(t *testing.T) {
	var sizes []string
	a := src(func(_ context.Context, path string) ([]byte, error) {
		u, _ := url.Parse(path)
		q := u.Query()
		sizes = append(sizes, q.Get("page_size"))
		if q.Get("project_id") != "7" || q.Get("cluster_id") != "3" {
			t.Fatal(path)
		}
		page := q.Get("page")
		return fmt.Appendf(nil, `{"code":0,"data":{"page":%s,"page_size":1,"total":3,"list":[{"id":%s,"project_id":7,"cluster_id":%s}]}}`, page, page, page), nil
	})
	rows, err := a.All(t.Context(), Query{ProjectID: 7, ClusterID: 3})
	if err != nil || len(rows) != 1 || rows[0].ID != 3 || strings.Join(sizes, ",") != "100,1,1" {
		t.Fatal(rows, sizes, err)
	}
	p, err := a.List(t.Context(), Query{ProjectID: 7, ClusterID: 3, PageSize: 1})
	if err != nil || p.Total != 1 || p.List[0].ID != 3 {
		t.Fatal(p, err)
	}
	p, err = a.List(t.Context(), Query{ProjectID: 7, ClusterID: 3, PageSize: 1, Page: 2})
	if err != nil || p.Total != 1 || len(p.List) != 0 {
		t.Fatal(p, err)
	}
}

func TestNeverReturnIncompleteSnapshot(t *testing.T) {
	first := `{"code":0,"data":{"page":1,"page_size":1,"total":2,"list":[{"id":1}]}}`
	for _, test := range []struct {
		body string
		want error
	}{
		{`{"code":0,"data":{"page":2,"page_size":1,"total":2,"list":[]}}`, ErrIncomplete},
		{`{"code":0,"data":{"page":2,"page_size":1,"total":2,"list":[{"id":1}]}}`, ErrIncomplete},
		{`{"code":0,"data":{"page":2,"page_size":1,"total":3,"list":[{"id":2}]}}`, ErrIncomplete},
		{first, ErrInvalid}, {`{}`, ErrInvalid}, {`{"code":1002,"message":"secret"}`, ErrInvalid},
		{`{"code":0,"data":{"page":2,"page_size":1,"list":[{"id":2}]}}`, ErrInvalid},
		{`{"code":0,"data":{"page":2,"page_size":1,"total":2,"list":[{}]}}`, ErrInvalid},
		{strings.Repeat("a", MaxResponseBytes+1), ErrLimit},
	} {
		n := 0
		a := src(func(context.Context, string) ([]byte, error) {
			n++
			if n == 1 {
				return []byte(first), nil
			}
			return []byte(test.body), nil
		})
		rows, err := a.All(t.Context(), Query{})
		if !errors.Is(err, test.want) || rows != nil || strings.Contains(err.Error(), "secret") {
			t.Fatal(err, rows)
		}
	}
	large := src(fixture(strings.Replace(first, `"total":2`, `"total":100001`, 1)))
	if rows, err := large.All(t.Context(), Query{}); !errors.Is(err, ErrLimit) || rows != nil {
		t.Fatal(rows, err)
	}
}

func TestBoundaryChecks(t *testing.T) {
	a := src(fixture(`{"code":0,"data":{"page":1,"page_size":1,"total":1,"cluster_id":3,"list":[{"id":2,"project_id":1,"cluster_id":4}]}}`))
	for _, q := range []Query{{ProjectID: 2}, {ClusterID: 3}, {ClusterID: 2}} {
		if _, err := a.List(t.Context(), q); !errors.Is(err, ErrInvalid) {
			t.Fatal(q, err)
		}
	}
	for _, q := range []Query{{Keyword: "\r\n"}, {ProjectID: ^uint64(0)}, {Status: strings.Repeat("x", 65)}} {
		if _, err := a.List(t.Context(), q); !errors.Is(err, ErrQuery) {
			t.Fatal(q, err)
		}
	}
	empty := src(fixture(`{"code":0,"data":{"page":1,"page_size":50,"total":0,"list":[]}}`))
	if p, err := empty.List(t.Context(), Query{}); err != nil || p.List == nil || p.Total != 0 {
		t.Fatal(p, err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := a.All(ctx, Query{}); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if _, err := src(nil).List(t.Context(), Query{}); !errors.Is(err, ErrQuery) {
		t.Fatal(err)
	}
}

func TestGetAndDirectory(t *testing.T) {
	a := src(fixture(`{"code":0,"data":{"agent":{"id":2,"project_id":1}}}`))
	if h, err := a.Get(t.Context(), 1, 2); err != nil || h.ID != 2 {
		t.Fatal(h, err)
	}
	for _, id := range [][2]uint64{{1, 0}, {2, 2}, {1, 3}} {
		if _, err := a.Get(t.Context(), id[0], id[1]); err == nil {
			t.Fatal(id)
		}
	}
	rows, err := Projects(t.Context(), fixture(`{"code":0,"data":{"list":[{"id":3,"name":"ci"}],"total":1,"page":1,"page_size":100}}`))
	if err != nil || len(rows) != 1 || rows[0].Name != "ci" {
		t.Fatal(rows, err)
	}
	legacy := fixture(`{"code":0,"data":{"list":[{"id":2,"project_id":3,"name":"web"}]}}`)
	if c, err := Clusters(t.Context(), legacy, 3); err != nil || len(c) != 1 || c[0].Name != "web" {
		t.Fatal(c, err)
	}
	if _, err := Clusters(t.Context(), legacy, 2); !errors.Is(err, ErrInvalid) {
		t.Fatal(err)
	}
	if _, err := Clusters(t.Context(), legacy, 0); !errors.Is(err, ErrQuery) {
		t.Fatal(err)
	}
}
