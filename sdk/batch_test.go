package tuxbuddy

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func largePlan(id int64, count int) Plan {
	p := Plan{ProjectID: id}
	for i := 1; i <= count; i++ {
		p.Targets = append(p.Targets, Target{AgentID: int64(i)})
	}
	return p
}

func batchSample(q Query, at int64) Snapshot {
	s := Snapshot{ProjectID: q.ProjectID, ObservedAt: at, SchemaVersion: 1, Items: []Observation{}}
	for _, id := range q.AgentIDs {
		s.Items = append(s.Items, Observation{ID: id, ProjectID: q.ProjectID, Status: "allowed", Online: true, AgentInstalled: true, LastSeenAt: at})
	}
	return s
}

func TestBatchCoverageAndLifetime(t *testing.T) {
	plans := []Plan{largePlan(7, 201), largePlan(8, 100)}
	var active, peak, samples atomic.Int32
	providers := 0
	now := time.Now().Unix()
	provider := func(_ context.Context, project int64) (Observer, error) {
		providers++
		return observerFunc(func(_ context.Context, q Query) (Snapshot, error) {
			if q.ProjectID != project || len(q.AgentIDs) > MaxAgents {
				t.Error("request escaped project or chunk")
			}
			samples.Add(1)
			cur := active.Add(1)
			defer active.Add(-1)
			for old := peak.Load(); old < cur && !peak.CompareAndSwap(old, cur); old = peak.Load() {
			}
			at := now
			if q.ProjectID == 7 && q.AgentIDs[0] == 1 {
				at -= 3
				time.Sleep(5 * time.Millisecond)
			}
			return batchSample(q, at), nil
		}), nil
	}
	r, err := PreflightBatch(t.Context(), provider, plans, BatchOptions{Concurrency: 2})
	if err != nil || len(r.Projects) != 2 || samples.Load() != 4 || peak.Load() > 2 || providers != 2 || r.ValidUntil != now+12 || !r.ReadyAt(time.Unix(now+12, 0)) || r.ReadyAt(time.Unix(now+13, 0)) {
		t.Fatal("batch boundaries", err)
	}
	for i, p := range r.Projects {
		if p.ProjectID != plans[i].ProjectID || len(p.Results) != len(plans[i].Targets) {
			t.Fatal("project order")
		}
		for j, v := range p.Results {
			if v.AgentID != int64(j+1) {
				t.Fatal("target order")
			}
		}
	}
}

func TestNoPartialAdmission(t *testing.T) {
	p := largePlan(7, 101)
	for _, failure := range []error{nil, ErrUnavailable, ErrUnauthorized, ErrNotReady} {
		o := observerFunc(func(_ context.Context, q Query) (Snapshot, error) {
			s := batchSample(q, time.Now().Unix())
			if q.AgentIDs[0] == 101 {
				if failure != nil {
					return Snapshot{}, failure
				}
				s.Items = []Observation{}
			}
			return s, nil
		})
		b, err := PreflightBatch(t.Context(), func(context.Context, int64) (Observer, error) { return o, nil }, []Plan{p}, BatchOptions{})
		if b.ReadyAt(time.Now()) || b.ValidUntil != 0 {
			t.Fatal("partial admission")
		}
		if failure == nil {
			if !errors.Is(err, ErrNotReady) || len(b.Projects) != 1 || len(b.Projects[0].Results) != 101 || b.Projects[0].Results[100].Reason != Missing {
				t.Fatal("incomplete blocked evidence")
			}
		} else {
			if failure == ErrNotReady {
				failure = ErrInvalidResponse
			}
			if !errors.Is(err, failure) || len(b.Projects) != 0 {
				t.Fatal(err)
			}
		}
	}
	var calls atomic.Int32
	provider := func(_ context.Context, id int64) (Observer, error) {
		if id == 8 {
			return nil, ErrCredential
		}
		return observerFunc(func(context.Context, Query) (Snapshot, error) { calls.Add(1); return Snapshot{}, nil }), nil
	}
	_, err := PreflightBatch(t.Context(), provider, []Plan{p, largePlan(8, 1)}, BatchOptions{})
	if !errors.Is(err, ErrCredential) || calls.Load() != 0 {
		t.Fatal("sampled before provider validation")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := PreflightBatch(ctx, provider, []Plan{p}, BatchOptions{}); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	duplicate := largePlan(7, 101)
	duplicate.Targets[100].AgentID = 1
	for _, invalid := range [][]Plan{nil, {p, p}, {duplicate}, {largePlan(1, MaxBatchTargets+1)}, {largePlan(1, 0)}, {largePlan(0, 1)}} {
		if err := ValidateBatch(invalid); !errors.Is(err, ErrInvalidArgument) {
			t.Fatal("bad batch accepted")
		}
	}
	if _, err := PreflightBatch(t.Context(), provider, []Plan{p}, BatchOptions{Concurrency: MaxConcurrency + 1}); !errors.Is(err, ErrInvalidArgument) {
		t.Fatal(err)
	}
}

func TestBatchRejectsExpiryDuringFlight(t *testing.T) {
	p, s := sample(2000)
	r, err := Evaluate(p, s, time.Unix(2000, 0))
	if err != nil {
		t.Fatal(err)
	}
	b, err := mergeSamples([]Plan{p}, []sampleJob{{plan: p, report: r}}, time.Unix(2016, 0))
	if !errors.Is(err, ErrInvalidResponse) || len(b.Projects) != 0 {
		t.Fatal("expired chunk released")
	}
}

func TestProjectKeysRotationAndConfinement(t *testing.T) {
	ctx, dir := t.Context(), t.TempDir()
	keys := ProjectKeyDir(dir)
	if _, err := keys(ctx, 0); !errors.Is(err, ErrInvalidArgument) {
		t.Fatal(err)
	}
	if _, err := keys(ctx, 7); !errors.Is(err, ErrCredential) {
		t.Fatal(err)
	}
	for _, bad := range []string{"", ".", string(filepath.Separator)} {
		if _, err := ProjectKeyDir(bad)(ctx, 7); err == nil {
			t.Fatal("unsafe path")
		}
	}
	path := filepath.Join(dir, "7")
	key := func(ch string) string { return "msk_" + strings.Repeat(ch, 43) }
	write := func(path, value string) {
		if err := os.WriteFile(path, []byte(value), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write(path, key("a"))
	s, err := keys(ctx, 7)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := s.Load(ctx); err != nil || got != key("a") {
		t.Fatal("initial credential failed")
	}
	write(path, key("b")+"\n")
	if got, err := s.Load(ctx); err != nil || got != key("b") {
		t.Fatal("credential not rotated")
	}
	write(path, strings.Repeat("x", 257))
	if _, err := s.Load(ctx); !errors.Is(err, ErrCredential) {
		t.Fatal("oversize key accepted")
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(t.TempDir(), "key")
	write(outside, key("c"))
	if err := os.Symlink(outside, path); err != nil {
		t.Skip("symlinks unavailable")
	}
	if _, err := s.Load(ctx); !errors.Is(err, ErrCredential) {
		t.Fatal("symlink escaped project directory")
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	write(filepath.Join(dir, "rotated"), key("d"))
	if err := os.Symlink("rotated", path); err != nil {
		t.Fatal(err)
	}
	if got, err := s.Load(ctx); err != nil || got != key("d") {
		t.Fatal("in-root rotation failed")
	}
}
