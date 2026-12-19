package agent

import (
	"context"
	"net"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/tuxbuddy/manage-service/internal/conf"
	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
	"github.com/tuxbuddy/manage-service/internal/repo/redis"
)

// TestHeartbeatPersistThrottleRedis 验证 Redis 存在时同一节点在节流窗口内
// 只写一次 DB（last_seen/version），删除节流键后立即恢复写库。
func TestHeartbeatPersistThrottleRedis(t *testing.T) {
	addr := os.Getenv("REDIS_TEST_ADDR")
	if addr == "" {
		t.Skip("REDIS_TEST_ADDR is not set")
	}
	host, portStr, err := net.SplitHostPort(addr)
	if err != nil {
		t.Fatalf("parse REDIS_TEST_ADDR: %v", err)
	}
	port, _ := strconv.Atoi(portStr)
	if err := redis.Init(&conf.RedisConfig{Host: host, Port: port, DB: 14}); err != nil {
		t.Fatalf("init redis: %v", err)
	}
	t.Cleanup(func() {
		_ = redis.GetClient().Client().FlushDB(context.Background()).Err()
		_ = redis.Close(context.Background())
	})

	svc := newTestService(t, time.Minute) // 阈值 1min → 节流窗口 30s
	ctx := context.Background()
	res, err := svc.RegisterWithOptions(ctx, sampleInput(), RegisterOptions{})
	if err != nil {
		t.Fatalf("register: %v", err)
	}
	if _, err := svc.Heartbeat(ctx, res.Agent.ID, "v1", nil); err != nil {
		t.Fatalf("first heartbeat: %v", err)
	}
	var first model.Agent
	if err := db.GetDB().First(&first, res.Agent.ID).Error; err != nil {
		t.Fatalf("load agent: %v", err)
	}
	if first.AgentVersion != "v1" {
		t.Fatalf("first heartbeat not persisted: version=%q", first.AgentVersion)
	}

	// 窗口内第二次心跳：响应更新，但不写 DB。
	view, err := svc.Heartbeat(ctx, res.Agent.ID, "v2", nil)
	if err != nil {
		t.Fatalf("second heartbeat: %v", err)
	}
	if view.AgentVersion != "v2" {
		t.Fatalf("second heartbeat response version = %q, want v2", view.AgentVersion)
	}
	var second model.Agent
	if err := db.GetDB().First(&second, res.Agent.ID).Error; err != nil {
		t.Fatalf("reload agent: %v", err)
	}
	if second.AgentVersion != "v1" {
		t.Fatalf("throttled heartbeat should not write DB: version=%q", second.AgentVersion)
	}

	// 删除节流键后（模拟窗口到期）立即恢复写库。
	if err := redis.Del(ctx, heartbeatPersistKeyPrefix+strconv.FormatUint(res.Agent.ID, 10)); err != nil {
		t.Fatalf("del throttle key: %v", err)
	}
	if _, err := svc.Heartbeat(ctx, res.Agent.ID, "v3", nil); err != nil {
		t.Fatalf("third heartbeat: %v", err)
	}
	var third model.Agent
	if err := db.GetDB().First(&third, res.Agent.ID).Error; err != nil {
		t.Fatalf("reload agent: %v", err)
	}
	if third.AgentVersion != "v3" {
		t.Fatalf("heartbeat after window not persisted: version=%q", third.AgentVersion)
	}
}
