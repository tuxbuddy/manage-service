// clickhouse.go bpf 遥测的 ClickHouse 镜像（issue #8 建议方案 3）。
//
// 关系库是主链路与降级查询面；这里只做长期分析的逐桶 / 事件镜像：
//   - URL 未配置 → 镜像为 nil，摄取路径零开销（明确的降级形态：关系库摘要）；
//   - 写入失败 → 仅记录日志，不影响摄取主链路（「不影响控制面主链路」）。
//
// 表结构：
//   - bpf_histogram_buckets(agent_id, resource_id, kind, le, count,
//     sum/count/min/max 汇总冗余在摘要行, observed_at, ingested_at)
//   - bpf_kernel_events(event_id 幂等去重, agent_id, resource_id, kind,
//     severity, value, unit, payload_json, quality, reason,
//     observed_at, ingested_at)
//
// 保留周期（issue #43）：两张镜像表都带表级 TTL，表达式与关系库同源同参
// （conf.BPFTelemetry.RetentionHours，缺省 720 小时 = 30 天），且按
// observed_at 过期——与关系库删除列（dao.DeleteHistogramsBefore /
// DeleteEventsBefore 同样按 observed_at < cutoff）一致，保证两层语义相同。
// 配置变更通过 ALTER TABLE … MODIFY TTL 生效（老表同样被修正）。
// RetentionHours <= 0 时与关系库同语义：禁用自动清理（REMOVE TTL）。
package bpftelemetry

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/oekit/logx"

	plugindata "github.com/tuxbuddy/manage-service/internal/app/plugindata"
	"github.com/tuxbuddy/manage-service/internal/conf"
)

var chIdentifier = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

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
		logx.Warn("init clickhouse bpf mirror failed", "error", err.Error())
		return nil
	}
	sharedMirror = mirror
	return sharedMirror
}

func newClickHouseMirror(baseURL, database, user, password string) (*clickhouseMirror, error) {
	if !chIdentifier.MatchString(database) {
		return nil, fmt.Errorf("invalid ClickHouse database name")
	}
	mirror := &clickhouseMirror{
		baseURL: strings.TrimRight(baseURL, "/"), database: database,
		bucketTable: "bpf_histogram_buckets", eventTable: "bpf_kernel_events",
		user: user, password: password,
		client: newClickHouseHTTPClient(),
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := mirror.ensureTables(ctx); err != nil {
		return nil, err
	}
	return mirror, nil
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
			payload_json String,
			quality String,
			reason String,
			observed_at DateTime64(3),
			ingested_at DateTime64(3)
		) ENGINE = ReplacingMergeTree ORDER BY (event_id, observed_at)%s`, c.database, c.eventTable, ttl),
	}
	for _, stmt := range statements {
		if _, err := c.exec(ctx, stmt); err != nil {
			return err
		}
	}
	// TTL 必须显式应用：CREATE TABLE IF NOT EXISTS 对已存在的表不会改 TTL，
	// 配置变更（保留周期调整）只有在 MODIFY TTL 后才对老表生效。
	// ALTER 失败只记日志：镜像本就是 best-effort 面，不能因 TTL 应用失败
	// 让整块镜像不可用（数据仍可写，清理由 RunRetention 的 purge 兜底）。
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

// purgeBefore 按 cutoff 主动删除过期行（ALTER TABLE … DELETE WHERE）。
// 表级 TTL 只在后台 merge 时生效，实际清理滞后于保留期；本方法让镜像
// 与关系库在同一清理周期、同一切片时间上收敛。失败为 best-effort。
func (c *clickhouseMirror) purgeBefore(ctx context.Context, cutoff time.Time) error {
	if c == nil {
		return nil
	}
	for _, table := range []string{c.bucketTable, c.eventTable} {
		// ★ 时间必须带引号：ClickHouse 的内联 SQL 里未加引号的日期字面量
		//   会被解析成语法错误（SYNTAX_ERROR），purge 静默失败 ⇒ 镜像表只增
		//   不减（best-effort 只记一条警告）。真实环境验证见 issue #49。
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

// mirrorEvent 镜像一条内核事件（ReplacingMergeTree 按 event_id 幂等）。
func (c *clickhouseMirror) mirrorEvent(agentID uint64, plugin string,
	item plugindata.TypedItem, severity string, observed, now time.Time, quality, reason string,
) {
	if c == nil {
		return
	}
	row := map[string]any{
		"event_id": kernelEventID(agentID, plugin, item),
		"agent_id": agentID, "resource_id": item.ResourceID, "kind": item.Kind,
		"severity": severity, "value": item.Value, "unit": item.Unit,
		"payload_json": string(item.Raw), "quality": quality, "reason": reason,
		"observed_at": chTime(observed), "ingested_at": chTime(now),
	}
	raw, err := json.Marshal(row)
	if err != nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	sql := fmt.Sprintf("INSERT INTO %s.%s (event_id, agent_id, resource_id, kind, severity, value, unit, payload_json, quality, reason, observed_at, ingested_at) FORMAT JSONEachRow",
		c.database, c.eventTable)
	if _, err := c.execBody(ctx, sql, raw); err != nil {
		logCHFailure("event mirror", err)
	}
}

func logCHFailure(what string, err error) {
	logx.Warn("clickhouse bpf "+what+" failed (best-effort)", "error", err.Error())
}

// chRetentionHours 读取镜像表保留周期（小时）。与关系库 RunRetention 同源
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
//	建表与 MODIFY TTL 双双失败 ⇒ 镜像面静默停用（best-effort 只会记一条
//	警告日志），真实环境验证见 issue #49。
//	表级 TTL 本身只在后台 merge 时生效，确定性的清理路径是 RunRetention 的
//	主动 DELETE（按 observed_at 原列比较，不受此处秒级截断影响）。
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
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.URL.RawQuery += "&query=" + url.QueryEscape(sql)
	req.Header.Set("X-ClickHouse-User", c.user)
	if c.password != "" {
		req.Header.Set("X-ClickHouse-Key", c.password)
	}
	resp, err := c.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return nil, fmt.Errorf("clickhouse HTTP %d", resp.StatusCode)
	}
	return nil, nil
}

func chTime(value time.Time) string {
	return value.UTC().Format("2006-01-02 15:04:05.000")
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
