// lockout_test.go issue #71：登录防爆破分层节流的状态机单测（假时钟，全确定）。
package auth

import (
	"testing"
	"time"
)

// fakeClock 可推进的测试时钟。
type fakeClock struct{ t time.Time }

func newFakeClock() *fakeClock {
	return &fakeClock{t: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
}
func (c *fakeClock) now() time.Time          { return c.t }
func (c *fakeClock) advance(d time.Duration) { c.t = c.t.Add(d) }

func newTestThrottle(threshold int, window, lockDur time.Duration, clock *fakeClock) *loginThrottle {
	th := newLoginThrottle(threshold, window, lockDur)
	th.now = clock.now
	return th
}

// TestLockoutEscalatingDelay 递增延迟阶梯：1s/2s/4s… 封顶 30s，闸门到期自解。
func TestLockoutEscalatingDelay(t *testing.T) {
	clock := newFakeClock()
	th := newTestThrottle(10, 10*time.Minute, time.Minute, clock)

	for i, want := range []time.Duration{time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second} {
		outcome := th.recordFailure("admin")
		if outcome.locked {
			t.Fatalf("failure %d unexpectedly locked", i+1)
		}
		remain, gated := th.gate("admin")
		if !gated {
			t.Fatalf("failure %d must open a delay gate", i+1)
		}
		if remain != want {
			t.Fatalf("gate remain after failure %d = %v, want %v", i+1, remain, want)
		}
		clock.advance(want) // 恰好跨过闸门
		if _, gated := th.gate("admin"); gated {
			t.Fatalf("gate must expire after %v", want)
		}
	}
	// 封顶：失败次数堆到阈值以上后闸门不超过 30s。
	for i := 0; i < 10; i++ {
		th.recordFailure("admin")
	}
	if remain, gated := th.gate("admin"); !gated || remain > 30*time.Second {
		t.Fatalf("gate remain = %v gated=%v, want <=30s", remain, gated)
	}
}

// TestLockoutThresholdAndEscalation 阈值触发首回合 60s 锁定；锁定期内失败
// 不升级；锁定过期后的新回合按 5×/15 分钟阶梯升级；超记忆窗口清零回 60s。
func TestLockoutThresholdAndEscalation(t *testing.T) {
	clock := newFakeClock()
	th := newTestThrottle(3, 10*time.Minute, time.Minute, clock)

	// 阈值内：无锁定。
	for i := 0; i < 2; i++ {
		if out := th.recordFailure("u"); out.locked {
			t.Fatalf("failure %d must not lock below threshold", i+1)
		}
	}
	out := th.recordFailure("u") // 第 3 次：首回合锁定
	if !out.locked || !out.triggered || out.remain != time.Minute || out.level != 1 {
		t.Fatalf("outcome = %+v, want locked level1 60s", out)
	}
	// 锁定期内失败：仍 locked 但不重复触发（审计不刷屏），不延长锁定。
	clock.advance(10 * time.Second)
	out = th.recordFailure("u")
	if !out.locked || out.triggered {
		t.Fatalf("in-lock outcome = %+v, want locked not triggered", out)
	}
	if out.remain != 50*time.Second {
		t.Fatalf("in-lock remain = %v, want 50s (不延长)", out.remain)
	}

	// 锁定过期 + 窗口内仍有样本 → 新回合升级到 2 档 = min(5×60s, 15m) = 5m。
	clock.advance(51 * time.Second) // 锁定到期
	out = th.recordFailure("u")
	if !out.locked || !out.triggered || out.level != 2 || out.remain != 5*time.Minute {
		t.Fatalf("outcome = %+v, want level2 5m", out)
	}
	// 第 3 回合 = 15 分钟档（异常来源档）。
	clock.advance(5*time.Minute + time.Second)
	out = th.recordFailure("u")
	if !out.locked || !out.triggered || out.level != 3 || out.remain != maxLockoutDuration {
		t.Fatalf("outcome = %+v, want level3 15m", out)
	}
	// 第 4 回合封顶 15 分钟。注意首回合（60s）以外的锁定时长都超过计数
	// 窗口（10m），锁定过期后窗口已滑空——需重新攒到阈值才再次锁定；
	// 24h 记忆内 strikes 继续累积，时长仍封顶 15 分钟。
	clock.advance(15*time.Minute + time.Second)
	for i := 0; i < 2; i++ {
		if out := th.recordFailure("u"); out.locked {
			t.Fatalf("fresh window failure %d must not lock", i+1)
		}
	}
	out = th.recordFailure("u")
	if !out.triggered || out.level != 4 || out.remain != maxLockoutDuration {
		t.Fatalf("outcome = %+v, want strikes=4 capped 15m", out)
	}
	// 超过记忆窗口（24h）无新锁定 → strikes 清零：重新攒到阈值后回到
	// 60s 首档（窗口同样滑空，需重新累计 3 次失败）。
	clock.advance(lockoutStrikeTTL + time.Hour)
	for i := 0; i < 2; i++ {
		if out := th.recordFailure("u"); out.locked {
			t.Fatalf("fresh window failure %d must not lock", i+1)
		}
	}
	out = th.recordFailure("u")
	if !out.triggered || out.level != 1 || out.remain != time.Minute {
		t.Fatalf("outcome = %+v, want strikes reset to level1 60s", out)
	}
}

// TestLockoutResetClearsState 成功登录清零：条目移除、闸门/锁定消失，
// reset 如实报告此前是否处于锁定/闸门（解锁审计判据）。
func TestLockoutResetClearsState(t *testing.T) {
	clock := newFakeClock()
	th := newTestThrottle(3, 10*time.Minute, time.Minute, clock)

	if res := th.reset("ghost"); res.locked || res.gated {
		t.Fatalf("unknown key reset = %+v, want zero", res)
	}
	// 只有失败计数、无生效闸门/锁定：清零但不报解锁。
	th.recordFailure("u")
	clock.advance(time.Minute)
	if res := th.reset("u"); res.locked || res.gated {
		t.Fatalf("expired state reset = %+v, want zero", res)
	}
	if _, gated := th.gate("u"); gated {
		t.Fatal("gate must be cleared after reset")
	}
	// 闸门生效中清零 → gated=true。
	th.recordFailure("u")
	if res := th.reset("u"); !res.gated || res.locked {
		t.Fatalf("gated reset = %+v, want gated only", res)
	}
	// 锁定生效中清零 → locked=true。
	for i := 0; i < 3; i++ {
		th.recordFailure("u")
	}
	if res := th.reset("u"); !res.locked {
		t.Fatalf("locked reset = %+v, want locked", res)
	}
	if _, gated := th.gate("u"); gated {
		t.Fatal("state must be fully cleared after reset")
	}
}

// TestLockoutWindowSlides 窗口滑出后失败样本老化：阈值不跨窗口累计。
func TestLockoutWindowSlides(t *testing.T) {
	clock := newFakeClock()
	th := newTestThrottle(3, 10*time.Minute, time.Minute, clock)

	th.recordFailure("u")
	th.recordFailure("u")
	clock.advance(11 * time.Minute) // 两次失败都滑出窗口
	out := th.recordFailure("u")
	if out.locked {
		t.Fatalf("aged failures must not accumulate to lock, got %+v", out)
	}
}
