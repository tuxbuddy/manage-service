package metric

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/oekit/concurrency/breaker"
	"github.com/oekit/logx"

	"github.com/tuxbuddy/manage-service/internal/conf"
	"github.com/tuxbuddy/manage-service/internal/pkg/upstream"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

var chIdentifier = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

type clickhouseStore struct {
	baseURL  string
	database string
	table    string
	user     string
	password string
	client   *http.Client
}

func newClickHouseStore(cfg conf.ClickHouseConfig) (*clickhouseStore, error) {
	if cfg.URL == "" {
		return nil, nil
	}
	if !chIdentifier.MatchString(cfg.Database) || !chIdentifier.MatchString(cfg.Table) {
		return nil, fmt.Errorf("invalid ClickHouse database/table name")
	}
	store := &clickhouseStore{
		baseURL: cfg.URL, database: cfg.Database, table: cfg.Table,
		user: cfg.User, password: cfg.Password,
		client: newClickHouseHTTPClient(),
	}
	if err := store.ensureTable(context.Background()); err != nil {
		return nil, err
	}
	return store, nil
}

func metricRetentionHours() int {
	hours := 720
	if conf.GlobalConfig != nil && conf.GlobalConfig.Metric.RetentionHours >= 0 {
		hours = conf.GlobalConfig.Metric.RetentionHours
	}
	return hours
}

func (c *clickhouseStore) ensureTable(ctx context.Context) error {
	if err := c.ensureDatabase(ctx); err != nil {
		return err
	}
	ttl := ""
	if hours := metricRetentionHours(); hours > 0 {
		ttl = fmt.Sprintf(" TTL toDateTime(ts) + INTERVAL %d HOUR", hours)
	}
	sql := fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %s.%s (
		agent_id UInt64,
		metric String,
		value Float64,
		tags String,
		ts DateTime64(3)
	) ENGINE = MergeTree ORDER BY (agent_id, metric, ts)%s`, c.database, c.table, ttl)
	if _, err := c.exec(ctx, sql); err != nil {
		return err
	}
	// 配置保留期变化时同步到存量表（CREATE IF NOT EXISTS 不会更新 TTL）。
	if hours := metricRetentionHours(); hours > 0 {
		alter := fmt.Sprintf("ALTER TABLE %s.%s MODIFY TTL toDateTime(ts) + INTERVAL %d HOUR", c.database, c.table, hours)
		if _, err := c.exec(ctx, alter); err != nil {
			logx.Warn("modify clickhouse metric TTL failed", "error", err)
		}
	} else {
		_, _ = c.exec(ctx, fmt.Sprintf("ALTER TABLE %s.%s REMOVE TTL", c.database, c.table))
	}
	return nil
}

func (c *clickhouseStore) Insert(ctx context.Context, samples []*model.MetricSample) error {
	if len(samples) == 0 {
		return nil
	}
	var buf bytes.Buffer
	for _, sample := range samples {
		row := map[string]any{
			"agent_id": sample.AgentID,
			"metric":   sample.Metric,
			"value":    sample.Value,
			"tags":     sample.Tags,
			"ts":       sample.TS.Format("2006-01-02 15:04:05.000"),
		}
		raw, err := json.Marshal(row)
		if err != nil {
			return err
		}
		buf.Write(raw)
		buf.WriteByte('\n')
	}
	sql := fmt.Sprintf("INSERT INTO %s.%s (agent_id, metric, value, tags, ts) FORMAT JSONEachRow", c.database, c.table)
	_, err := c.execBody(ctx, sql, buf.Bytes())
	return err
}

func (c *clickhouseStore) Query(ctx context.Context, agentIDs []uint64, metric string,
	from, to time.Time, limit int,
) ([]*model.MetricSample, error) {
	if len(agentIDs) == 0 {
		return []*model.MetricSample{}, nil
	}
	if limit <= 0 || limit > 10000 {
		limit = 2000
	}
	where := []string{fmt.Sprintf("agent_id IN (%s)", joinUint64(agentIDs))}
	if metric != "" {
		where = append(where, "metric = "+chQuote(metric))
	}
	if !from.IsZero() {
		where = append(where, "ts >= "+chTime(from))
	}
	if !to.IsZero() {
		where = append(where, "ts <= "+chTime(to))
	}
	// limit 截断时保留窗口内最新的 limit 条（返回顺序仍为时间升序），与关系库实现保持一致。
	sql := fmt.Sprintf("SELECT agent_id, metric, value, tags, ts FROM %s.%s WHERE %s ORDER BY ts DESC LIMIT %d FORMAT JSON",
		c.database, c.table, strings.Join(where, " AND "), limit)
	raw, err := c.exec(ctx, sql)
	if err != nil {
		return nil, err
	}
	rows, err := decodeCHSamples(raw)
	if err != nil {
		return nil, err
	}
	for i, j := 0, len(rows)-1; i < j; i, j = i+1, j-1 {
		rows[i], rows[j] = rows[j], rows[i]
	}
	return rows, nil
}

// AgentAggregates 按节点集合聚合窗口内单指标（告警评估下推 #94 的 ClickHouse 路径）：
// 与关系库 AggregateByAgentsMetric 同口径，返回每个有数据节点的 max/min/count 与首末秒级时间戳。
func (c *clickhouseStore) AgentAggregates(ctx context.Context, agentIDs []uint64, metric string,
	from, to time.Time,
) ([]dao.MetricAgentAggregate, error) {
	if len(agentIDs) == 0 {
		return []dao.MetricAgentAggregate{}, nil
	}
	where := []string{fmt.Sprintf("agent_id IN (%s)", joinUint64(agentIDs))}
	where = append(where, "metric = "+chQuote(metric))
	if !from.IsZero() {
		where = append(where, "ts >= "+chTime(from))
	}
	if !to.IsZero() {
		where = append(where, "ts <= "+chTime(to))
	}
	sql := fmt.Sprintf("SELECT agent_id, max(value) AS max_v, min(value) AS min_v, count() AS cnt, "+
		"min(toUnixTimestamp64Second(ts)) AS first_tu, max(toUnixTimestamp64Second(ts)) AS last_tu "+
		"FROM %s.%s WHERE %s GROUP BY agent_id FORMAT JSON",
		c.database, c.table, strings.Join(where, " AND "))
	raw, err := c.exec(ctx, sql)
	if err != nil {
		return nil, err
	}
	var payload struct {
		Data []struct {
			AgentID any `json:"agent_id"`
			MaxV    any `json:"max_v"`
			MinV    any `json:"min_v"`
			Cnt     any `json:"cnt"`
			FirstTU any `json:"first_tu"`
			LastTU  any `json:"last_tu"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return nil, err
	}
	out := make([]dao.MetricAgentAggregate, 0, len(payload.Data))
	for _, item := range payload.Data {
		out = append(out, dao.MetricAgentAggregate{
			AgentID:   chUint64(item.AgentID),
			MaxValue:  chFloat64(item.MaxV),
			MinValue:  chFloat64(item.MinV),
			Count:     int64(chUint64(item.Cnt)),
			FirstUnix: int64(chUint64(item.FirstTU)),
			LastUnix:  int64(chUint64(item.LastTU)),
		})
	}
	return out, nil
}

// AgentBoundaries 返回窗口内各节点首/末样本值（growth 比较符专用，argMin/argMax 同口径）。
func (c *clickhouseStore) AgentBoundaries(ctx context.Context, agentIDs []uint64, metric string,
	from, to time.Time,
) (map[uint64][2]float64, error) {
	out := map[uint64][2]float64{}
	if len(agentIDs) == 0 {
		return out, nil
	}
	where := []string{fmt.Sprintf("agent_id IN (%s)", joinUint64(agentIDs))}
	where = append(where, "metric = "+chQuote(metric))
	if !from.IsZero() {
		where = append(where, "ts >= "+chTime(from))
	}
	if !to.IsZero() {
		where = append(where, "ts <= "+chTime(to))
	}
	sql := fmt.Sprintf("SELECT agent_id, argMin(value, ts) AS first_v, argMax(value, ts) AS last_v "+
		"FROM %s.%s WHERE %s GROUP BY agent_id FORMAT JSON",
		c.database, c.table, strings.Join(where, " AND "))
	raw, err := c.exec(ctx, sql)
	if err != nil {
		return nil, err
	}
	var payload struct {
		Data []struct {
			AgentID any `json:"agent_id"`
			FirstV  any `json:"first_v"`
			LastV   any `json:"last_v"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return nil, err
	}
	for _, item := range payload.Data {
		out[chUint64(item.AgentID)] = [2]float64{chFloat64(item.FirstV), chFloat64(item.LastV)}
	}
	return out, nil
}

// chUint64/chFloat64 兼容 ClickHouse FORMAT JSON 对 64 位整数输出带引号字符串的行为。
func chUint64(v any) uint64 {
	switch t := v.(type) {
	case float64:
		return uint64(t)
	case string:
		n, _ := strconv.ParseUint(t, 10, 64)
		return n
	}
	return 0
}

func chFloat64(v any) float64 {
	switch t := v.(type) {
	case float64:
		return t
	case string:
		f, _ := strconv.ParseFloat(t, 64)
		return f
	}
	return 0
}

// Aggregate 在 ClickHouse 侧按时间桶聚合（issue #69：与关系库路径同为
// 聚合下推，只回桶不回原始样本）。桶 = intDiv(toUnixTimestamp64Second(ts), step)*step，
// 与关系库 floor(epoch/step)*step 口径一致；limit 截断保留最新桶（DESC LIMIT），
// 由 service 层反转并打截断标志。
func (c *clickhouseStore) Aggregate(ctx context.Context, agentIDs []uint64, metric string,
	from, to time.Time, stepSec, limit int,
) ([]dao.AggregateRow, error) {
	if len(agentIDs) == 0 {
		return []dao.AggregateRow{}, nil
	}
	if stepSec <= 0 {
		return nil, fmt.Errorf("metric aggregate: step must be > 0")
	}
	if limit <= 0 {
		limit = dao.MaxAggregateBuckets + 1
	}
	where := []string{fmt.Sprintf("agent_id IN (%s)", joinUint64(agentIDs))}
	if metric != "" {
		where = append(where, "metric = "+chQuote(metric))
	}
	if !from.IsZero() {
		where = append(where, "ts >= "+chTime(from))
	}
	if !to.IsZero() {
		where = append(where, "ts <= "+chTime(to))
	}
	sql := fmt.Sprintf(
		"SELECT intDiv(toUnixTimestamp64Second(ts), %d) * %d AS bucket, "+
			"avg(value) AS avg_v, min(value) AS min_v, max(value) AS max_v, "+
			"sum(value) AS sum_v, count() AS cnt "+
			"FROM %s.%s WHERE %s GROUP BY bucket ORDER BY bucket DESC LIMIT %d FORMAT JSON",
		stepSec, stepSec, c.database, c.table, strings.Join(where, " AND "), limit)
	raw, err := c.exec(ctx, sql)
	if err != nil {
		return nil, err
	}
	var payload struct {
		Data []struct {
			Bucket int64   `json:"bucket"`
			Avg    float64 `json:"avg_v"`
			Min    float64 `json:"min_v"`
			Max    float64 `json:"max_v"`
			Sum    float64 `json:"sum_v"`
			Cnt    int64   `json:"cnt"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return nil, err
	}
	rows := make([]dao.AggregateRow, 0, len(payload.Data))
	for _, item := range payload.Data {
		rows = append(rows, dao.AggregateRow{
			Bucket: item.Bucket, Avg: item.Avg, Min: item.Min, Max: item.Max,
			Sum: item.Sum, Cnt: item.Cnt,
		})
	}
	// 反转回时间升序，与关系库路径一致。
	for i, j := 0, len(rows)-1; i < j; i, j = i+1, j-1 {
		rows[i], rows[j] = rows[j], rows[i]
	}
	return rows, nil
}

func (c *clickhouseStore) Names(ctx context.Context, agentIDs []uint64) ([]string, error) {
	if len(agentIDs) == 0 {
		return []string{}, nil
	}
	sql := fmt.Sprintf("SELECT DISTINCT metric FROM %s.%s WHERE agent_id IN (%s) ORDER BY metric FORMAT JSON",
		c.database, c.table, joinUint64(agentIDs))
	raw, err := c.exec(ctx, sql)
	if err != nil {
		return nil, err
	}
	var payload struct {
		Data []struct {
			Metric string `json:"metric"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return nil, err
	}
	out := make([]string, 0, len(payload.Data))
	for _, item := range payload.Data {
		out = append(out, item.Metric)
	}
	return out, nil
}

func (c *clickhouseStore) Latest(ctx context.Context, agentID uint64) ([]*model.MetricSample, error) {
	// 外层再别名一次 ts：ClickHouse 会把与源列同名的聚合别名替换进 argMax，导致嵌套聚合报错。
	sql := fmt.Sprintf(`SELECT agent_id, metric, value, tags, last_ts AS ts FROM (
		SELECT agent_id, metric, argMax(value, ts) AS value, any(tags) AS tags, max(ts) AS last_ts
		FROM %s.%s WHERE agent_id = %d GROUP BY agent_id, metric
	) ORDER BY metric FORMAT JSON`, c.database, c.table, agentID)
	raw, err := c.exec(ctx, sql)
	if err != nil {
		return nil, err
	}
	return decodeCHSamples(raw)
}

func (c *clickhouseStore) PurgeBefore(ctx context.Context, cutoff time.Time) error {
	sql := fmt.Sprintf("ALTER TABLE %s.%s DELETE WHERE ts < %s", c.database, c.table, chTime(cutoff))
	_, err := c.exec(ctx, sql)
	return err
}

type chSample struct {
	AgentID uint64  `json:"agent_id"`
	Metric  string  `json:"metric"`
	Value   float64 `json:"value"`
	Tags    string  `json:"tags"`
	TS      string  `json:"ts"`
}

func decodeCHSamples(raw []byte) ([]*model.MetricSample, error) {
	var payload struct {
		Data []chSample `json:"data"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return nil, err
	}
	out := make([]*model.MetricSample, 0, len(payload.Data))
	for _, item := range payload.Data {
		ts, _ := time.ParseInLocation("2006-01-02 15:04:05.000", item.TS, time.UTC)
		if ts.IsZero() {
			ts, _ = time.ParseInLocation("2006-01-02 15:04:05", item.TS, time.UTC)
		}
		out = append(out, &model.MetricSample{
			AgentID: item.AgentID, Metric: item.Metric, Value: item.Value, Tags: item.Tags, TS: ts,
		})
	}
	return out, nil
}

func (c *clickhouseStore) exec(ctx context.Context, sql string) ([]byte, error) {
	return c.execBody(ctx, sql, nil)
}

// ensureDatabase 在库不存在时创建；CREATE DATABASE 不能带 database 查询参数发起。
func (c *clickhouseStore) ensureDatabase(ctx context.Context) error {
	_, err := c.execEndpoint(ctx, c.baseURL+"/",
		fmt.Sprintf(`CREATE DATABASE IF NOT EXISTS %s`, c.database), nil)
	return err
}

func (c *clickhouseStore) execBody(ctx context.Context, sql string, body []byte) ([]byte, error) {
	endpoint := c.baseURL + "/?database=" + url.QueryEscape(c.database) +
		"&output_format_json_quote_64bit_integers=0"
	return c.execEndpoint(ctx, endpoint, sql, body)
}

// execEndpoint 是全部 ClickHouse 访问的收口，统一走熔断：
// 连接失败/5xx 记入熔断窗口，CH 掉线时写入与查询快速失败而不是
// 每个请求等满 30s 客户端超时；4xx（库表/权限配置问题）不计失败。
// 熔断封套单源 internal/pkg/upstream.Call（骨架与 repository-node 同构）。
func (c *clickhouseStore) execEndpoint(ctx context.Context, endpoint, sql string, body []byte) ([]byte, error) {
	raw, err := upstream.Call(ctx, chBreaker, c.client, 16<<20, "clickhouse",
		func() (*http.Request, error) {
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
			if err != nil {
				return nil, err
			}
			req.URL.RawQuery += "&query=" + url.QueryEscape(sql)
			req.Header.Set("X-ClickHouse-User", c.user)
			if c.password != "" {
				req.Header.Set("X-ClickHouse-Key", c.password)
			}
			return req, nil
		})
	if err != nil {
		if errors.Is(err, breaker.ErrCircuitOpen) {
			return nil, errors.New("clickhouse is temporarily unavailable (circuit open); retry shortly")
		}
		return nil, err
	}
	return raw, nil
}

// chBreaker 熔断 ClickHouse 调用：CH 掉线时指标写入/查询快速失败，
// 不再每个请求等满 30s 客户端超时；冷却期满后半开探测。
var chBreaker = breaker.NewBreaker("clickhouse",
	breaker.WithCooldown(30*time.Second),
	breaker.WithProbeTimeout(10*time.Second))

func joinUint64(ids []uint64) string {
	parts := make([]string, 0, len(ids))
	for _, id := range ids {
		parts = append(parts, strconv.FormatUint(id, 10))
	}
	return strings.Join(parts, ",")
}

func chQuote(value string) string {
	value = strings.ReplaceAll(value, `\`, `\\`)
	value = strings.ReplaceAll(value, `'`, `\'`)
	return "'" + value + "'"
}

func chTime(value time.Time) string {
	return "toDateTime64('" + value.UTC().Format("2006-01-02 15:04:05.000") + "', 3)"
}

// newClickHouseHTTPClient 构造 ClickHouse HTTP 客户端。
// ClickHouse 默认 keep_alive_timeout=3s，Go 默认 Transport 会复用空闲连接 90s；
// 复用已被服务端关闭的连接会返回 EOF/connection reset，并被上游熔断器计为失败
// （表现为「clickhouse is temporarily unavailable (circuit open)」）。
// 集群内本地调用开销极小，直接禁用 keep-alive 避免陈旧连接。
func newClickHouseHTTPClient() *http.Client {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.DisableKeepAlives = true
	return &http.Client{Timeout: 30 * time.Second, Transport: tr}
}

// MergeTree has no unique sample ID. Page distinct tuples, including the
// exact floating-point bits, and replay counts to preserve duplicate weights.
// This also handles thousands of different containers at a single tick.
func (c *clickhouseStore) walkSeries(ctx context.Context, ids []uint64, metric string, from, to time.Time, visit func(*model.MetricSample) error) error {
	const pageSize = 4096
	filter := fmt.Sprintf("agent_id IN (%s) AND metric = %s AND ts >= %s AND ts <= %s",
		joinUint64(ids), chQuote(metric), chTime(from), chTime(to))
	after := ""
	for {
		sql := fmt.Sprintf(`SELECT agent_id, toUnixTimestamp64Milli(ts) AS ms, tags,
 reinterpretAsUInt64(value) AS bits, count() AS copies
 FROM %s.%s WHERE %s %s
 GROUP BY agent_id, ts, tags, bits ORDER BY agent_id, ts, tags, bits LIMIT %d FORMAT JSON`,
			c.database, c.table, filter, after, pageSize)
		raw, err := c.exec(ctx, sql)
		if err != nil {
			return err
		}
		var page struct {
			Data []struct {
				AgentID uint64 `json:"agent_id"`
				MS      int64  `json:"ms"`
				Tags    string `json:"tags"`
				Bits    uint64 `json:"bits"`
				Copies  uint64 `json:"copies"`
			} `json:"data"`
		}
		if err := json.Unmarshal(raw, &page); err != nil {
			return err
		}
		for _, r := range page.Data {
			for i := uint64(0); i < r.Copies; i++ {
				if err := ctx.Err(); err != nil {
					return err
				}
				if err := visit(&model.MetricSample{AgentID: r.AgentID, Metric: metric, TS: time.UnixMilli(r.MS).UTC(), Tags: r.Tags, Value: math.Float64frombits(r.Bits)}); err != nil {
					return err
				}
			}
		}
		if len(page.Data) < pageSize {
			return nil
		}
		last := page.Data[len(page.Data)-1]
		after = fmt.Sprintf("AND (agent_id, ts, tags, reinterpretAsUInt64(value)) > (%d, fromUnixTimestamp64Milli(%d), %s, %d)",
			last.AgentID, last.MS, chQuote(last.Tags), last.Bits)
	}
}
