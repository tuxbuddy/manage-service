package ingestguard

import (
	"context"
	"database/sql"
	"sync"
	"testing"
	"time"
)

func mockTraffic(limit int, wait time.Duration) *Traffic {
	return newTraffic(func() sql.DBStats {
		return sql.DBStats{MaxOpenConnections: limit, OpenConnections: 6, InUse: 3, WaitCount: 10, WaitDuration: 1200 * time.Millisecond}
	}, wait)
}

func TestTrafficPoolBudgets(t *testing.T) {
	if mockTraffic(0, 0).Snapshot() != nil {
		t.Fatal("unbounded pool should be disabled")
	}
	for _, n := range []int{1, 2, 3, 4, 5, 8, 10, 20, 100, 512, 1000000} {
		tr := mockTraffic(n, time.Second)
		s := tr.Snapshot()
		if s.OpenLimit != n || s.InUse != 3 || s.Waits != 10 || s.WaitMillis != 1200 || s.Open != 6 || s.QueueMillis != 1000 {
			t.Fatalf("incorrect stats: %+v", s)
		}
		if n >= 4 && s.Upload.Limit+s.Heartbeat.Limit+s.Pull.Limit >= n {
			t.Fatalf("no headroom %+v", s)
		}
		if n == 20 && (s.Upload.Limit != 10 || s.Heartbeat.Limit != 4 || s.Pull.Limit != 4) {
			t.Fatalf("default: %+v", s)
		}
		for _, w := range []TrafficLane{s.Upload, s.Heartbeat, s.Pull} {
			if w.Limit < 1 || w.QueueLimit != w.Limit*8 || w.Limit > 256 {
				t.Fatalf("bad budget %+v", w)
			}
		}
	}
}

func TestTrafficPressureLeavesIndependentPaths(t *testing.T) {
	tr := mockTraffic(4, 10*time.Millisecond)
	ctx := t.Context()
	lock, ok := tr.Enter(ctx, Upload)
	if !ok {
		t.Fatal("first upload should enter")
	}
	if more, ok := tr.Enter(ctx, Upload); ok || more != nil {
		t.Fatal("should time out")
	}
	for _, class := range []TrafficClass{Heartbeat, TaskPull} {
		leave, ok := tr.Enter(ctx, class)
		if !ok {
			t.Fatal("blocked by upload")
		}
		defer leave()
	}
	s := tr.Snapshot()
	if s.Upload.Active != 1 || s.Upload.Waiting != 0 || s.Upload.TimedOut != 1 || s.Upload.Queued != 1 || s.Upload.LastRefusal == nil || s.Upload.Full != 0 ||
		s.Heartbeat.Active != 1 || s.Pull.Active != 1 || s.Pull.Queued != 0 {
		t.Fatalf("%+v", s)
	}
	lock()
	again, ok := tr.Enter(ctx, Upload)
	if !ok {
		t.Fatal("capacity did not recover")
	}
	again()
	if a := tr.Snapshot().Upload; a.Active != 0 || a.TimedOut != 1 {
		t.Fatalf("counters %+v", a)
	}
}

func TestTrafficQueueBoundAndCancellation(t *testing.T) {
	tr := mockTraffic(4, 20*time.Second)
	ctx := t.Context()
	lock, _ := tr.Enter(ctx, Upload)
	canceled, cancel := context.WithCancel(ctx)
	defer cancel()
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			release, ok := tr.Enter(canceled, Upload)
			if ok {
				release()
				t.Error("admitted canceled request")
			}
		}()
	}
	until := time.Now().Add(10 * time.Second)
	for tr.Snapshot().Upload.Waiting != 8 {
		if time.Now().After(until) {
			t.Fatal("not queued")
		}
		time.Sleep(time.Millisecond)
	}
	if _, ok := tr.Enter(ctx, Upload); ok {
		t.Fatal("overfilled")
	}
	cancel()
	wg.Wait()
	lock()
	a := tr.Snapshot().Upload
	if a.Canceled != 8 || a.Full != 1 || a.Queued != 8 || a.Waiting != 0 || a.Active != 0 || a.TimedOut != 0 || a.LastRefusal == nil {
		t.Fatalf("%+v", a)
	}
	if _, ok := tr.Enter(canceled, Upload); ok {
		t.Fatal("admitted after cancellation")
	}
}

func TestTrafficQueuedResumesExactlyOnce(t *testing.T) {
	tr := mockTraffic(4, 15*time.Second)
	ctx := t.Context()
	hold, _ := tr.Enter(ctx, Upload)
	done := make(chan bool, 1)
	go func() {
		leave, ok := tr.Enter(ctx, Upload)
		if ok {
			leave()
		}
		done <- ok
	}()
	until := time.Now().Add(10 * time.Second)
	for tr.Snapshot().Upload.Waiting != 1 {
		if time.Now().After(until) {
			t.Fatal("not queued")
		}
		time.Sleep(time.Millisecond)
	}
	hold()
	if !<-done {
		t.Fatal("not admitted")
	}
	s := tr.Snapshot().Upload
	if s.Queued != 1 || s.Resumed != 1 || s.Waiting != 0 || s.Active != 0 || s.LastRefusal != nil {
		t.Fatalf("%+v", s)
	}
}
