package tuxbuddy

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"
)

type observerFunc func(context.Context, Query) (Snapshot, error)

func (f observerFunc) ObserveAgents(ctx context.Context, q Query) (Snapshot, error) { return f(ctx, q) }

func sample(now int64) (Plan, Snapshot) {
	return Plan{ProjectID: 7, Targets: []Target{{AgentID: 41, ClusterID: 2, AgentUUID: "node-a", Arch: "amd64"}}},
		Snapshot{SchemaVersion: 1, ProjectID: 7, ObservedAt: now, Items: []Observation{{
			ID: 41, ProjectID: 7, ClusterID: 2, AgentUUID: "node-a", Arch: "x86_64", AgentVersion: "1",
			Status: "allowed", Online: true, AgentInstalled: true, LastSeenAt: now - 10,
		}}}
}

func TestPreflightReasonsAndExpiry(t *testing.T) {
	now := time.Unix(10000, 0)
	for _, tc := range []struct {
		reason Reason
		change func(*Observation)
	}{
		{Ready, func(*Observation) {}},
		{Blocked, func(a *Observation) { a.Status = "blocked" }},
		{NotInstalled, func(a *Observation) { a.AgentInstalled = false }},
		{WrongIdentity, func(a *Observation) { a.AgentUUID = "node-b" }},
		{WrongArch, func(a *Observation) { a.Arch = "arm64" }},
		{WrongCluster, func(a *Observation) { a.ClusterID = 42 }},
		{Offline, func(a *Observation) { a.Online = false }},
		{StaleHeartbeat, func(a *Observation) { a.LastSeenAt = now.Unix() - 181 }},
		{NoHeartbeat, func(a *Observation) { a.LastSeenAt = 0 }},
		{FutureHeartbeat, func(a *Observation) { a.LastSeenAt = now.Unix() + 1 }},
	} {
		t.Run(string(tc.reason), func(t *testing.T) {
			p, s := sample(now.Unix())
			tc.change(&s.Items[0])
			r, err := Evaluate(p, s, now)
			if len(r.Results) != 1 || r.Results[0].Reason != tc.reason {
				t.Fatalf("%+v %v", r, err)
			}
			if tc.reason == Ready {
				if err != nil || !r.ReadyAt(now) || !r.ReadyAt(now.Add(15*time.Second)) || r.ReadyAt(now.Add(16*time.Second)) || r.ReadyAt(now.Add(-time.Second)) {
					t.Fatalf("unexpected validity: %+v %v", r, err)
				}
			} else if !errors.Is(err, ErrNotReady) || r.ReadyAt(now) || r.ValidUntil != 0 {
				t.Fatalf("must block: %+v %v", r, err)
			}
		})
	}
	p, s := sample(now.Unix())
	s.Items[0].LastSeenAt = now.Unix() - 180
	r, err := Evaluate(p, s, now)
	if err != nil || r.ValidUntil != now.Unix() || r.ReadyAt(now.Add(time.Second)) {
		t.Fatal("heartbeat must cap report expiry")
	}
	p.MaxHeartbeatAge = 30 * time.Second
	if r, err := Evaluate(p, s, now); !errors.Is(err, ErrNotReady) || r.Results[0].Reason != StaleHeartbeat {
		t.Fatal("custom age ignored")
	}
	if (Report{}).ReadyAt(now) {
		t.Fatal("zero report must block")
	}
}

func TestPreflightPreservesRequestedOrderAndMissing(t *testing.T) {
	now := time.Unix(10000, 0)
	p, s := sample(now.Unix())
	p.Targets = []Target{{AgentID: 45}, {AgentID: 46}, p.Targets[0]}
	second := s.Items[0]
	second.ID = 45
	s.Items = append(s.Items, second)
	r, err := Evaluate(p, s, now)
	if !errors.Is(err, ErrNotReady) || len(r.Results) != 3 || r.Results[0].AgentID != 45 || r.Results[0].Reason != Ready ||
		r.Results[1].Reason != Missing || r.Results[1].Observed != nil || r.Results[2].AgentID != 41 || r.Results[2].Reason != Ready {
		t.Fatalf("unexpected result: %+v %v", r, err)
	}
	s.Items[0].ID = 666
	if r.Results[2].Observed.ID != 41 {
		t.Fatal("caller mutation changed evidence")
	}
}

func TestInvalidSnapshotsNeverProducePartialReports(t *testing.T) {
	for name, mutate := range map[string]func(*Snapshot){
		"unknown schema":     func(s *Snapshot) { s.SchemaVersion++ },
		"project":            func(s *Snapshot) { s.ProjectID++ },
		"row project":        func(s *Snapshot) { s.Items[0].ProjectID++ },
		"unexpected target":  func(s *Snapshot) { s.Items[0].ID = 43 },
		"duplicate target":   func(s *Snapshot) { s.Items = append(s.Items, s.Items[0]) },
		"missing array":      func(s *Snapshot) { s.Items = nil },
		"unknown status":     func(s *Snapshot) { s.Items[0].Status = "new" },
		"negative heartbeat": func(s *Snapshot) { s.Items[0].LastSeenAt = -1 },
		"stale snapshot":     func(s *Snapshot) { s.ObservedAt -= 16 },
		"future snapshot":    func(s *Snapshot) { s.ObservedAt++ },
	} {
		t.Run(name, func(t *testing.T) {
			p, s := sample(10000)
			p.Targets = append(p.Targets, Target{AgentID: 42})
			mutate(&s)
			r, err := Evaluate(p, s, time.Unix(10000, 0))
			if !errors.Is(err, ErrInvalidResponse) || len(r.Results) != 0 {
				t.Fatalf("%+v %v", r, err)
			}
		})
	}
}

func TestPreflightValidatesBeforeIOAndPropagatesCancellation(t *testing.T) {
	noIO := observerFunc(func(context.Context, Query) (Snapshot, error) { t.Fatal("unexpected I/O"); return Snapshot{}, nil })
	p, s := sample(time.Now().Unix())
	for _, plan := range []Plan{
		{}, {ProjectID: 1}, {Targets: p.Targets}, {ProjectID: 1, Targets: []Target{{AgentID: -1}}},
		{ProjectID: 1, Targets: []Target{{AgentID: 1}, {AgentID: 1}}},
		{ProjectID: 1, Targets: make([]Target, MaxAgents+1)},
		{ProjectID: 1, Targets: p.Targets, MaxSnapshotAge: time.Millisecond},
		{ProjectID: 1, Targets: p.Targets, MaxHeartbeatAge: -time.Second},
		{ProjectID: 1, Targets: []Target{{AgentID: 1, ClusterID: -1}}},
	} {
		if _, err := Preflight(t.Context(), noIO, plan); !errors.Is(err, ErrInvalidArgument) {
			t.Fatalf("invalid plan: %v", err)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := Preflight(ctx, noIO, p); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled: %v", err)
	}
	ctx, cancel = context.WithCancel(t.Context())
	defer cancel()
	_, err := Preflight(ctx, observerFunc(func(_ context.Context, q Query) (Snapshot, error) {
		if !reflect.DeepEqual(q, Query{ProjectID: 7, AgentIDs: []int64{41}}) {
			t.Fatalf("query: %+v", q)
		}
		cancel()
		return s, nil
	}), p)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("late cancellation: %v", err)
	}
}

func BenchmarkEvaluate100(b *testing.B) {
	now := time.Now()
	p, s := sample(now.Unix())
	for id := int64(1); id <= MaxAgents; id++ {
		if id == 41 {
			continue
		}
		p.Targets = append(p.Targets, Target{AgentID: id})
		a := s.Items[0]
		a.ID = id
		s.Items = append(s.Items, a)
	}
	b.ReportAllocs()
	for b.Loop() {
		if _, err := Evaluate(p, s, now); err != nil {
			b.Fatal(err)
		}
	}
}
