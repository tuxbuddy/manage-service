// otelexport_test.go OTel 导出器的行为背书（manage-service#39）：
// 缺省关闭、端到端映射（指标名/资源属性/kind 对齐）、分批、有界队列
// 背压（满即丢 + 计数）、发送失败计数。
package otelexport

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	collectorlogsv1 "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	collectormetricsv1 "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	commonv1 "go.opentelemetry.io/proto/otlp/common/v1"
	"google.golang.org/protobuf/proto"

	ekitmetrics "github.com/oekit/metrics"
	"github.com/tuxbuddy/manage-service/internal/conf"
	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// newExportEnv 内存 SQLite + 一条节点资产（导出资源属性的来源）。
func newExportEnv(t *testing.T) *model.Agent {
	t.Helper()
	if err := db.Init(&conf.DatabaseConfig{Driver: "sqlite", DBName: ":memory:"}); err != nil {
		t.Fatalf("init db: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.AutoMigrate(); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	agent := &model.Agent{
		AgentUUID: "uuid-otel", ProjectID: 1, Hostname: "node-otel",
		IP: "10.0.0.8", Status: model.AgentStatusAllowed, AgentInstalled: true,
		RegisteredAt: time.Now().UTC(), LastSeenAt: time.Now().UTC(),
	}
	if err := db.GetDB().Create(agent).Error; err != nil {
		t.Fatalf("create agent: %v", err)
	}
	return agent
}

// insertMetric 落一条指标样本。
func insertMetric(t *testing.T, agentID uint64, name string, value float64, tags string) {
	t.Helper()
	if err := db.GetDB().Create(&model.MetricSample{
		AgentID: agentID, Metric: name, Value: value, Tags: tags,
		TS: time.Now().UTC(),
	}).Error; err != nil {
		t.Fatalf("insert metric: %v", err)
	}
}

// insertEvent 落一条内核事件。
func insertEvent(t *testing.T, agentID uint64, eventID, kind, severity, labels string) {
	t.Helper()
	now := time.Now().UTC()
	if err := db.GetDB().Create(&model.BPFKernelEvent{
		EventID: eventID, AgentID: agentID, Kind: kind, Severity: severity,
		Value: 1, Unit: "count", LabelsJSON: labels,
		Quality: model.BPFQualityValid, ObservedAt: now, IngestedAt: now,
	}).Error; err != nil {
		t.Fatalf("insert event: %v", err)
	}
}

// otlpSink 是假 OTLP 接收端（httptest）：按路径缓存请求体，可注入
// 状态码与阻塞（背压用例）。
type otlpSink struct {
	mu       sync.Mutex
	metrics  [][]byte
	logs     [][]byte
	status   int
	logACK   <-chan struct{}
	block    chan struct{} // 非 nil 时请求阻塞到关闭（或收到为止）
	requests int
}

func (s *otlpSink) handler() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		body := make([]byte, 0, 4096)
		buf := make([]byte, 4096)
		for {
			n, err := r.Body.Read(buf)
			body = append(body, buf[:n]...)
			if err != nil {
				break
			}
		}
		s.mu.Lock()
		s.requests++
		switch r.URL.Path {
		case "/v1/metrics":
			s.metrics = append(s.metrics, body)
		case "/v1/logs":
			s.logs = append(s.logs, body)
		}
		status := s.status
		if status == 0 {
			status = http.StatusOK
		}
		block := s.block
		s.mu.Unlock()
		if block != nil {
			<-block
		}
		if r.URL.Path == "/v1/logs" && s.logACK != nil {
			<-s.logACK
		}
		w.WriteHeader(status)
	}
}

func (s *otlpSink) counts() (metrics, logs int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.metrics), len(s.logs)
}

// counterValue 读共享 Registry 上带标签计数器的当前值。
func counterValue(t *testing.T, name string, labels map[string]string) float64 {
	t.Helper()
	families, err := ekitmetrics.Registry.Gather()
	if err != nil {
		t.Fatalf("gather: %v", err)
	}
	for _, family := range families {
		if family.GetName() != name {
			continue
		}
		total := 0.0
		for _, metric := range family.GetMetric() {
			match := true
			for _, pair := range metric.GetLabel() {
				if want, ok := labels[pair.GetName()]; ok && want != pair.GetValue() {
					match = false
					break
				}
			}
			if !match {
				continue
			}
			if counter := metric.GetCounter(); counter != nil {
				total += counter.GetValue()
			}
		}
		return total
	}
	return 0
}

// waitFor 轮询等待条件成立（假服务器异步收包）。
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("等待超时: %s", what)
}

// TestNewDefaultOff 缺省关闭（判据：开关缺省 OFF，零行为变化）——
// Enabled=false 时 New 返回 nil，bootstrap 据此不拉起任何协程。
func TestNewDefaultOff(t *testing.T) {
	if exp := New(conf.OTelExportConfig{}); exp != nil {
		t.Fatalf("缺省配置构造出非 nil 导出器（应为关闭）")
	}
	// 显式 false 同样关闭。
	if exp := New(conf.OTelExportConfig{Enabled: false,
		Endpoint: "http://127.0.0.1:4318"}); exp != nil {
		t.Fatalf("Enabled=false 构造出非 nil 导出器")
	}
	// 非法端点（非 http/https）→ 关闭并记日志，不在启动路径上炸。
	if exp := New(conf.OTelExportConfig{Enabled: true,
		Endpoint: "ftp://collector"}); exp != nil {
		t.Fatalf("非法端点应返回 nil")
	}
	// 启用 + 合法端点 → 构造成功。
	if exp := New(conf.OTelExportConfig{Enabled: true,
		Endpoint: "http://127.0.0.1:4318"}); exp == nil {
		t.Fatalf("启用配置构造出 nil 导出器")
	}
}

// TestExportEndToEnd 端到端：指标按映射表导出（名字/换算/资源属性/
// datapoint 属性），内核事件按 kind 1:1 导出（event.name/severity/
// 观测时间/pod 标签改名），未登记指标名丢弃并计数。
func TestExportEndToEnd(t *testing.T) {
	agent := newExportEnv(t)
	insertMetric(t, agent.ID, "cpu_usage", 42.5, "cpu=0")
	insertMetric(t, agent.ID, "mem_used_kb", 100, "")
	insertMetric(t, agent.ID, "topk.sched.migrations", 7, "pid=1,comm=proc")
	insertEvent(t, agent.ID, "ev-oom-1", "memory.oom", "critical",
		`{"pid":42,"comm":"python3","pod_name":"pod-x","namespace":"ns-x"}`)

	logACK := make(chan struct{})
	acknowledge := sync.OnceFunc(func() { close(logACK) })
	sink := &otlpSink{logACK: logACK}
	srv := httptest.NewServer(sink.handler())
	defer srv.Close()
	defer acknowledge()
	exported := func() float64 {
		return counterValue(t, "otel_export_batches_total", map[string]string{"signal": "logs", "result": "exported"})
	}
	baseline := exported()

	beforeUnmapped := counterValue(t, "otel_export_rows_total",
		map[string]string{"signal": "metrics", "result": "unmapped"})
	exp := New(conf.OTelExportConfig{
		Enabled: true, Endpoint: srv.URL,
		BatchSize: 100, QueueSize: 4, TimeoutSec: 5,
	})
	if exp == nil {
		t.Fatalf("启用配置构造出 nil 导出器")
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go exp.worker(ctx)
	exp.tick(ctx)

	waitFor(t, "metrics+logs 各收到一批", func() bool {
		m, l := sink.counts()
		return m >= 1 && l >= 1
	})

	// The test server records each request before writing its HTTP response.
	// No export success may be recorded while the acknowledgement is held.
	if got := exported() - baseline; got != 0 {
		t.Fatalf("logs counted before response: %v", got)
	}
	acknowledge()
	waitFor(t, "接收端确认后更新日志批次计数", func() bool { return exported()-baseline >= 1 })

	// ---- 指标面 ----
	var mreq collectormetricsv1.ExportMetricsServiceRequest
	if err := proto.Unmarshal(sink.snapshotMetrics(t, 0), &mreq); err != nil {
		t.Fatalf("unmarshal metrics: %v", err)
	}
	names := map[string]bool{}
	hostName := ""
	for _, rm := range mreq.ResourceMetrics {
		for _, a := range rm.GetResource().GetAttributes() {
			if a.GetKey() == "host.name" {
				hostName = a.GetValue().GetStringValue()
			}
		}
		for _, sm := range rm.ScopeMetrics {
			for _, m := range sm.Metrics {
				names[m.GetName()] = true
			}
		}
	}
	if !names["manage_agent_host_cpu_usage_percent"] ||
		!names["manage_agent_host_mem_used_bytes"] {
		t.Fatalf("导出指标名 = %v, want manage_agent_host_*（与 Prometheus 面一致）", names)
	}
	if names["topk.sched.migrations"] {
		t.Fatalf("未登记样本名进了导出面")
	}
	if hostName != "node-otel" {
		t.Fatalf("host.name = %q, want node-otel", hostName)
	}
	// KB→bytes 换算。
	mem := findMetric(t, &mreq, "manage_agent_host_mem_used_bytes")
	if dp := mem.GetGauge().GetDataPoints(); len(dp) != 1 || dp[0].GetAsDouble() != 102400 {
		t.Fatalf("mem_used_kb 导出值 = %v, want 102400", dp)
	}
	// 未登记样本计数 +1。
	afterUnmapped := counterValue(t, "otel_export_rows_total",
		map[string]string{"signal": "metrics", "result": "unmapped"})
	if afterUnmapped-beforeUnmapped != 1 {
		t.Fatalf("unmapped 计数增量 = %v, want 1", afterUnmapped-beforeUnmapped)
	}

	// ---- 日志面（内核事件） ----
	var lreq collectorlogsv1.ExportLogsServiceRequest
	if err := proto.Unmarshal(sink.snapshotLogs(t, 0), &lreq); err != nil {
		t.Fatalf("unmarshal logs: %v", err)
	}
	rec := findRecord(t, &lreq, "memory.oom")
	if rec.GetBody().GetStringValue() != "memory.oom" {
		t.Fatalf("body = %q, want memory.oom", rec.GetBody().GetStringValue())
	}
	if got := rec.GetSeverityNumber().String(); got != "SEVERITY_NUMBER_FATAL" {
		t.Fatalf("severity = %s, want FATAL", got)
	}
	// 观测时间原样导出（observed_at，spool 补发语义不改写）。
	attrs := map[string]string{}
	for _, a := range rec.GetAttributes() {
		if str, ok := a.GetValue().GetValue().(*commonv1.AnyValue_StringValue); ok {
			attrs[a.GetKey()] = str.StringValue
		}
	}
	if attrs["event.name"] != "memory.oom" {
		t.Fatalf("event.name = %q, want memory.oom", attrs["event.name"])
	}
	// CRI 富化的 pod 标签按 OTel 语义键导出。
	if attrs["k8s.pod.name"] != "pod-x" {
		t.Fatalf("k8s.pod.name = %q, want pod-x", attrs["k8s.pod.name"])
	}
	if attrs["k8s.namespace.name"] != "ns-x" {
		t.Fatalf("k8s.namespace.name = %q, want ns-x", attrs["k8s.namespace.name"])
	}
	if got := exported() - baseline; got != 1 {
		t.Fatalf("logs exported 增量 = %v, want 1", got)
	}
}

// TestBatchingSplitsByBatchSize 分批：单轮拉取按 BatchSize 切成多个
// 请求（5 行 / 批 2 → 3 批 2+2+1）。
func TestBatchingSplitsByBatchSize(t *testing.T) {
	agent := newExportEnv(t)
	for i := 0; i < 5; i++ {
		insertMetric(t, agent.ID, "cpu_usage", float64(i), "cpu=0")
	}
	sink := &otlpSink{}
	srv := httptest.NewServer(sink.handler())
	defer srv.Close()

	exp := New(conf.OTelExportConfig{
		Enabled: true, Endpoint: srv.URL,
		BatchSize: 2, QueueSize: 8, TimeoutSec: 5,
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go exp.worker(ctx)
	exp.tick(ctx)

	waitFor(t, "3 个指标批次", func() bool {
		m, _ := sink.counts()
		return m >= 3
	})
	total := 0
	sink.mu.Lock()
	for _, body := range sink.metrics {
		var req collectormetricsv1.ExportMetricsServiceRequest
		if err := proto.Unmarshal(body, &req); err != nil {
			sink.mu.Unlock()
			t.Fatalf("unmarshal: %v", err)
		}
		points := 0
		for _, rm := range req.ResourceMetrics {
			for _, sm := range rm.ScopeMetrics {
				for _, m := range sm.Metrics {
					if gauge := m.GetGauge(); gauge != nil {
						points += len(gauge.DataPoints)
					}
				}
			}
		}
		if points > 2 {
			sink.mu.Unlock()
			t.Fatalf("批内点数 = %d, 超出 BatchSize=2", points)
		}
		total += points
	}
	sink.mu.Unlock()
	if total != 5 {
		t.Fatalf("导出点总数 = %d, want 5", total)
	}
}

// TestQueueFullDropsWithCounter 背压：有界队列满 → 丢批 + 计数，
// 不阻塞调用方（导出面慢不反压摄取/查询路径）。
func TestQueueFullDropsWithCounter(t *testing.T) {
	newExportEnv(t)
	sink := &otlpSink{}
	srv := httptest.NewServer(sink.handler())
	defer srv.Close()

	exp := New(conf.OTelExportConfig{
		Enabled: true, Endpoint: srv.URL,
		BatchSize: 10, QueueSize: 1, TimeoutSec: 5,
	})
	if exp == nil {
		t.Fatalf("nil exporter")
	}
	beforeDrop := counterValue(t, "otel_export_batches_total",
		map[string]string{"signal": "metrics", "result": "dropped"})
	beforeRows := counterValue(t, "otel_export_rows_total",
		map[string]string{"signal": "metrics", "result": "dropped"})

	// 队列容量 1：第一批判入，第二批判丢——enqueue 必须立即返回。
	done := make(chan struct{})
	go func() {
		exp.enqueue(job{signal: signalMetrics, path: "/v1/metrics", rows: 7})
		exp.enqueue(job{signal: signalMetrics, path: "/v1/metrics", rows: 7})
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatalf("enqueue 在队列满时阻塞（背压必须丢弃而非阻塞）")
	}
	if got := counterValue(t, "otel_export_batches_total",
		map[string]string{"signal": "metrics", "result": "dropped"}) - beforeDrop; got != 1 {
		t.Fatalf("dropped 批次增量 = %v, want 1", got)
	}
	// 第一批入队成功（不计数），第二批整批丢弃：7 行计入 dropped。
	if got := counterValue(t, "otel_export_rows_total",
		map[string]string{"signal": "metrics", "result": "dropped"}) - beforeRows; got != 7 {
		t.Fatalf("dropped 行增量 = %v, want 7", got)
	}
}

// TestWorkerCountsFailedBatch 发送失败（非 2xx）计数，不重试不阻塞
// （导出 best-effort，与镜像面同纪律）。
func TestWorkerCountsFailedBatch(t *testing.T) {
	newExportEnv(t)
	sink := &otlpSink{status: http.StatusBadGateway}
	srv := httptest.NewServer(sink.handler())
	defer srv.Close()

	exp := New(conf.OTelExportConfig{
		Enabled: true, Endpoint: srv.URL,
		BatchSize: 10, QueueSize: 4, TimeoutSec: 5,
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go exp.worker(ctx)

	before := counterValue(t, "otel_export_batches_total",
		map[string]string{"signal": "metrics", "result": "failed"})
	exp.enqueue(job{signal: signalMetrics, path: "/v1/metrics", rows: 3})
	waitFor(t, "failed 批次计数", func() bool {
		return counterValue(t, "otel_export_batches_total",
			map[string]string{"signal": "metrics", "result": "failed"}) > before
	})
}

// TestCursorSkipsHistoricalRows Run 的游标初始化语义：初始化后只导出
// 此后新写入的行（不回填历史）。
func TestCursorSkipsHistoricalRows(t *testing.T) {
	agent := newExportEnv(t)
	insertMetric(t, agent.ID, "cpu_usage", 1, "cpu=0") // 历史行
	sink := &otlpSink{}
	srv := httptest.NewServer(sink.handler())
	defer srv.Close()

	exp := New(conf.OTelExportConfig{
		Enabled: true, Endpoint: srv.URL,
		BatchSize: 10, QueueSize: 4, TimeoutSec: 5,
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if !exp.initCursors(ctx) {
		t.Fatalf("游标初始化失败")
	}
	go exp.worker(ctx)
	exp.tick(ctx)
	// 历史行被游标跳过 → 无导出。
	if m, _ := sink.counts(); m != 0 {
		t.Fatalf("历史行被回导出: %d 批", m)
	}
	// 游标之后的新行正常导出。
	insertMetric(t, agent.ID, "cpu_usage", 2, "cpu=0")
	exp.tick(ctx)
	waitFor(t, "新行导出", func() bool {
		m, _ := sink.counts()
		return m >= 1
	})
}

// snapshotMetrics / snapshotLogs 取第 n 批请求体。
func (s *otlpSink) snapshotMetrics(t *testing.T, n int) []byte {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	if n >= len(s.metrics) {
		t.Fatalf("metrics 批次数 = %d, want > %d", len(s.metrics), n)
	}
	return s.metrics[n]
}

func (s *otlpSink) snapshotLogs(t *testing.T, n int) []byte {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	if n >= len(s.logs) {
		t.Fatalf("logs 批次数 = %d, want > %d", len(s.logs), n)
	}
	return s.logs[n]
}

// TestNewDisabledWhenClickHousePrimary CH 主存储下关系库游标表不再有新行，
// 导出器必须明确禁用（返回 nil），避免静默导出空数据。
func TestNewDisabledWhenClickHousePrimary(t *testing.T) {
	old := conf.GlobalConfig
	conf.GlobalConfig = &conf.Config{ClickHouse: conf.ClickHouseConfig{URL: "http://clickhouse:8123"}}
	t.Cleanup(func() { conf.GlobalConfig = old })
	if exp := New(conf.OTelExportConfig{Enabled: true, Endpoint: "http://127.0.0.1:4318"}); exp != nil {
		t.Fatal("exporter must be disabled when ClickHouse is the primary telemetry store")
	}
}
