package agent

import (
	"context"
	"net"
	"strconv"
	"testing"

	"github.com/alicebob/miniredis/v2"

	"github.com/tuxbuddy/manage-service/internal/conf"
	"github.com/tuxbuddy/manage-service/internal/repo/redis"
)

// startTestRedis 启动进程内 miniredis 并初始化 repo/redis（测试结束自动清理）。
// 无需外部 Redis 依赖，也不污染生产 Redis。
func startTestRedis(t *testing.T, db int) *miniredis.Miniredis {
	t.Helper()
	mr := miniredis.RunT(t)
	host, portStr, err := net.SplitHostPort(mr.Addr())
	if err != nil {
		t.Fatalf("parse miniredis addr %q: %v", mr.Addr(), err)
	}
	port, _ := strconv.Atoi(portStr)
	if err := redis.Init(&conf.RedisConfig{Host: host, Port: port, DB: db}); err != nil {
		t.Fatalf("init redis(miniredis): %v", err)
	}
	t.Cleanup(func() {
		_ = redis.Close(context.Background())
		redis.ResetBreakerForTest()
	})
	return mr
}
