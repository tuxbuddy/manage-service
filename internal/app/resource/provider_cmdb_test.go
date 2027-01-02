package resource

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestCMDBProviderListAndGet(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer tok" {
			t.Errorf("missing bearer token")
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte("{\"items\":[{\"id\":\"ci-1\",\"name\":\"orders\",\"ip\":\"10.1.1.1\",\"status\":\"active\",\"attributes\":{\"owner\":\"alice\",\"tier\":2}}]}"))
	}))
	defer srv.Close()
	p := NewCMDBProvider(srv.URL, "tok", time.Second)
	if p.Name() != CMDBProviderName || p.Source() != ProviderSourceCMDB {
		t.Fatalf("bad identity: %s/%s", p.Name(), p.Source())
	}
	if err := NewRegistry().Register(p); err != nil {
		t.Fatalf("register provider: %v", err)
	}
	rows, err := p.List(context.Background(), Scope{})
	if err != nil || len(rows) != 1 {
		t.Fatalf("list: rows=%d err=%v", len(rows), err)
	}
	r := rows[0]
	if r.Kind != KindCMDB || r.ID != "cmdb-ci-1" || r.Hostname != "orders" || r.IP != "10.1.1.1" || r.Source != ProviderSourceCMDB {
		t.Fatalf("unexpected resource: %+v", r)
	}
	if r.Labels["owner"] != "alice" || r.Labels["tier"] != "2" {
		t.Fatalf("unexpected labels: %+v", r.Labels)
	}
	got, err := p.Get(context.Background(), Scope{}, "cmdb-ci-1")
	if err != nil || got == nil || got.Hostname != "orders" {
		t.Fatalf("get: got=%+v err=%v", got, err)
	}
	if rows, _ := p.List(context.Background(), Scope{Kind: "linux.host"}); len(rows) != 0 {
		t.Fatalf("kind filter should exclude: %d", len(rows))
	}
}

func TestCMDBProviderErrorsAndProjectVisibility(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte("[{\"id\":\"ci-2\",\"name\":\"proj-app\",\"project_id\":7}]"))
	}))
	defer srv.Close()
	p := NewCMDBProvider(srv.URL, "", time.Second)
	if rows, err := p.List(context.Background(), Scope{ProjectIDs: []uint64{1}}); err != nil || len(rows) != 0 {
		t.Fatalf("expected hidden for other project: rows=%d err=%v", len(rows), err)
	}
	if rows, err := p.List(context.Background(), Scope{ProjectIDs: []uint64{7}}); err != nil || len(rows) != 1 {
		t.Fatalf("expected visible for project 7: rows=%d err=%v", len(rows), err)
	}
	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(500) }))
	defer bad.Close()
	if _, err := NewCMDBProvider(bad.URL, "", time.Second).List(context.Background(), Scope{}); err == nil {
		t.Fatal("expected error on HTTP 500")
	}
}
