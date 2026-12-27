// clickhouse.go bpf 遥测的 ClickHouse 存储面。
//
// 存储分层（issue #8 + 控制面瘦身）：
//   - 直方图沿用关系库主链路 + ClickHouse 逐桶镜像（bpf_histogram_buckets）；
//   - 内核事件在配置 CLICKHOUSE_URL 时以 ClickHouse 为主存储：事件量大
//     （cpu.throttling 可达每秒数条）、payload 大，放 SQLite 会持续膨胀
//     控制面库；未配置或初始化失败时完整回退关系库 bpf_kernel_events。
//
// 事件表 manage_bpf_kernel_events：
//   - ORDER BY (agent_id, kind, observed_at, event_id) 同时服务
//     「按节点 + 类型 + 时间窗口」查询与 ReplacingMergeTree 去重；
//   - event_id 是内容指纹（含 agent/kind/observed_at），重复写入同一 Order
//     Key 由 ReplacingMergeTree 合并，查询侧 FINAL 保证结果去重；
//   - 表级 TTL 按 observed_at 过期，与配置 BPFTelemetry.RetentionHours 同源；
//     周期清理不再发每小时 ALTER TABLE DELETE（避免整表 mutation）。
package bpftelemetry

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

	plugindata "github.com/tuxbuddy/manage-service/internal/app/plugindata"
	"github.com/tuxbuddy/manage-service/internal/conf"
	"github.com/tuxbuddy/manage-service/internal/pkg/upstream"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

var chIdentifier = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

const kernelEventCHTable = "manage_bpf_kernel_events"

type clickhouseMirror struct {
	baseURL     string
	database    string
	bucketTable string
	eventTable  string
	user        string
	password    string
	client      *http.Client
}

var (
	mirrorMu     sync.Mutex
	sharedMirror *clickhouseMirror
)

// sharedClickHouseMirror 进程单例（建库建表只做一次；与 metric 同模式）。
func sharedClickHouseMirror() *clickhouseMirror {
	mirrorMu.Lock()
	defer mirrorMu.Unlock()
	if sharedMirror != nil {
		return sharedMirror
	}
	if conf.GlobalConfig == nil || conf.GlobalConfig.ClickHouse.URL == "" {
		return nil
	}
	cfg := conf.GlobalConfig.ClickHouse
	database := cfg.Database
	if database == "" {
		database = "msg_etl"
	}
	mirror, err := newClickHouseMirror(cfg.URL, database, cfg.User, cfg.Password)
	if err != nil {
		logx.Warn("init clickhouse bpf store failed", "error", err.Error())
		return nil
	}
	sharedMirror = mirror
	return sharedMirror
}

// ResetClickHouseMirrorForTest 清空进程内 bpf ClickHouse 镜像单例，供测试隔离用
// （与 metric.ResetClickHouseStoreForTest 同形；生产不发版本化调用）。
func ResetClickHouseMirrorForTest() {
	mirrorMu.Lock()
	sharedMirror = nil
	mirrorMu.Unlock()
}

func newClickHouseMirror(baseURL, database, user, password string) (*clickhouseMirror, error) {
	if !chIdentifier.MatchString(database) {
		return nil, fmt.Errorf("invalid ClickHouse database name")
	}
	mirror := &clickhouseMirror{
		baseURL: strings.TrimRight(baseURL, "/"), database: database,
		bucketTable: "bpf_histogram_buckets", eventTable: kernelEventCHTable,
		user: user, password: password,
		client: newClickHouseHTTPClient(),
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := mirror.ensureDatabase(ctx); err != nil {
		return nil, err
	}
	if err := mirror.ensureTables(ctx); err != nil {
		return nil, err
	}
	return mirror, nil
}

func (c *clickhouseMirror) ensureDatabase(ctx context.Context) error {
	_, err := c.execEndpoint(ctx, c.baseURL+"/",
		fmt.Sprintf("CREATE DATABASE IF NOT EXISTS %s", c.database), nil)
	return err
}

func (c *clickhouseMirror) ensureTables(ctx context.Context) error {
	hours := chRetentionHours()
	ttl := chTTLSuffix(hours)
	statements := []string{
		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %s.%s (
			agent_id UInt64,
			resource_id String,
			kind String,
			le Float64,
			count UInt64,
			observed_at DateTime64(3),
			ingested_at DateTime64(3)
		) ENGINE = MergeTree ORDER BY (agent_id, kind, observed_at)%s`, c.database, c.bucketTable, ttl),
		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %s.%s (
			event_id String,
			agent_id UInt64,
			resource_id String,
			kind String,
			severity String,
			value Float64,
			unit String,
			labels_json String,
			payload_json String,
			artifact_ref String,
			source String,
			quality String,
			reason String,
			plugin String,
			agent_version String,
			observed_at DateTime64(3),
			ingested_at DateTime64(3)
		) ENGINE = ReplacingMergeTree ORDER BY (agent_id, kind, observed_at, event_id)%s`, c.database, c.eventTable, ttl),
	}
	for _, stmt := range statements {
		if _, err := c.exec(ctx, stmt); err != nil {
			return err
		}
	}
	// TTL 必须显式应用：CREATE TABLE IF NOT EXISTS 对已存在的表不会改 TTL，
	// 配置变更（保留周期调整）只有在 MODIFY TTL 后才对老表生效。
	// ALTER 失败只记日志：表本身已可用，不能让 TTL 对齐失败拖垮整块存储。
	if err := c.applyTTL(ctx, chTTLExpr(hours)); err != nil {
		logCHFailure("apply ttl", err)
	}
	return nil
}

// applyTTL 把表级 TTL 与当前配置对齐：保留周期 > 0 时 MODIFY TTL，
// <= 0 时 REMOVE TTL（与关系库「禁用自动清理」同语义）。
func (c *clickhouseMirror) applyTTL(ctx context.Context, expr string) error {
	for _, table := range []string{c.bucketTable, c.eventTable} {
		stmt := fmt.Sprintf("ALTER TABLE %s.%s REMOVE TTL", c.database, table)
		if expr != "" {
			stmt = fmt.Sprintf("ALTER TABLE %s.%s MODIFY TTL %s", c.database, table, expr)
		}
		if _, err := c.exec(ctx, stmt); err != nil {
			return err
		}
	}
	return nil
}

// purgeBefore 按 cutoff 主动删除过期行（运维手工/测试用）。
// 常规保留期由表级 TTL 在后台 merge 时增量清理，RunRetention 不再每小时
// 发 ALTER TABLE DELETE，避免对百万行表反复创建整表 mutation。
func (c *clickhouseMirror) purgeBefore(ctx context.Context, cutoff time.Time) error {
	if c == nil {
		return nil
	}
	for _, table := range []string{c.bucketTable, c.eventTable} {
		// ★ 时间必须带引号：ClickHouse 的内联 SQL 里未加引号的日期字面量
		//   会被解析成语法错误（SYNTAX_ERROR），purge 静默失败 ⇒ 镜像表只增
		//   不减（best-effort 只记一条警告日志）。真实环境验证见 issue #49。
		stmt := fmt.Sprintf("ALTER TABLE %s.%s DELETE WHERE observed_at < '%s'",
			c.database, table, chTime(cutoff))
		if _, err := c.exec(ctx, stmt); err != nil {
			return err
		}
	}
	return nil
}

// mirrorHistogram 逐桶镜像一次直方图批次（best-effort）。
func (c *clickhouseMirror) mirrorHistogram(agentID uint64,
	item plugindata.TypedItem, observed, now time.Time,
) {
	if c == nil || len(item.Buckets) == 0 {
		return
	}
	var buf bytes.Buffer
	for _, bucket := range item.Buckets {
		row := map[string]any{
			"agent_id": agentID, "resource_id": item.ResourceID, "kind": item.Kind,
			"le": bucket.LE, "count": bucket.Count,
			"observed_at": chTime(observed), "ingested_at": chTime(now),
		}
		if raw, err := json.Marshal(row); err == nil {
			buf.Write(raw)
			buf.WriteByte('\n')
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	sql := fmt.Sprintf("INSERT INTO %s.%s (agent_id, resource_id, kind, le, count, observed_at, ingested_at) FORMAT JSONEachRow",
		c.database, c.bucketTable)
	if _, err := c.execBody(ctx, sql, buf.Bytes()); err != nil {
		logCHFailure("histogram mirror", err)
	}
}

// ExistingEventIDs 返回同一节点在时间窗口内已入库的 event_id 集合，
// 供摄取路径做幂等判定（与关系库唯一索引同口径；并发重复最终由
// ReplacingMergeTree + FINAL 兜底）。
func (c *clickhouseMirror) ExistingEventIDs(ctx context.Context, agentID uint64,
	from, to time.Time,
) (map[string]bool, error) {
	sql := fmt.Sprintf("SELECT DISTINCT event_id FROM %s.%s WHERE agent_id = %d AND observed_at >= %s AND observed_at <= %s FORMAT JSON",
		c.database, c.eventTable, agentID, chTimeExpr(from), chTimeExpr(to))
	raw, err := c.exec(ctx, sql)
	if err != nil {
		return nil, err
	}
	var payload struct {
		Data []struct {
			EventID string `json:"event_id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return nil, err
	}
	out := make(map[string]bool, len(payload.Data))
	for _, item := range payload.Data {
		out[item.EventID] = true
	}
	return out, nil
}

// InsertEvents 批量写入内核事件（JSONEachRow）。重复 event_id 由调用方先
// 过滤；即使并发重复写入，ReplacingMergeTree 按 Order Key 合并、查询 FINAL
// 也会去重。
func (c *clickhouseMirror) InsertEvents(ctx context.Context, rows []*model.BPFKernelEvent) error {
	if len(rows) == 0 {
		return nil
	}
	var buf bytes.Buffer
	for _, row := range rows {
		item := map[string]any{
			"event_id":      row.EventID,
			"agent_id":      row.AgentID,
			"resource_id":   row.ResourceID,
			"kind":          row.Kind,
			"severity":      row.Severity,
			"value":         row.Value,
			"unit":          row.Unit,
			"labels_json":   row.LabelsJSON,
			"payload_json":  row.PayloadJSON,
			"artifact_ref":  row.ArtifactRef,
			"source":        row.Source,
			"quality":       row.Quality,
			"reason":        row.Reason,
			"plugin":        row.Plugin,
			"agent_version": row.AgentVersion,
			"observed_at":   chTime(row.ObservedAt),
			"ingested_at":   chTime(row.IngestedAt),
		}
		raw, err := json.Marshal(item)
		if err != nil {
			return err
		}
		buf.Write(raw)
		buf.WriteByte('\n')
	}
	sql := fmt.Sprintf("INSERT INTO %s.%s (event_id, agent_id, resource_id, kind, severity, value, unit, labels_json, payload_json, artifact_ref, source, quality, reason, plugin, agent_version, observed_at, ingested_at) FORMAT JSONEachRow",
		c.database, c.eventTable)
	_, err := c.execBody(ctx, sql, buf.Bytes())
	return err
}

type chKernelEventRow struct {
	EventID      string  `json:"event_id"`
	AgentID      uint64  `json:"agent_id"`
	ResourceID   string  `json:"resource_id"`
	Kind         string  `json:"kind"`
	Severity     string  `json:"severity"`
	Value        float64 `json:"value"`
	Unit         string  `json:"unit"`
	LabelsJSON   string  `json:"labels_json"`
	PayloadJSON  string  `json:"payload_json"`
	ArtifactRef  string  `json:"artifact_ref"`
	Source       string  `json:"source"`
	Quality      string  `json:"quality"`
	Reason       string  `json:"reason"`
	Plugin       string  `json:"plugin"`
	AgentVersion string  `json:"agent_version"`
	ObservedAt   string  `json:"observed_at"`
	IngestedAt   string  `json:"ingested_at"`
}

// QueryEvents 按事件过滤器查询内核事件（observed_at 倒序）。
// FINAL 保证重复写入的 event_id 在查询结果中只出现一次。
func (c *clickhouseMirror) QueryEvents(ctx context.Context, f dao.EventFilter) ([]*model.BPFKernelEvent, error) {
	if f.Limit <= 0 || f.Limit > 2000 {
		f.Limit = 500
	}
	where := []string{"1 = 1"}
	if len(f.AgentIDs) > 0 {
		where = append(where, fmt.Sprintf("agent_id IN (%s)", joinUint64IDs(f.AgentIDs)))
	}
	if f.AgentID > 0 {
		where = append(where, fmt.Sprintf("agent_id = %d", f.AgentID))
	}
	if f.ResourceID != "" {
		where = append(where, "resource_id = "+chQuote(f.ResourceID))
	}
	if f.Kind != "" {
		where = append(where, "kind = "+chQuote(f.Kind))
	}
	if f.Severity != "" {
		where = append(where, "severity = "+chQuote(f.Severity))
	}
	if f.Quality != "" {
		where = append(where, "quality = "+chQuote(f.Quality))
	}
	if !f.From.IsZero() {
		where = append(where, "observed_at >= "+chTimeExpr(f.From))
	}
	if !f.To.IsZero() {
		where = append(where, "observed_at <= "+chTimeExpr(f.To))
	}
	if f.PageByEventID && f.BeforeEventID != "" {
		where = append(where, fmt.Sprintf("(observed_at, event_id) < (%s, %s)", chTimeExpr(f.BeforeObservedAt), chQuote(f.BeforeEventID)))
	}
	sql := fmt.Sprintf("SELECT event_id, agent_id, resource_id, kind, severity, value, unit, labels_json, payload_json, artifact_ref, source, quality, reason, plugin, agent_version, observed_at, ingested_at FROM %s.%s FINAL WHERE %s ORDER BY observed_at DESC, event_id DESC LIMIT %d FORMAT JSON",
		c.database, c.eventTable, strings.Join(where, " AND "), f.Limit)
	raw, err := c.exec(ctx, sql)
	if err != nil {
		return nil, err
	}
	var payload struct {
		Data []chKernelEventRow `json:"data"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return nil, err
	}
	out := make([]*model.BPFKernelEvent, 0, len(payload.Data))
	for _, item := range payload.Data {
		out = append(out, &model.BPFKernelEvent{
			EventID: item.EventID, AgentID: item.AgentID, ResourceID: item.ResourceID,
			Kind: item.Kind, Severity: item.Severity, Value: item.Value, Unit: item.Unit,
			LabelsJSON: item.LabelsJSON, PayloadJSON: item.PayloadJSON,
			ArtifactRef: item.ArtifactRef, Source: item.Source,
			Quality: item.Quality, Reason: item.Reason,
			Plugin: item.Plugin, AgentVersion: item.AgentVersion,
			ObservedAt: parseCHTime(item.ObservedAt), IngestedAt: parseCHTime(item.IngestedAt),
		})
	}
	return out, nil
}

func logCHFailure(what string, err error) {
	logx.Warn("clickhouse bpf "+what+" failed (best-effort)", "error", err.Error())
}

// chRetentionHours 读取存储表保留周期（小时）。与关系库 RunRetention 同源
// 同参：conf.BPFTelemetry.RetentionHours，缺省 720（30 天）；<= 0 表示
// 禁用自动清理。
func chRetentionHours() int {
	hours := 720
	if conf.GlobalConfig != nil && conf.GlobalConfig.BPFTelemetry.RetentionHours >= 0 {
		hours = conf.GlobalConfig.BPFTelemetry.RetentionHours
	}
	return hours
}

// chTTLExpr 生成 TTL 表达式（不含 TTL 关键字）。按 observed_at 过期——与
// 关系库删除列（observed_at < cutoff）同列同语义；返回空串表示不设 TTL。
//
// ★ 必须显式转 DateTime：ClickHouse 不接受结果为 DateTime64 的 TTL 表达式
//
//	（BAD_TTL_EXPRESSION: "TTL expression result column should have DateTime
//	or Date type, but has DateTime64(3)"）。直接写 observed_at + INTERVAL 会让
//	建表与 MODIFY TTL 双双失败 ⇒ 存储面静默停用。
func chTTLExpr(hours int) string {
	if hours <= 0 {
		return ""
	}
	return fmt.Sprintf("toDateTime(observed_at) + INTERVAL %d HOUR", hours)
}

// chTTLSuffix 生成 CREATE TABLE 用的表级 TTL 子句（含 TTL 关键字）。
func chTTLSuffix(hours int) string {
	expr := chTTLExpr(hours)
	if expr == "" {
		return ""
	}
	return " TTL " + expr
}

func (c *clickhouseMirror) exec(ctx context.Context, sql string) ([]byte, error) {
	return c.execBody(ctx, sql, nil)
}

func (c *clickhouseMirror) execBody(ctx context.Context, sql string, body []byte) ([]byte, error) {
	endpoint := c.baseURL + "/?database=" + url.QueryEscape(c.database) +
		"&output_format_json_quote_64bit_integers=0"
	return c.execEndpoint(ctx, endpoint, sql, body)
}

var bpfCHBreaker = breaker.NewBreaker("clickhouse-bpf",
	breaker.WithCooldown(30*time.Second),
	breaker.WithProbeTimeout(10*time.Second))

// execEndpoint 统一收口 ClickHouse HTTP 访问并走熔断：
// 连接失败/5xx 快速失败，避免 CH 掉线时每次请求等满 30s 超时。
func (c *clickhouseMirror) execEndpoint(ctx context.Context, endpoint, sql string, body []byte) ([]byte, error) {
	raw, err := upstream.Call(ctx, bpfCHBreaker, c.client, 16<<20, "clickhouse",
		func() (*http.Request, error) {
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
			if err != nil {
				return nil, err
			}
			if strings.Contains(endpoint, "?") {
				req.URL.RawQuery += "&query=" + url.QueryEscape(sql)
			} else {
				req.URL.RawQuery += "query=" + url.QueryEscape(sql)
			}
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

func chTime(value time.Time) string {
	return value.UTC().Format("2006-01-02 15:04:05.000")
}

func chTimeExpr(value time.Time) string {
	return "toDateTime64('" + chTime(value) + "', 3)"
}

func chQuote(value string) string {
	value = strings.ReplaceAll(value, `\`, `\\`)
	value = strings.ReplaceAll(value, "'", `\'`)
	return "'" + value + "'"
}

func joinUint64IDs(ids []uint64) string {
	parts := make([]string, 0, len(ids))
	for _, id := range ids {
		parts = append(parts, strconv.FormatUint(id, 10))
	}
	return strings.Join(parts, ",")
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
