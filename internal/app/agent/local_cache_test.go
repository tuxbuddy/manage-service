package agent

import (
	"context"
	"strings"
	"testing"
	"time"

	apperrors "github.com/tuxbuddy/manage-service/internal/pkg/errors"
	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
	"github.com/tuxbuddy/manage-service/internal/repo/redis"
)

// useFakeLocalCacheClock 注入可控时钟，确定性驱动本地缓存 TTL（无 sleep）。
func useFakeLocalCacheClock(t *testing.T) *time.Time {
	t.Helper()
	base := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	now := &base
	prev := localCacheNow
	localCacheNow = func() time.Time { return *now }
	t.Cleanup(func() { localCacheNow = prev })
	return now
}

// TestAgentAuthCacheLocalWithoutRedis 验证单机未配置 Redis 时的本地 map
// 鉴权缓存：命中免 DB、TTL 过期回落 DB、状态变更/吊销/轮换主动失效。
func TestAgentAuthCacheLocalWithoutRedis(t *testing.T) {
	_ = redis.Close(context.Background()) // 确保未配置 Redis（走本地 map）
	svc := newTestService(t, time.Minute)
	now := useFakeLocalCacheClock(t)
	ctx := context.Background()

	res, err := svc.RegisterWithOptions(ctx, sampleInput(), RegisterOptions{})
	if err != nil {
		t.Fatalf("register: %v", err)
	}
	if _, err := svc.Authenticate(ctx, res.Agent.ID, res.AgentToken); err != nil {
		t.Fatalf("first authenticate: %v", err)
	}

	// 篡改 DB 令牌哈希但不失效缓存：命中本地缓存应仍认证成功（证明未查 DB 哈希）。
	if err := db.GetDB().Model(&model.Agent{}).Where("id = ?", res.Agent.ID).
		Update("auth_token_hash", strings.Repeat("0", 64)).Error; err != nil {
		t.Fatalf("tamper db hash: %v", err)
	}
	if _, err := svc.Authenticate(ctx, res.Agent.ID, res.AgentToken); err != nil {
		t.Fatalf("local cache hit should authenticate without DB hash check: %v", err)
	}

	// TTL 过期后本地条目失效 → 回落 DB 校验（看到篡改后的哈希）→ 401。
	*now = now.Add(agentAuthCacheTTL + time.Second)
	if _, err := svc.Authenticate(ctx, res.Agent.ID, res.AgentToken); err == nil {
		t.Fatal("expired local cache entry accepted (should fall back to DB)")
	} else {
		assertBizError(t, err, apperrors.CodeUnauthorized)
	}

	// 重新注册轮换令牌：旧缓存已失效，新令牌走 DB 校验并重新建立缓存。
	res2, err := svc.RegisterWithOptions(ctx, sampleInput(), RegisterOptions{})
	if err != nil {
		t.Fatalf("re-register: %v", err)
	}
	if _, err := svc.Authenticate(ctx, res.Agent.ID, res2.AgentToken); err != nil {
		t.Fatalf("authenticate rotated token: %v", err)
	}
	// 再次篡改 DB 确认缓存已重建。
	if err := db.GetDB().Model(&model.Agent{}).Where("id = ?", res.Agent.ID).
		Update("auth_token_hash", strings.Repeat("1", 64)).Error; err != nil {
		t.Fatalf("tamper db hash again: %v", err)
	}
	if _, err := svc.Authenticate(ctx, res.Agent.ID, res2.AgentToken); err != nil {
		t.Fatalf("rebuilt local cache should authenticate without DB hash check: %v", err)
	}

	// blocked 状态变更主动本地 DEL：立即拒绝，不得命中旧缓存放行。
	if _, err := svc.UpdateStatus(ctx, res.Agent.ID, model.AgentStatusBlocked); err != nil {
		t.Fatalf("block agent: %v", err)
	}
	if _, err := svc.Authenticate(ctx, res.Agent.ID, res2.AgentToken); err == nil {
		t.Fatal("blocked agent accepted via local cache")
	} else {
		assertBizError(t, err, apperrors.CodeForbidden)
	}

	// 允许 + 重新注册后吊销令牌：本地缓存即时失效，令牌 401。
	if _, err := svc.UpdateStatus(ctx, res.Agent.ID, model.AgentStatusAllowed); err != nil {
		t.Fatalf("unblock agent: %v", err)
	}
	res3, err := svc.RegisterWithOptions(ctx, sampleInput(), RegisterOptions{})
	if err != nil {
		t.Fatalf("re-register after unblock: %v", err)
	}
	if _, err := svc.Authenticate(ctx, res.Agent.ID, res3.AgentToken); err != nil {
		t.Fatalf("authenticate before revoke: %v", err)
	}
	operator := &model.User{ID: 1, IsSuperAdmin: true}
	if err := svc.RevokeAgentToken(ctx, operator, res.Agent.ID); err != nil {
		t.Fatalf("revoke agent token: %v", err)
	}
	if _, err := svc.Authenticate(ctx, res.Agent.ID, res3.AgentToken); err == nil {
		t.Fatal("revoked token accepted via local cache")
	} else {
		assertBizError(t, err, apperrors.CodeUnauthorized)
	}
}

// TestHeartbeatPersistThrottleLocalWithoutRedis 验证单机未配置 Redis 时
// 进程内 map 的心跳节流：窗口内只写一次 DB，TTL 到期恢复写库。
func TestHeartbeatPersistThrottleLocalWithoutRedis(t *testing.T) {
	_ = redis.Close(context.Background())
	svc := newTestService(t, time.Minute) // 阈值 1min → 节流窗口 30s
	now := useFakeLocalCacheClock(t)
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

	// TTL 到期后立即恢复写库。
	*now = now.Add(31 * time.Second)
	if _, err := svc.Heartbeat(ctx, res.Agent.ID, "v3", nil, nil, nil); err != nil {
		t.Fatalf("third heartbeat: %v", err)
	}
	var third model.Agent
	if err := db.GetDB().First(&third, res.Agent.ID).Error; err != nil {
		t.Fatalf("reload agent: %v", err)
	}
	if third.AgentVersion != "v3" {
		t.Fatalf("heartbeat after local TTL not persisted: version=%q", third.AgentVersion)
	}
}
