package ingestguard

import (
	"sync"
	"testing"
)

func TestOpsPullCountersAreIndependentAndCoherent(t *testing.T) {
	var p pullCounts
	var callers sync.WaitGroup
	for range 32 {
		callers.Add(1)
		go func() {
			defer callers.Done()
			for range 75 {
				p.add(false, 0)
				p.add(true, 0)
				p.add(true, 3)
				current := p.snapshot()
				if current.Targets != 3*current.WithTasks {
					t.Error("partial counter update")
					return
				}
			}
		}()
	}
	callers.Wait()
	expected := OpsPullStatus{Idle: 2400, EmptyAfterLookup: 2400, WithTasks: 2400, Targets: 7200}
	if got := p.snapshot(); got != expected {
		t.Fatalf("pull counters = %+v want %+v", got, expected)
	}
}
