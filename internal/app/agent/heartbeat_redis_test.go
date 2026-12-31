package agent

import (
	"context"
	"testing"
	"time"

	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
	"github.com/tuxbuddy/manage-service/internal/repo/redis"
)

// TestHeartbeatPersistThrottleRedis 验证 Redis 存在时同一节点在节流窗口内
// 只写一次 DB（last_seen/version），TTL 到期后恢复写库。使用 miniredis。
func TestHeartbeatPersistThrottleRedis(t *testing.T) {
	mr := startTestRedis(t, 14)
	svc := newTestService(t, time.Minute) // 阈值 1min → 节流窗口 30s
	ctx := context.Background()
	res, err := svc.RegisterWithOptions(ctx, sampleInput(), RegisterOptions{})
	if err != nil {
		t.Fatalf("register: %v", err)
	}
	if _, err := svc.Heartbeat(ctx, res.Agent.ID, "v1", nil, nil, nil); err != nil {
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
	view, err := svc.Heartbeat(ctx, res.Agent.ID, "v2", nil, nil, nil)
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

	// TTL 到期（miniredis FastForward）后立即恢复写库。
	mr.FastForward(31 * time.Second)
	if _, err := svc.Heartbeat(ctx, res.Agent.ID, "v3", nil, nil, nil); err != nil {
		t.Fatalf("third heartbeat: %v", err)
	}
	var third model.Agent
	if err := db.GetDB().First(&third, res.Agent.ID).Error; err != nil {
		t.Fatalf("reload agent: %v", err)
	}
	if third.AgentVersion != "v3" {
		t.Fatalf("heartbeat after TTL not persisted: version=%q", third.AgentVersion)
	}

	// Redis 故障降级：熔断打开后每次心跳都回落写库，响应不报错。
	mr.SetError("ERR simulated outage")
	if _, err := svc.Heartbeat(ctx, res.Agent.ID, "v4", nil, nil, nil); err != nil {
		t.Fatalf("heartbeat v4 during outage: %v", err)
	}
	if _, err := svc.Heartbeat(ctx, res.Agent.ID, "v5", nil, nil, nil); err != nil {
		t.Fatalf("heartbeat v5 during outage: %v", err)
	}
	var fourth model.Agent
	if err := db.GetDB().First(&fourth, res.Agent.ID).Error; err != nil {
		t.Fatalf("reload agent: %v", err)
	}
	if fourth.AgentVersion != "v5" {
		t.Fatalf("outage fallback should persist every heartbeat: version=%q", fourth.AgentVersion)
	}

	// 恢复后重置熔断并等待当前节流窗口到期，缓存节流重新生效。
	mr.SetError("")
	redis.ResetBreakerForTest()
	mr.FastForward(31 * time.Second)
	if _, err := svc.Heartbeat(ctx, res.Agent.ID, "v6", nil, nil, nil); err != nil {
		t.Fatalf("heartbeat v6: %v", err)
	}
	if _, err := svc.Heartbeat(ctx, res.Agent.ID, "v7", nil, nil, nil); err != nil {
		t.Fatalf("heartbeat v7: %v", err)
	}
	var fifth model.Agent
	if err := db.GetDB().First(&fifth, res.Agent.ID).Error; err != nil {
		t.Fatalf("reload agent: %v", err)
	}
	if fifth.AgentVersion != "v6" {
		t.Fatalf("throttle not restored after recovery: version=%q, want v6", fifth.AgentVersion)
	}
}
