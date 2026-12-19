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

// TestAgentAuthCacheRedis 验证 Redis 共享鉴权缓存：首次校验写缓存、命中免 DB、
// 状态变更主动失效、TTL 过期后回落 DB。使用 miniredis，无外部依赖。
func TestAgentAuthCacheRedis(t *testing.T) {
	mr := startTestRedis(t, 15)
	svc := newTestService(t, time.Minute)
	ctx := context.Background()
	res, err := svc.RegisterWithOptions(ctx, sampleInput(), RegisterOptions{})
	if err != nil {
		t.Fatalf("register: %v", err)
	}
	if _, err := svc.Authenticate(ctx, res.Agent.ID, res.AgentToken); err != nil {
		t.Fatalf("first authenticate: %v", err)
	}
	cached, err := redis.Get(ctx, agentAuthCacheKey(res.Agent.ID))
	if err != nil || cached == "" {
		t.Fatalf("auth cache not populated: %q err=%v", cached, err)
	}

	// 篡改 DB 令牌哈希但不失效缓存：命中缓存应仍认证成功（证明未查 DB 哈希）。
	if err := db.GetDB().Model(&model.Agent{}).Where("id = ?", res.Agent.ID).
		Update("auth_token_hash", strings.Repeat("0", 64)).Error; err != nil {
		t.Fatalf("tamper db hash: %v", err)
	}
	if _, err := svc.Authenticate(ctx, res.Agent.ID, res.AgentToken); err != nil {
		t.Fatalf("cache hit should authenticate without DB hash check: %v", err)
	}

	// 状态变更主动 DEL：立即变成 blocked，且缓存键已删除。
	if _, err := svc.UpdateStatus(ctx, res.Agent.ID, model.AgentStatusBlocked); err != nil {
		t.Fatalf("block agent: %v", err)
	}
	if _, err := svc.Authenticate(ctx, res.Agent.ID, res.AgentToken); err == nil {
		t.Fatal("blocked agent accepted")
	} else {
		assertBizError(t, err, apperrors.CodeForbidden)
	}
	if n, err := redis.Exists(ctx, agentAuthCacheKey(res.Agent.ID)); err != nil || n != 0 {
		t.Fatalf("auth cache not invalidated on block: exists=%d err=%v", n, err)
	}

	// 重新允许 + 重新注册轮换令牌：新令牌可用且缓存重新建立。
	if _, err := svc.UpdateStatus(ctx, res.Agent.ID, model.AgentStatusAllowed); err != nil {
		t.Fatalf("unblock agent: %v", err)
	}
	res2, err := svc.RegisterWithOptions(ctx, sampleInput(), RegisterOptions{})
	if err != nil {
		t.Fatalf("re-register: %v", err)
	}
	if _, err := svc.Authenticate(ctx, res.Agent.ID, res2.AgentToken); err != nil {
		t.Fatalf("authenticate rotated token: %v", err)
	}
	if v, err := redis.Get(ctx, agentAuthCacheKey(res.Agent.ID)); err != nil || v == "" {
		t.Fatalf("auth cache not rebuilt after re-register: %q err=%v", v, err)
	}

	// TTL 过期后 key 自动消失（回落 DB 路径）。
	mr.FastForward(agentAuthCacheTTL + time.Second)
	if n, err := redis.Exists(ctx, agentAuthCacheKey(res.Agent.ID)); err != nil || n != 0 {
		t.Fatalf("auth cache TTL not expired: exists=%d err=%v", n, err)
	}
	if _, err := svc.Authenticate(ctx, res.Agent.ID, res2.AgentToken); err != nil {
		t.Fatalf("authenticate after cache expiry via DB: %v", err)
	}
}

// TestAgentAuthCacheFallsBackWhenRedisDown 验证 Redis 故障降级：
// Redis 报错时熔断打开、认证回落 DB 权威校验，旧令牌不会被陈旧缓存放行，
// Redis 恢复后可重新建立缓存。
func TestAgentAuthCacheFallsBackWhenRedisDown(t *testing.T) {
	mr := startTestRedis(t, 15)
	svc := newTestService(t, time.Minute)
	ctx := context.Background()
	res, err := svc.RegisterWithOptions(ctx, sampleInput(), RegisterOptions{})
	if err != nil {
		t.Fatalf("register: %v", err)
	}
	if _, err := svc.Authenticate(ctx, res.Agent.ID, res.AgentToken); err != nil {
		t.Fatalf("first authenticate: %v", err)
	}

	// 模拟 Redis 故障。
	mr.SetError("ERR simulated outage")
	// 故障期间重新注册轮换令牌（invalidate 的 DEL 会失败，熔断打开）。
	res2, err := svc.RegisterWithOptions(ctx, sampleInput(), RegisterOptions{})
	if err != nil {
		t.Fatalf("re-register during outage: %v", err)
	}
	// 旧令牌必须被拒绝（不得从陈旧缓存命中，DB 校验见新哈希）。
	if _, err := svc.Authenticate(ctx, res.Agent.ID, res.AgentToken); err == nil {
		t.Fatal("old token accepted while Redis down (stale cache bypass)")
	} else {
		assertBizError(t, err, apperrors.CodeUnauthorized)
	}
	// 新令牌经 DB 回落校验成功，写缓存失败不阻断认证。
	if _, err := svc.Authenticate(ctx, res.Agent.ID, res2.AgentToken); err != nil {
		t.Fatalf("new token authenticate via DB fallback: %v", err)
	}

	// Redis 恢复 + 重置熔断：缓存重新建立。
	mr.SetError("")
	redis.ResetBreakerForTest()
	if _, err := svc.Authenticate(ctx, res.Agent.ID, res2.AgentToken); err != nil {
		t.Fatalf("authenticate after Redis recovery: %v", err)
	}
	if v, err := redis.Get(ctx, agentAuthCacheKey(res.Agent.ID)); err != nil || v == "" {
		t.Fatalf("cache not rebuilt after Redis recovery: %q err=%v", v, err)
	}
}
