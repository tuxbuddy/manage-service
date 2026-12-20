package dao

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// MaxAggregateBuckets 单次序列聚合返回的时间桶上限（issue #69）。
// 窗口/step 超过该值时保留最新桶并在响应里打 truncated 标志——绝不静默
// 丢数据（旧实现 1 万行静默截断把 7 天图画成 4.7 小时即此问题）。
// 20000 桶 ≈ 1.5MB JSON，常见组合完整返回（7d/60 = 10080、24h/30 = 2880）；
// 更细的步长（如 7d/30 = 20160 桶）截掉最早一段并如实打标志。
const MaxAggregateBuckets = 20000

// MetricRepository 指标采样点。
type MetricRepository struct {
	db *gorm.DB
}

func NewMetricRepository() *MetricRepository {
	return &MetricRepository{db: db.GetDB()}
}

func (r *MetricRepository) Insert(ctx context.Context, samples []*model.MetricSample) error {
	if len(samples) == 0 {
		return nil
	}
	return r.db.WithContext(ctx).CreateInBatches(samples, 500).Error
}

// Query 按项目/节点/指标/时间窗口查询原始采样点。
// limit 截断时保留窗口内最新的 limit 条（返回顺序仍为时间升序）：
// 监控页查询 3d/7d 这类宽窗口时，窗口内采样点数量远超上限，
// 若按时间升序截断只会取到最旧的一段，图表右侧（最近时段）会整段缺失。
func (r *MetricRepository) Query(ctx context.Context, projectID, agentID uint64, metric string,
	from, to time.Time, limit int,
) ([]*model.MetricSample, error) {
	query := r.db.WithContext(ctx).Table("metric_samples AS m").
		Select("m.*").
		Joins("JOIN agents AS a ON a.id = m.agent_id").
		Where("a.project_id = ?", projectID)
	if agentID > 0 {
		query = query.Where("m.agent_id = ?", agentID)
	}
	if metric != "" {
		query = query.Where("m.metric = ?", metric)
	}
	if !from.IsZero() {
		query = query.Where("m.ts >= ?", from)
	}
	if !to.IsZero() {
		query = query.Where("m.ts <= ?", to)
	}
	if limit <= 0 || limit > 10000 {
		limit = 2000
	}
	var rows []*model.MetricSample
	if err := query.Order("m.ts DESC").Limit(limit).Scan(&rows).Error; err != nil {
		return nil, err
	}
	// 反转回时间升序，保持对外的时间序契约。
	for i, j := 0, len(rows)-1; i < j; i, j = i+1, j-1 {
		rows[i], rows[j] = rows[j], rows[i]
	}
	return rows, nil
}

// QueryByAgents 按节点集合 / 指标 / 时间窗口查询原始采样点（告警评估引擎
// 内部面，issue #37）：与 Query 同序契约（时间升序，limit 截断保留最新）。
func (r *MetricRepository) QueryByAgents(ctx context.Context, agentIDs []uint64, metric string,
	from, to time.Time, limit int,
) ([]*model.MetricSample, error) {
	if len(agentIDs) == 0 {
		return []*model.MetricSample{}, nil
	}
	query := r.db.WithContext(ctx).Table("metric_samples").
		Where("agent_id IN ?", agentIDs)
	if metric != "" {
		query = query.Where("metric = ?", metric)
	}
	if !from.IsZero() {
		query = query.Where("ts >= ?", from)
	}
	if !to.IsZero() {
		query = query.Where("ts <= ?", to)
	}
	if limit <= 0 || limit > 10000 {
		limit = 2000
	}
	var rows []*model.MetricSample
	if err := query.Order("ts DESC").Limit(limit).Scan(&rows).Error; err != nil {
		return nil, err
	}
	for i, j := 0, len(rows)-1; i < j; i, j = i+1, j-1 {
		rows[i], rows[j] = rows[j], rows[i]
	}
	return rows, nil
}

// MetricAgentAggregate 单节点在窗口内对单指标的聚合结果（manage-service#94：
// 告警指标规则的判定下推——旧行数上限 10000 会静默缩短评估窗口、超限节点
// 整轮漏评；GROUP BY 后行数 = 节点数，与采样密度无关）。
type MetricAgentAggregate struct {
	AgentID  uint64  `gorm:"column:agent_id"`
	MaxValue float64 `gorm:"column:max_v"`
	MinValue float64 `gorm:"column:min_v"`
	Count    int64   `gorm:"column:cnt"`
	// FirstUnix / LastUnix 窗口内首末样本的 epoch 秒（growth 比较符取边界值用）。
	FirstUnix int64 `gorm:"column:first_tu"`
	LastUnix  int64 `gorm:"column:last_tu"`
}

// AggregateByAgentsMetric 按节点集合聚合窗口内单指标样本。
// 走覆盖索引 idx_metric_epoch_cover(agent_id, metric, ts_unix, value)——
// 过滤、分组与 MAX/MIN(value) 全在索引内完成，返回行数 = 有数据的节点数，
// 无原始行数上限。时间过滤用 ts_unix 整数（免 TEXT 时间逐行解析）。
func (r *MetricRepository) AggregateByAgentsMetric(ctx context.Context, agentIDs []uint64,
	metric string, from, to time.Time,
) ([]*MetricAgentAggregate, error) {
	if len(agentIDs) == 0 {
		return []*MetricAgentAggregate{}, nil
	}
	var rows []*MetricAgentAggregate
	err := r.db.WithContext(ctx).Table("metric_samples").
		Select("agent_id, MAX(value) AS max_v, MIN(value) AS min_v, COUNT(*) AS cnt, "+
			"MIN(ts_unix) AS first_tu, MAX(ts_unix) AS last_tu").
		Where("agent_id IN ?", agentIDs).
		Where("metric = ?", metric).
		Where("ts_unix >= ? AND ts_unix <= ?", from.Unix(), to.Unix()).
		Group("agent_id").
		Scan(&rows).Error
	return rows, err
}

// MetricBoundaryValues 取窗口内各节点首/末样本的值（growth 比较符专用：
// 末样本 − 首样本）。JOIN 子查询锁定每个节点的 MIN/MAX ts_unix，再回表取
// 这两个时刻的 value——每节点至多 2 行，与采样密度无关。返回
// map[agentID]{首样本值, 末样本值}；首末 ts 相同（单样本）时两者相等。
func (r *MetricRepository) MetricBoundaryValues(ctx context.Context, agentIDs []uint64,
	metric string, from, to time.Time,
) (map[uint64][2]float64, error) {
	if len(agentIDs) == 0 {
		return map[uint64][2]float64{}, nil
	}
	var rows []struct {
		AgentID uint64  `gorm:"column:agent_id"`
		TSUnix  int64   `gorm:"column:ts_unix"`
		Value   float64 `gorm:"column:value"`
	}
	err := r.db.WithContext(ctx).Raw(
		"SELECT s.agent_id AS agent_id, s.ts_unix AS ts_unix, s.value AS value "+
			"FROM metric_samples s "+
			"JOIN (SELECT agent_id, MIN(ts_unix) AS f, MAX(ts_unix) AS l "+
			"  FROM metric_samples WHERE agent_id IN ? AND metric = ? AND ts_unix >= ? AND ts_unix <= ? "+
			"  GROUP BY agent_id) b "+
			"  ON s.agent_id = b.agent_id AND (s.ts_unix = b.f OR s.ts_unix = b.l) "+
			"WHERE s.metric = ? AND s.ts_unix >= ? AND s.ts_unix <= ?",
		agentIDs, metric, from.Unix(), to.Unix(), metric, from.Unix(), to.Unix(),
	).Scan(&rows).Error
	if err != nil {
		return nil, err
	}
	type candidate struct {
		firstTS, lastTS int64
		first, last     float64
	}
	cands := make(map[uint64]*candidate, len(rows))
	for _, row := range rows {
		c, ok := cands[row.AgentID]
		if !ok {
			cands[row.AgentID] = &candidate{firstTS: row.TSUnix, lastTS: row.TSUnix,
				first: row.Value, last: row.Value}
			continue
		}
		if row.TSUnix < c.firstTS {
			c.firstTS, c.first = row.TSUnix, row.Value
		}
		if row.TSUnix > c.lastTS {
			c.lastTS, c.last = row.TSUnix, row.Value
		}
	}
	out := make(map[uint64][2]float64, len(cands))
	for id, c := range cands {
		out[id] = [2]float64{c.first, c.last}
	}
	return out, nil
}

// Names 返回项目内出现过的指标名。
//
// 已知慢路径（issue #68）：JOIN agents 全表扫 metric_samples 取 DISTINCT，
// 294 万行 3.7s。仅作为 metric_catalog 维度表为空时的兜底（见
// MetricRepository.NamesFromCatalog），正常请求不再走本方法。
func (r *MetricRepository) Names(ctx context.Context, projectID uint64) ([]string, error) {
	var names []string
	err := r.db.WithContext(ctx).Table("metric_samples AS m").
		Select("DISTINCT m.metric").
		Joins("JOIN agents AS a ON a.id = m.agent_id").
		Where("a.project_id = ?", projectID).
		Order("m.metric ASC").Pluck("m.metric", &names).Error
	return names, err
}

// NamesFromCatalog 从指标名维度表读取项目指标名（issue #68 快路径）。
// 唯一索引 uk_metric_catalog_project_metric(project_id, metric) 前缀点查：
// SEARCH metric_catalog USING INDEX（project_id=?），行数 = 项目指标基数，
// 且索引已按 metric 有序——免 DISTINCT、免临时 B-Tree 排序、零采样表扫描。
func (r *MetricRepository) NamesFromCatalog(ctx context.Context, projectID uint64) ([]string, error) {
	var names []string
	err := r.db.WithContext(ctx).Model(&model.MetricCatalog{}).
		Where("project_id = ?", projectID).
		Order("metric ASC").Pluck("metric", &names).Error
	return names, err
}

// EnsureCatalog 幂等登记 (project_id, metric) 维度行（Ingest 上报面调用）。
// 先查后插：稳态心跳批次里指标名都已登记，一次唯一索引读即短路、零写
// 放大；新指标首次出现才落写（ON CONFLICT 忽略，多副本并发上报安全）。
func (r *MetricRepository) EnsureCatalog(ctx context.Context, projectID uint64, metrics []string) error {
	if projectID == 0 || len(metrics) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(metrics))
	uniq := make([]string, 0, len(metrics))
	for _, metric := range metrics {
		metric = strings.TrimSpace(metric)
		if metric == "" {
			continue
		}
		if _, ok := seen[metric]; ok {
			continue
		}
		seen[metric] = struct{}{}
		uniq = append(uniq, metric)
	}
	if len(uniq) == 0 {
		return nil
	}
	var existing []string
	if err := r.db.WithContext(ctx).Model(&model.MetricCatalog{}).
		Where("project_id = ? AND metric IN ?", projectID, uniq).
		Pluck("metric", &existing).Error; err != nil {
		return err
	}
	registered := make(map[string]struct{}, len(existing))
	for _, metric := range existing {
		registered[metric] = struct{}{}
	}
	rows := make([]*model.MetricCatalog, 0, len(uniq))
	for _, metric := range uniq {
		if _, ok := registered[metric]; ok {
			continue
		}
		rows = append(rows, &model.MetricCatalog{ProjectID: projectID, Metric: metric})
	}
	if len(rows) == 0 {
		return nil
	}
	return r.db.WithContext(ctx).
		Clauses(clause.OnConflict{DoNothing: true}).
		Create(rows).Error
}

// Latest 返回某节点每个指标的最新值。
func (r *MetricRepository) Latest(ctx context.Context, agentID uint64) ([]*model.MetricSample, error) {
	var rows []*model.MetricSample
	err := r.db.WithContext(ctx).Raw(`
		SELECT m.* FROM metric_samples m
		JOIN (SELECT metric, MAX(ts) AS ts FROM metric_samples WHERE agent_id = ? GROUP BY metric) latest
		ON m.metric = latest.metric AND m.ts = latest.ts
		WHERE m.agent_id = ?`, agentID, agentID).Scan(&rows).Error
	return rows, err
}

// DeleteBefore 清理过期采样点。
func (r *MetricRepository) DeleteBefore(ctx context.Context, cutoff time.Time) (int64, error) {
	result := r.db.WithContext(ctx).Where("ts < ?", cutoff).Delete(&model.MetricSample{})
	return result.RowsAffected, result.Error
}

// MaxID 返回采样点表的最大自增 id（无行时为 0）；OTel 导出游标初始化用
// （issue #39：导出面只增量拉取启动后的新行，不回填历史）。
func (r *MetricRepository) MaxID(ctx context.Context) (uint64, error) {
	var id *uint64
	if err := r.db.WithContext(ctx).Model(&model.MetricSample{}).
		Select("MAX(id)").Scan(&id).Error; err != nil {
		return 0, err
	}
	if id == nil {
		return 0, nil
	}
	return *id, nil
}

// ListAfterID 按自增 id 游标升序取新采样点（OTel 导出面增量拉取，
// issue #39：导出面只增量拉取启动后的新行，不回填历史）。
func (r *MetricRepository) ListAfterID(ctx context.Context, afterID uint64, limit int) ([]*model.MetricSample, error) {
	if limit <= 0 || limit > 10000 {
		limit = 1000
	}
	var rows []*model.MetricSample
	err := r.db.WithContext(ctx).Where("id > ?", afterID).
		Order("id ASC").Limit(limit).Find(&rows).Error
	return rows, err
}

// AggregateRow 是 SQL 侧时间桶聚合的一行（issue #69 聚合下推）。
// 一行 = 一个时间桶，字段与旧 Go 内存分桶的 SeriesPoint 一一对应。
type AggregateRow struct {
	Bucket int64   `gorm:"column:bucket"`
	Avg    float64 `gorm:"column:avg_v"`
	Min    float64 `gorm:"column:min_v"`
	Max    float64 `gorm:"column:max_v"`
	Sum    float64 `gorm:"column:sum_v"`
	Cnt    int64   `gorm:"column:cnt"`
}

// bucketExpr 返回「ts_unix → floor(epoch/step)*step 分桶」的方言表达式；
// 表达式内两个 ? 依次绑定 step（除数、乘数）。
//
// 三种方言统一对 ts_unix（INTEGER epoch 秒）做整型算术，不再逐行解析
// TEXT/DATETIME 时间（strftime / UNIX_TIMESTAMP / EXTRACT EPOCH 每行一次是
// 宽窗口聚合的主要 CPU 成本）。ts_unix 由写入钩子/迁移回填维护，与 Go 侧
// time.Unix() 口径逐秒一致；epoch 为正，整型除法等价 floor。
//   - mysql：CAST AS SIGNED 钉死 BIGINT，免 DECIMAL 小数串解析。
//   - postgres：先转 numeric 再 floor 后转回 bigint，避开整数除法截断差异。
func (r *MetricRepository) bucketExpr() string {
	name := ""
	if r.db != nil && r.db.Dialector != nil {
		name = r.db.Name() // QF1008: Dialector 为嵌入字段,直接方法集
	}
	switch name {
	case "mysql":
		return "CAST(FLOOR(m.ts_unix / ?) AS SIGNED) * ?"
	case "postgres":
		return "CAST(FLOOR(m.ts_unix::numeric / ?) AS bigint) * ?"
	default:
		return "m.ts_unix / ? * ?"
	}
}

// Aggregate 按时间桶在 SQL 侧聚合（issue #69：聚合下推）。
//
// 与旧实现的本质差异：旧路径把窗口内原始样本（ORDER BY ts DESC LIMIT 10000）
// 全量搬进 Go 再分桶——宽窗口既慢（7d 16.4 万行 only 6% 进了结果）又静默
// 截断；本方法只做 GROUP BY，返回行数 = 有数据的桶数（≤ 窗口/step），
// 窗口内全部样本参与聚合，无行数上限截断。
//
// 顺序契约：bucket 降序 + LIMIT limit（调用方反转回升序；limit 截断时保留
// 最新桶，与 Query 的「截断保留最新」一致，由 service 层加截断标志）。
func (r *MetricRepository) Aggregate(ctx context.Context, projectID, agentID uint64, metric string,
	from, to time.Time, stepSec, limit int,
) ([]AggregateRow, error) {
	if stepSec <= 0 {
		return nil, fmt.Errorf("metric aggregate: step must be > 0")
	}
	if limit <= 0 {
		limit = MaxAggregateBuckets + 1
	}
	query := r.db.WithContext(ctx).Table("metric_samples AS m").
		Select(r.bucketExpr()+" AS bucket, AVG(m.value) AS avg_v, MIN(m.value) AS min_v, "+
			"MAX(m.value) AS max_v, SUM(m.value) AS sum_v, COUNT(*) AS cnt",
			stepSec, stepSec).
		Joins("JOIN agents AS a ON a.id = m.agent_id").
		Where("a.project_id = ?", projectID)
	if agentID > 0 {
		query = query.Where("m.agent_id = ?", agentID)
	}
	if metric != "" {
		query = query.Where("m.metric = ?", metric)
	}
	// ts_unix 整数范围过滤：与 GROUP BY 的分桶算术同列，走覆盖索引
	// idx_metric_epoch_cover(agent_id, metric, ts_unix, value) 且免逐行解析。
	if !from.IsZero() {
		query = query.Where("m.ts_unix >= ?", from.Unix())
	}
	if !to.IsZero() {
		query = query.Where("m.ts_unix <= ?", to.Unix())
	}
	var rows []AggregateRow
	if err := query.Group("bucket").Order("bucket DESC").Limit(limit).
		Scan(&rows).Error; err != nil {
		return nil, err
	}
	// 反转回时间升序，保持对外的时间序契约。
	for i, j := 0, len(rows)-1; i < j; i, j = i+1, j-1 {
		rows[i], rows[j] = rows[j], rows[i]
	}
	return rows, nil
}

// ---- 轻量分层（简易监控去 ClickHouse）：rollup / latest / 分批清理 ----

// AggregateRawBucketRange 对原始样本按 [start, end) epoch 秒窗口内的 step 桶
// 做 (bucket, agent_id, metric) 粒度聚合——rollup worker 的批量来源：
// 一轮追赶的整段桶从「每桶一条查询」收敛为整段一条 GROUP BY。
func (r *MetricRepository) AggregateRawBucketRange(ctx context.Context, start, end, step int64,
) ([]*model.MetricRollup, error) {
	if step <= 0 {
		return nil, fmt.Errorf("metric rollup range aggregate: step must be > 0")
	}
	var rows []*model.MetricRollup
	err := r.db.WithContext(ctx).Table("metric_samples").
		Select("(ts_unix / ? * ?) AS bucket, agent_id, metric, "+
			"AVG(value) AS avg, MIN(value) AS min, MAX(value) AS max, "+
			"SUM(value) AS sum, COUNT(*) AS cnt", step, step).
		Where("ts_unix >= ? AND ts_unix < ?", start, end).
		Group("bucket, agent_id, metric").Scan(&rows).Error
	return rows, err
}

// UpsertRollups 幂等合并 rollup 行（同桶跨轮可能重复处理）：
// 先一条范围 SELECT 取回受影响桶的现有行，在 Go 侧合并（sum/cnt 累加、
// min/max 收敛、avg 重算），再逐行按唯一键 ON CONFLICT 覆盖写
// （plain 赋值由 gorm 按方言翻译，不经 excluded./VALUES() 语法差异）。
// 相比旧实现（每行 First + FirstOrCreate = 3 条语句），语句数收敛为
// 「1 + 每行 1 条」。
func (r *MetricRepository) UpsertRollups(ctx context.Context, rows []*model.MetricRollup) error {
	if len(rows) == 0 {
		return nil
	}
	step := rows[0].StepSec
	minBucket, maxBucket := rows[0].Bucket, rows[0].Bucket
	for _, row := range rows {
		if row.StepSec != step {
			return fmt.Errorf("upsert rollups: mixed step_sec in one batch")
		}
		if row.Bucket < minBucket {
			minBucket = row.Bucket
		}
		if row.Bucket > maxBucket {
			maxBucket = row.Bucket
		}
	}
	var olds []*model.MetricRollup
	if err := r.db.WithContext(ctx).
		Where("step_sec = ? AND bucket BETWEEN ? AND ?", step, minBucket, maxBucket).
		Find(&olds).Error; err != nil {
		return err
	}
	type rollupKey struct {
		agentID uint64
		metric  string
		bucket  int64
	}
	oldByKey := make(map[rollupKey]*model.MetricRollup, len(olds))
	for _, old := range olds {
		oldByKey[rollupKey{old.AgentID, old.Metric, old.Bucket}] = old
	}
	now := time.Now().UTC()
	conflictColumns := []clause.Column{
		{Name: "agent_id"}, {Name: "metric"}, {Name: "step_sec"}, {Name: "bucket"},
	}
	return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		for _, row := range rows {
			if old, ok := oldByKey[rollupKey{row.AgentID, row.Metric, row.Bucket}]; ok {
				row.Sum += old.Sum
				row.Cnt += old.Cnt
				if old.Min < row.Min {
					row.Min = old.Min
				}
				if old.Max > row.Max {
					row.Max = old.Max
				}
				if row.Cnt > 0 {
					row.Avg = row.Sum / float64(row.Cnt)
				}
			}
			row.UpdatedAt = now
			// plain 赋值（字面量）由 gorm 按方言翻译 upsert，避开
			// excluded./VALUES() 的语法差异；每行赋值不同故逐行 Create。
			if err := tx.Clauses(clause.OnConflict{
				Columns: conflictColumns,
				DoUpdates: clause.Assignments(map[string]any{
					"avg": row.Avg, "min": row.Min, "max": row.Max, "sum": row.Sum,
					"cnt": row.Cnt, "updated_at": row.UpdatedAt,
				}),
			}).Create(row).Error; err != nil {
				return err
			}
		}
		return nil
	})
}

// RollupStateGet 读游标（无行返回 nil，不视为错误）。
func (r *MetricRepository) RollupStateGet(ctx context.Context, stepSec int) (*model.MetricRollupState, error) {
	var row model.MetricRollupState
	err := r.db.WithContext(ctx).Where("step_sec = ?", stepSec).First(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &row, nil
}

// RollupStateSet 写游标（upsert；SQLite/MySQL/PG 各自支持本方言的 upsert 语法，
// 这里为保持方言中立用「删后插」的幂等写）。
func (r *MetricRepository) RollupStateSet(ctx context.Context, stepSec int, lastBucket int64) error {
	return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Where("step_sec = ?", stepSec).Delete(&model.MetricRollupState{}).Error; err != nil {
			return err
		}
		return tx.Create(&model.MetricRollupState{StepSec: stepSec, LastBucket: lastBucket,
			UpdatedAt: time.Now().UTC()}).Error
	})
}

// AggregateRollup 从 rollup 表读聚合序列：storedStep 为存储粒度（300/3600），
// 目标分桶在 SQL 侧按 targetStep 重分桶（avg 按样本数加权 = sum/cnt）。
func (r *MetricRepository) AggregateRollup(ctx context.Context, agentIDs []uint64, metric string,
	from, to time.Time, storedStep, targetStep, limit int,
) ([]AggregateRow, error) {
	if len(agentIDs) == 0 {
		return nil, nil
	}
	if storedStep <= 0 || targetStep <= 0 {
		return nil, fmt.Errorf("metric rollup aggregate: step must be > 0")
	}
	if limit <= 0 {
		limit = MaxAggregateBuckets + 1
	}
	// 目标桶起始 = bucket - bucket % targetStep（300/3600 均为 60 倍数，恒整对齐）。
	outer := fmt.Sprintf("(r.bucket - (r.bucket %% %d))", targetStep)
	query := r.db.WithContext(ctx).Table("metric_rollups AS r").
		Select(outer+" AS bucket, CASE WHEN SUM(r.cnt) > 0 THEN SUM(r.sum)/SUM(r.cnt) ELSE 0 END AS avg_v, "+
			"MIN(r.min) AS min_v, MAX(r.max) AS max_v, SUM(r.sum) AS sum_v, SUM(r.cnt) AS cnt").
		Where("r.step_sec = ?", storedStep).
		Where("r.bucket >= ? AND r.bucket <= ?", from.Unix()-int64(storedStep)+1, to.Unix()).
		Where("r.agent_id IN ?", agentIDs)
	if metric != "" {
		query = query.Where("r.metric = ?", metric)
	}
	var rows []AggregateRow
	if err := query.Group("bucket").Order("bucket DESC").Limit(limit).
		Scan(&rows).Error; err != nil {
		return nil, err
	}
	for i, j := 0, len(rows)-1; i < j; i, j = i+1, j-1 {
		rows[i], rows[j] = rows[j], rows[i]
	}
	return rows, nil
}

// RollupPurgeBefore 清理过期 rollup 行（按 step 粒度）。
func (r *MetricRepository) RollupPurgeBefore(ctx context.Context, stepSec int, cutoff time.Time,
) (int64, error) {
	res := r.db.WithContext(ctx).
		Where("step_sec = ? AND bucket < ?", stepSec, cutoff.Unix()).
		Delete(&model.MetricRollup{})
	return res.RowsAffected, res.Error
}

// LatestUpsert 批量覆盖写最新值缓存（Ingest 顺手维护）：
// 单条批量 upsert（唯一键冲突按全列覆盖），2N 条语句收敛为 1 条。
func (r *MetricRepository) LatestUpsert(ctx context.Context, rows []*model.MetricLatest) error {
	if len(rows) == 0 {
		return nil
	}
	return r.db.WithContext(ctx).Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "agent_id"}, {Name: "metric"}},
		DoUpdates: clause.AssignmentColumns([]string{"value", "ts", "updated_at"}),
	}).CreateInBatches(rows, 100).Error
}

// LatestFromTable 读最新值缓存表；返回 model.MetricSample 形态以对齐查询面契约。
func (r *MetricRepository) LatestFromTable(ctx context.Context, agentID uint64,
) ([]*model.MetricSample, error) {
	var rows []*model.MetricLatest
	if err := r.db.WithContext(ctx).Where("agent_id = ?", agentID).
		Order("metric ASC").Find(&rows).Error; err != nil {
		return nil, err
	}
	out := make([]*model.MetricSample, 0, len(rows))
	for _, row := range rows {
		out = append(out, &model.MetricSample{
			AgentID: row.AgentID, Metric: row.Metric, Value: row.Value, TS: time.Unix(row.TS, 0).UTC(),
		})
	}
	return out, nil
}

// DeleteSamplesBatch 分批删除过期采样点：先按覆盖索引取主键，再按主键删
// （SQLite/PG 无 DELETE ... LIMIT；分批避免长事务锁表）。
func (r *MetricRepository) DeleteSamplesBatch(ctx context.Context, cutoff time.Time, limit int,
) (int64, error) {
	if limit <= 0 || limit > 10000 {
		limit = 5000
	}
	var ids []uint64
	if err := r.db.WithContext(ctx).Model(&model.MetricSample{}).
		Where("ts < ?", cutoff).Limit(limit).Pluck("id", &ids).Error; err != nil {
		return 0, err
	}
	if len(ids) == 0 {
		return 0, nil
	}
	res := r.db.WithContext(ctx).Where("id IN ?", ids).Delete(&model.MetricSample{})
	return res.RowsAffected, res.Error
}
