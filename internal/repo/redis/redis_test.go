package redis

import (
	"context"
	"net"
	"strconv"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"

	"github.com/tuxbuddy/manage-service/internal/conf"
)

func initMiniRedis(t *testing.T) *miniredis.Miniredis {
	t.Helper()
	mr := miniredis.RunT(t)
	host, portStr, err := net.SplitHostPort(mr.Addr())
	if err != nil {
		t.Fatalf("parse miniredis addr: %v", err)
	}
	port, _ := strconv.Atoi(portStr)
	if err := Init(&conf.RedisConfig{Host: host, Port: port, DB: 13}); err != nil {
		t.Fatalf("init redis: %v", err)
	}
	t.Cleanup(func() {
		_ = Close(context.Background())
		ResetBreakerForTest()
	})
	return mr
}

// TestInitDegradedWhenRedisUnreachable 验证启动期 Redis 不可达不阻断：
// Init 返回 nil、client 保留（等待自动重连），操作经熔断快速失败。
func TestInitDegradedWhenRedisUnreachable(t *testing.T) {
	mr := miniredis.RunT(t)
	addr := mr.Addr()
	mr.Close() // 端口关闭，模拟启动时 Redis 不可用
	host, portStr, _ := net.SplitHostPort(addr)
	port, _ := strconv.Atoi(portStr)
	if err := Init(&conf.RedisConfig{Host: host, Port: port, DB: 13}); err != nil {
		t.Fatalf("Init must degrade instead of failing: %v", err)
	}
	t.Cleanup(func() { _ = Close(context.Background()); ResetBreakerForTest() })
	if GetClient() == nil {
		t.Fatal("client should be kept for auto-reconnect")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	if _, err := Get(ctx, "missing"); err == nil {
		t.Fatal("Get against unreachable redis should return error")
	}
}

// TestBreakerFastFailAndRecover 验证连续失败后熔断打开快速失败，冷却后恢复。
func TestBreakerFastFailAndRecover(t *testing.T) {
	mr := initMiniRedis(t)
	ctx := context.Background()
	if err := Set(ctx, "k", "v", time.Minute); err != nil {
		t.Fatalf("set: %v", err)
	}
	if v, err := Get(ctx, "k"); err != nil || v != "v" {
		t.Fatalf("get = %q err=%v", v, err)
	}
	// 故障：第一次失败即开闸。
	mr.SetError("ERR simulated outage")
	if err := Set(ctx, "k2", "v2", time.Minute); err == nil {
		t.Fatal("set should fail during outage")
	}
	// 熔断打开期间快速失败（不依赖网络超时）。
	start := time.Now()
	if _, err := Get(ctx, "k"); err == nil {
		t.Fatal("get should fail while circuit open")
	}
	if elapsed := time.Since(start); elapsed > 300*time.Millisecond {
		t.Fatalf("open-circuit failure too slow: %s", elapsed)
	}
	// 恢复后重置熔断器（生产为冷却后自动半开探活），操作恢复。
	mr.SetError("")
	ResetBreakerForTest()
	if v, err := Get(ctx, "k"); err != nil || v != "v" {
		t.Fatalf("get after recovery = %q err=%v", v, err)
	}
}

// TestGetMissDoesNotTripBreaker 验证 key miss（redis.Nil）被视为合法负回复：
// Get 返回 ("", nil) 且不触发熔断，后续命令仍正常执行（经 redisx Pipeline.ExecChecked）。
func TestGetMissDoesNotTripBreaker(t *testing.T) {
	_ = initMiniRedis(t)
	ctx := context.Background()
	if v, err := Get(ctx, "missing"); err != nil || v != "" {
		t.Fatalf("Get(missing) = %q, err=%v; want empty, nil", v, err)
	}
	if err := Set(ctx, "k", "v", time.Minute); err != nil {
		t.Fatalf("breaker tripped by key miss: %v", err)
	}
	if v, err := Get(ctx, "k"); err != nil || v != "v" {
		t.Fatalf("Get(k) = %q, err=%v; want v, nil", v, err)
	}
}
