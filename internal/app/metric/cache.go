package metric

import (
	"context"
	"strings"
	"sync"
	"time"

	"gorm.io/gorm"

	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
)

// 指标上报面进程内缓存：
//   - agentStateTTL：节点状态/归属项目缓存 5s。Ingest 原本每请求一次 agents
//     点查（校验 status/installed 并取 projectID），10 万节点 × 15s 上报 ≈
//     6667 QPS → 单是这一步就 6667 次/秒 PG 读；缓存后每节点每 5s 最多一次。
//     状态变更（blocked/迁移项目）最迟 5s 生效，属于可接受的短窗口。
//   - catalogCacheTTL：metric_catalog (project_id, metric) 已登记集合缓存 10min。
//     EnsureCatalog 原本每请求一次 SELECT metric_catalog + 偶尔 INSERT；指标名
//     极少新增，命中缓存后零 DB 往返。失败不写缓存，下一批重试自愈。
var (
	agentStateTTL    = 5 * time.Second
	catalogCacheTTL  = 10 * time.Minute
	metricCacheLimit = 500000
)

type metricAgentState struct {
	projectID uint64
	status    string
	installed bool
	expiresAt time.Time
}

type metricCatalogSet struct {
	metrics   map[string]struct{}
	expiresAt time.Time
}

type metricCaches struct {
	mu       sync.RWMutex
	db       *gorm.DB
	agents   map[uint64]metricAgentState
	catalogs map[uint64]metricCatalogSet
}

var metricCache = &metricCaches{}

// bindDB 在底层 *gorm.DB 变化（测试重新 Init / 重建连接）时清空缓存，
// 避免不同库实例之间串用节点状态。
func (c *metricCaches) bindDB() {
	cur := db.GetDB()
	c.mu.Lock()
	if c.db != cur {
		c.db = cur
		c.agents = make(map[uint64]metricAgentState)
		c.catalogs = make(map[uint64]metricCatalogSet)
	}
	c.mu.Unlock()
}

// ResetMetricCachesForTest 清空指标缓存（测试隔离用）。
func ResetMetricCachesForTest() {
	metricCache.mu.Lock()
	metricCache.db = nil
	metricCache.agents = nil
	metricCache.catalogs = nil
	metricCache.mu.Unlock()
}

// loadAgentState 返回节点状态快照（status/installed/projectID），命中缓存不查库。
func (c *metricCaches) loadAgentState(ctx context.Context, repo *dao.AgentRepository,
	agentID uint64,
) (metricAgentState, error) {
	c.bindDB()
	now := time.Now()
	c.mu.RLock()
	state, ok := c.agents[agentID]
	c.mu.RUnlock()
	if ok && now.Before(state.expiresAt) {
		return state, nil
	}
	agent, err := repo.GetByID(ctx, agentID)
	if err != nil {
		return metricAgentState{}, err
	}
	state = metricAgentState{
		projectID: agent.ProjectID,
		status:    agent.Status,
		installed: agent.AgentInstalled,
		expiresAt: now.Add(agentStateTTL),
	}
	c.mu.Lock()
	if len(c.agents) >= metricCacheLimit {
		c.agents = make(map[uint64]metricAgentState)
	}
	c.agents[agentID] = state
	c.mu.Unlock()
	return state, nil
}

// agentProjectID 返回节点归属项目（走同一个 5s 状态缓存）。
func (c *metricCaches) agentProjectID(ctx context.Context, repo *dao.AgentRepository,
	agentID uint64,
) (uint64, error) {
	state, err := c.loadAgentState(ctx, repo, agentID)
	if err != nil {
		return 0, err
	}
	return state.projectID, nil
}

// missingCatalogMetrics 返回尚未确认登记到 metric_catalog 的指标名。
func (c *metricCaches) missingCatalogMetrics(projectID uint64, metrics []string) []string {
	if projectID == 0 || len(metrics) == 0 {
		return nil
	}
	c.bindDB()
	now := time.Now()
	c.mu.RLock()
	set, ok := c.catalogs[projectID]
	registered := map[string]struct{}(nil)
	if ok && now.Before(set.expiresAt) {
		registered = set.metrics
	}
	c.mu.RUnlock()
	seen := make(map[string]struct{}, len(metrics))
	missing := make([]string, 0, len(metrics))
	for _, metric := range metrics {
		metric = strings.TrimSpace(metric)
		if metric == "" {
			continue
		}
		if _, dup := seen[metric]; dup {
			continue
		}
		seen[metric] = struct{}{}
		if _, done := registered[metric]; done {
			continue
		}
		missing = append(missing, metric)
	}
	return missing
}

// markCatalogRegistered 在 EnsureCatalog 成功后更新缓存。
func (c *metricCaches) markCatalogRegistered(projectID uint64, metrics []string) {
	if projectID == 0 || len(metrics) == 0 {
		return
	}
	c.bindDB()
	now := time.Now()
	c.mu.Lock()
	defer c.mu.Unlock()
	set, ok := c.catalogs[projectID]
	if !ok || !now.Before(set.expiresAt) {
		if len(c.catalogs) >= metricCacheLimit {
			c.catalogs = make(map[uint64]metricCatalogSet)
		}
		set = metricCatalogSet{metrics: make(map[string]struct{}, len(metrics)), expiresAt: now.Add(catalogCacheTTL)}
	}
	for _, metric := range metrics {
		if metric = strings.TrimSpace(metric); metric != "" {
			set.metrics[metric] = struct{}{}
		}
	}
	c.catalogs[projectID] = set
}
