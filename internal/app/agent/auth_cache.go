package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"time"

	"github.com/oekit/pkg/cache"

	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
	"github.com/tuxbuddy/manage-service/internal/repo/redis"
)

// agent 令牌鉴权缓存与心跳节流（双后端）：
//
//   - 配置 Redis（多副本部署）：使用共享键 agent:auth:<id>（TTL 5min）与
//     agent:hb:persist:<id>（SETNX EX offlineThreshold/2）。注册轮换/吊销/
//     blocked/删除/项目迁移等变更点主动 DEL，所有副本立即失效；Redis 故障
//     时熔断打开并回落 DB 校验（见 internal/repo/redis）。
//   - 未配置 Redis（单机/单副本部署）：自动使用进程内 map（oekit/pkg/cache
//     LocalCache），同样缓存鉴权快照与心跳节流窗口，不再依赖 Redis 组件。
//     失效点仍走同一组函数（本地 Del 即时生效）。注意本地缓存只在当前进程
//     生效：多副本部署若未配置 Redis，令牌吊销/blocked 等变更在其他副本上
//     最多滞后 agentAuthCacheTTL；多副本部署请配置 Redis。
//
// 背景：每个 agent 请求（心跳/指标/遥测/拉取/插件上报）中间件都会调用
// Authenticate，原实现每次 GetByID 查库——10 万节点默认节奏约 1.6 万 QPS，
// 全部打在 agents 主键点查上。缓存「验证成功的鉴权快照」后命中免 DB。
const (
	agentAuthCachePrefix    = "agent:auth:"
	agentAuthCacheTTL       = 5 * time.Minute
	agentAuthCacheOpTimeout = 150 * time.Millisecond
	// localCacheMaxEntries 进程内缓存条目上限（防止无界增长；1000 节点远小于该值）。
	localCacheMaxEntries = 50000
)

type agentAuthSnapshot struct {
	ProjectID          uint64     `json:"project_id"`
	AgentInstalled     bool       `json:"agent_installed"`
	Status             string     `json:"status"`
	AuthTokenHash      string     `json:"auth_token_hash"`
	AuthTokenExpiresAt *time.Time `json:"auth_token_expires_at,omitempty"`
}

// localCacheNow 本地缓存时钟（测试可注入以确定性驱动 TTL 过期）。
var localCacheNow = time.Now

// 进程内缓存（未配置 Redis 的部署形态使用）。NoBackgroundSweep：进程内不追加
// 常驻清扫 goroutine，过期条目由读写路径惰性回收 + MaxSize 淘汰兜底。
var (
	localAuthCache = cache.NewLocalCache(cache.LocalConfig[agentAuthSnapshot]{
		TTL:               agentAuthCacheTTL,
		MaxSize:           localCacheMaxEntries,
		NoBackgroundSweep: true,
		EvictPolicy:       cache.EvictLRU,
		Now:               func() time.Time { return localCacheNow() },
	})
	localHeartbeatCache = cache.NewLocalCache(cache.LocalConfig[struct{}]{
		TTL:               agentAuthCacheTTL,
		MaxSize:           localCacheMaxEntries,
		NoBackgroundSweep: true,
		Now:               func() time.Time { return localCacheNow() },
	})
	localHeartbeatMark = struct{}{}
)

func agentAuthCacheKey(agentID uint64) string {
	return fmt.Sprintf("%s%d", agentAuthCachePrefix, agentID)
}

// localCacheKey 本地缓存键（auth 与 heartbeat 各自独立缓存实例，键可复用）。
func localCacheKey(agentID uint64) string {
	return strconv.FormatUint(agentID, 10)
}

func snapshotFromAgent(agent *model.Agent) agentAuthSnapshot {
	return agentAuthSnapshot{
		ProjectID: agent.ProjectID, AgentInstalled: agent.AgentInstalled,
		Status: agent.Status, AuthTokenHash: agent.AuthTokenHash,
		AuthTokenExpiresAt: agent.AuthTokenExpiresAt,
	}
}

func agentFromSnapshot(agentID uint64, snap *agentAuthSnapshot) *model.Agent {
	return &model.Agent{
		ID: agentID, ProjectID: snap.ProjectID, AgentInstalled: snap.AgentInstalled,
		Status: snap.Status, AuthTokenHash: snap.AuthTokenHash,
		AuthTokenExpiresAt: snap.AuthTokenExpiresAt,
	}
}

// cachedAgentAuth 读取鉴权快照；未命中/解析失败返回 nil。
func cachedAgentAuth(ctx context.Context, agentID uint64) *model.Agent {
	if redis.GetClient() == nil {
		snap, err := localAuthCache.Get(ctx, localCacheKey(agentID))
		if err != nil || snap == nil {
			return nil
		}
		return agentFromSnapshot(agentID, snap)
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
	return agentFromSnapshot(agentID, &snap)
}

// rememberAgentAuth 在 DB 校验成功后写入鉴权快照（best-effort）。
func rememberAgentAuth(ctx context.Context, agent *model.Agent) {
	if agent == nil {
		return
	}
	snap := snapshotFromAgent(agent)
	if redis.GetClient() == nil {
		_ = localAuthCache.SetWithTTL(ctx, localCacheKey(agent.ID), &snap, agentAuthCacheTTL)
		return
	}
	raw, err := json.Marshal(snap)
	if err != nil {
		return
	}
	cctx, cancel := context.WithTimeout(ctx, agentAuthCacheOpTimeout)
	defer cancel()
	_ = redis.Set(cctx, agentAuthCacheKey(agent.ID), string(raw), agentAuthCacheTTL)
}

// invalidateAgentAuthCache 删除鉴权缓存：Redis 模式所有副本经共享 DEL 立即
// 失效；本地模式删除当前进程条目（单副本即全部生效）。同时 bump 令牌鉴权
// 代际（issue #95）：token hash 维度的缓存条目读到新代际即失效（本进程）。
func invalidateAgentAuthCache(ctx context.Context, agentID uint64) {
	bumpTokenGeneration()
	if agentID == 0 {
		return
	}
	if redis.GetClient() == nil {
		_ = localAuthCache.Del(context.Background(), localCacheKey(agentID))
		return
	}
	cctx, cancel := context.WithTimeout(context.Background(), agentAuthCacheOpTimeout)
	defer cancel()
	_ = redis.Del(cctx, agentAuthCacheKey(agentID))
}

const heartbeatPersistKeyPrefix = "agent:hb:persist:"

// claimHeartbeatPersist 判断本次心跳是否需要持久化到 DB：
//   - 未配置 Redis（单机本地 map）：进程内 LocalCache.SetNX 同样的窗口节流；
//   - 配置 Redis：SETNX agent:hb:persist:<id> EX ttl 成功才写库。同一节点在
//     ttl 窗口内的心跳只更新内存响应、不再每 30s 打一次 agents UPDATE；
//     默认 ttl = offlineThreshold/2（180s 阈值 → 90s），最坏 last_seen 滞后
//     约 90s，仍远小于离线阈值，在线判定语义不变（离线判定只会更保守）。
//   - Redis 异常时返回 true 回落写库，避免状态长期陈旧。
func claimHeartbeatPersist(ctx context.Context, agentID uint64, ttl time.Duration) bool {
	if agentID == 0 {
		return true
	}
	if redis.GetClient() == nil {
		ok, err := localHeartbeatCache.SetNX(ctx, localCacheKey(agentID), &localHeartbeatMark, ttl)
		if err != nil {
			return true
		}
		return ok
	}
	cctx, cancel := context.WithTimeout(ctx, agentAuthCacheOpTimeout)
	defer cancel()
	ok, err := redis.SetNX(cctx,
		heartbeatPersistKeyPrefix+strconv.FormatUint(agentID, 10), "1", ttl)
	if err != nil {
		return true
	}
	return ok
}

// ResetLocalCachesForTest 清空进程内缓存并恢复默认时钟（测试隔离用）。
func ResetLocalCachesForTest() {
	localAuthCache.Clear()
	localHeartbeatCache.Clear()
	localCacheNow = time.Now
}
