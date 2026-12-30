package ingestguard

import (
	"math"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func write(t *testing.T, dir, name, value string) {
	t.Helper()
	file := filepath.Join(dir, name)
	if err := os.MkdirAll(filepath.Dir(file), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte(value), 0600); err != nil {
		t.Fatal(err)
	}
}

func TestCgroupPathsAndCache(t *testing.T) {
	root := t.TempDir()
	write(t, root, "memory.max", "max\n")
	write(t, root, "memory/memory.limit_in_bytes", "9223372036854771712\n")
	if find(root, "0::/").limit != 0 {
		t.Fatal("unlimited")
	}
	write(t, root, "memory.max", "8388608\n")
	write(t, root, "pod/memory.max", "4194304")
	write(t, root, "pod/task/memory.max", "6291456")
	write(t, root, "pod/memory.current", "3000000")
	write(t, root, "pod/memory.stat", "file 110000\nshmem 888\ninactive_file 100000\n")
	g := find(root, "4:cpuset:/x\n0::/pod/task\n")
	if used, ok := g.active(); !ok || g.limit != 4194304 || used != 2900000 {
		t.Fatalf("%+v %d", g, used)
	}
	write(t, root, "pod/memory.stat", "inactive_file 100000000\n")
	if n, ok := g.active(); !ok || n != 3000000 {
		t.Fatal("negative usage from malformed cache")
	}
	if find(root, "not a /proc entry").limit != 8388608 {
		t.Fatal("private mount root")
	}
	write(t, root, "memory/child/memory.limit_in_bytes", "1048576")
	write(t, root, "memory/child/memory.usage_in_bytes", "524288")
	write(t, root, "memory/child/memory.stat", "inactive_file 0\ntotal_inactive_file 100\n")
	v1 := find(root, "9:memory,cpu:/child")
	if n, ok := v1.active(); !ok || n != 524188 || v1.limit != 1048576 {
		t.Fatalf("v1 %+v %d", v1, n)
	}
}

func TestExplicitMemorySettingsTakePriority(t *testing.T) {
	const cap = 448 << 20
	for _, tc := range []struct {
		before int64
		env    string
		want   int64
	}{
		{math.MaxInt64, "", 336 << 20}, {math.MaxInt64, "off", math.MaxInt64}, {180 << 20, "180MiB", 180 << 20}, {155 << 20, "", 155 << 20},
	} {
		if got := softLimit(cap, tc.before, tc.env); got != tc.want {
			t.Fatalf("%v: %d", tc, got)
		}
	}
}

func TestBusyThenRecoversWithoutAcknowledgingWrites(t *testing.T) {
	root := t.TempDir()
	write(t, root, "memory.max", "1048576")
	write(t, root, "memory.current", "950000")
	old := installed.Load()
	t.Cleanup(func() { installed.Store(old) })
	g := &guard{group: find(root, "0::/"), state: Status{Limit: 1048576}}
	installed.Store(g)
	if release, ok := Reserve(128); ok || release != nil {
		t.Fatal("cannot accept under pressure")
	}
	first := Snapshot()
	if !first.Busy || first.Last == nil || first.Refused != 1 || first.Reserved != 0 {
		t.Fatalf("%+v", first)
	}
	write(t, root, "memory.current", "120000")
	g.sampled = time.Time{}
	release, ok := Reserve(32)
	if !ok || Snapshot().Reserved != minimum+96 {
		t.Fatal("should resume")
	}
	release()
	if s := Snapshot(); s.Busy || s.Reserved != 0 || s.Refused != 1 || *first.Active != 950000 {
		t.Fatalf("%+v", s)
	}
	for _, bytes := range []int64{-1, math.MaxInt64, 1048576} {
		if _, accepted := Reserve(bytes); accepted {
			t.Fatal("size overflow")
		}
	}
	installed.Store(nil)
	if release, ok := Reserve(12); !ok || release == nil || Snapshot() != nil {
		t.Fatal("no container limit")
	} else {
		release()
	}
}

func TestSharedReservationsBoundAndRelease(t *testing.T) {
	// The cgroup reading may temporarily be unavailable. Keep a hard reservation bound.
	g := &guard{group: group{dir: t.TempDir(), usage: "current"}, state: Status{Limit: 8 * minimum}}
	var arrived, done sync.WaitGroup
	var accepted atomic.Int64
	gate := make(chan struct{})
	arrived.Add(80)
	for range 80 {
		done.Go(func() {
			release, ok := g.reserve(0, time.Now())
			if ok {
				accepted.Add(1)
				defer release()
			}
			arrived.Done()
			<-gate
		})
	}
	arrived.Wait()
	close(gate)
	done.Wait()
	if accepted.Load() != 7 || g.state.Refused != 73 || g.state.Reserved != 0 || g.state.Active != nil {
		t.Fatalf("%+v", g.state)
	}
}
