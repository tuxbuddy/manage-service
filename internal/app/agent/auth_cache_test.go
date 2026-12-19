package agent

import (
	"context"
	"net"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/tuxbuddy/manage-service/internal/conf"
	apperrors "github.com/tuxbuddy/manage-service/internal/pkg/errors"
	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
	"github.com/tuxbuddy/manage-service/internal/repo/redis"
)

// TestAgentAuthCacheRedis 验证 Redis 共享鉴权缓存：首次校验写缓存、命中免 DB、
// 状态变更主动失效且多端立即可见。未设置 REDIS_TEST_ADDR 时跳过（CI 无 Redis）。
func TestAgentAuthCacheRedis(t *testing.T) {
	addr := os.Getenv("REDIS_TEST_ADDR")
	if addr == "" {
		t.Skip("REDIS_TEST_ADDR is not set")
	}
	host, portStr, err := net.SplitHostPort(addr)
	if err != nil {
		t.Fatalf("parse REDIS_TEST_ADDR: %v", err)
	}
	port, _ := strconv.Atoi(portStr)
	if err := redis.Init(&conf.RedisConfig{Host: host, Port: port, DB: 15}); err != nil {
		t.Fatalf("init redis: %v", err)
	}
	t.Cleanup(func() {
		_ = redis.GetClient().Client().FlushDB(context.Background()).Err()
		_ = redis.Close(context.Background())
	})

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
}
