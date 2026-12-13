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
		client: &http.Client{Timeout: 30 * time.Second},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := mirror.ensureTables(ctx); err != nil {
		return nil, err
	}
	return mirror, nil
}

func (c *clickhouseMirror) ensureTables(ctx context.Context) error {
	statements := []string{
		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %s.%s (
			agent_id UInt64,
			resource_id String,
			kind String,
			le Float64,
			count UInt64,
			observed_at DateTime64(3),
			ingested_at DateTime64(3)
		) ENGINE = MergeTree ORDER BY (agent_id, kind, observed_at)`, c.database, c.bucketTable),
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
		) ENGINE = ReplacingMergeTree ORDER BY (event_id, observed_at)`, c.database, c.eventTable),
	}
	for _, stmt := range statements {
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
