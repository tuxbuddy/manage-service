package ingestguard

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// Hold the wake-up right before the admission decision. Fake time keeps the
// result deterministic even on very slow runners, with no production hooks.
type delayedDecision struct {
	context.Context
	pause  time.Duration
	queued bool
}

func (c *delayedDecision) Done() <-chan struct{} {
	c.queued = true
	return c.Context.Done()
}
func (c *delayedDecision) Err() error {
	if c.queued {
		c.queued = false
		time.Sleep(c.pause)
	}
	return c.Context.Err()
}

func TestTrafficDeadlineAfterSlot(t *testing.T) {
	for _, class := range []TrafficClass{Upload, Heartbeat, TaskPull} {
		for _, delta := range []time.Duration{-time.Nanosecond, 0, 3 * time.Second} {
			t.Run(fmt.Sprintf("%d/%s", class, delta), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					tr := mockTraffic(4, queueBudget)
					first, ok := tr.Enter(t.Context(), class)
					if !ok {
						t.Fatal("first handler refused")
					}
					ctx := &delayedDecision{Context: t.Context(), pause: queueBudget + delta}
					done := make(chan bool, 1)
					go func() {
						release, admitted := tr.Enter(ctx, class)
						if admitted {
							release()
						} else if release != nil {
							t.Error("refusal has a release")
						}
						done <- admitted
					}()
					synctest.Wait()
					if tr.lanes[class].status().Waiting != 1 {
						t.Fatal("waiter never queued")
					}
					first()
					got := <-done
					if got != (delta < 0) {
						t.Errorf("admitted=%v after waiting %v, budget=%v", got, queueBudget+delta, queueBudget)
					}
					s := tr.lanes[class].status()
					if s.Active != 0 || s.Waiting != 0 || s.Queued != 1 || s.TimedOut+s.Resumed != 1 ||
						(s.LastRefusal != nil) != (delta >= 0) || s.Full != 0 || s.Canceled != 0 {
						t.Errorf("accounting: %+v", s)
					}
					again, ok := tr.Enter(t.Context(), class)
					if !ok {
						t.Fatal("late slot leaked")
					}
					again()
				})
			})
		}
	}
}

func assertTrafficTiming(t *testing.T, s TrafficLane, want map[string]uint64) {
	t.Helper()
	raw, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	var wire struct {
		Timing map[string]uint64 `json:"timing"`
	}
	if err = json.Unmarshal(raw, &wire); err != nil {
		t.Fatal(err)
	}
	for k, n := range want {
		if v, ok := wire.Timing[k]; !ok || v != n {
			t.Errorf("%s=%d present=%v, want %d", k, v, ok, n)
		}
	}
}

func TestTrafficTimingBoundaries(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tr := mockTraffic(4, queueBudget)
		run := func(d time.Duration, cancel, late bool) {
			t.Helper()
			hold, _ := tr.Enter(t.Context(), Heartbeat)
			ctx, stop := context.WithCancel(t.Context())
			defer stop()
			var waiter context.Context = ctx
			if late {
				waiter = &delayedDecision{Context: ctx, pause: queueBudget}
			}
			done := make(chan bool, 1)
			go func() {
				release, ok := tr.Enter(waiter, Heartbeat)
				if ok {
					time.Sleep(499 * time.Millisecond)
					release()
				}
				done <- ok
			}()
			synctest.Wait()
			if tr.Snapshot().Heartbeat.Waiting != 1 {
				t.Fatal("missing pending waiter")
			}
			time.Sleep(d)
			if cancel {
				stop()
				synctest.Wait()
			}
			if d > queueBudget {
				synctest.Wait()
			}
			hold()
			if got := <-done; got != (!cancel && !late && d < queueBudget) {
				t.Errorf("admitted=%v delay=%v cancel=%v late=%v", got, d, cancel, late)
			}
		}
		run(499*time.Millisecond, false, false)
		run(500*time.Millisecond, false, false)
		run(600*time.Millisecond, true, false)
		run(3*time.Second, false, false)
		run(300*time.Millisecond, false, true)
		s := tr.Snapshot()
		h := s.Heartbeat
		if h.Waiting != 0 || h.Active != 0 || h.Queued != 5 || h.Resumed != 2 || h.Canceled != 1 || h.TimedOut != 2 || h.Full != 0 {
			t.Errorf("lane totals: %+v", h)
		}
		assertTrafficTiming(t, h, map[string]uint64{
			"wait_finished_total": 5, "wait_ge_500ms_total": 4, "wait_max_ms": 2300,
			"handler_finished_total": 7, "handler_ge_500ms_total": 3, "handler_max_ms": 3000,
			"deadline_after_acquire_total": 1,
		})
		for _, lane := range []TrafficLane{s.Upload, s.Pull} {
			assertTrafficTiming(t, lane, map[string]uint64{"wait_finished_total": 0, "handler_finished_total": 0, "deadline_after_acquire_total": 0})
		}
	})
}

func TestTrafficRefusalAndCancellationPriority(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tr := mockTraffic(4, queueBudget)
		hold, _ := tr.Enter(t.Context(), TaskPull)
		s, stop := context.WithCancel(t.Context())
		results := make(chan bool, 8)
		for i := 0; i < 8; i++ {
			go func() {
				release, ok := tr.Enter(s, TaskPull)
				if ok {
					release()
				}
				results <- ok
			}()
		}
		synctest.Wait()
		if tr.Snapshot().Pull.Waiting != 8 {
			t.Fatal("queue not full")
		}
		if _, ok := tr.Enter(t.Context(), TaskPull); ok {
			t.Fatal("overflow admitted")
		}
		assertTrafficTiming(t, tr.Snapshot().Pull, map[string]uint64{"wait_finished_total": 0, "handler_finished_total": 0})
		time.Sleep(500 * time.Millisecond)
		stop()
		hold()
		for i := 0; i < 8; i++ {
			if <-results {
				t.Fatal("canceled waiter admitted")
			}
		}
		p := tr.Snapshot().Pull
		if p.Full != 1 || p.TimedOut != 0 || p.Canceled != 8 || p.Waiting != 0 || p.Active != 0 {
			t.Fatalf("final pull totals: %+v", p)
		}
		assertTrafficTiming(t, p, map[string]uint64{"wait_finished_total": 8, "wait_ge_500ms_total": 8, "wait_max_ms": 500,
			"handler_finished_total": 1, "handler_ge_500ms_total": 1, "handler_max_ms": 500, "deadline_after_acquire_total": 0})
	})
}

func TestTrafficConcurrentTiming(t *testing.T) {
	tr := mockTraffic(20, queueBudget)
	var wg sync.WaitGroup
	var admitted atomic.Uint64
	checkState := func(lane TrafficLane) {
		a := lane.Timing
		if lane.Active > lane.Limit || lane.Waiting > lane.QueueLimit || lane.Queued != uint64(lane.Waiting)+a.WaitFinished ||
			a.WaitFinished != lane.Resumed+lane.TimedOut+lane.Canceled || a.WaitSlow > a.WaitFinished ||
			a.HandlerSlow > a.HandlerFinished || a.ExpiredAcquisitions > lane.TimedOut {
			t.Errorf("inconsistent snapshot: %+v", lane)
		}
	}
	for i := 0; i < 96; i++ {
		wg.Go(func() {
			for j := 0; j < 12; j++ {
				release, ok := tr.Enter(t.Context(), Upload)
				if ok {
					admitted.Add(1)
					checkState(tr.Snapshot().Upload)
					release()
				}
				checkState(tr.Snapshot().Upload)
			}
		})
	}
	wg.Wait()
	lane := tr.Snapshot().Upload
	if lane.Timing.HandlerFinished != admitted.Load() || lane.Full+lane.TimedOut+lane.Timing.HandlerFinished != 96*12 ||
		lane.Active != 0 || lane.Waiting != 0 {
		t.Fatalf("unfinished work or double counting: %+v", lane)
	}
}
