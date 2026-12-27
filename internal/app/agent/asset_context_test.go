package agent

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

func TestAssetContextVisibilityAndFailure(t *testing.T) {
	s := newTestService(t, time.Minute)
	ctx := t.Context()
	admin := seedUser(t, "admin", true)
	alice := seedUser(t, "alice", false)
	bob := seedUser(t, "bob", false)
	p1 := seedProject(t, alice, model.ProjectRoleAdmin)
	p2 := seedProject(t, bob, model.ProjectRoleAdmin)
	makeAgent := func(uuid string, project uint64) uint64 {
		in := sampleInput()
		in.AgentUUID = uuid
		in.Hostname = uuid
		if uuid == "host-b" {
			in.IP = "10.0.0.12"
			in.MAC = "AA:BB:CC:DD:EE:02"
		}
		a, e := s.Register(ctx, in)
		if e != nil {
			t.Fatal(e)
		}
		if _, e = s.Assign(ctx, admin, a.ID, project, 0); e != nil {
			t.Fatal(e)
		}
		return a.ID
	}
	a, b := makeAgent("host-a", p1.ID), makeAgent("host-b", p2.ID)
	var calls atomic.Int32
	token := strings.Repeat("x", 40)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var q contextQuery
		if json.NewDecoder(r.Body).Decode(&q) != nil || len(q.Targets) != 1 || q.Targets[0].ResourceID != "host-a" || r.Header.Get("Authorization") != "Bearer "+token || r.Header.Get("Cookie") != "" || r.Header.Get("X-API-Key") != "" {
			t.Error("unscoped or invalid request")
			w.WriteHeader(400)
			return
		}
		mode := calls.Add(1)
		row := q.Targets[0]
		if mode == 2 {
			row.ResourceID = "not-host-a"
		}
		if mode == 3 {
			w.WriteHeader(503)
			return
		}
		now := time.Now()
		if err := json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": []AssetContext{{AssetRef: row, State: "linked", Synced: &now, Environment: "prod"}}}); err != nil {
			t.Error(err)
		}
	}))
	defer server.Close()
	t.Setenv("ARK_CONTEXT_URL", server.URL)
	t.Setenv("ARK_CONTEXT_SOURCE", "test")
	t.Setenv("ARK_CONTEXT_TOKEN", token)
	if _, e := s.AssetContexts(ctx, bob, p1.ID, []uint64{a}); e == nil {
		t.Fatal("foreign project accepted")
	}
	if rows, e := s.AssetContexts(ctx, alice, p1.ID, []uint64{b, 9999}); e != nil || len(rows) != 0 || calls.Load() != 0 {
		t.Fatal("unauthorized IDs forwarded", e)
	}
	for _, state := range []string{"linked", "unavailable", "unavailable"} {
		rows, e := s.AssetContexts(ctx, alice, p1.ID, []uint64{a, b, a})
		if e != nil || len(rows) != 1 || rows[0].State != state {
			t.Fatalf("expected %s, got %v %v", state, rows, e)
		}
	}
	t.Setenv("ARK_CONTEXT_URL", "")
	rows, e := s.AssetContexts(ctx, alice, p1.ID, []uint64{a})
	if e != nil || len(rows) != 1 || rows[0].State != "disabled" || calls.Load() != 3 {
		t.Fatal("toggle ignored", e)
	}
}

func TestAlertAssetRoundBatchesByProjectAndStopsOnOutage(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var q contextQuery
		if err := json.NewDecoder(r.Body).Decode(&q); err != nil {
			t.Error(err)
			return
		}
		n := calls.Add(1)
		if n == 1 {
			if q.Project != "4" || len(q.Targets) != 100 {
				t.Errorf("bad first page %s/%d", q.Project, len(q.Targets))
			}
			for _, target := range q.Targets {
				if target.ResourceID == "foreign" {
					t.Error("leaked cross-project resource")
				}
			}
			now := time.Now().UTC()
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": []AssetContext{{AssetRef: q.Targets[0], State: "linked", Synced: &now, Environment: "prod"}}})
			return
		}
		w.WriteHeader(503)
	}))
	t.Cleanup(srv.Close)
	t.Setenv("ARK_CONTEXT_URL", srv.URL)
	t.Setenv("ARK_CONTEXT_TOKEN", strings.Repeat("x", 40))
	t.Setenv("ARK_CONTEXT_SOURCE", "test")
	ctx := WithAlertAssetRound(t.Context())
	nodes := []*model.Agent{}
	for k := 1; k <= 205; k++ {
		nodes = append(nodes, &model.Agent{ID: uint64(k), AgentUUID: "resource", ProjectID: 4})
	}
	nodes = append(nodes, &model.Agent{ID: 99, AgentUUID: "foreign", ProjectID: 5}, nodes[0])
	PrepareAlertAssets(ctx, 4, nodes)
	if calls.Load() != 0 {
		t.Fatal("prefetch on read")
	}
	for j := 0; j < 205; j++ {
		got := AlertAssetContext(ctx, nodes[j])
		if j == 0 && got.Environment != "prod" || j != 0 && got.State != "unavailable" {
			t.Fatalf("wrong identity %d: %+v", j, got)
		}
	}
	if calls.Load() != 2 || AlertAssetContext(ctx, nodes[0]).Environment != "prod" {
		t.Fatal("ignored outage or lost cache")
	}
	if AlertAssetContext(ctx, nodes[205]).Environment != "" {
		t.Fatal("used a different project's entry")
	}
}
