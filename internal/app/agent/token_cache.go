package agent

import (
	"context"
	"crypto/subtle"
	"sync/atomic"
	"time"

	"github.com/oekit/pkg/cache"

	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// tokenAuthCache per-agent 令牌鉴权缓存（issue #95）：
//
// 终端轮询（每节点 ~3.3 QPS）把 per-agent 令牌鉴权放大成最高的固定开销——
// CPU profile 显示 Authenticate → GetByID 占进程 CPU 41%。在既有的
// agent:auth:<id> 快照缓存（auth_cache.go，仍保留）之外增加一条
// 「token hash → (agent_id, status, 过期时间)」的进程内缓存：命中时以
// 缓存条目直接应答，不再点查 agents。
//
// 开关与失效语义：
//   - AGENT_TOKEN_CACHE_TTL_SEC 缺省 0 = 关闭（不读不写缓存，行为与现状
//     逐字节一致）；>0 时按该 TTL 写条目（建议验证后设 30~60）。
//   - 任何令牌效力变化（吊销 / 禁用 / 注册轮换 / 删除节点）都会
//     bumpTokenGeneration：缓存条目带着写入时的代际，读到旧代际即视为
//     未命中并删除（模式对齐 Service.certGen / BumpCertificateGeneration）。
//     计数器是进程内的：多副本部署下其他副本的失效最多滞后一个 TTL。
type tokenAuthEntry struct {
	// Gen 写入时的鉴权代际（tokenAuthGeneration）。
	Gen uint64 `json:"gen"`
	// AgentID 是该令牌哈希归属的节点（路径 agent_id 不一致视为未命中）。
	AgentID uint64 `json:"agent_id"`
	// Snap 与 agent:auth:<id> 同构的鉴权快照（复用校验口径）。
	Snap agentAuthSnapshot `json:"snap"`
}

// tokenAuthGeneration 鉴权代际计数器（进程内原子；invalidateAgentAuthCache
// 与显式失效点统一 bump，读侧比对旧代际即失效）。
var tokenAuthGeneration atomic.Uint64

func bumpTokenGeneration() { tokenAuthGeneration.Add(1) }

// tokenAuthCache 进程内条目缓存（实例 TTL 上限仅为占位，实际条目 TTL 由
// SetWithTTL 按配置写入；与 agent:auth:<id> 同一惰性回收 + LRU 兜底策略）。
var tokenAuthCache = cache.NewLocalCache(cache.LocalConfig[tokenAuthEntry]{
	TTL:               time.Hour,
	MaxSize:           localCacheMaxEntries,
	NoBackgroundSweep: true,
	EvictPolicy:       cache.EvictLRU,
	Now:               func() time.Time { return localCacheNow() },
})

// cachedTokenAuth 以 token 哈希查缓存；缓存关闭（TTL≤0）/ 未命中 / 代际或
// agentID 不匹配 / 状态或有效期不再放行时返回 nil（回落数据库路径）。
// 命中口径与数据库路径逐条对齐：status=allowed、令牌哈希存在且常量时间
// 相等、未过期——四者任一不满足都不放行。
func (s *Service) cachedTokenAuth(ctx context.Context, agentID uint64, tokenHash string) *model.Agent {
	if s.tokenCacheTTL <= 0 {
		return nil
	}
	entry, err := tokenAuthCache.Get(ctx, tokenHash)
	if err != nil || entry == nil {
		return nil
	}
	if entry.Gen != s.tokenGeneration() || entry.AgentID != agentID {
		_ = tokenAuthCache.Del(ctx, tokenHash)
		return nil
	}
	snap := entry.Snap
	if snap.Status != model.AgentStatusAllowed || snap.AuthTokenHash == "" {
		return nil
	}
	if snap.AuthTokenExpiresAt != nil && time.Now().UTC().After(*snap.AuthTokenExpiresAt) {
		return nil
	}
	if subtle.ConstantTimeCompare([]byte(snap.AuthTokenHash), []byte(tokenHash)) != 1 {
		return nil
	}
	return agentFromSnapshot(agentID, &snap)
}

// rememberTokenAuth 数据库校验成功后写缓存条目（best-effort；缓存关闭时为空操作）。
func (s *Service) rememberTokenAuth(ctx context.Context, agent *model.Agent) {
	if s.tokenCacheTTL <= 0 || agent == nil || agent.AuthTokenHash == "" {
		return
	}
	entry := &tokenAuthEntry{
		Gen:     s.tokenGeneration(),
		AgentID: agent.ID,
		Snap:    snapshotFromAgent(agent),
	}
	_ = tokenAuthCache.SetWithTTL(ctx, agent.AuthTokenHash, entry, s.tokenCacheTTL)
}

// ResetTokenAuthCacheForTest 清空进程内令牌缓存并复位代际（测试隔离用）。
func ResetTokenAuthCacheForTest() {
	tokenAuthCache.Clear()
	tokenAuthGeneration.Store(0)
}
