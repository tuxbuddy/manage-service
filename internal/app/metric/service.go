// Package metric 实现节点指标上报、查询与清理。
package metric

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"gorm.io/gorm"

	"github.com/oekit/logx"
	projectsvc "github.com/tuxbuddy/manage-service/internal/app/project"
	"github.com/tuxbuddy/manage-service/internal/conf"
	apperrors "github.com/tuxbuddy/manage-service/internal/pkg/errors"
	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// v0.5.0 和 v0.6.0 Agent 会把失败批次与新样本合并重传，最多保留
// 10,000 条。服务端上限若更小，断网积压越过上限后就无法自行恢复。
// HTTP 请求体和内存预算仍单独生效，关系库写入继续分小批执行。
const maxBatch = 10_000

// ===== issue #69：指标读并发闸 =====

// maxConcurrentMetricReads 指标读查询（原始点/聚合/序列/最新值/指标名）的
// 进程内并发上限。宽窗口聚合曾把进程 CPU 打满、连带饿死主键查询（实测
// GET /agents/3 探针 13ms → 3215ms）；聚合下推 SQL 后单请求成本大降，但
// 监控页多图并发 + 突发重试仍需闸门兜底：超出的请求排队等待（ctx 取消
// 即放弃），写路径与轻量主键查询不经过此闸，不受排队影响。
const maxConcurrentMetricReads = 8

var metricReadGate = make(chan struct{}, maxConcurrentMetricReads)

// acquireMetricRead 获取一个指标读槽位；ctx 取消/超时时立即返回错误，
// 不再排队。返回的 release 幂等性由调用方 defer 保证（每请求恰好一次）。
func acquireMetricRead(ctx context.Context) (func(), error) {
	select {
	case metricReadGate <- struct{}{}:
		return func() { <-metricReadGate }, nil
	case <-ctx.Done():
		return nil, apperrors.Wrap(apperrors.CodeInternalError,
			"metric read canceled", ctx.Err())
	}
}

type Service struct {
	metrics  *dao.MetricRepository
	agents   *dao.AgentRepository
	projects *projectsvc.Service
	meta     *dao.MetricMetaRepository
	ch       *clickhouseStore
}

// ClickHouse 配置在进程内不变，store（含建库建表）按进程单例缓存。
// 此前每个请求 NewService() 都会走 ensureDatabase + CREATE TABLE 两次
// ClickHouse HTTP 往返，指标上报是全节点心跳级频率，开销不可忽视。
var (
	chStoreMu sync.Mutex
	chStore   *clickhouseStore
)

func sharedClickHouseStore() *clickhouseStore {
	chStoreMu.Lock()
	defer chStoreMu.Unlock()
	if chStore != nil {
		return chStore
	}
	if conf.GlobalConfig == nil || conf.GlobalConfig.ClickHouse.URL == "" {
		return nil
	}
	store, err := newClickHouseStore(conf.GlobalConfig.ClickHouse)
	if err != nil {
		logx.Warn("init clickhouse metric store failed", "error", err)
		return nil
	}
	chStore = store
	return chStore
}

// ResetClickHouseStoreForTest 清空进程内 ClickHouse store 单例，供集成测试在
// 改写 conf.GlobalConfig 后重建使用（与 authsvc.ResetDefaultForTest 同一测试
// 注入约定）；生产路径不调用。
func ResetClickHouseStoreForTest() {
	chStoreMu.Lock()
	chStore = nil
	chStoreMu.Unlock()
}

func NewService() *Service {
	return &Service{
		metrics:  dao.NewMetricRepository(),
		agents:   dao.NewAgentRepository(),
		projects: projectsvc.NewService(),
		meta:     dao.NewMetricMetaRepository(),
		ch:       sharedClickHouseStore(),
	}
}

type Sample struct {
	Metric string            `json:"metric"`
	Value  float64           `json:"value"`
	Tags   map[string]string `json:"tags"`
	TS     int64             `json:"ts"`
}

// Ingest 由 agent 上报；ts 缺省为服务端当前时间。
func (s *Service) Ingest(ctx context.Context, agentID uint64, samples []Sample) error {
	_, err := s.IngestWithResult(ctx, agentID, samples)
	return err
}

func (s *Service) IngestWithResult(ctx context.Context, agentID uint64, samples []Sample) (IngestResult, error) {
	var result IngestResult
	if err := s.ingest(ctx, agentID, samples, &result); err != nil {
		return IngestResult{}, err
	}
	return result, nil
}

func (s *Service) ingest(ctx context.Context, agentID uint64, samples []Sample, result *IngestResult) error {
	state, err := metricCache.loadAgentState(ctx, s.agents, agentID)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return apperrors.NotFound("agent not found")
		}
		return apperrors.Wrap(apperrors.CodeDBError, "database error", err)
	}
	if state.status != model.AgentStatusAllowed || !state.installed {
		return apperrors.Forbidden("agent is blocked or not installed")
	}
	if len(samples) == 0 {
		return apperrors.BadRequest("samples is required")
	}
	if len(samples) > maxBatch {
		return apperrors.BadRequest(fmt.Sprintf("at most %d samples per batch", maxBatch))
	}
	now := time.Now().UTC()
	rows := make([]*model.MetricSample, 0, len(samples))
	for i, sample := range samples {
		name := strings.TrimSpace(sample.Metric)
		if name == "" || len(name) > 64 {
			// A positive receipt covers every sample, including retries. Reject
			// mixed packets before inserting a prefix into any storage backend.
			return apperrors.BadRequest(fmt.Sprintf("samples[%d].metric must contain 1 to 64 bytes after trimming", i))
		}
		ts := now
		if sample.TS > 0 {
			ts = time.Unix(sample.TS, 0).UTC()
			// 容忍少量时钟漂移，拒绝明显未来时间。
			if ts.After(now.Add(10 * time.Minute)) {
				ts = now
			}
		}
		rows = append(rows, &model.MetricSample{
			// The receipt transaction inserts private copies. BeforeCreate on
			// those copies cannot fill the epoch used by the latest-value cache.
			AgentID: agentID, Metric: name, Value: sample.Value, Tags: encodeTags(sample.Tags), TS: ts, TSUnix: ts.Unix(),
		})
	}
	err = s.insertBatch(ctx, samples, rows, now, result)
	if errors.Is(err, dao.ErrTelemetryNotWritten) {
		return apperrors.RefusedIngest("sqlite busy: metric batch not accepted; retry later", err)
	}
	return err
}

// InsertSamples 按指标面**选层**写入样本：ClickHouse 启用时只写镜像面，
// 否则写关系库——与 Ingest 同一个存储分支，供同面消费者
// （toptelemetry 进程级 Top-K）复用，避免各写各的导致两库分叉。
func (s *Service) InsertSamples(ctx context.Context, rows []*model.MetricSample) error {
	if len(rows) == 0 {
		return nil
	}
	if s.ch != nil {
		if err := s.ch.Insert(ctx, rows); err != nil {
			return apperrors.Wrap(apperrors.CodeDBError, "insert metrics failed", err)
		}
	} else if err := s.metrics.Insert(ctx, rows); err != nil {
		return apperrors.Wrap(apperrors.CodeDBError, "insert metrics failed", err)
	}
	s.afterInsert(ctx, rows)
	return nil
}

func (s *Service) afterInsert(ctx context.Context, rows []*model.MetricSample) {
	if s.ch == nil {
		// 轻量分层：关系库路径顺手维护每节点×指标最新值缓存（O(series) 点查
		// 供 KPI/最新值卡），失败不阻断上报。
		if err := s.updateLatest(ctx, rows); err != nil {
			logx.Warn("update metric latest failed", "error", err)
		}
	}
	// 上报成功后登记指标名维度（issue #68）：/metrics/names 从此只读
	// metric_catalog，不再全表扫采样表。指标名极少新增，EnsureCatalog 先查
	// 后插（稳态批次仅一次索引读、零写放大）；失败只告警不阻断上报——
	// 下批次重试自愈，查询面发现项目维度为空时也会兜底回填。
	if err := s.registerCatalog(ctx, rows); err != nil {
		logx.Warn("ensure metric catalog failed", "error", err)
	}
}

// registerCatalog 按样本行所属节点反查项目并登记指标名维度（issue #68）。
// 样本行只带 agent_id：批次内按 agent 去重后经节点行反查 project_id
// （主键读，单批至多每 agent 一次），再幂等 upsert (project_id, metric)。
func (s *Service) registerCatalog(ctx context.Context, rows []*model.MetricSample) error {
	metricsByAgent := make(map[uint64][]string, 2)
	for _, row := range rows {
		metricsByAgent[row.AgentID] = append(metricsByAgent[row.AgentID], row.Metric)
	}
	var firstErr error
	for agentID, metrics := range metricsByAgent {
		projectID, err := metricCache.agentProjectID(ctx, s.agents, agentID)
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		missing := metricCache.missingCatalogMetrics(projectID, metrics)
		if len(missing) == 0 {
			continue
		}
		if err := s.metrics.EnsureCatalog(ctx, projectID, missing); err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		metricCache.markCatalogRegistered(projectID, missing)
	}
	return firstErr
}

type Query struct {
	ProjectID uint64
	AgentID   uint64
	Metric    string
	From      time.Time
	To        time.Time
	Limit     int
}

// authorizeQuery 校验操作者对项目/节点的查询权限（Query 与 Aggregate 共用）。
func (s *Service) authorizeQuery(ctx context.Context, operator *model.User, q Query) error {
	if _, err := s.projects.Get(ctx, operator, q.ProjectID); err != nil {
		return err
	}
	if q.AgentID > 0 {
		agent, err := s.agents.GetByID(ctx, q.AgentID)
		if err != nil {
			return apperrors.NotFound("agent not found")
		}
		if agent.ProjectID != q.ProjectID {
			return apperrors.BadRequest("agent does not belong to the project")
		}
	}
	return nil
}

// Query 按操作者权限读取原始采样点（issue #69）：授权后委托存储分支。
func (s *Service) Query(ctx context.Context, operator *model.User, q Query) ([]*model.MetricSample, error) {
	if err := s.authorizeQuery(ctx, operator, q); err != nil {
		return nil, err
	}
	return s.QuerySamples(ctx, q.ProjectID, q.AgentID, q.Metric, q.From, q.To, q.Limit)
}

// QuerySamples 按指标面**选层**读取：ClickHouse 启用时按项目节点集合查
// 镜像面，否则查关系库——与 Query 同一个存储分支（同面消费者复用）。
// issue #69：读并发闸挂在存储分支上，一切原始样本读取（含同面复用方）
// 都排队限流，突发并发不再打满进程。
func (s *Service) QuerySamples(ctx context.Context, projectID, agentID uint64,
	metric string, from, to time.Time, limit int,
) ([]*model.MetricSample, error) {
	release, err := acquireMetricRead(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	if s.ch != nil {
		agentIDs, err := s.projectAgentIDs(ctx, projectID, agentID)
		if err != nil {
			return nil, err
		}
		rows, err := s.ch.Query(ctx, agentIDs, strings.TrimSpace(metric), from, to, limit)
		if err != nil {
			return nil, apperrors.Wrap(apperrors.CodeDBError, "query metrics failed", err)
		}
		return rows, nil
	}
	rows, err := s.metrics.Query(ctx, projectID, agentID, strings.TrimSpace(metric),
		from, to, limit)
	if err != nil {
		return nil, apperrors.Wrap(apperrors.CodeDBError, "query metrics failed", err)
	}
	return rows, nil
}

// AgentSeries 按节点集合取窗口内指标序列（告警评估引擎内部面，issue #37：
// 免操作者上下文，节点集合由调用方按规则所属项目圈定）。存储层与查询面
// 同源：ClickHouse 启用时走 CH，否则关系库。
func (s *Service) AgentSeries(ctx context.Context, agentIDs []uint64, metric string,
	from, to time.Time, limit int,
) ([]*model.MetricSample, error) {
	if len(agentIDs) == 0 {
		return []*model.MetricSample{}, nil
	}
	metric = strings.TrimSpace(metric)
	release, err := acquireMetricRead(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	if s.ch != nil {
		rows, err := s.ch.Query(ctx, agentIDs, metric, from, to, limit)
		if err != nil {
			return nil, apperrors.Wrap(apperrors.CodeDBError, "query agent metric series failed", err)
		}
		return rows, nil
	}
	rows, err := s.metrics.QueryByAgents(ctx, agentIDs, metric, from, to, limit)
	if err != nil {
		return nil, apperrors.Wrap(apperrors.CodeDBError, "query agent metric series failed", err)
	}
	return rows, nil
}

// AgentMetricAggregates 按节点集合下推聚合窗口内单指标（告警规则判定用）。
// 存储层与 AgentSeries 同源：ClickHouse 启用时走 CH，否则关系库 SQL 聚合——
// #94 的下推判定必须跟随写入存储，否则 CH 部署下关系库为空表、指标规则永不触发。
func (s *Service) AgentMetricAggregates(ctx context.Context, agentIDs []uint64, metric string,
	from, to time.Time,
) ([]dao.MetricAgentAggregate, error) {
	if len(agentIDs) == 0 {
		return []dao.MetricAgentAggregate{}, nil
	}
	metric = strings.TrimSpace(metric)
	release, err := acquireMetricRead(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	if s.ch != nil {
		return s.ch.AgentAggregates(ctx, agentIDs, metric, from, to)
	}
	rows, err := s.metrics.AggregateByAgentsMetric(ctx, agentIDs, metric, from, to)
	if err != nil {
		return nil, err
	}
	out := make([]dao.MetricAgentAggregate, 0, len(rows))
	for _, row := range rows {
		if row != nil {
			out = append(out, *row)
		}
	}
	return out, nil
}

// AgentMetricBoundaries 返回窗口内各节点首/末样本值（growth 比较符；存储层同源）。
func (s *Service) AgentMetricBoundaries(ctx context.Context, agentIDs []uint64, metric string,
	from, to time.Time,
) (map[uint64][2]float64, error) {
	if len(agentIDs) == 0 {
		return map[uint64][2]float64{}, nil
	}
	metric = strings.TrimSpace(metric)
	release, err := acquireMetricRead(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	if s.ch != nil {
		return s.ch.AgentBoundaries(ctx, agentIDs, metric, from, to)
	}
	return s.metrics.MetricBoundaryValues(ctx, agentIDs, metric, from, to)
}

// Names 返回项目指标名（issue #68）。
//
// 关系库路径：优先读 metric_catalog 维度表——唯一索引前缀点查，行数 = 项目
// 指标基数，零采样表扫描（旧路径 JOIN 全表扫 294 万行 3.7s，监控页首屏被
// 卡 4 秒）。维度表为空（未回填 / 新项目首轮）时兜底走旧查询并当场回填，
// 下一轮请求即入快路径；兜底查询仍慢，因此同样经过指标读并发闸。
func (s *Service) Names(ctx context.Context, operator *model.User, projectID uint64) ([]string, error) {
	if _, err := s.projects.Get(ctx, operator, projectID); err != nil {
		return nil, err
	}
	if s.ch != nil {
		agentIDs, err := s.projectAgentIDs(ctx, projectID, 0)
		if err != nil {
			return nil, err
		}
		release, err := acquireMetricRead(ctx)
		if err != nil {
			return nil, err
		}
		defer release()
		names, err := s.ch.Names(ctx, agentIDs)
		if err != nil {
			return nil, apperrors.Wrap(apperrors.CodeDBError, "list metric names failed", err)
		}
		return names, nil
	}
	catalog, catalogErr := s.metrics.NamesFromCatalog(ctx, projectID)
	if catalogErr == nil && len(catalog) > 0 {
		return catalog, nil
	}
	release, err := acquireMetricRead(ctx)
	if err != nil {
		return nil, err
	}
	names, err := s.metrics.Names(ctx, projectID)
	release()
	if err != nil {
		return nil, apperrors.Wrap(apperrors.CodeDBError, "list metric names failed", err)
	}
	// 兜底结果回填维度表（仅维度表可读时尝试），让后续请求走快路径；
	// 失败不影响本次返回——下一次上报/查询会再试。
	if catalogErr == nil && len(names) > 0 {
		if cerr := s.metrics.EnsureCatalog(ctx, projectID, names); cerr != nil {
			logx.Warn("metric catalog backfill from fallback failed",
				"project_id", projectID, "error", cerr)
		}
	}
	return names, nil
}

func (s *Service) Latest(ctx context.Context, operator *model.User, agentID uint64) ([]*model.MetricSample, error) {
	projectID, err := s.agents.ProjectIDByID(ctx, agentID)
	if err != nil {
		return nil, apperrors.NotFound("agent not found")
	}
	if _, err := s.projects.Get(ctx, operator, projectID); err != nil {
		return nil, err
	}
	release, err := acquireMetricRead(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	if s.ch != nil {
		return s.ch.Latest(ctx, agentID)
	}
	// 轻量分层：优先读最新值缓存表（点查）；表为空（存量部署首轮上报前）
	// 回退旧查询，下一批上报后即入快路径。
	rows, err := s.metrics.LatestFromTable(ctx, agentID)
	if err == nil && len(rows) > 0 {
		return rows, nil
	}
	return s.metrics.Latest(ctx, agentID)
}

// updateLatest 维护每节点×指标最新值缓存（关系库路径，Ingest 顺手写）。
func (s *Service) updateLatest(ctx context.Context, rows []*model.MetricSample) error {
	// 按缓存表唯一键去重。同一批可能包含多个节点，迟到的样本仍保留在原始表。
	type series struct {
		agent uint64
		name  string
	}
	seen := make(map[series]*model.MetricLatest, len(rows))
	latest := make([]*model.MetricLatest, 0, len(rows))
	now := time.Now().UTC()
	for _, row := range rows {
		key := series{row.AgentID, row.Metric}
		if prev := seen[key]; prev != nil {
			if row.TSUnix > prev.TS {
				prev.Value, prev.TS = row.Value, row.TSUnix
			}
			continue
		}
		item := &model.MetricLatest{
			AgentID: row.AgentID, Metric: row.Metric,
			Value: row.Value, TS: row.TSUnix, UpdatedAt: now,
		}
		seen[key] = item
		latest = append(latest, item)
	}
	// 指标和插件并发上报时，按一致顺序获取唯一索引上的行锁。
	sort.Slice(latest, func(i, j int) bool {
		if latest[i].AgentID != latest[j].AgentID {
			return latest[i].AgentID < latest[j].AgentID
		}
		return latest[i].Metric < latest[j].Metric
	})
	return s.metrics.LatestUpsert(ctx, latest)
}

// projectAgentIDs 返回项目内节点 ID；agentID>0 时直接返回该节点（归属已由
// authorizeQuery 校验）。只取 id 列，避免为构造 IN 列表加载整行大字段。
func (s *Service) projectAgentIDs(ctx context.Context, projectID, agentID uint64) ([]uint64, error) {
	if agentID > 0 {
		return []uint64{agentID}, nil
	}
	ids, err := s.agents.AgentIDsByProject(ctx, projectID)
	if err != nil {
		return nil, apperrors.Wrap(apperrors.CodeDBError, "list project agents failed", err)
	}
	return ids, nil
}

// PurgeBefore 清理历史采样点（运维手工/测试可调用；ClickHouse 启用时
// 发异步 mutation）。周期清理不走此路径：CH 表由表级 TTL 增量清理，
// 关系库由 RunRetention 每小时 DELETE。
func (s *Service) PurgeBefore(ctx context.Context, cutoff time.Time) (int64, error) {
	if s.ch != nil {
		if err := s.ch.PurgeBefore(ctx, cutoff); err != nil {
			return 0, err
		}
		return 0, nil
	}
	return s.purgeRawBatched(ctx, cutoff, deleteSamplesBatch)
}

// 原始样本分批清理的节流参数。SQLite 单写者：一批 DELETE 持写锁期间其余写入
// 都在等（busy_timeout 5s）。快速盘上 5000 行一批只要几十毫秒；慢盘上（20 环境
// 实测 250 行一批要 0.7 秒）大存量首清时会长期占着写锁。按上一批的实际耗时在
// [min, max] 间调节批量；批间至少让出与上一批等长的时间（占空比不超过一半）；
// 撞锁退避重试，而不是放弃本轮。
const (
	purgeBatchMax        = 5000
	purgeBatchMin        = 250
	purgeBatchShrinkOver = 400 * time.Millisecond // 单批超过它：减半
	purgeBatchGrowUnder  = 100 * time.Millisecond // 单批低于它：加倍
	purgeBatchPause      = 20 * time.Millisecond  // 批间最少让出
	purgeBusyRetries     = 5                      // 单批连续撞锁的上限，超过即放弃本轮
)

// purgeBusyBackoff 撞锁后的首次退避，之后逐次加倍（测试可注入小值）。
var purgeBusyBackoff = 2 * time.Second

// deleteSamplesBatch 供 purgeRawBatched 调用的批量删除（测试可注入撞锁等故障）。
var deleteSamplesBatch = func(ctx context.Context, s *Service, cutoff time.Time, limit int) (int64, error) {
	return s.metrics.DeleteSamplesBatch(ctx, cutoff, limit)
}

// nextPurgeBatchSize 按上一批的耗时给出下一批的行数上限。
func nextPurgeBatchSize(prev int, elapsed time.Duration) int {
	switch {
	case elapsed > purgeBatchShrinkOver && prev > purgeBatchMin:
		return max(purgeBatchMin, prev/2)
	case elapsed < purgeBatchGrowUnder && prev < purgeBatchMax:
		return min(purgeBatchMax, prev*2)
	default:
		return prev
	}
}

// purgePause 批间让出时长：至少与上一批耗时等长，清理占用写锁的时间不超过一半，
// 慢盘上的在线写入（busy_timeout 5s）才等得到锁。20 环境实测只让 20ms 时，
// 同一小时触发的其它清理与 agent 上报等满超时（SQLITE_BUSY → 500）。
func purgePause(elapsed time.Duration) time.Duration {
	return max(purgeBatchPause, elapsed)
}

// isBusyLockErr 判断是否写锁竞争（可退避重试），与 repo/db 的建连重试同口径。
func isBusyLockErr(err error) bool {
	return db.IsSQLiteBusy(err)
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// purgeRawBatched 分批删除过期原始样本（防 SQLite 长锁/长事务）：
// 先按覆盖索引取主键再按主键删，直至删净；批量随单批耗时自适应，批间让出写锁。
// 撞锁时退避后重试同一批并减半批量，连续撞锁达到上限才放弃本轮（下个周期接着清）。
type sampleDeleter func(context.Context, *Service, time.Time, int) (int64, error)

func (s *Service) purgeRawBatched(ctx context.Context, cutoff time.Time, drop sampleDeleter) (int64, error) {
	total := int64(0)
	batch := purgeBatchSize
	// ceiling 本轮批量上限：某个批量被判定过慢后，本轮不再长回去。否则会在
	// 「慢→减半 / 快→翻倍」之间来回振荡（20 环境一轮清理刷了 46 条 shrunk 告警）。
	ceiling := purgeBatchMax
	busy := 0
	for {
		start := time.Now()
		removed, err := drop(ctx, s, cutoff, batch)
		elapsed := time.Since(start)
		if err != nil {
			if !isBusyLockErr(err) {
				return total, err
			}
			busy++
			if busy >= purgeBusyRetries {
				return total, err
			}
			// 锁被在线写入占着：它优先，退避后再来；批量减半缩短下一次持锁时间。
			batch = max(purgeBatchMin, batch/2)
			if err := sleepCtx(ctx, purgeBusyBackoff<<uint(busy-1)); err != nil {
				return total, err
			}
			continue
		}
		busy = 0
		total += removed
		if removed < int64(batch) {
			return total, nil
		}
		if next := nextPurgeBatchSize(batch, elapsed); next != batch {
			// 只在减小时记日志：它说明这块盘扛不住当前批量，是排查写入卡顿的线索。
			if next < batch {
				logx.Warn("metric retention purge batch shrunk", "rows", next, "prev_rows", batch,
					"last_ms", elapsed.Milliseconds())
				ceiling = next
			}
			batch = min(next, ceiling)
		}
		if err := sleepCtx(ctx, purgePause(elapsed)); err != nil {
			return total, err
		}
	}
}

var (
	// retentionStagger 首次清理相对进程启动的错峰：bootstrap 同一秒拉起的几套小时级
	// 清理（插件数据、终端、bpf 遥测、制品、审计）都会在启动满一小时的那一秒触发，
	// SQLite 单写者下互相撞锁（20 环境实测同一秒内两套清理 SQLITE_BUSY）。
	// 本循环的存量最大、持锁最久，错开它们。
	retentionStagger = 5 * time.Minute
	// retentionInterval 清理周期（测试可注入小值）。
	retentionInterval = time.Hour
)

// RunRetention 每小时清理超过保留窗口的采样点。此前 PurgeBefore 没有任何
// 生产调用方，metric_samples 随心跳写入无限增长，查询成本随之上升。
// retentionHours <= 0 时禁用。随 ctx 退出。
func (s *Service) RunRetention(ctx context.Context, retentionHours int, logger interface {
	Info(msg string, keysAndValues ...interface{})
	Warn(msg string, keysAndValues ...interface{})
}) {
	if retentionHours <= 0 {
		return
	}
	if s.ch != nil {
		// ClickHouse 表已在建表/启动时对齐 TTL（METRIC_RETENTION_HOURS），
		// 过期由后台 merge 增量完成；避免每小时 ALTER DELETE 造成整表 mutation。
		logger.Info("metric retention delegated to clickhouse table TTL", "hours", retentionHours)
		return
	}
	if err := sleepCtx(ctx, retentionStagger); err != nil {
		return
	}
	ticker := time.NewTicker(retentionInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			plan := s.retentionPlan(ctx, time.Now().UTC(), retentionHours)
			cutoff, heldBack := plan.cutoff, len(plan.waiting) > 0
			if heldBack {
				logger.Warn("metric retention purge held back by rollup cursor",
					"cutoff", cutoff.Format(time.RFC3339), "waiting_for_steps", plan.waiting)
			}
			started := time.Now()
			purged, err := s.purgeScheduled(ctx, plan)
			s.recordPurge(started, plan, purged, err)
			if err != nil {
				logger.Warn("metric retention purge failed", "error", err, "rows", purged)
				continue
			}
			if purged > 0 {
				logger.Info("metric retention purged samples", "rows", purged,
					"cutoff", cutoff.Format(time.RFC3339))
			}
		}
	}
}

type retentionPlan struct {
	cutoff          time.Time
	hard            time.Time
	fiveMinuteStart time.Time
	waiting         []int
}

// A recent 5m cursor says nothing about the hourly worker. Missing or
// unreadable progress on either layer permits only the full retention TTL.
func (s *Service) retentionPlan(ctx context.Context, now time.Time, hours int) retentionPlan {
	hard := now.Add(-time.Duration(hours) * time.Hour)
	plan := retentionPlan{cutoff: hard, hard: hard, fiveMinuteStart: now.Add(-time.Duration(rollup5mRetentionHours) * time.Hour)}
	raw := rawRetentionSeconds()
	target := now.Add(-time.Duration(raw) * time.Second)
	if raw <= 0 || !target.After(hard) {
		return plan
	}
	plan.cutoff = target
	for _, step := range rollupStepsArr {
		state, err := s.metrics.RollupStateGet(ctx, step)
		boundary := hard
		if err == nil && state != nil && state.LastBucket > 0 {
			boundary = time.Unix(state.LastBucket, 0).UTC()
		}
		if boundary.Before(target) {
			plan.waiting = append(plan.waiting, step)
			if boundary.Before(plan.cutoff) {
				plan.cutoff = boundary
			}
		}
	}
	return plan
}

// purgeScheduled verifies still-retained history before shortening the TTL.
// Do not advance either cursor or change the semantics of manual deletion.
// A failed repair leaves raw samples available for the next attempt.
func (s *Service) purgeScheduled(ctx context.Context, plan retentionPlan) (int64, error) {
	if !plan.cutoff.After(plan.hard) {
		return s.PurgeBefore(ctx, plan.cutoff)
	}
	through, err := s.metrics.LastSampleID(ctx)
	if err != nil || through == 0 {
		return 0, err
	}
	for _, step := range rollupStepsArr {
		from := plan.hard
		if step == 300 {
			from = plan.fiveMinuteStart
		}
		for from.Before(plan.cutoff) {
			first, err := s.metrics.FirstSampleSince(ctx, from)
			if err != nil {
				return 0, err
			}
			if first.IsZero() || !first.Before(plan.cutoff) {
				break
			}
			hour := first.UTC().Truncate(time.Hour)
			if err := s.metrics.RepairRollupHour(ctx, hour.Unix(), step); err != nil {
				return 0, err
			}
			from = hour.Add(time.Hour)
		}
	}
	return s.purgeRawBatched(ctx, plan.cutoff, func(ctx context.Context, s *Service, t time.Time, n int) (int64, error) {
		return s.metrics.DeleteSamplesThrough(ctx, t, n, through)
	})
}

func encodeTags(tags map[string]string) string {
	if len(tags) == 0 {
		return ""
	}
	parts := make([]string, 0, len(tags))
	for key, value := range tags {
		// The legacy wire format is comma-delimited. A tag may not inject
		// another field, e.g. a second resource identity.
		if strings.ContainsAny(key, ",=") || SupportedLabel(key) && !ValidTarget(value) {
			continue
		}
		parts = append(parts, key+"="+strings.ReplaceAll(value, ",", "%2C"))
	}
	sort.Strings(parts)
	return strings.Join(parts, ",")
}

// SeriesPoint 是按时间桶聚合后的指标点。
type SeriesPoint struct {
	Bucket int64   `json:"bucket"`
	Avg    float64 `json:"avg"`
	Min    float64 `json:"min"`
	Max    float64 `json:"max"`
	Sum    float64 `json:"sum"`
	Count  int     `json:"count"`
}

// SeriesCoverage 描述序列聚合结果的窗口覆盖情况（issue #69）。
//
// 旧实现静默截断（窗口内样本只取最新 1 万行、Go 内存分桶）导致「7 天」
// 图实际只画了最近 4.7 小时且无任何标记，用户/告警据此判断趋势会全错。
// 聚合下推 SQL 后窗口内样本全部参与聚合；仅当桶数超过 dao.MaxAggregateBuckets
// 才截断（保留最新桶），此时 truncated=true 且 from 为实际返回的最早桶——
// 前端据此即可画出「数据不完整」区间，禁止再出现静默截断。
type SeriesCoverage struct {
	// From 实际返回数据的最早时间桶（epoch 秒）；空结果为请求窗口起点。
	From int64 `json:"from"`
	// To 实际返回数据的最晚时间桶（epoch 秒）；空结果为请求窗口终点。
	To int64 `json:"to"`
	// Truncated 是否因桶数超上限只保留了最新一段（issue #69 判据）。
	Truncated bool `json:"truncated"`
	// SampledRows 参与聚合的原始样本行数（各桶 count 之和）。
	SampledRows int64 `json:"sampled_rows"`
}

// Aggregate 在服务端按时间桶降采样；agg 支持 avg/min/max/sum/count。
//
// issue #69 重构：分桶（GROUP BY floor(epoch/step)*step）下推到存储层——
// 关系库走 SQL 聚合、ClickHouse 走 CH 聚合，返回行数 = 有数据的桶数
// （≤ 窗口/step），窗口内全部样本参与，不再「取 1 万原始行进 Go 内存分桶」
// （旧行为既慢——CPU 打满饿死主键查询——又静默截断）。结果附带
// SeriesCoverage，截断语义显式化。
func (s *Service) Aggregate(ctx context.Context, operator *model.User, q Query,
	stepSec int, agg string,
) ([]SeriesPoint, SeriesCoverage, error) {
	if stepSec < 5 {
		stepSec = 60
	}
	agg = strings.ToLower(strings.TrimSpace(agg))
	if agg == "" {
		agg = "avg"
	}
	// 窗口缺省回退「最近 24 小时」：旧行为空窗口取最新 1 万条原始样本
	// （同样只覆盖近期），且窗口可计算才能核对覆盖范围。To 缺省为 now
	//（上报面已把明显未来时间钳到 now，右边界取 now 不丢有效数据）。
	if q.To.IsZero() {
		q.To = time.Now().UTC()
	}
	if q.From.IsZero() {
		q.From = q.To.Add(-24 * time.Hour)
	}
	coverage := SeriesCoverage{From: q.From.Unix(), To: q.To.Unix()}
	if err := s.authorizeQuery(ctx, operator, q); err != nil {
		return nil, coverage, err
	}
	release, err := acquireMetricRead(ctx)
	if err != nil {
		return nil, coverage, err
	}
	defer release()

	// 多取 1 桶用于判定截断：SQL 端 DESC LIMIT，被截掉的最旧桶不进结果集。
	limit := dao.MaxAggregateBuckets + 1
	var rows []dao.AggregateRow
	if s.ch != nil {
		agentIDs, aerr := s.projectAgentIDs(ctx, q.ProjectID, q.AgentID)
		if aerr != nil {
			return nil, coverage, aerr
		}
		rows, err = s.ch.Aggregate(ctx, agentIDs, strings.TrimSpace(q.Metric),
			q.From, q.To, stepSec, limit)
	} else if storedStep, ok := s.rollupLayerFor(int64(q.To.Sub(q.From).Seconds())); ok {
		// 轻量分层：窗口超过原始保留窗口时主体走 rollup 层（简易监控去
		// ClickHouse，见 rollup.go）；尾窗（原始保留窗口内）用原始层补齐最新
		// 数据——rollup 封口有巡检+宽限滞后，不拼接会让「最近几分钟」缺数。
		agentIDs, aerr := s.projectAgentIDs(ctx, q.ProjectID, q.AgentID)
		if aerr != nil {
			return nil, coverage, aerr
		}
		rows, err = s.metrics.AggregateRollup(ctx, agentIDs, strings.TrimSpace(q.Metric),
			q.From, q.To, storedStep, stepSec, limit)
		if err == nil {
			raw := rawRetentionSeconds()
			if raw > 0 {
				tailFrom := q.To.Add(-time.Duration(raw) * time.Second)
				if tailFrom.Before(q.From) {
					tailFrom = q.From
				}
				if tailFrom.Before(q.To) {
					tailRows, terr := s.metrics.Aggregate(ctx, q.ProjectID, q.AgentID,
						strings.TrimSpace(q.Metric), tailFrom, q.To, stepSec, limit)
					if terr == nil {
						rows = mergeRollupWithRawTail(rows, tailRows)
					}
				}
			}
		}
	} else {
		rows, err = s.metrics.Aggregate(ctx, q.ProjectID, q.AgentID, strings.TrimSpace(q.Metric),
			q.From, q.To, stepSec, limit)
	}
	if err != nil {
		return nil, coverage, apperrors.Wrap(apperrors.CodeDBError, "query metrics failed", err)
	}
	truncated := false
	if len(rows) > dao.MaxAggregateBuckets {
		// 保留最新桶（与 Query「截断保留最新」契约一致），并如实打标志。
		rows = rows[len(rows)-dao.MaxAggregateBuckets:]
		truncated = true
	}
	points := make([]SeriesPoint, 0, len(rows))
	var sampled int64
	for _, row := range rows {
		point := SeriesPoint{
			Bucket: row.Bucket, Avg: row.Avg, Min: row.Min, Max: row.Max,
			Sum: row.Sum, Count: int(row.Cnt),
		}
		switch agg {
		case "min":
			point.Avg = point.Min
		case "max":
			point.Avg = point.Max
		case "sum":
			point.Avg = row.Sum
		case "count":
			point.Avg = float64(row.Cnt)
		}
		sampled += row.Cnt
		points = append(points, point)
	}
	if len(points) > 0 {
		coverage.From = points[0].Bucket
		coverage.To = points[len(points)-1].Bucket
	}
	coverage.Truncated = truncated
	coverage.SampledRows = sampled
	return points, coverage, nil
}

// TagValues 返回某指标在时间窗口内出现过的 tag 值集合。
func (s *Service) TagValues(ctx context.Context, operator *model.User, q Query,
	tag string,
) ([]string, error) {
	tag = strings.TrimSpace(tag)
	if tag == "" {
		return nil, apperrors.BadRequest("tag is required")
	}
	q.Limit = 5000
	rows, err := s.Query(ctx, operator, q)
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	for _, row := range rows {
		for _, pair := range strings.Split(row.Tags, ",") {
			key, value, ok := strings.Cut(pair, "=")
			if ok && strings.TrimSpace(key) == tag && strings.TrimSpace(value) != "" {
				seen[strings.TrimSpace(value)] = true
			}
		}
	}
	out := make([]string, 0, len(seen))
	for value := range seen {
		out = append(out, value)
	}
	sort.Strings(out)
	return out, nil
}

// MetricDescriptions 返回指标元数据；metric 为空时返回全部。
func (s *Service) MetricDescriptions(ctx context.Context, metric string) ([]*model.MetricDescription, error) {
	rows, err := s.meta.List(ctx, metric)
	if err != nil {
		return nil, apperrors.Wrap(apperrors.CodeDBError, "list metric meta failed", err)
	}
	return rows, nil
}

// SaveMetricDescription 仅超级管理员可维护指标元数据。
func (s *Service) SaveMetricDescription(ctx context.Context, operator *model.User,
	row *model.MetricDescription,
) (*model.MetricDescription, error) {
	if operator == nil || !operator.IsSuperAdmin {
		return nil, apperrors.Forbidden("super admin required")
	}
	if strings.TrimSpace(row.MetricsName) == "" {
		return nil, apperrors.BadRequest("metrics_name is required")
	}
	if row.PluginName == "" {
		row.PluginName = "os_monitor"
	}
	row.UpdatedAt = time.Now().UTC()
	row.CreatedAt = time.Now().UTC()
	if err := s.meta.Save(ctx, row); err != nil {
		return nil, apperrors.Wrap(apperrors.CodeDBError, "save metric meta failed", err)
	}
	return row, nil
}

// MetricTagInfos 返回指标 tag 配置。
func (s *Service) MetricTagInfos(ctx context.Context, metric string) ([]*model.MetricTagInfo, error) {
	rows, err := s.meta.ListTags(ctx, metric)
	if err != nil {
		return nil, apperrors.Wrap(apperrors.CodeDBError, "list metric tag meta failed", err)
	}
	return rows, nil
}

// tagsFromJSON 兼容未来 JSON 编码；当前 encodeTags 使用 k=v,k=v。
func tagsFromJSON(raw string) map[string]string {
	out := map[string]string{}
	if strings.HasPrefix(strings.TrimSpace(raw), "{") {
		_ = json.Unmarshal([]byte(raw), &out)
	}
	return out
}
