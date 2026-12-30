// Command perf1000 是 1000 节点规模的控制面压测（manage-service#15）。
//
// 四个阶段：
//
//  1. 装配：登录 → 解析项目 → 批量签发一次性注册令牌并注册 N 个 agent 身份
//     → 分配到项目（共享注册令牌按来源 IP 限流，必须走一次性令牌）；
//  2. 稳态：N 个 agent 协程按间隔发心跳 + 上传指标 + 拉取运维任务，
//     控制台 worker 并发打查询/资产接口，任务下发按间隔创建（对齐
//     「1000 节点 × 60s 心跳 + 常驻指标上报」场景）；
//  3. 观测：周期抓 /metrics（审计队列水位/丢弃、goroutine、RSS、bpf 遥测计数）；
//  4. 报告：分档（ingest / dispatch / query / asset）延迟分位 + 队列水位 +
//     心跳新鲜度，-json-out 落盘机器可读结果。
//
// 用法（推荐经 scripts/e2e/perf1000.sh 一键起停）：
//
//	go run ./cmd/perf1000 -base http://127.0.0.1:18082 -project 1 \
//	  -password xxx -agents 1000 -duration 60s
package main

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"math/rand"
	"net/http"
	"os"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"google.golang.org/protobuf/encoding/protowire"
)

// 分档顺序（报告表格按此排列）：接入面 / 任务下发 / 查询面 / 资产面。
var classOrder = []string{
	"ingest/heartbeat", "ingest/metrics", "ingest/telemetry",
	"dispatch/pull", "dispatch/create",
	"query/instances", "query/overview",
	"asset/inventory", "asset/packages",
}

// p99GateClasses 判据档位（issue #15 判据 1：查询/任务下发/资产 P99 < 500ms）。
var p99GateClasses = []string{
	"dispatch/pull", "dispatch/create",
	"query/instances", "query/overview",
	"asset/inventory", "asset/packages",
}

const p99Gate = 500 * time.Millisecond

type envelope struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data"`
}

// api 控制面 HTTP 客户端（控制台 JWT 与 agent 令牌分开关）。
type api struct {
	base       string
	client     *http.Client
	token      string
	agentToken string
}

func newAPI(base string) *api {
	return &api{
		base: strings.TrimRight(base, "/"),
		client: &http.Client{
			Timeout: 15 * time.Second,
			Transport: &http.Transport{
				MaxIdleConns:        2048,
				MaxIdleConnsPerHost: 1024,
				IdleConnTimeout:     90 * time.Second,
			},
		},
	}
}

// 鉴权模式：控制台 JWT / agent 共享令牌 / 一次性注册令牌。
type authMode string

const (
	authJWT      authMode = "jwt"
	authAgent    authMode = "agent"
	authRegToken authMode = "register"
)

// call 发一次请求并解出信封 data，按 mode 附带对应凭据头。
func (a *api) call(mode authMode, method, path string, body any, out any) error {
	return a.callAuth(mode, "", method, path, body, out)
}

// callAuth 同 call，但一次性注册令牌按调用传入（并发注册不能共享字段，
// 否则 goroutine 间互相覆盖令牌 → "register token already used"）。
func (a *api) callAuth(mode authMode, regToken, method, path string, body any, out any) error {
	var reader io.Reader
	rawBody, isRaw := body.([]byte)
	if body != nil && !isRaw {
		marshaled, err := json.Marshal(body)
		if err != nil {
			return err
		}
		reader = bytes.NewReader(marshaled)
	} else if isRaw {
		reader = bytes.NewReader(rawBody)
	}
	req, err := http.NewRequest(method, a.base+path, reader)
	if err != nil {
		return err
	}
	if isRaw {
		// 二进制载荷（PluginData protobuf）原样发出。
		req.Header.Set("Content-Type", "application/octet-stream")
	} else {
		req.Header.Set("Content-Type", "application/json")
	}
	switch mode {
	case authAgent:
		req.Header.Set("X-Agent-Token", a.agentToken)
	case authRegToken:
		// 一次性注册令牌必须走头：中间件只认 X-Register-Token 头，
		// 且不能带共享 X-Agent-Token（否则落入按 IP 限流的共享注册路径）。
		req.Header.Set("X-Register-Token", regToken)
	case authJWT:
		req.Header.Set("Authorization", "Bearer "+a.token)
	}
	resp, err := a.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("status %d: %s", resp.StatusCode, truncate(string(raw), 200))
	}
	var env envelope
	if err := json.Unmarshal(raw, &env); err != nil {
		return fmt.Errorf("decode envelope: %w", err)
	}
	if env.Code != 0 {
		return fmt.Errorf("code %d: %s", env.Code, env.Message)
	}
	if out != nil && len(env.Data) > 0 {
		if err := json.Unmarshal(env.Data, out); err != nil {
			return fmt.Errorf("decode data: %w", err)
		}
	}
	return nil
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}

// classStats 单档延迟统计。
type classStats struct {
	requests atomic.Int64
	errors   atomic.Int64
	mu       sync.Mutex
	lat      []time.Duration
	buckets  map[int][]time.Duration
	lastErr  atomic.Value // string
}

// recorder 全档统计收集器。
type recorder struct {
	mu          sync.Mutex
	classes     map[string]*classStats
	windowStart time.Time
	bucket      time.Duration
}

func newRecorder() *recorder {
	r := &recorder{classes: map[string]*classStats{}}
	for _, name := range classOrder {
		r.classes[name] = &classStats{}
	}
	return r
}

func (r *recorder) get(name string) *classStats {
	r.mu.Lock()
	defer r.mu.Unlock()
	if c, ok := r.classes[name]; ok {
		return c
	}
	c := &classStats{}
	r.classes[name] = c
	return c
}

// measure 计时执行 fn 并按档记录（fn 返回 error 计入 errors，延迟照记）。
func (r *recorder) measure(class string, fn func() error) {
	c := r.get(class)
	start := time.Now()
	err := fn()
	elapsed := time.Since(start)
	c.requests.Add(1)
	if err != nil {
		c.errors.Add(1)
		c.lastErr.Store(err.Error())
	}
	c.mu.Lock()
	c.lat = append(c.lat, elapsed)
	if r.bucket > 0 && !r.windowStart.IsZero() {
		idx := int(start.Sub(r.windowStart) / r.bucket)
		if idx < 0 {
			idx = 0
		}
		if c.buckets == nil {
			c.buckets = map[int][]time.Duration{}
		}
		c.buckets[idx] = append(c.buckets[idx], elapsed)
	}
	c.mu.Unlock()
}

// curveRow 单个时间桶的曲线点。
type curveRow struct {
	Bucket   int              `json:"bucket"`
	Seconds  int              `json:"seconds"`
	Requests int64            `json:"requests"`
	QPS      float64          `json:"qps"`
	P99NS    map[string]int64 `json:"p99_ns"`
}

// curve 按桶输出各档 QPS/P99 曲线（报告「数据曲线」的机器可读形态）。
func (r *recorder) curve(bucket time.Duration) []curveRow {
	if bucket <= 0 {
		return nil
	}
	buckets := map[int]*curveRow{}
	for _, name := range classOrder {
		c, ok := r.classes[name]
		if !ok {
			continue
		}
		c.mu.Lock()
		for idx, lat := range c.buckets {
			row, ok := buckets[idx]
			if !ok {
				row = &curveRow{
					Bucket:  idx,
					Seconds: int((time.Duration(idx) * bucket).Seconds()),
					P99NS:   map[string]int64{},
				}
				buckets[idx] = row
			}
			row.Requests += int64(len(lat))
			sorted := append([]time.Duration(nil), lat...)
			sort.Slice(sorted, func(i, j int) bool { return sorted[i] < sorted[j] })
			row.P99NS[name] = int64(percentile(sorted, 0.99))
		}
		c.mu.Unlock()
	}
	keys := make([]int, 0, len(buckets))
	for k := range buckets {
		keys = append(keys, k)
	}
	sort.Ints(keys)
	out := make([]curveRow, 0, len(keys))
	for _, k := range keys {
		row := buckets[k]
		row.QPS = float64(row.Requests) / bucket.Seconds()
		out = append(out, *row)
	}
	return out
}

type classRow struct {
	Class    string        `json:"class"`
	Requests int64         `json:"requests"`
	Errors   int64         `json:"errors"`
	QPS      float64       `json:"qps"`
	P50      time.Duration `json:"p50_ns"`
	P95      time.Duration `json:"p95_ns"`
	P99      time.Duration `json:"p99_ns"`
	Max      time.Duration `json:"max_ns"`
	Pass     bool          `json:"p99_under_500ms"`
	LastErr  string        `json:"last_error,omitempty"`
}

func percentile(sorted []time.Duration, p float64) time.Duration {
	if len(sorted) == 0 {
		return 0
	}
	index := int(float64(len(sorted)-1) * p)
	return sorted[index]
}

// rows 汇总各档统计（wall 为稳态窗口时长，用于 QPS）。
func (r *recorder) rows(wall time.Duration) []classRow {
	var rows []classRow
	for _, name := range classOrder {
		c, ok := r.classes[name]
		if !ok {
			continue
		}
		c.mu.Lock()
		lat := append([]time.Duration(nil), c.lat...)
		c.mu.Unlock()
		sort.Slice(lat, func(i, j int) bool { return lat[i] < lat[j] })
		var sum time.Duration
		for _, d := range lat {
			sum += d
		}
		reqs, errs := c.requests.Load(), c.errors.Load()
		row := classRow{
			Class: name, Requests: reqs, Errors: errs,
			P50: percentile(lat, 0.50), P95: percentile(lat, 0.95),
			P99: percentile(lat, 0.99),
		}
		if len(lat) > 0 {
			row.Max = lat[len(lat)-1]
		}
		if wall > 0 {
			row.QPS = float64(reqs) / wall.Seconds()
		}
		if v, _ := c.lastErr.Load().(string); v != "" {
			row.LastErr = v
		}
		for _, gated := range p99GateClasses {
			if gated == name {
				row.Pass = row.P99 > 0 && row.P99 < p99Gate
			}
		}
		rows = append(rows, row)
	}
	return rows
}

// queueSample 一次 /metrics 抓取的水位快照。
type queueSample struct {
	AuditWrites       *auditWriteSample `json:"audit_writes,omitempty"`
	At                time.Time         `json:"at"`
	AuditDepth        float64           `json:"audit_queue_depth"`
	AuditDropped      float64           `json:"audit_dropped_total"`
	Goroutines        float64           `json:"go_goroutines"`
	ResidentBytes     float64           `json:"process_resident_memory_bytes"`
	BPFTelemetryItems float64           `json:"bpf_telemetry_items_total"`
}

// scrapeMetrics 抓 /metrics 文本并抽取关注指标（缺省 0）。
func (a *api) scrapeMetrics() (queueSample, error) {
	sample := queueSample{At: time.Now()}
	req, err := http.NewRequest(http.MethodGet, a.base+"/metrics", nil)
	if err != nil {
		return sample, err
	}
	// issue #66：/metrics 需 METRICS_TOKEN（Bearer）；未配置时端点关闭，
	// 抓取拿不到样本（缺省 0），不影响压测本身。
	if tok := strings.TrimSpace(os.Getenv("METRICS_TOKEN")); tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	resp, err := a.client.Do(req)
	if err != nil {
		return sample, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return sample, fmt.Errorf("metrics HTTP %d (METRICS_TOKEN 未配置时 /metrics 默认关闭)", resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return sample, err
	}
	auditValues := make(map[string]float64)
	for _, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) != 2 {
			continue
		}
		var value float64
		if _, err := fmt.Sscanf(fields[1], "%g", &value); err != nil {
			continue
		}
		name := fields[0]
		if strings.HasPrefix(name, "app_audit_") {
			auditValues[name] = value
		}
		switch {
		case name == "app_audit_queue_depth":
			sample.AuditDepth = value
		case name == "app_audit_queue_dropped_total":
			sample.AuditDropped = value
		case name == "go_goroutines":
			sample.Goroutines = value
		case name == "process_resident_memory_bytes":
			sample.ResidentBytes = value
		case strings.HasPrefix(name, "bpf_telemetry_items_total"):
			sample.BPFTelemetryItems += value
		}
	}
	sample.AuditWrites = auditSnapshot(auditValues)
	return sample, nil
}

// agentRef 已注册的压测节点。
type agentRef struct {
	ID uint64 `json:"id"`
}

// setupResult 装配阶段结果。
type setupResult struct {
	Agents      int           `json:"agents"`
	Registered  int           `json:"registered"`
	Assignments int           `json:"assignments"`
	Elapsed     time.Duration `json:"elapsed_ns"`
	FirstErr    string        `json:"first_error,omitempty"`
}

// setupAgents 批量注册 N 个 agent 身份并分配到项目。
//
// 共享注册令牌按来源 IP 限流（5 突发 + 1/12s），1000 台从同一 IP 注册必然
// 429 —— 因此每台先签发一次性注册令牌（不限流、双模式兼容）再注册。
func setupAgents(a *api, projectID uint64, count, concurrency int) setupResult {
	start := time.Now()
	result := setupResult{Agents: count}
	if concurrency <= 0 {
		concurrency = 1
	}
	ids := make([]uint64, count)
	var (
		wg         sync.WaitGroup
		next       atomic.Int64
		registered atomic.Int64
		assigned   atomic.Int64
		firstErr   atomic.Value
	)
	for w := 0; w < concurrency; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				i := int(next.Add(1)) - 1
				if i >= count {
					return
				}
				// 瞬态冲突（如 409 token already used）重试 3 次再判失败。
				var err error
				for attempt := 0; attempt < 3; attempt++ {
					if err = registerOne(a, projectID, i, ids, &registered, &assigned); err == nil {
						break
					}
					time.Sleep(time.Duration(attempt+1) * 50 * time.Millisecond)
				}
				if err != nil {
					firstErr.Store(fmt.Sprintf("agent %d: %v", i, err))
					return
				}
				if done := registered.Load(); done%100 == 0 {
					fmt.Printf("  registered %d/%d\n", done, count)
				}
			}
		}()
	}
	wg.Wait()
	result.Registered = int(registered.Load())
	result.Assignments = int(assigned.Load())
	result.Elapsed = time.Since(start)
	if v, _ := firstErr.Load().(string); v != "" {
		result.FirstErr = v
	}
	return result
}

// registerOne 单台：签发一次性令牌 → 注册 → 分配项目。
// ids[i] 兼作重试标记：注册成功后置位，重试只补分配，不重复计数。
func registerOne(a *api, projectID uint64, i int, ids []uint64,
	registered, assigned *atomic.Int64,
) error {
	if ids[i] != 0 {
		if err := a.call(authJWT, http.MethodPatch,
			fmt.Sprintf("/api/v1/agents/%d/assignment", ids[i]),
			map[string]any{"project_id": projectID}, nil); err != nil {
			return fmt.Errorf("assign(retry): %w", err)
		}
		assigned.Add(1)
		return nil
	}
	var tokenResp struct {
		TokenValue string `json:"token_value"`
	}
	if err := a.call(authJWT, http.MethodPost, "/api/v1/agent-register-tokens",
		map[string]any{
			"description": fmt.Sprintf("perf1000-%04d", i),
			"ttl_hours":   1,
		}, &tokenResp); err != nil {
		return fmt.Errorf("create register token: %w", err)
	}
	uuid := fmt.Sprintf("perf1000-%04d-%06x", i, rand.Intn(0xffffff))
	var regResp struct {
		Agent agentRef `json:"agent"`
	}
	// 注册凭据只放 X-Register-Token 头（业务层同时兼容 body 字段）。
	if err := a.callAuth(authRegToken, tokenResp.TokenValue,
		http.MethodPost, "/api/v1/agents/register",
		map[string]any{
			"agent_uuid":      uuid,
			"hostname":        fmt.Sprintf("perf1000-%04d", i),
			"ip":              fmt.Sprintf("10.77.%d.%d", (i/256)%256, i%256),
			"mac":             fmt.Sprintf("02:00:%02x:%02x:%02x:%02x", byte(i>>24), byte(i>>16), byte(i>>8), byte(i)),
			"agent_version":   "0.0.0-perf1000",
			"server_sub_type": "virtual",
			"register_token":  tokenResp.TokenValue,
		}, &regResp); err != nil {
		return fmt.Errorf("register: %w", err)
	}
	if regResp.Agent.ID == 0 {
		return fmt.Errorf("register: empty agent id")
	}
	ids[i] = regResp.Agent.ID
	registered.Add(1)
	if err := a.call(authJWT, http.MethodPatch,
		fmt.Sprintf("/api/v1/agents/%d/assignment", regResp.Agent.ID),
		map[string]any{"project_id": projectID}, nil); err != nil {
		return fmt.Errorf("assign: %w", err)
	}
	assigned.Add(1)
	return nil
}

// heartbeatBody 心跳请求体（agent_id 由路径绑定）。
func heartbeatBody() map[string]any {
	return map[string]any{"agent_version": "0.0.0-perf1000"}
}

// metricsBody 指标上报体（6 条样本，与 cmd/loadtest 同形）。
func metricsBody(worker, seq int) map[string]any {
	now := time.Now().Unix()
	names := []string{"cpu_usage", "load1", "mem_usage", "disk_usage", "net_rx_bytes", "net_tx_bytes"}
	samples := make([]map[string]any, 0, len(names))
	for index, name := range names {
		samples = append(samples, map[string]any{
			"metric": name,
			"value":  float64((worker*7+seq+index)%100) / 10,
			"ts":     now,
		})
	}
	return map[string]any{"samples": samples}
}

// telemetryBody 构造 bpf 直方图批次（data_type=41）的 PluginData protobuf
// 外壳：field1 plugin / field2 version / field10 data_type / field11 data(JSON)。
// 与 manage-agent 上报形态一致，用于激活遥测分级的 events 档与
// bpf_telemetry_items_total 计数（issue #15 判据 2 的遥测侧观测）。
func telemetryBody(i int) []byte {
	now := time.Now().UTC().Format(time.RFC3339)
	dataJSON := fmt.Sprintf(
		`{"schema":"bpf-event/v1","kind":"blockio.latency","observed_at":%q,`+
			`"unit":"microseconds","resource_id":"res-perf-%04d",`+
			`"buckets":[{"le":10,"count":2},{"le":50,"count":3},{"le":100,"count":6}],`+
			`"labels":{"comm":"perf1000"}}`, now, i)
	out := protowire.AppendTag(nil, 1, protowire.BytesType)
	out = protowire.AppendString(out, "ebpf_sensor")
	out = protowire.AppendTag(out, 2, protowire.BytesType)
	out = protowire.AppendString(out, "1.0.0-perf1000")
	out = protowire.AppendTag(out, 10, protowire.VarintType)
	out = protowire.AppendVarint(out, 41)
	out = protowire.AppendTag(out, 11, protowire.BytesType)
	out = protowire.AppendBytes(out, []byte(dataJSON))
	return out
}

// main 压测主流程。
func main() {
	var (
		base           = flag.String("base", "http://127.0.0.1:18082", "manage-service 地址")
		username       = flag.String("username", "admin", "登录用户名")
		password       = flag.String("password", os.Getenv("LOADTEST_PASSWORD"), "登录密码")
		projectID      = flag.Uint64("project", 0, "项目 ID；0 表示自动取第一个项目")
		agentToken     = flag.String("agent-token", os.Getenv("AGENT_REGISTER_TOKEN"), "agent 共享令牌")
		agents         = flag.Int("agents", 1000, "模拟节点数")
		duration       = flag.Duration("duration", 60*time.Second, "稳态窗口时长")
		heartbeatEvery = flag.Duration("heartbeat-every", 30*time.Second, "心跳间隔")
		metricsEvery   = flag.Duration("metrics-every", 15*time.Second, "指标上报间隔")
		telemetryEvery = flag.Duration("telemetry-every", 30*time.Second, "bpf 遥测批次上报间隔")
		taskEvery      = flag.Duration("task-every", 2*time.Second, "任务下发（创建）间隔")
		consoleWorkers = flag.Int("console-workers", 16, "控制台查询/资产并发")
		consoleEvery   = flag.Duration("console-every", 50*time.Millisecond,
			"控制台 worker 每请求间隔（0 = 不限速打满）")
		bucket       = flag.Duration("bucket", 10*time.Second, "曲线分桶时长")
		setupWorkers = flag.Int("setup-workers", 32, "装配（注册）并发")
		jsonOut      = flag.String("json-out", "", "把机器可读报告写入该路径")
	)
	flag.Parse()
	if *password == "" {
		fmt.Fprintln(os.Stderr, "missing -password or LOADTEST_PASSWORD")
		os.Exit(2)
	}

	a := newAPI(*base)
	a.agentToken = *agentToken
	if strings.TrimSpace(os.Getenv("METRICS_TOKEN")) == "" {
		fmt.Fprintln(os.Stderr, "warn: METRICS_TOKEN is not set; /metrics is disabled by default (set it to collect queue/resource metrics)")
	}
	var metricsErrors atomic.Int64

	// ---- 阶段 1：登录与项目 ----
	if err := a.login(*username, *password); err != nil {
		fatalf("login failed: %v", err)
	}
	if *projectID == 0 {
		pid, err := a.firstProject()
		if err != nil {
			fatalf("resolve project failed: %v", err)
		}
		*projectID = pid
	}
	fmt.Printf("perf1000 base=%s project=%d agents=%d duration=%s hb=%s metrics=%s telemetry=%s\n",
		*base, *projectID, *agents, *duration, *heartbeatEvery, *metricsEvery, *telemetryEvery)

	// 装配前水位：把「注册突发期」的审计丢弃与稳态窗口分开归因。
	preSetup, err := a.scrapeMetrics()
	if err != nil {
		metricsErrors.Add(1)
		fmt.Printf("warn: pre-setup metrics scrape failed: %v\n", err)
	}

	// ---- 阶段 2：装配 1000 个 agent 身份 ----
	fmt.Println("phase: setup (register + assign) ...")
	setup := setupAgents(a, *projectID, *agents, *setupWorkers)
	fmt.Printf("phase: setup done registered=%d assigned=%d elapsed=%s first_err=%q\n",
		setup.Registered, setup.Assignments, setup.Elapsed.Round(time.Millisecond), setup.FirstErr)
	if setup.Registered != *agents {
		fatalf("registration incomplete: %d/%d (%s)", setup.Registered, *agents, setup.FirstErr)
	}
	ids := collectIDs(a, *agents)
	if len(ids) != *agents {
		fatalf("agent list mismatch: got %d want %d", len(ids), *agents)
	}

	// ---- 阶段 3：稳态窗口 ----
	fmt.Println("phase: steady state ...")
	rec := newRecorder()
	rec.bucket = *bucket
	rec.windowStart = time.Now()
	baseline, err := a.scrapeMetrics()
	if err != nil {
		metricsErrors.Add(1)
		fmt.Printf("warn: baseline metrics scrape failed: %v\n", err)
	}
	samples := []queueSample{baseline}
	setupDrops := baseline.AuditDropped - preSetup.AuditDropped
	var sampleMu sync.Mutex

	done := make(chan struct{})
	var wg sync.WaitGroup

	// 采样协程：每 5s 抓一次水位。
	wg.Add(1)
	go func() {
		defer wg.Done()
		ticker := time.NewTicker(5 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-done:
				return
			case <-ticker.C:
				if s, err := a.scrapeMetrics(); err == nil {
					sampleMu.Lock()
					samples = append(samples, s)
					sampleMu.Unlock()
				} else {
					metricsErrors.Add(1)
				}
			}
		}
	}()

	// agent 协程：心跳/任务拉取与指标上报分两条错峰循环
	// （首拍立即执行 + 每间隔一拍，60s 窗口内每台约 2 次心跳、4 次上报）。
	start := time.Now()
	for i := 0; i < len(ids); i++ {
		id := ids[i]
		offsetHB := time.Duration(int64(*heartbeatEvery) * int64(i) / int64(len(ids)))
		offsetMet := time.Duration(int64(*metricsEvery) * int64(i) / int64(len(ids)))
		offsetTel := time.Duration(int64(*telemetryEvery) * int64(i) / int64(len(ids)))

		doBeat := func() {
			rec.measure("ingest/heartbeat", func() error {
				return a.call(authAgent, http.MethodPost,
					fmt.Sprintf("/api/v1/agents/%d/heartbeat", id),
					heartbeatBody(), nil)
			})
			rec.measure("dispatch/pull", func() error {
				return a.call(authAgent, http.MethodGet,
					fmt.Sprintf("/api/v1/agents/%d/ops-tasks?limit=5", id),
					nil, nil)
			})
		}
		doMetrics := func() {
			body := metricsBody(i, i)
			rec.measure("ingest/metrics", func() error {
				return a.call(authAgent, http.MethodPost,
					fmt.Sprintf("/api/v1/agents/%d/metrics", id),
					body, nil)
			})
		}
		doTelemetry := func() {
			raw := telemetryBody(i)
			rec.measure("ingest/telemetry", func() error {
				return a.call(authAgent, http.MethodPost,
					fmt.Sprintf("/api/v1/agents/%d/plugin-data", id),
					raw, nil)
			})
		}

		wg.Add(3)
		go func() {
			defer wg.Done()
			select {
			case <-done:
				return
			case <-time.After(offsetHB):
			}
			doBeat()
			ticker := time.NewTicker(*heartbeatEvery)
			defer ticker.Stop()
			for {
				select {
				case <-done:
					return
				case <-ticker.C:
					doBeat()
				}
			}
		}()
		go func() {
			defer wg.Done()
			select {
			case <-done:
				return
			case <-time.After(offsetMet):
			}
			doMetrics()
			ticker := time.NewTicker(*metricsEvery)
			defer ticker.Stop()
			for {
				select {
				case <-done:
					return
				case <-ticker.C:
					doMetrics()
				}
			}
		}()
		go func() {
			defer wg.Done()
			select {
			case <-done:
				return
			case <-time.After(offsetTel):
			}
			doTelemetry()
			ticker := time.NewTicker(*telemetryEvery)
			defer ticker.Stop()
			for {
				select {
				case <-done:
					return
				case <-ticker.C:
					doTelemetry()
				}
			}
		}()
	}

	// 控制台 worker：查询 / 资产两档轮转。
	for w := 0; w < *consoleWorkers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			jobs := []struct {
				class string
				path  string
			}{
				{"query/instances", fmt.Sprintf("/api/v1/projects/%d/instances?page=1&page_size=20", *projectID)},
				{"query/overview", fmt.Sprintf("/api/v1/projects/%d/overview", *projectID)},
				{"asset/inventory", ""},
				{"asset/packages", ""},
			}
			rng := rand.New(rand.NewSource(int64(w) + 7))
			for i := 0; ; i++ {
				select {
				case <-done:
					return
				default:
				}
				job := jobs[i%len(jobs)]
				path := job.path
				if path == "" {
					path = fmt.Sprintf("/api/v1/agents/%d/%s", ids[rng.Intn(len(ids))],
						strings.TrimPrefix(job.class, "asset/"))
					if job.class == "asset/packages" {
						path += "?page=1&page_size=20"
					}
				}
				rec.measure(job.class, func() error {
					return a.call(authJWT, http.MethodGet, path, nil, nil)
				})
				if *consoleEvery > 0 {
					select {
					case <-done:
						return
					case <-time.After(*consoleEvery):
					}
				}
			}
		}(w)
	}

	// 任务下发：每 2s 创建一个 10 目标的运维任务。
	wg.Add(1)
	go func() {
		defer wg.Done()
		ticker := time.NewTicker(*taskEvery)
		defer ticker.Stop()
		rng := rand.New(rand.NewSource(99))
		for {
			select {
			case <-done:
				return
			case <-ticker.C:
				targets := make([]uint64, 0, 10)
				for len(targets) < 10 {
					targets = append(targets, ids[rng.Intn(len(ids))])
				}
				body := map[string]any{
					"action":    "restart",
					"agent_ids": targets,
					"payload":   map[string]any{"reason": "perf1000"},
				}
				rec.measure("dispatch/create", func() error {
					return a.call(authJWT, http.MethodPost,
						fmt.Sprintf("/api/v1/projects/%d/ops-tasks", *projectID),
						body, nil)
				})
			}
		}
	}()

	// 稳态窗口结束。
	windowEnd := time.After(*duration)
	<-windowEnd
	close(done)
	wg.Wait()
	wall := time.Since(start)

	// 收尾采样。
	if s, err := a.scrapeMetrics(); err == nil {
		sampleMu.Lock()
		samples = append(samples, s)
		sampleMu.Unlock()
	} else {
		metricsErrors.Add(1)
	}

	// ---- 阶段 4：心跳新鲜度与报告 ----
	fresh := freshness(a)
	rows := rec.rows(wall)
	queue := summarizeSamples(samples, baseline)
	queue.AuditDroppedBeforeWindow = setupDrops

	printReport(setup, wall, rows, queue, fresh, len(ids),
		rec.curve(*bucket), bucket.String(), metricsErrors.Load())
	if *jsonOut != "" {
		report := map[string]any{
			"env": map[string]any{
				"base": *base, "agents": *agents, "duration": duration.String(),
				"heartbeat_every": heartbeatEvery.String(), "metrics_every": metricsEvery.String(),
				"telemetry_every": telemetryEvery.String(),
				"console_workers": *consoleWorkers, "task_every": taskEvery.String(),
				"console_every":         consoleEvery.String(),
				"metrics_scrape_errors": metricsErrors.Load(),
			},
			"setup_ns":  setup.Elapsed.Nanoseconds(),
			"wall_ns":   wall.Nanoseconds(),
			"classes":   rows,
			"curve":     rec.curve(*bucket),
			"queue":     queue,
			"freshness": fresh,
		}
		raw, _ := json.MarshalIndent(report, "", "  ")
		if err := os.WriteFile(*jsonOut, append(raw, '\n'), 0o644); err != nil {
			fmt.Fprintf(os.Stderr, "write json-out: %v\n", err)
		} else {
			fmt.Printf("json report: %s\n", *jsonOut)
		}
	}
}

func (a *api) login(username, password string) error {
	body, _ := json.Marshal(map[string]string{"username": username, "password": password})
	resp, err := a.client.Post(a.base+"/api/v1/auth/login", "application/json", bytes.NewReader(body))
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	var env struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
		Data    struct {
			Token string `json:"token"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return err
	}
	if env.Code != 0 || env.Data.Token == "" {
		return fmt.Errorf("code=%d message=%s", env.Code, env.Message)
	}
	a.token = env.Data.Token
	return nil
}

func (a *api) firstProject() (uint64, error) {
	var data struct {
		List []struct {
			ID uint64 `json:"id"`
		} `json:"list"`
	}
	if err := a.call(authJWT, http.MethodGet, "/api/v1/projects?page=1&page_size=1", nil, &data); err != nil {
		return 0, err
	}
	if len(data.List) == 0 {
		return 0, fmt.Errorf("no project available")
	}
	return data.List[0].ID, nil
}

// collectIDs 拉全量节点列表拿 id（page_size 上限 100，翻页取齐）。
func collectIDs(a *api, want int) []uint64 {
	ids := make([]uint64, 0, want)
	for page := 1; len(ids) < want; page++ {
		var data struct {
			List  []agentRef `json:"list"`
			Total int64      `json:"total"`
		}
		path := fmt.Sprintf("/api/v1/agents?page=%d&page_size=100", page)
		if err := a.call(authJWT, http.MethodGet, path, nil, &data); err != nil {
			fmt.Printf("warn: list agents page %d: %v\n", page, err)
			break
		}
		if len(data.List) == 0 {
			break
		}
		for _, item := range data.List {
			ids = append(ids, item.ID)
		}
		if int64(len(ids)) >= data.Total {
			break
		}
	}
	return ids
}

// freshnessReport 心跳新鲜度（issue #15 判据 2 的控制面侧观测：接入无积压）。
type freshnessReport struct {
	Agents      int           `json:"agents"`
	P50Age      time.Duration `json:"p50_age_ns"`
	P99Age      time.Duration `json:"p99_age_ns"`
	MaxAge      time.Duration `json:"max_age_ns"`
	OfflineLike int           `json:"last_seen_over_180s"`
}

// freshness 拉全量节点 last_seen_at，统计距今时长。
func freshness(a *api) freshnessReport {
	report := freshnessReport{}
	var ages []time.Duration
	now := time.Now().Unix()
	for page := 1; ; page++ {
		var data struct {
			List []struct {
				LastSeenAt int64 `json:"last_seen_at"`
			} `json:"list"`
			Total int64 `json:"total"`
		}
		path := fmt.Sprintf("/api/v1/agents?page=%d&page_size=100", page)
		if err := a.call(authJWT, http.MethodGet, path, nil, &data); err != nil {
			fmt.Printf("warn: freshness page %d: %v\n", page, err)
			break
		}
		if len(data.List) == 0 {
			break
		}
		for _, item := range data.List {
			if item.LastSeenAt > 0 {
				age := time.Duration(now-item.LastSeenAt) * time.Second
				if age < 0 {
					age = 0
				}
				ages = append(ages, age)
				if age >= 180*time.Second {
					report.OfflineLike++
				}
			}
		}
		if int64(len(ages)) >= data.Total {
			break
		}
	}
	sort.Slice(ages, func(i, j int) bool { return ages[i] < ages[j] })
	report.Agents = len(ages)
	if len(ages) > 0 {
		report.P50Age = percentile(ages, 0.50)
		report.P99Age = percentile(ages, 0.99)
		report.MaxAge = ages[len(ages)-1]
	}
	return report
}

// queueSummary 水位汇总（稳态窗口内的峰值与增量）。
type queueSummary struct {
	AuditWriteSamples        int               `json:"audit_write_samples"`
	AuditWrites              *auditWriteSample `json:"audit_writes_last_sample,omitempty"`
	Samples                  int               `json:"samples"`
	AuditDepthMax            float64           `json:"audit_queue_depth_max"`
	AuditDroppedDelta        float64           `json:"audit_dropped_delta"`
	AuditDroppedBeforeWindow float64           `json:"audit_dropped_before_window"`
	GoroutinesMax            float64           `json:"go_goroutines_max"`
	ResidentBytesMax         float64           `json:"process_resident_memory_bytes_max"`
	BPFTelemetryDelta        float64           `json:"bpf_telemetry_items_delta"`
	AuditDroppedTotal        float64           `json:"audit_dropped_total_final"`
}

func summarizeSamples(samples []queueSample, baseline queueSample) queueSummary {
	summary := queueSummary{Samples: len(samples)}
	if len(samples) == 0 {
		return summary
	}
	last := samples[len(samples)-1]
	summary.AuditWrites = last.AuditWrites
	summary.AuditDroppedDelta = last.AuditDropped - baseline.AuditDropped
	summary.AuditDroppedTotal = last.AuditDropped
	summary.BPFTelemetryDelta = last.BPFTelemetryItems - baseline.BPFTelemetryItems
	for _, s := range samples {
		if s.AuditWrites != nil {
			summary.AuditWriteSamples++
		}
		if s.AuditDepth > summary.AuditDepthMax {
			summary.AuditDepthMax = s.AuditDepth
		}
		if s.Goroutines > summary.GoroutinesMax {
			summary.GoroutinesMax = s.Goroutines
		}
		if s.ResidentBytes > summary.ResidentBytesMax {
			summary.ResidentBytesMax = s.ResidentBytes
		}
	}
	return summary
}

// shortClass 曲线表头缩写。
func shortClass(name string) string {
	return strings.ReplaceAll(name, "/", "_")
}

// printReport 人读报告（docs/PERF_1000.md 的数据来源）。
func printReport(setup setupResult, wall time.Duration, rows []classRow,
	queue queueSummary, fresh freshnessReport, agents int,
	curve []curveRow, bucketStr string, metricsErrors int64,
) {
	fmt.Println()
	fmt.Println("=== perf1000 report ===")
	fmt.Printf("setup: registered=%d assigned=%d elapsed=%s\n",
		setup.Registered, setup.Assignments, setup.Elapsed.Round(time.Millisecond))
	fmt.Printf("steady window: %s (agents=%d)\n", wall.Round(time.Millisecond), agents)
	fmt.Println()
	fmt.Printf("%-20s %8s %6s %8s %9s %9s %9s %9s %6s\n",
		"class", "reqs", "errs", "qps", "p50", "p95", "p99", "max", "gate")
	for _, row := range rows {
		gate := "-"
		if contains(p99GateClasses, row.Class) {
			if row.Pass {
				gate = "PASS"
			} else {
				gate = "FAIL"
			}
		}
		fmt.Printf("%-20s %8d %6d %8.1f %9s %9s %9s %9s %6s\n",
			row.Class, row.Requests, row.Errors, row.QPS,
			row.P50.Round(time.Microsecond), row.P95.Round(time.Microsecond),
			row.P99.Round(time.Microsecond), row.Max.Round(time.Microsecond), gate)
		if row.Errors > 0 && row.LastErr != "" {
			fmt.Printf("    last error: %s\n", row.LastErr)
		}
	}
	fmt.Println()
	fmt.Printf("curve (%s buckets, per-class p99)\n", bucketStr)
	fmt.Printf("%-8s %7s %8s", "bucket", "reqs", "qps")
	for _, name := range classOrder {
		fmt.Printf(" %14s", shortClass(name))
	}
	fmt.Println()
	for _, row := range curve {
		fmt.Printf("%-8s %7d %8.1f", fmt.Sprintf("%ds", row.Seconds), row.Requests, row.QPS)
		for _, name := range classOrder {
			if ns, ok := row.P99NS[name]; ok {
				fmt.Printf(" %14s", time.Duration(ns).Round(time.Microsecond))
			} else {
				fmt.Printf(" %14s", "-")
			}
		}
		fmt.Println()
	}
	fmt.Println()
	fmt.Printf("queue/资源: audit_depth_max=%.0f audit_dropped(window)=%.0f "+
		"audit_dropped(setup)=%.0f audit_dropped(total)=%.0f "+
		"goroutines_max=%.0f rss_max=%.1fMiB bpf_items_delta=%.0f samples=%d\n",
		queue.AuditDepthMax, queue.AuditDroppedDelta, queue.AuditDroppedBeforeWindow,
		queue.AuditDroppedTotal, queue.GoroutinesMax,
		float64(queue.ResidentBytesMax)/(1<<20), queue.BPFTelemetryDelta, queue.Samples)
	printAuditWrites(queue)
	if metricsErrors > 0 {
		fmt.Printf("WARN: /metrics scrape failed %d time(s); queue/resource metrics may be zero (set METRICS_TOKEN)\n", metricsErrors)
	}
	fmt.Printf("心跳新鲜度: agents=%d age p50=%s p99=%s max=%s (≥180s: %d)\n",
		fresh.Agents, fresh.P50Age.Round(time.Second), fresh.P99Age.Round(time.Second),
		fresh.MaxAge.Round(time.Second), fresh.OfflineLike)
	fmt.Println()
	failed := 0
	for _, row := range rows {
		if contains(p99GateClasses, row.Class) && !row.Pass {
			failed++
			fmt.Printf("GATE FAIL %s p99=%s (≥500ms)\n", row.Class, row.P99.Round(time.Microsecond))
		}
	}
	if failed == 0 {
		fmt.Println("GATE: query/dispatch/asset p99 < 500ms — PASS")
	} else {
		fmt.Printf("GATE: %d class(es) over 500ms — FAIL\n", failed)
	}
}

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

func fatalf(format string, args ...any) {
	fmt.Fprintf(os.Stderr, format+"\n", args...)
	os.Exit(1)
}
