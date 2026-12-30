package plugindata

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/oekit/concurrency/breaker"
	"github.com/oekit/logx"

	"github.com/tuxbuddy/manage-service/internal/conf"
	"github.com/tuxbuddy/manage-service/internal/pkg/upstream"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

const (
	pluginDataCHTable       = "manage_plugin_data"
	pluginDataCHLatestTable = "manage_plugin_data_latest"
	pluginDataCHLatestView  = "manage_plugin_data_latest_mv"
)

var chIdentifier = regexp.MustCompile("^[A-Za-z_][A-Za-z0-9_]*$")

type clickhouseStore struct {
	baseURL     string
	database    string
	table       string
	user        string
	password    string
	client      *http.Client
	uploadReady bool
}

var (
	chStoreMu sync.Mutex
	chStore   *clickhouseStore
)

// sharedClickHouseStore 在配置 CLICKHOUSE_URL 时返回进程内单例；未配置或初始化
// 失败返回 nil，由调用方回退 SQLite instance_plugin_data（与指标面同款降级口径）。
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
		logx.Warn("init clickhouse plugin data store failed", "error", err)
		return nil
	}
	chStore = store
	return chStore
}

// ResetClickHouseStoreForTest 清空进程内单例，供测试注入配置后重建。
func ResetClickHouseStoreForTest() {
	chStoreMu.Lock()
	chStore = nil
	chStoreMu.Unlock()
}

func newClickHouseStore(cfg conf.ClickHouseConfig) (*clickhouseStore, error) {
	if cfg.URL == "" {
		return nil, nil
	}
	database := cfg.Database
	if database == "" {
		database = "msg_etl"
	}
	if !chIdentifier.MatchString(database) {
		return nil, fmt.Errorf("invalid ClickHouse database name")
	}
	store := &clickhouseStore{
		baseURL: strings.TrimRight(cfg.URL, "/"), database: database, table: pluginDataCHTable,
		user: cfg.User, password: cfg.Password,
		client: newClickHouseHTTPClient(),
	}
	if err := store.ensureTable(context.Background()); err != nil {
		return nil, err
	}
	// Keep existing unmarked collectors available when the account lacks
	// ALTER permission. A marked upload must never silently lose its key.
	store.uploadReady = store.ensureUploadReference(context.Background())
	if !store.uploadReady {
		logx.Warn("ClickHouse plugin uploads need the manage_upload_ref column", "table", store.table)
	}
	return store, nil
}

func (c *clickhouseStore) ensureUploadReference(ctx context.Context) bool {
	available := func() bool {
		sql := fmt.Sprintf("SELECT count() FROM system.columns WHERE database=%s AND table=%s AND name='manage_upload_ref' AND type='String' FORMAT TabSeparated", chQuote(c.database), chQuote(c.table))
		rows, err := c.exec(ctx, sql)
		return err == nil && strings.TrimSpace(string(rows)) == "1"
	}
	if available() {
		return true
	}
	// Additive upgrade: old rows read the empty default. The latest table
	// and its view explicitly select the public measurement columns.
	sql := fmt.Sprintf("ALTER TABLE %s.%s ADD COLUMN IF NOT EXISTS manage_upload_ref String DEFAULT ''", c.database, c.table)
	if _, err := c.exec(ctx, sql); err != nil {
		return false
	}
	return available()
}

func newClickHouseHTTPClient() *http.Client {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	// ClickHouse 默认 keep_alive_timeout=3s，避免复用已被服务端关闭的连接。
	tr.DisableKeepAlives = true
	return &http.Client{Timeout: 30 * time.Second, Transport: tr}
}

func pluginDataRetentionHours() int {
	hours := 168
	if conf.GlobalConfig != nil && conf.GlobalConfig.PluginData.RetentionHours >= 0 {
		hours = conf.GlobalConfig.PluginData.RetentionHours
	}
	return hours
}

func (c *clickhouseStore) ensureTable(ctx context.Context) error {
	if err := c.ensureDatabase(ctx); err != nil {
		return err
	}
	ttl := ""
	if hours := pluginDataRetentionHours(); hours > 0 {
		ttl = fmt.Sprintf(" TTL toDateTime(ts) + INTERVAL %d HOUR", hours)
	}
	schemas := []struct {
		name   string
		engine string
	}{
		{c.table, "MergeTree ORDER BY (agent_id, plugin, group_name, ts)"},
		// latest 表按「序列键」排序：每个序列只保留 ts 最新的一行，
		// latest 查询直接读该表（FINAL 合并未合并版本），避免对全部历史
		// 原始行做 ORDER BY ts DESC LIMIT 1 BY 的全量排序。
		{pluginDataCHLatestTable, "ReplacingMergeTree(ts) ORDER BY (agent_id, plugin, group_name, metric_name, str_value)"},
	}
	for _, schema := range schemas {
		sql := fmt.Sprintf("CREATE TABLE IF NOT EXISTS %s.%s (\n"+
			"\tagent_id UInt64,\n"+
			"\tplugin String,\n"+
			"\tversion String,\n"+
			"\tdata_type Int32,\n"+
			"\tgroup_name String,\n"+
			"\tmetric_name String,\n"+
			"\tnum_value Nullable(Float64),\n"+
			"\tstr_value String,\n"+
			"\ttags_json String,\n"+
			"\tts DateTime64(3),\n"+
			"\tcreated_at DateTime64(3)\n"+
			") ENGINE = %s%s", c.database, schema.name, schema.engine, ttl)
		if _, err := c.exec(ctx, sql); err != nil {
			return err
		}
	}
	// 物化视图把每次写入同步进 latest 表；ReplacingMergeTree(ts) 以 ts 为
	// 版本列，乱序补写旧数据不会覆盖更新的值。
	mv := fmt.Sprintf("CREATE MATERIALIZED VIEW IF NOT EXISTS %s.%s TO %s.%s AS "+
		"SELECT agent_id, plugin, version, data_type, group_name, metric_name, "+
		"num_value, str_value, tags_json, ts, created_at FROM %s.%s",
		c.database, pluginDataCHLatestView, c.database, pluginDataCHLatestTable, c.database, c.table)
	if _, err := c.exec(ctx, mv); err != nil {
		return err
	}
	// 配置中的保留期变化时同步到存量表（CREATE IF NOT EXISTS 不会更新 TTL）。
	for _, table := range []string{c.table, pluginDataCHLatestTable} {
		if hours := pluginDataRetentionHours(); hours > 0 {
			alter := fmt.Sprintf("ALTER TABLE %s.%s MODIFY TTL toDateTime(ts) + INTERVAL %d HOUR", c.database, table, hours)
			if _, err := c.exec(ctx, alter); err != nil {
				logx.Warn("modify clickhouse plugin data TTL failed", "table", table, "error", err)
			}
		} else {
			_, _ = c.exec(ctx, fmt.Sprintf("ALTER TABLE %s.%s REMOVE TTL", c.database, table))
		}
	}
	return nil
}

func (c *clickhouseStore) ensureDatabase(ctx context.Context) error {
	_, err := c.execEndpoint(ctx, c.baseURL+"/",
		fmt.Sprintf("CREATE DATABASE IF NOT EXISTS %s", c.database), nil)
	return err
}

func (c *clickhouseStore) Insert(ctx context.Context, rows []*model.InstancePluginData) error {
	return c.insert(ctx, rows, "")
}

// confirmUpload binds a complete reservation to its original ingest time.
// The date strings are the same UTC wall times written by insert, including
// milliseconds. Do not substitute the recovery request's clock.
func (c *clickhouseStore) confirmUpload(ctx context.Context, agent uint64, ref string, count int) (time.Time, error) {
	if !c.uploadReady || agent == 0 || !dao.ValidPluginUploadID(ref) || count < 1 {
		return time.Time{}, dao.ErrPluginExternalUnknown
	}
	sql := fmt.Sprintf("SELECT count(), min(created_at), max(created_at) FROM %s.%s WHERE agent_id=%d AND manage_upload_ref=%s FORMAT TabSeparated", c.database, c.table, agent, chQuote(ref))
	data, err := c.exec(ctx, sql)
	if err != nil {
		return time.Time{}, err
	}
	fields := strings.Split(strings.TrimSuffix(string(data), "\n"), "\t")
	if len(fields) != 3 || fields[0] != strconv.Itoa(count) || fields[1] != fields[2] {
		return time.Time{}, dao.ErrPluginExternalUnknown
	}
	// DateTime64 may omit trailing zeroes. Accept whole seconds through
	// milliseconds, but no extra rows, malformed fields or sentinel dates.
	const layout = "2006-01-02 15:04:05"
	raw := fields[1]
	if len(raw) != len(layout) && (len(raw) < len(layout)+2 || len(raw) > len(layout)+4 || raw[len(layout)] != '.') {
		return time.Time{}, dao.ErrPluginExternalUnknown
	}
	first, err := time.ParseInLocation(layout, raw, time.UTC)
	if err != nil || first.Unix() <= 0 {
		return time.Time{}, dao.ErrPluginExternalUnknown
	}
	return first, nil
}

func (c *clickhouseStore) insert(ctx context.Context, rows []*model.InstancePluginData, ref string) error {
	if ref != "" && (!c.uploadReady || !dao.ValidPluginUploadID(ref)) {
		return dao.ErrPluginExternalUnknown
	}
	if len(rows) == 0 {
		return nil
	}
	var buf bytes.Buffer
	now := time.Now().UTC()
	for _, row := range rows {
		ts := row.TS.UTC()
		if ts.IsZero() {
			ts = now
		}
		createdAt := row.CreatedAt.UTC()
		if createdAt.IsZero() {
			createdAt = now
		}
		item := map[string]any{
			"agent_id":    row.AgentID,
			"plugin":      row.Plugin,
			"version":     row.Version,
			"data_type":   row.DataType,
			"group_name":  row.GroupName,
			"metric_name": row.MetricName,
			"num_value":   row.NumValue,
			"str_value":   row.StrValue,
			"tags_json":   row.TagsJSON,
			"ts":          ts.Format("2006-01-02 15:04:05.000"),
			"created_at":  createdAt.Format("2006-01-02 15:04:05.000"),
		}
		if ref != "" {
			item["manage_upload_ref"] = ref
		}
		raw, err := json.Marshal(item)
		if err != nil {
			return err
		}
		buf.Write(raw)
		buf.WriteByte('\n')
	}
	extra := ""
	if ref != "" {
		extra = ", manage_upload_ref"
	}
	sql := fmt.Sprintf("INSERT INTO %s.%s (agent_id, plugin, version, data_type, group_name, metric_name, num_value, str_value, tags_json, ts, created_at%s) FORMAT JSONEachRow", c.database, c.table, extra)
	data, err := c.execBody(ctx, sql, buf.Bytes())
	if err == nil && ref != "" && len(bytes.TrimSpace(data)) != 0 {
		// Even an HTTP 2xx with an unexpected response body is not proof
		// that the complete insert succeeded. Reconcile on retry.
		return dao.ErrPluginExternalUnknown
	}
	return err
}

type chPluginRow struct {
	Plugin     string   `json:"plugin"`
	Version    string   `json:"version"`
	DataType   int      `json:"data_type"`
	GroupName  string   `json:"group_name"`
	MetricName string   `json:"metric_name"`
	NumValue   *float64 `json:"num_value"`
	StrValue   string   `json:"str_value"`
	TagsJSON   string   `json:"tags_json"`
	TS         string   `json:"ts"`
	CreatedAt  string   `json:"created_at"`
}

func (c *clickhouseStore) List(ctx context.Context, agentID uint64, plugin, group, keyword string,
	limit int,
) ([]*model.InstancePluginData, error) {
	if limit <= 0 || limit > 5000 {
		limit = 1000
	}
	where := []string{fmt.Sprintf("agent_id = %d", agentID)}
	if plugin != "" {
		where = append(where, "plugin = "+chQuote(plugin))
	}
	if group != "" {
		where = append(where, "group_name = "+chQuote(group))
	}
	if keyword != "" {
		kw := chQuote(keyword)
		where = append(where, fmt.Sprintf("(positionCaseInsensitive(metric_name, %s) > 0 OR positionCaseInsensitive(str_value, %s) > 0)", kw, kw))
	}
	sql := fmt.Sprintf("SELECT plugin, version, data_type, group_name, metric_name, num_value, str_value, tags_json, ts, created_at FROM %s.%s WHERE %s ORDER BY ts DESC LIMIT %d FORMAT JSON",
		c.database, c.table, strings.Join(where, " AND "), limit)
	return c.queryRows(ctx, agentID, sql)
}

// ListLatest 返回每个序列（plugin/group/metric/str_value）的最新一行。
// 直接读 LIMIT 1 BY 无法在 ClickHouse 上增量裁剪（对全量历史排序会随保留
// 期线性变慢），因此由物化视图维护按序列键排序的 latest 表（ReplacingMergeTree
// 以 ts 为版本），这里只查该表并 FINAL 合并，查询成本与序列数而非历史行数成正比。
func (c *clickhouseStore) ListLatest(ctx context.Context, agentID uint64, plugin, group, keyword string,
	limit int,
) ([]*model.InstancePluginData, error) {
	if limit <= 0 || limit > 5000 {
		limit = 1000
	}
	where := []string{fmt.Sprintf("agent_id = %d", agentID)}
	if plugin != "" {
		where = append(where, "plugin = "+chQuote(plugin))
	}
	if group != "" {
		where = append(where, "group_name = "+chQuote(group))
	}
	if keyword != "" {
		kw := chQuote(keyword)
		where = append(where, fmt.Sprintf("(positionCaseInsensitive(metric_name, %s) > 0 OR positionCaseInsensitive(str_value, %s) > 0)", kw, kw))
	}
	sql := fmt.Sprintf("SELECT plugin, version, data_type, group_name, metric_name, num_value, str_value, tags_json, ts, created_at "+
		"FROM %s.%s FINAL WHERE %s ORDER BY ts DESC LIMIT %d FORMAT JSON",
		c.database, pluginDataCHLatestTable, strings.Join(where, " AND "), limit)
	return c.queryRows(ctx, agentID, sql)
}

func (c *clickhouseStore) queryRows(ctx context.Context, agentID uint64, sql string) ([]*model.InstancePluginData, error) {
	raw, err := c.exec(ctx, sql)
	if err != nil {
		return nil, err
	}
	var payload struct {
		Data []chPluginRow `json:"data"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return nil, err
	}
	out := make([]*model.InstancePluginData, 0, len(payload.Data))
	for i, item := range payload.Data {
		out = append(out, &model.InstancePluginData{
			ID: uint64(i + 1), AgentID: agentID,
			Plugin: item.Plugin, Version: item.Version, DataType: item.DataType,
			GroupName: item.GroupName, MetricName: item.MetricName,
			NumValue: item.NumValue, StrValue: item.StrValue, TagsJSON: item.TagsJSON,
			TS: parseCHTime(item.TS), CreatedAt: parseCHTime(item.CreatedAt),
		})
	}
	return out, nil
}

func (c *clickhouseStore) Groups(ctx context.Context, agentID uint64) ([]*dao.PluginGroup, error) {
	sql := fmt.Sprintf("SELECT plugin, group_name, count() AS count, toString(max(ts)) AS last_ts FROM %s.%s WHERE agent_id = %d GROUP BY plugin, group_name ORDER BY plugin ASC, group_name ASC FORMAT JSON",
		c.database, c.table, agentID)
	raw, err := c.exec(ctx, sql)
	if err != nil {
		return nil, err
	}
	var payload struct {
		Data []struct {
			Plugin    string `json:"plugin"`
			GroupName string `json:"group_name"`
			Count     int64  `json:"count"`
			LastTS    string `json:"last_ts"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return nil, err
	}
	out := make([]*dao.PluginGroup, 0, len(payload.Data))
	for _, item := range payload.Data {
		out = append(out, &dao.PluginGroup{Plugin: item.Plugin, GroupName: item.GroupName, Count: item.Count, LastTS: item.LastTS})
	}
	return out, nil
}

func (c *clickhouseStore) DeleteBefore(ctx context.Context, cutoff time.Time) error {
	sql := fmt.Sprintf("ALTER TABLE %s.%s DELETE WHERE ts < %s", c.database, c.table, chTime(cutoff))
	_, err := c.exec(ctx, sql)
	return err
}

func (c *clickhouseStore) exec(ctx context.Context, sql string) ([]byte, error) {
	return c.execBody(ctx, sql, nil)
}

func (c *clickhouseStore) execBody(ctx context.Context, sql string, body []byte) ([]byte, error) {
	endpoint := c.baseURL + "/?database=" + url.QueryEscape(c.database) +
		"&output_format_json_quote_64bit_integers=0"
	return c.execEndpoint(ctx, endpoint, sql, body)
}

var pluginCHBreaker = breaker.NewBreaker("clickhouse-plugin-data",
	breaker.WithCooldown(30*time.Second),
	breaker.WithProbeTimeout(10*time.Second))

func (c *clickhouseStore) execEndpoint(ctx context.Context, endpoint, sql string, body []byte) ([]byte, error) {
	raw, err := upstream.Call(ctx, pluginCHBreaker, c.client, 16<<20, "clickhouse",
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

func chQuote(value string) string {
	value = strings.ReplaceAll(value, `\`, `\\`)
	value = strings.ReplaceAll(value, `'`, `\'`)
	return "'" + value + "'"
}

func chTime(value time.Time) string {
	return "toDateTime64('" + value.UTC().Format("2006-01-02 15:04:05.000") + "', 3)"
}

func parseCHTime(raw string) time.Time {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return time.Time{}
	}
	for _, layout := range []string{"2006-01-02 15:04:05.999999999", "2006-01-02 15:04:05.000", "2006-01-02 15:04:05"} {
		if t, err := time.ParseInLocation(layout, raw, time.UTC); err == nil {
			return t
		}
	}
	return time.Time{}
}
