package tuxbuddy

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"testing"
	"time"
)

type listFunc func(context.Context, AgentQuery) (Page[Agent], error)

func (f listFunc) ListAgents(ctx context.Context, q AgentQuery) (Page[Agent], error) {
	return f(ctx, q)
}

func TestWalkAgentsPagination(t *testing.T) {
	q := AgentQuery{ProjectID: 7, PageSize: 1}
	makeList := func(mode string) listFunc {
		return func(_ context.Context, q AgentQuery) (Page[Agent], error) {
			p := Page[Agent]{Page: q.Page, PageSize: 1, Total: 2, Items: []Agent{{Observation: Observation{ID: 3 - int64(q.Page), ProjectID: 7, Status: "allowed"}}}}
			if q.Page == 2 {
				switch mode {
				case "duplicate":
					p.Items[0].ID = 2
				case "change":
					p.Total = 3
				case "empty":
					p.Items = []Agent{}
				case "other":
					p.Items[0].ProjectID = 8
				case "error":
					return Page[Agent]{}, ErrUnavailable
				}
			}
			return p, nil
		}
	}
	for mode, want := range map[string]error{"ok": nil, "duplicate": ErrListChanged, "change": ErrListChanged, "empty": ErrListChanged, "other": ErrInvalidResponse, "error": ErrUnavailable} {
		n := 0
		err := WalkAgents(t.Context(), makeList(mode), q, func(a Agent) error { n++; return nil })
		if !errors.Is(err, want) || n < 1 || (err != nil && n != 1) || (err == nil && n != 2) {
			t.Fatalf("%s visits=%d err=%v", mode, n, err)
		}
	}
	stop := errors.New("stop")
	if !errors.Is(WalkAgents(t.Context(), makeList("ok"), q, func(Agent) error { return stop }), stop) {
		t.Fatal("ignored visitor error")
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	if !errors.Is(WalkAgents(ctx, makeList("ok"), q, func(Agent) error { cancel(); return nil }), context.Canceled) {
		t.Fatal("ignored context")
	}
}

func TestReadValidationBeforeIO(t *testing.T) {
	var c Client
	ctx := t.Context()
	for _, q := range []AgentQuery{{}, {ProjectID: 7, Page: -1}, {ProjectID: 7, PageSize: 101}, {ProjectID: 7, Status: "unknown"}, {ProjectID: 7, Keyword: "a\nb"}, {ProjectID: 7, Page: 1 << 30}} {
		if _, err := c.ListAgents(ctx, q); !errors.Is(err, ErrInvalidArgument) {
			t.Fatal(err)
		}
	}
	for _, q := range []TaskQuery{{}, {ProjectID: 7, RepositoryID: 1, TaskType: "bad type"}, {ProjectID: 7, RepositoryID: 3, PageSize: -1}} {
		if _, err := c.ListRepositoryTasks(ctx, q); !errors.Is(err, ErrInvalidArgument) {
			t.Fatal(err)
		}
	}
	if _, err := c.GetCommandAction(ctx, 7, -1); !errors.Is(err, ErrInvalidArgument) {
		t.Fatal(err)
	}
	if _, err := c.GetRepository(ctx, 0, 1); !errors.Is(err, ErrInvalidArgument) {
		t.Fatal(err)
	}
	if _, err := c.GetAgent(ctx, 0, 1); !errors.Is(err, ErrInvalidArgument) {
		t.Fatal(err)
	}
}

func TestHTTPReadContracts(t *testing.T) {
	const agent = `{"id":41,"project_id":7,"arch":"amd64","status":"allowed","online":"online","agent_installed":true,"agent_uuid":"a","last_seen_at":20}`
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		var data string
		switch r.URL.Path {
		case "/gateway/api/v1/agents/41":
			data = `{"agent":` + agent + `}`
		case "/gateway/api/v1/agents":
			if q.Get("online_only") != "true" || q.Get("keyword") != "a+b &c" || q.Get("project_id") != "7" || q.Get("page_size") != "20" || q.Get("status") != "allowed" {
				t.Error("incorrect query")
			}
			data = `{"page":1,"page_size":20,"list":[` + agent + `],"total":1}`
		case "/gateway/api/v1/repositories/3":
			data = `{"repository":{"id":3,"project_id":7,"name":"packages","package_format":"rpm","status":"enabled","last_sync_at":30}}`
		case "/gateway/api/v1/repositories/3/tasks":
			if q.Get("project_id") != "7" || q.Get("task_type") != "repository_sync" {
				t.Error("missing task filters")
			}
			data = `{"project_id":7,"page":1,"page_size":20,"list":[{"id":9,"repository_id":3,"type":"repository_sync","status":"pending","created_at":22,"finished_at":-62135596800}],"total":1}`
		case "/gateway/api/v1/command-actions/3":
			if q.Get("metadata_only") != "true" {
				t.Error("requested full command output")
			}
			data = `{"action":{"id":3,"project_id":7,"agent_id":41,"command_id":9,"status":"success","created_at":22,"finished_at":23}}`
		default:
			t.Error("unexpected path")
		}
		_, _ = fmt.Fprintf(w, `{"code":0,"data":%s}`, data)
	})
	ctx := t.Context()
	a, err := c.GetAgent(ctx, 7, 41)
	if err != nil || !a.Online || !a.AgentInstalled {
		t.Fatal(err)
	}
	p, err := c.ListAgents(ctx, AgentQuery{ProjectID: 7, Keyword: "a+b &c", OnlineOnly: true, Status: "allowed"})
	if err != nil || p.Total != 1 || p.Items[0] != a {
		t.Fatal(err)
	}
	r, err := c.GetRepository(ctx, 7, 3)
	if err != nil || !r.Enabled || r.LastSyncAt != 30 {
		t.Fatal(err)
	}
	page, err := c.ListRepositoryTasks(ctx, TaskQuery{ProjectID: 7, RepositoryID: 3, TaskType: "repository_sync"})
	if err != nil || page.Items[0].FinishedAt != 0 {
		t.Fatal(err)
	}
	record, err := c.GetCommandAction(ctx, 7, 3)
	if err != nil || record.Status != "success" {
		t.Fatal(err)
	}
	if _, err := c.GetAgent(ctx, 8, 41); !errors.Is(err, ErrInvalidResponse) {
		t.Fatal(err)
	}
	if _, err := c.GetRepository(ctx, 8, 3); !errors.Is(err, ErrInvalidResponse) {
		t.Fatal(err)
	}
	if _, err := c.GetCommandAction(ctx, 8, 3); !errors.Is(err, ErrInvalidResponse) {
		t.Fatal(err)
	}
}

type actionFunc func() (CommandAction, error)

func (f actionFunc) GetCommandAction(context.Context, int64, int64) (CommandAction, error) {
	return f()
}

func TestWaitCommandAction(t *testing.T) {
	ref := ActionRef{ProjectID: 7, ActionID: 3, AgentID: 41, CommandID: 9, BatchID: "b"}
	a := CommandAction{ID: 3, ProjectID: 7, AgentID: 41, CommandID: 9, BatchID: "b", CreatedAt: 20, FinishedAt: 21}
	for status, want := range map[string]error{"success": nil, "failed": ErrActionFailed, "timeout": ErrActionFailed, "unknown": ErrOutcomeUnknown, "new": ErrInvalidResponse} {
		a.Status = status
		n := 0
		got, err := WaitCommandAction(t.Context(), actionFunc(func() (CommandAction, error) { n++; return a, nil }), ref, 0)
		if !errors.Is(err, want) || n != 1 || (status != "new" && got.Status != status) {
			t.Fatalf("%s calls=%d err=%v", status, n, err)
		}
	}
	a.Status = "success"
	for _, change := range []func(*CommandAction){
		func(a *CommandAction) { a.AgentID++ }, func(a *CommandAction) { a.CommandID++ }, func(a *CommandAction) { a.BatchID = "another" },
		func(a *CommandAction) { a.ExitCode = 1 }, func(a *CommandAction) { a.FinishedAt = 0 }, func(a *CommandAction) { a.ProjectID++ },
	} {
		b := a
		change(&b)
		got, err := WaitCommandAction(t.Context(), actionFunc(func() (CommandAction, error) { return b, nil }), ref, 0)
		if !errors.Is(err, ErrInvalidResponse) || got.ID != 0 {
			t.Fatal("accepted mismatched action")
		}
	}
	n := 0
	b := a
	b.Status = "running"
	b.FinishedAt = 0
	poll := actionFunc(func() (CommandAction, error) {
		n++
		if n == 1 {
			return b, nil
		}
		return a, nil
	})
	if _, err := WaitCommandAction(t.Context(), poll, ref, 100*time.Millisecond); err != nil || n != 2 {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	if _, err := WaitCommandAction(ctx, actionFunc(func() (CommandAction, error) { return b, nil }), ref, 0); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}
	if _, err := WaitCommandAction(t.Context(), poll, ref, time.Millisecond); !errors.Is(err, ErrInvalidArgument) {
		t.Fatal(err)
	}
}
