package metric

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/oekit/concurrency/breaker"
	"github.com/oekit/pkg/stringx"

	"github.com/tuxbuddy/manage-service/internal/conf"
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
		client: &http.Client{Timeout: 30 * time.Second},
	}
	if err := store.ensureTable(context.Background()); err != nil {
		return nil, err
	}
	return store, nil
}

func (c *clickhouseStore) ensureTable(ctx context.Context) error {
	if err := c.ensureDatabase(ctx); err != nil {
		return err
	}
	sql := fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %s.%s (
		agent_id UInt64,
		metric String,
		value Float64,
		tags String,
		ts DateTime64(3)
	) ENGINE = MergeTree ORDER BY (agent_id, metric, ts)`, c.database, c.table)
	_, err := c.exec(ctx, sql)
	return err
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
func (c *clickhouseStore) execEndpoint(ctx context.Context, endpoint, sql string, body []byte) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.URL.RawQuery += "&query=" + url.QueryEscape(sql)
	req.Header.Set("X-ClickHouse-User", c.user)
	if c.password != "" {
		req.Header.Set("X-ClickHouse-Key", c.password)
	}
	var raw []byte
	err = chBreaker.DoWithAcceptable(ctx, func() error {
		resp, doErr := c.client.Do(req)
		if doErr != nil {
			return doErr
		}
		defer resp.Body.Close()
		raw, doErr = io.ReadAll(io.LimitReader(resp.Body, 16<<20))
		if doErr != nil {
			return doErr
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return &chHTTPError{code: resp.StatusCode, body: truncateCH(string(raw), 300)}
		}
		return nil
	}, func(callErr error) bool {
		var httpErr *chHTTPError
		return errors.As(callErr, &httpErr) && httpErr.code >= 400 && httpErr.code < 500
	})
	if err != nil {
		if errors.Is(err, breaker.ErrCircuitOpen) {
			return nil, errors.New("clickhouse is temporarily unavailable (circuit open); retry shortly")
		}
		return nil, err
	}
	return raw, nil
}

// chHTTPError 携带 ClickHouse 响应状态码，供熔断 acceptable 区分 4xx/5xx。
type chHTTPError struct {
	code int
	body string
}

func (e *chHTTPError) Error() string {
	return fmt.Sprintf("clickhouse: HTTP %d: %s", e.code, e.body)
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

// truncateCH 收敛 oekit stringx 单源（字节预算：错误响应体留痕）。
func truncateCH(value string, limit int) string {
	out, _ := stringx.TruncBytes(value, limit)
	return out
}
