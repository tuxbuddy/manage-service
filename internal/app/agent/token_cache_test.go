package agent

import (
	"context"
	"testing"
	"time"

	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// TestTokenAuthCacheDisabledByDefault issue #95：AGENT_TOKEN_CACHE_TTL_SEC
// 缺省 0 = 关闭——Authenticate 走数据库路径，缓存读写均为空操作
// （行为与现状逐字节一致）。
func TestTokenAuthCacheDisabledByDefault(t *testing.T) {
	svc := newTestService(t, time.Minute)
	ctx := context.Background()

	result, err := svc.RegisterWithOptions(ctx, sampleInput(), RegisterOptions{})
	if err != nil {
		t.Fatalf("register: %v", err)
	}
	if svc.tokenCacheTTL != 0 {
		t.Fatalf("default tokenCacheTTL = %v, want 0", svc.tokenCacheTTL)
	}
	if _, err := svc.Authenticate(ctx, result.Agent.ID, result.AgentToken); err != nil {
		t.Fatalf("authenticate: %v", err)
	}
	// 关闭时不写条目：即便手动放一个条目也读不到。
	agent := &model.Agent{ID: result.Agent.ID, Status: model.AgentStatusAllowed,
		AuthTokenHash: hashToken("whatever")}
	svc.rememberTokenAuth(ctx, agent)
	if entry, _ := tokenAuthCache.Get(ctx, agent.AuthTokenHash); entry != nil {
		t.Fatal("cache must not be written while disabled")
	}
	if got := svc.cachedTokenAuth(ctx, result.Agent.ID, agent.AuthTokenHash); got != nil {
		t.Fatal("cache lookup must miss while disabled")
	}
}

// TestTokenAuthCacheHitAndInvalidate issue #95：开启缓存后
//   - 首次鉴权写条目，二次鉴权命中缓存（删掉 agents 行后仍放行 = 走的缓存）；
//   - 路径 agent_id 与条目不一致时视为未命中；
//   - 吊销令牌（invalidateAgentAuthCache → bumpTokenGeneration）后旧条目立即
//     失效，回到数据库路径返回 401。
func TestTokenAuthCacheHitAndInvalidate(t *testing.T) {
	svc := newTestService(t, time.Minute)
	svc.tokenCacheTTL = time.Minute
	ResetTokenAuthCacheForTest()
	t.Cleanup(ResetTokenAuthCacheForTest)
	ctx := context.Background()

	result, err := svc.RegisterWithOptions(ctx, sampleInput(), RegisterOptions{})
	if err != nil {
		t.Fatalf("register: %v", err)
	}
	agentID := result.Agent.ID
	token := result.AgentToken
	if _, err := svc.Authenticate(ctx, agentID, token); err != nil {
		t.Fatalf("authenticate #1: %v", err)
	}
	entry, _ := tokenAuthCache.Get(ctx, hashToken(token))
	if entry == nil || entry.AgentID != agentID {
		t.Fatalf("cache entry missing after first auth: %+v", entry)
	}
	// 命中：把 agents 行删掉再鉴权仍成功（数据只可能来自缓存）。
	if err := db.GetDB().Where("id = ?", agentID).Delete(&model.Agent{}).Error; err != nil {
		t.Fatalf("delete agent row: %v", err)
	}
	if got, err := svc.Authenticate(ctx, agentID, token); err != nil || got == nil {
		t.Fatalf("cached authenticate: %v err=%v", got, err)
	}
	// agent_id 不一致：视为未命中（agents 行已删，数据库路径 401）。
	if _, err := svc.Authenticate(ctx, agentID+1, token); err == nil {
		t.Fatal("mismatched agent_id must not be served from cache")
	}

	// 吊销：重建节点行 → 鉴权写入新条目 → RevokeAgentToken 清空令牌并
	// bump 代际 → 旧条目立即失效，下一次鉴权 401（invalid agent token）。
	second := sampleInput()
	second.AgentUUID = "uuid-cache-2"
	second.MAC = "aa:bb:cc:dd:ee:02"
	secondResult, err := svc.RegisterWithOptions(ctx, second, RegisterOptions{})
	if err != nil {
		t.Fatalf("register #2: %v", err)
	}
	if _, err := svc.Authenticate(ctx, secondResult.Agent.ID, secondResult.AgentToken); err != nil {
		t.Fatalf("authenticate #2: %v", err)
	}
	admin := &model.User{Username: "root", PasswordHash: "x", DisplayName: "root",
		IsSuperAdmin: true, Status: model.UserStatusActive}
	if err := db.GetDB().Create(admin).Error; err != nil {
		t.Fatalf("create admin: %v", err)
	}
	if err := svc.RevokeAgentToken(ctx, admin, secondResult.Agent.ID); err != nil {
		t.Fatalf("revoke: %v", err)
	}
	if _, err := svc.Authenticate(ctx, secondResult.Agent.ID, secondResult.AgentToken); err == nil {
		t.Fatal("revoked token must not authenticate (cached entry must be invalidated)")
	}
}
