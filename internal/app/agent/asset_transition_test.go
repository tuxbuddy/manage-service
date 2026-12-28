package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

func TestAssetContextMoveAndReenable(t *testing.T) {
	s := newTestService(t, time.Minute)
	ctx := t.Context()
	admin := seedUser(t, "admin", true)
	alice := seedUser(t, "alice", false)
	bob := seedUser(t, "bob", false)
	first := seedProject(t, alice, model.ProjectRoleAdmin)
	second := seedProject(t, bob, model.ProjectRoleMember)
	in := sampleInput()
	in.AgentUUID = "stable"
	a, err := s.Register(ctx, in)
	if err != nil {
		t.Fatal(err)
	}
	assign := func(pid uint64) {
		t.Helper()
		if _, err := s.Assign(ctx, admin, a.ID, pid, 0); err != nil {
			t.Fatal(err)
		}
	}
	assign(first.ID)
	ref := AssetRef{AgentID: fmt.Sprint(a.ID), ResourceID: in.AgentUUID, ClusterID: "0"}
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var q contextQuery
		if json.NewDecoder(r.Body).Decode(&q) != nil || q.Source != "lab" || len(q.Targets) != 1 || q.Targets[0] != ref {
			t.Errorf("wrong inventory scope: %+v", q)
			w.WriteHeader(400)
			return
		}
		calls.Add(1)
		now := time.Now()
		if err := json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": []AssetContext{{
			AssetRef: ref, State: "linked", ProjectName: q.Project, Synced: &now,
		}}}); err != nil {
			t.Error(err)
		}
	}))
	defer server.Close()
	t.Setenv("ARK_CONTEXT_URL", server.URL)
	t.Setenv("ARK_CONTEXT_SOURCE", "lab")
	t.Setenv("ARK_CONTEXT_TOKEN", strings.Repeat("x", 40))
	check := func(user *model.User, pid uint64, want string, count int32) {
		t.Helper()
		for i, ids := range [][]uint64{{a.ID}, {a.ID, 99999, a.ID}} {
			rows, err := s.AssetContexts(ctx, user, pid, ids)
			switch want {
			case "denied":
				if err == nil || len(rows) > 0 {
					t.Fatal("foreign project accepted")
				}
			case "absent":
				if err != nil || len(rows) != 0 {
					t.Fatalf("old project still contains moved host: %+v %v", rows, err)
				}
			default:
				if err != nil || len(rows) != 1 || rows[0].State != want || rows[0].AssetRef != ref {
					t.Fatalf("%s: %+v %v", want, rows, err)
				}
				if want == "linked" {
					count++
					if rows[0].ProjectName != fmt.Sprint(pid) {
						t.Fatal("stale project", rows)
					}
				} else if !reflect.DeepEqual(rows[0], AssetContext{AssetRef: ref, State: "disabled"}) {
					t.Fatal("disabled with stale data", rows)
				}
			}
			if calls.Load() != count {
				t.Fatalf("request %d: got %d upstream calls, want %d", i, calls.Load(), count)
			}
		}
	}
	check(alice, first.ID, "linked", 0)
	t.Setenv("ARK_CONTEXT_URL", "")
	check(alice, first.ID, "disabled", 2)
	assign(second.ID)
	check(alice, first.ID, "absent", 2)
	check(bob, second.ID, "disabled", 2)
	t.Setenv("ARK_CONTEXT_URL", server.URL)
	check(alice, first.ID, "absent", 2)
	check(alice, second.ID, "denied", 2)
	check(bob, second.ID, "linked", 2)
}

func TestAssetContextDegradedResponses(t *testing.T) {
	ref := AssetRef{AgentID: "5", ResourceID: "stable", ClusterID: "3"}
	q := contextQuery{Source: "lab", Project: "2", Targets: []AssetRef{ref}}
	now := time.Now()
	for _, state := range []string{"stale", "unlinked", "restricted"} {
		t.Run(state, func(t *testing.T) {
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if err := json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": []AssetContext{{
					AssetRef: ref, State: state, Synced: &now, ProjectName: "prior", Environment: "old", Status: "active", HostOwners: []string{"private"},
				}}}); err != nil {
					t.Error(err)
				}
			}))
			defer upstream.Close()
			rows, code := lookupAssets(t.Context(), upstream.URL, strings.Repeat("x", 40), q)
			row := rows[ref]
			if code != 200 || len(rows) != 1 || row.Synced == nil || !row.Synced.Equal(now) {
				t.Fatal(code, rows)
			}
			if !reflect.DeepEqual(row, AssetContext{AssetRef: ref, State: state, Synced: row.Synced}) {
				t.Fatal("degraded response retained summary", row)
			}
		})
	}
}

func TestAssetContextTimeout(t *testing.T) {
	var calls atomic.Int32
	stop := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		var q contextQuery
		if err := json.NewDecoder(r.Body).Decode(&q); err != nil {
			t.Error(err)
			return
		}
		select {
		case <-r.Context().Done():
		case <-stop:
		}
	}))
	defer server.Close()
	defer close(stop)
	if arkClient.Timeout != time.Second {
		t.Fatal("unexpected timeout", arkClient.Timeout)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	rows, status := lookupAssets(ctx, server.URL, strings.Repeat("x", 40), contextQuery{Source: "lab", Project: "2", Targets: []AssetRef{{AgentID: "5", ResourceID: "stable", ClusterID: "3"}}})
	if ctx.Err() != nil || len(rows) != 0 || status != 0 || calls.Load() != 1 {
		t.Fatalf("expected one bounded request: %d calls, %v, %d, %v", calls.Load(), ctx.Err(), status, rows)
	}
}
