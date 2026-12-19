package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
	"github.com/tuxbuddy/manage-service/internal/repo/redis"
)

// Redis 共享 agent 令牌鉴权缓存（多副本共享、DEL 即时失效）。
//
// 背景：每个 agent 请求（心跳/指标/遥测/拉取/插件上报）中间件都会调用
// Authenticate，原实现每次 GetByID 查库——10 万节点默认节奏约 1.6 万 QPS，
// 全部打在 PostgreSQL 的 agents 主键点查上。配置 Redis 后把「验证成功的
// 鉴权快照」缓存在 agent:auth:<id>（TTL 5min）；注册轮换/吊销/blocked/
// 删除/项目迁移等变更点主动 DEL，所有副本立即失效。
//
// 未配置 Redis（redis.GetClient()==nil）时完全保持原有 DB 校验路径；
// Redis 读写失败同样回落 DB，不阻断认证。
const (
	agentAuthCachePrefix    = "agent:auth:"
	agentAuthCacheTTL       = 5 * time.Minute
	agentAuthCacheOpTimeout = 150 * time.Millisecond
)

type agentAuthSnapshot struct {
	ProjectID          uint64     `json:"project_id"`
	AgentInstalled     bool       `json:"agent_installed"`
	Status             string     `json:"status"`
	AuthTokenHash      string     `json:"auth_token_hash"`
	AuthTokenExpiresAt *time.Time `json:"auth_token_expires_at,omitempty"`
}

func agentAuthCacheKey(agentID uint64) string {
	return fmt.Sprintf("%s%d", agentAuthCachePrefix, agentID)
}

// cachedAgentAuth 读取缓存的鉴权快照；未配置 Redis/未命中/解析失败返回 nil。
func cachedAgentAuth(ctx context.Context, agentID uint64) *model.Agent {
	if redis.GetClient() == nil {
		return nil
	}
	cctx, cancel := context.WithTimeout(ctx, agentAuthCacheOpTimeout)
	defer cancel()
	raw, err := redis.Get(cctx, agentAuthCacheKey(agentID))
	if err != nil || raw == "" {
		return nil
	}
	var snap agentAuthSnapshot
	if err := json.Unmarshal([]byte(raw), &snap); err != nil {
		return nil
	}
	return &model.Agent{
		ID: agentID, ProjectID: snap.ProjectID, AgentInstalled: snap.AgentInstalled,
		Status: snap.Status, AuthTokenHash: snap.AuthTokenHash,
		AuthTokenExpiresAt: snap.AuthTokenExpiresAt,
	}
}

// rememberAgentAuth 在 DB 校验成功后写入鉴权快照（best-effort）。
func rememberAgentAuth(ctx context.Context, agent *model.Agent) {
	if redis.GetClient() == nil || agent == nil {
		return
	}
	snap := agentAuthSnapshot{
		ProjectID: agent.ProjectID, AgentInstalled: agent.AgentInstalled,
		Status: agent.Status, AuthTokenHash: agent.AuthTokenHash,
		AuthTokenExpiresAt: agent.AuthTokenExpiresAt,
	}
	raw, err := json.Marshal(snap)
	if err != nil {
		return
	}
	cctx, cancel := context.WithTimeout(ctx, agentAuthCacheOpTimeout)
	defer cancel()
	_ = redis.Set(cctx, agentAuthCacheKey(agent.ID), string(raw), agentAuthCacheTTL)
}

// invalidateAgentAuthCache 删除鉴权缓存；所有副本经共享 Redis 立即看到失效。
func invalidateAgentAuthCache(ctx context.Context, agentID uint64) {
	if redis.GetClient() == nil || agentID == 0 {
		return
	}
	cctx, cancel := context.WithTimeout(context.Background(), agentAuthCacheOpTimeout)
	defer cancel()
	_ = redis.Del(cctx, agentAuthCacheKey(agentID))
}
