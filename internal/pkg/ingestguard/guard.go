// Package ingestguard reserves memory for control traffic on constrained Linux servers.
// Both HTTP listeners must share the same reservation counter.
package ingestguard

import (
	"math"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Status is process-wide and must only be returned to a super administrator.
type Status struct {
	Limit    int64      `json:"limit_bytes"`
	GoLimit  int64      `json:"go_limit_bytes,omitempty"`
	Active   *int64     `json:"active_bytes,omitempty"`
	Reserved int64      `json:"reserved_bytes"`
	Refused  uint64     `json:"refused"`
	Last     *time.Time `json:"last_refused,omitempty"`
	Busy     bool       `json:"busy"`
}

type group struct {
	limit                int64
	dir, usage, inactive string
}

func number(path string) (int64, bool) {
	b, err := os.ReadFile(path)
	if err != nil {
		return 0, false
	}
	v, err := strconv.ParseInt(strings.TrimSpace(string(b)), 10, 64)
	return v, err == nil && v >= 0
}

// Look for the tightest visible limit, including a parent shared by pod containers.
// A private cgroup namespace can expose only the mount root.
func find(root, proc string) group {
	var found group
	for _, v1 := range []bool{false, true} {
		base, capFile, name, field := root, "memory.max", "memory.current", "inactive_file"
		if v1 {
			base, capFile, name, field = filepath.Join(root, "memory"), "memory.limit_in_bytes", "memory.usage_in_bytes", "total_inactive_file"
		}
		dir := base
		for line := range strings.SplitSeq(proc, "\n") {
			parts := strings.SplitN(line, ":", 3)
			if len(parts) != 3 || !strings.HasPrefix(parts[2], "/") {
				continue
			}
			if (!v1 && parts[0] == "0" && parts[1] == "") || (v1 && strings.Contains(","+parts[1]+",", ",memory,")) {
				dir = filepath.Join(base, filepath.Clean(parts[2]))
				break
			}
		}
		for {
			// v1 uses an integer just below MaxInt64 to mean unlimited.
			if size, ok := number(filepath.Join(dir, capFile)); ok && size > 0 && size < 1<<60 && (found.limit == 0 || size < found.limit) {
				found = group{size, dir, name, field}
			}
			if dir == base {
				break
			}
			dir = filepath.Dir(dir)
		}
	}
	return found
}

func (g group) active() (int64, bool) {
	total, ok := number(filepath.Join(g.dir, g.usage))
	if !ok {
		return 0, false
	}
	// Cold file cache is reclaimable. Never deduct shmem or subtract a bad reading.
	raw, _ := os.ReadFile(filepath.Join(g.dir, "memory.stat"))
	for line := range strings.SplitSeq(string(raw), "\n") {
		if rest, match := strings.CutPrefix(line, g.inactive+" "); match {
			if n, err := strconv.ParseInt(strings.TrimSpace(rest), 10, 64); err == nil && n > 0 && n <= total {
				total -= n
			}
			break
		}
	}
	return total, true
}

type guard struct {
	mu      sync.Mutex
	group   group
	state   Status
	sampled time.Time
}

var installed atomic.Pointer[guard]

func softLimit(limit, current int64, configured string) int64 {
	if configured != "" || current != math.MaxInt64 {
		return current
	}
	return limit - limit/4
}

// Install runs once during bootstrap. Respect both a configured GOMEMLIMIT (including
// "off") and an existing programmatic runtime limit. The runtime target is soft.
func Install() *Status {
	if runtime.GOOS != "linux" {
		return nil
	}
	proc, _ := os.ReadFile("/proc/self/cgroup")
	g := find("/sys/fs/cgroup", string(proc))
	if g.limit == 0 {
		return nil
	}
	current := debug.SetMemoryLimit(-1)
	if goal := softLimit(g.limit, current, os.Getenv("GOMEMLIMIT")); goal != current {
		debug.SetMemoryLimit(goal)
		current = goal
	}
	if current == math.MaxInt64 {
		current = 0
	}
	installed.Store(&guard{group: g, state: Status{Limit: g.limit, GoLimit: current}})
	return Snapshot()
}

func (g *guard) available(now time.Time) int64 {
	if g.sampled.IsZero() || now.Sub(g.sampled) >= 250*time.Millisecond {
		g.sampled = now
		g.state.Active = nil
		if current, ok := g.group.active(); ok {
			g.state.Active = &current
		}
	}
	// Retain 1/8 of the cgroup limit for HTTP buffers, database work, heartbeats,
	// task acknowledgements and other activity outside the bulk write handlers.
	free := g.state.Limit - g.state.Limit/8 - g.state.Reserved
	if g.state.Active != nil {
		free -= *g.state.Active
	}
	return free
}

// Requests already buffered by the transport may also allocate decoded values,
// copies and SQL arguments. This estimate is a backpressure policy, not an RSS bound.
const minimum int64 = 256 << 10

func (g *guard) reserve(size int64, now time.Time) (func(), bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	free := g.available(now)
	if size < 0 || free < minimum || size > (free-minimum)/3 {
		g.state.Refused++
		at := now.UTC()
		g.state.Last = &at
		return nil, false
	}
	cost := minimum + 3*size
	g.state.Reserved += cost
	return func() { g.mu.Lock(); g.state.Reserved -= cost; g.mu.Unlock() }, true
}

// Reserve returns a release function to defer until the handler returns.
func Reserve(size int64) (func(), bool) {
	if g := installed.Load(); g != nil {
		return g.reserve(size, time.Now())
	}
	return func() {}, true
}

func Snapshot() *Status {
	g := installed.Load()
	if g == nil {
		return nil
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	g.state.Busy = g.available(time.Now()) < minimum
	s := g.state
	return &s
}
