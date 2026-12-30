package middleware

import (
	"runtime"
	"sync"
	"testing"
)

// The SDK scopes test resets per-process buckets between subtests while
// HTTP workers from the previous session may still be returning.
func TestConcurrentTestLimiterReset(t *testing.T) {
	reset := func() {
		ResetServiceAccountLimitersForTest()
		resetSharedRegisterLimitersForTest()
		resetAgentEndpointLimitersForTest()
		resetTerminalEndpointLimitersForTest()
	}
	reset()
	t.Cleanup(reset)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for range 3 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			for range 60 {
				allowServiceAccountRequest(42)
				allowServiceAccountIP("192.0.2.4")
				allowSharedRegister("192.0.2.4")
				allowAgentEndpoint("agent:42")
				allowAgentEndpointRate("/x/terminal-work", "agent:42")
				runtime.Gosched()
			}
		}()
	}
	close(start)
	for range 12 {
		runtime.Gosched()
		reset()
	}
	wg.Wait()
	reset()
	if !allowServiceAccountRequest(42) || !allowServiceAccountIP("192.0.2.4") || !allowSharedRegister("192.0.2.4") ||
		!allowAgentEndpoint("agent:42") || !allowAgentEndpointRate("/x/terminal-work", "agent:42") {
		t.Fatal("fresh limiters must accept the first request")
	}
}
