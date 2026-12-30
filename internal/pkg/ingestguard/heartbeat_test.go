package ingestguard

import (
	"sync"
	"testing"
	"time"
)

func TestHeartbeatStorageConcurrentPartition(t *testing.T) {
	var c heartbeatCounter
	if zero := c.snapshot(); zero != (HeartbeatStorageStatus{}) {
		t.Fatal("nonempty initial status")
	}
	check := func(s HeartbeatStorageStatus) {
		if s.Completed != s.Written+s.Reused+s.Superseded+s.Equivalent+s.Rejected+s.Unconfirmed ||
			s.Direct > s.Written || (s.Unconfirmed == 0) != (s.LastUnconfirmed == nil) {
			t.Error("inconsistent heartbeat snapshot")
		}
	}
	var wg sync.WaitGroup
	for result := HeartbeatUnconfirmed; result <= HeartbeatRejected; result++ {
		wg.Add(1)
		go func(outcome HeartbeatOutcome) {
			defer wg.Done()
			for range 500 {
				c.record(outcome)
				check(c.snapshot())
			}
		}(result)
	}
	wg.Wait()
	v := c.snapshot()
	if v.Completed != 3500 || v.Written != 1000 || v.Direct != 500 || v.Reused != 500 ||
		v.Superseded != 500 || v.Equivalent != 500 || v.Rejected != 500 || v.Unconfirmed != 500 || v.LastUnconfirmed == nil {
		t.Fatalf("bad partition: %+v", v)
	}
	*v.LastUnconfirmed = time.Time{}
	if c.snapshot().LastUnconfirmed.IsZero() {
		t.Error("caller mutated process status")
	}
}
