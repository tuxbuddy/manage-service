package otelexport

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/oekit/logx"
	ekitmetrics "github.com/oekit/metrics"
	"github.com/tuxbuddy/manage-service/internal/conf"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// 导出周期与批参数缺省值（conf.OTelExportConfig 零值时取此，保证测试与
// 手工构造的配置也有确定行为）。
const (
	defaultEndpoint    = "http://127.0.0.1:4318"
	defaultIntervalSec = 30
	defaultBatchSize   = 500
	defaultQueueSize   = 8
	defaultTimeoutSec  = 10
	// maxBatchesPerTick 单轮每信号最多入队的批数（拉取上限 =
	// BatchSize × 该值）：一轮导出有界，避免一次性把积压全塞进队列。
	maxBatchesPerTick = 4
	// cursorInitRetry 游标初始化失败的重试间隔（拉不到 MAX(id) 就不开始
	// 导出，避免从 0 起步回填全量历史）。
	cursorInitRetry = 5 * time.Second
	// responseBodyDrain 读取响应体的上限（排障只需状态码与短错误体）。
	responseBodyDrain = 4 << 10
)

// 信号（signal 标签取值有界）。
const (
	signalMetrics = "metrics"
	signalLogs    = "logs"
)

var (
	// otelBatches 导出批次计数：signal ∈ metrics/logs ×
	// result ∈ exported/failed/dropped（标签集合有界，代码路径写入）。
	otelBatches = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "otel_export_batches_total",
		Help: "OTLP export batches by signal and result (exported/failed/dropped)",
	}, []string{"signal", "result"})
	// otelRows 导出行计数：result 额含 unmapped（指标名未登记 / kind
	// 未在共享命名表——不进导出面，与 Prometheus 面同口径）。
	otelRows = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "otel_export_rows_total",
		Help: "OTLP export rows by signal and result (exported/failed/dropped/unmapped)",
	}, []string{"signal", "result"})
	registerOnce sync.Once
)

func registerMetrics() {
	registerOnce.Do(func() {
		ekitmetrics.Registry.MustRegister(otelBatches, otelRows)
	})
}

// job 是一个待发送的 OTLP 请求批（有界队列的单元）。
type job struct {
	signal string // metrics | logs
	path   string // /v1/metrics | /v1/logs
	body   []byte
	rows   int
}

// Exporter 是 OTLP 导出器：周期拉取 → 映射 → 有界队列 → HTTP 发送。
type Exporter struct {
	probe    *probe
	cfg      conf.OTelExportConfig
	endpoint string
	client   *http.Client

	metrics *dao.MetricRepository
	events  *dao.BPFTelemetryRepository
	agents  *dao.AgentRepository

	queue chan job

	// 游标（自增 id）：只增量导出启动后写入的行，不回填历史。
	metricCursor uint64
	eventCursor  uint64
}

// New 构造导出器；**Enabled=false 返回 nil**（缺省关闭，零行为变化——
// bootstrap 据此不拉起任何协程）。endpoint 非法同样返回 nil 并记日志
// （配置错误宁可不导出，也不在启动路径上炸）。
func New(cfg conf.OTelExportConfig) *Exporter {
	if !cfg.Enabled {
		newProbe("disabled", false, nil)
		return nil
	}
	if cfg.IntervalSec <= 0 {
		cfg.IntervalSec = defaultIntervalSec
	}
	if cfg.BatchSize <= 0 {
		cfg.BatchSize = defaultBatchSize
	}
	if cfg.QueueSize <= 0 {
		cfg.QueueSize = defaultQueueSize
	}
	if cfg.TimeoutSec <= 0 {
		cfg.TimeoutSec = defaultTimeoutSec
	}
	endpoint := strings.TrimRight(strings.TrimSpace(cfg.Endpoint), "/")
	if endpoint == "" {
		endpoint = defaultEndpoint
	}
	parsed, err := url.Parse(endpoint)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
		newProbe("invalid_config", true, nil)
		logx.Warn("otel export disabled: invalid OTEL_EXPORT_ENDPOINT")
		return nil
	}
	// ClickHouse 已成为指标/插件数据与内核事件的主存储；本导出器仍以
	// 关系库游标（metric_samples / bpf_kernel_events 的主键 id）增量拉取，
	// 在 CH 主存储下这两张表不再有新行。与其静默导出空数据，明确禁用并告警。
	if conf.GlobalConfig != nil && strings.TrimSpace(conf.GlobalConfig.ClickHouse.URL) != "" {
		newProbe("unsupported_storage", true, nil)
		logx.Warn("otel export disabled: ClickHouse is the primary telemetry store, exporter requires relational storage")
		return nil
	}
	registerMetrics()
	q := make(chan job, cfg.QueueSize)
	return &Exporter{
		probe:    newProbe("starting", true, q),
		cfg:      cfg,
		endpoint: endpoint,
		client:   &http.Client{Timeout: time.Duration(cfg.TimeoutSec) * time.Second},
		metrics:  dao.NewMetricRepository(),
		events:   dao.NewBPFTelemetryRepository(),
		agents:   dao.NewAgentRepository(),
		queue:    q,
	}
}

// Run 常驻导出循环（随 ctx 退出）：先初始化游标（拉取 MAX(id)，失败
// 重试——绝不从 0 起步回填历史），再起发送协程与周期 ticker。
func (e *Exporter) Run(ctx context.Context) {
	defer e.probe.state("stopped")
	for !e.initCursors(ctx) {
		e.probe.result("cursor", job{})
		select {
		case <-ctx.Done():
			return
		case <-time.After(cursorInitRetry):
		}
	}
	e.probe.state("ready")
	go e.worker(ctx)
	ticker := time.NewTicker(time.Duration(e.cfg.IntervalSec) * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			e.tick(ctx)
		}
	}
}

// initCursors 把游标推进到当前最大 id（只导出此后的新行）。
// 全部成功返回 true。
func (e *Exporter) initCursors(ctx context.Context) bool {
	ok := true
	if id, err := e.metrics.MaxID(ctx); err != nil {
		logx.Warn("otel export: init metric cursor failed", logx.ErrKey, err)
		ok = false
	} else {
		e.metricCursor = id
	}
	if id, err := e.events.MaxKernelEventID(ctx); err != nil {
		logx.Warn("otel export: init event cursor failed", logx.ErrKey, err)
		ok = false
	} else {
		e.eventCursor = id
	}
	return ok
}

// tick 执行一轮导出（拉取 → 映射 → 入队；发送由 worker 异步完成）。
// 用例直接调用断言映射与背压，无需等 ticker。
func (e *Exporter) tick(ctx context.Context) {
	e.exportMetrics(ctx)
	e.exportLogs(ctx)
}

// exportMetrics 增量拉取 metric_samples → 按映射表转换 → 分批入队。
// 拉取失败不动游标（下一轮重拉）；未登记样本名丢弃并计数（unmapped）。
func (e *Exporter) exportMetrics(ctx context.Context) {
	limit := e.cfg.BatchSize * maxBatchesPerTick
	rows, err := e.metrics.ListAfterID(ctx, e.metricCursor, limit)
	if err != nil {
		e.probe.result("read", job{})
		logx.Warn("otel export: list metrics failed", logx.ErrKey, err)
		return
	}
	if len(rows) == 0 {
		return
	}
	e.metricCursor = rows[len(rows)-1].ID

	agentIDs := make([]uint64, 0, 8)
	seen := map[uint64]bool{}
	mapped := make([]mappedRow, 0, len(rows))
	for _, row := range rows {
		def, ok := definitionFor(row)
		if !ok {
			e.probe.result("unmapped", job{})
			otelRows.WithLabelValues(signalMetrics, "unmapped").Inc()
			continue
		}
		if !seen[row.AgentID] {
			seen[row.AgentID] = true
			agentIDs = append(agentIDs, row.AgentID)
		}
		mapped = append(mapped, mappedRow{row: row, def: def})
	}
	if len(mapped) == 0 {
		return
	}
	agents := e.resolveAgents(ctx, agentIDs)
	for start := 0; start < len(mapped); start += e.cfg.BatchSize {
		end := start + e.cfg.BatchSize
		if end > len(mapped) {
			end = len(mapped)
		}
		body, err := buildMetricsRequest(mapped[start:end], agents)
		if err != nil {
			e.probe.result("encode", job{rows: end - start})
			logx.Warn("otel export: build metrics request failed", logx.ErrKey, err)
			continue
		}
		e.enqueue(job{signal: signalMetrics, path: "/v1/metrics",
			body: body, rows: end - start})
	}
}

// exportLogs 增量拉取 bpf_kernel_events → kind 1:1 转日志记录 → 分批入队。
func (e *Exporter) exportLogs(ctx context.Context) {
	limit := e.cfg.BatchSize * maxBatchesPerTick
	rows, err := e.events.ListKernelEventsAfterID(ctx, e.eventCursor, limit)
	if err != nil {
		e.probe.result("read", job{})
		logx.Warn("otel export: list kernel events failed", logx.ErrKey, err)
		return
	}
	if len(rows) == 0 {
		return
	}
	e.eventCursor = rows[len(rows)-1].ID

	agentIDs := make([]uint64, 0, 8)
	seen := map[uint64]bool{}
	mapped := make([]*mappedEvent, 0, len(rows))
	for _, row := range rows {
		// kind 与共享命名表 1:1（Evidence Contract 对齐）：未登记不导出。
		if !kindIsRegistered(row.Kind) {
			e.probe.result("unmapped", job{})
			otelRows.WithLabelValues(signalLogs, "unmapped").Inc()
			continue
		}
		if !seen[row.AgentID] {
			seen[row.AgentID] = true
			agentIDs = append(agentIDs, row.AgentID)
		}
		mapped = append(mapped, &mappedEvent{row: row})
	}
	if len(mapped) == 0 {
		return
	}
	agents := e.resolveAgents(ctx, agentIDs)
	for start := 0; start < len(mapped); start += e.cfg.BatchSize {
		end := start + e.cfg.BatchSize
		if end > len(mapped) {
			end = len(mapped)
		}
		body, err := buildLogsRequest(mapped[start:end], agents)
		if err != nil {
			e.probe.result("encode", job{rows: end - start})
			logx.Warn("otel export: build logs request failed", logx.ErrKey, err)
			continue
		}
		e.enqueue(job{signal: signalLogs, path: "/v1/logs",
			body: body, rows: end - start})
	}
}

// resolveAgents 批量解析节点资产（资源属性来源）；单个失败只记日志，
// 该批按「无资产属性」降级导出（不阻断）。
func (e *Exporter) resolveAgents(ctx context.Context, ids []uint64) map[uint64]*model.Agent {
	out := map[uint64]*model.Agent{}
	if len(ids) == 0 {
		return out
	}
	got, err := e.agents.GetByIDs(ctx, ids)
	if err != nil {
		e.probe.result("metadata", job{})
		logx.Warn("otel export: resolve agents failed", logx.ErrKey, err)
		return out
	}
	for id, agent := range got {
		out[id] = agent
	}
	return out
}

// enqueue 入队一个批：**队列满立即丢弃并计数**（背压——导出面慢不能
// 反压摄取/查询路径，与事件投递的丢弃计数同纪律）。
func (e *Exporter) enqueue(j job) {
	select {
	case e.queue <- j:
	default:
		e.probe.result("queue", j)
		otelBatches.WithLabelValues(j.signal, "dropped").Inc()
		otelRows.WithLabelValues(j.signal, "dropped").Add(float64(j.rows))
		logx.Warn("otel export: queue full, batch dropped",
			"signal", j.signal, "rows", j.rows, "queue_size", e.cfg.QueueSize)
	}
}

// worker 串行发送队列中的批（单 worker：发送顺序 = 入队顺序，天然限速）。
func (e *Exporter) worker(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case j := <-e.queue:
			if err := e.post(ctx, j.path, j.body); err != nil {
				e.probe.result("post", j)
				otelBatches.WithLabelValues(j.signal, "failed").Inc()
				otelRows.WithLabelValues(j.signal, "failed").Add(float64(j.rows))
				logx.Warn("otel export: post failed", "signal", j.signal)
				continue
			}
			e.probe.result("accepted", j)
			otelBatches.WithLabelValues(j.signal, "exported").Inc()
			otelRows.WithLabelValues(j.signal, "exported").Add(float64(j.rows))
		}
	}
}

// post 发送一个 OTLP/HTTP protobuf 请求（/v1/metrics、/v1/logs）。
func (e *Exporter) post(ctx context.Context, path string, body []byte) error {
	reqCtx, cancel := context.WithTimeout(ctx, time.Duration(e.cfg.TimeoutSec)*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost,
		e.endpoint+path, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/x-protobuf")
	resp, err := e.client.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	response, err := io.ReadAll(io.LimitReader(resp.Body, responseBodyDrain+1))
	if err != nil {
		return err
	}
	if len(response) > responseBodyDrain {
		return fmt.Errorf("OTLP response exceeded %d bytes", responseBodyDrain)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("otlp %s: status %d", path, resp.StatusCode)
	}
	return checkResponse(path, response)
}
