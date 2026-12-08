// Command loadtest 是 manage-service 的轻量压测工具：登录后按并发循环请求
// 实例列表（读）或指标上报（写），输出 QPS 与延迟分位。
//
// 用法：
//
//	go run ./cmd/loadtest -base http://127.0.0.1:18080 -duration 30s -concurrency 20
//	go run ./cmd/loadtest -agent 3 -agent-token xxx -mode metrics -duration 60s -concurrency 10
package main

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/oekit/concurrency/async"
)

type envelope struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data"`
}

type client struct {
	base       string
	username   string
	password   string
	token      string
	projectID  uint64
	agentID    uint64
	agentToken string
	mode       string
	http       *http.Client
}

func main() {
	var (
		base        = flag.String("base", "http://127.0.0.1:18080", "manage-service 地址")
		username    = flag.String("username", "admin", "登录用户名")
		password    = flag.String("password", os.Getenv("LOADTEST_PASSWORD"), "登录密码")
		projectID   = flag.Uint64("project", 0, "项目 ID；0 表示自动取第一个项目")
		agentID     = flag.Uint64("agent", 0, "指标上报的 agent ID（metrics/mixed 模式必填）")
		agentToken  = flag.String("agent-token", os.Getenv("AGENT_REGISTER_TOKEN"), "agent 共享令牌")
		mode        = flag.String("mode", "read", "read | metrics | mixed")
		duration    = flag.Duration("duration", 30*time.Second, "压测时长")
		concurrency = flag.Int("concurrency", 20, "并发数")
	)
	flag.Parse()
	if *password == "" {
		fmt.Fprintln(os.Stderr, "missing -password or LOADTEST_PASSWORD")
		os.Exit(2)
	}
	if (*mode == "metrics" || *mode == "mixed") && *agentID == 0 {
		fmt.Fprintln(os.Stderr, "-agent is required for metrics/mixed mode")
		os.Exit(2)
	}
	if *concurrency <= 0 {
		*concurrency = 1
	}
	c := &client{
		base: *base, username: *username, password: *password, projectID: *projectID,
		agentID: *agentID, agentToken: *agentToken, mode: *mode,
		http: &http.Client{Timeout: 15 * time.Second},
	}
	if err := c.login(); err != nil {
		fmt.Fprintf(os.Stderr, "login failed: %v\n", err)
		os.Exit(1)
	}
	if c.projectID == 0 {
		projectID, err := c.firstProject()
		if err != nil {
			fmt.Fprintf(os.Stderr, "resolve project failed: %v\n", err)
			os.Exit(1)
		}
		c.projectID = projectID
	}
	fmt.Printf("loadtest base=%s project=%d agent=%d mode=%s concurrency=%d duration=%s\n",
		c.base, c.projectID, c.agentID, c.mode, *concurrency, *duration)

	var (
		requests atomic.Int64
		errors   atomic.Int64
		mu       sync.Mutex
		latency  []time.Duration
	)
	stop := time.Now().Add(*duration)
	startedAt := time.Now()
	var wg sync.WaitGroup
	for i := 0; i < *concurrency; i++ {
		wg.Add(1)
		worker := i
		async.GoSafe(func() {
			defer wg.Done()
			seq := 0
			for time.Now().Before(stop) {
				start := time.Now()
				var err error
				switch c.mode {
				case "metrics":
					err = c.pushMetrics(worker, seq)
				case "mixed":
					if seq%2 == 0 {
						err = c.listInstances()
					} else {
						err = c.pushMetrics(worker, seq)
					}
				default:
					err = c.listInstances()
				}
				elapsed := time.Since(start)
				requests.Add(1)
				if err != nil {
					errors.Add(1)
				}
				mu.Lock()
				latency = append(latency, elapsed)
				mu.Unlock()
				seq++
			}
		})
	}
	wg.Wait()
	report(requests.Load(), errors.Load(), latency, time.Since(startedAt))
}

func (c *client) login() error {
	body, _ := json.Marshal(map[string]string{"username": c.username, "password": c.password})
	resp, err := c.http.Post(c.base+"/api/v1/auth/login", "application/json", bytes.NewReader(body))
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	var env envelope
	if err := json.Unmarshal(raw, &env); err != nil {
		return fmt.Errorf("decode login: %w", err)
	}
	if env.Code != 0 {
		return fmt.Errorf("login: %s", env.Message)
	}
	var payload struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(env.Data, &payload); err != nil || payload.Token == "" {
		return fmt.Errorf("login token missing")
	}
	c.token = payload.Token
	return nil
}

func (c *client) firstProject() (uint64, error) {
	resp, err := c.do(http.MethodGet, "/api/v1/projects?page=1&page_size=1", nil, false)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	var env struct {
		Code int `json:"code"`
		Data struct {
			List []struct {
				ID uint64 `json:"id"`
			} `json:"list"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &env); err != nil || env.Code != 0 || len(env.Data.List) == 0 {
		return 0, fmt.Errorf("no project available")
	}
	return env.Data.List[0].ID, nil
}

func (c *client) listInstances() error {
	resp, err := c.do(http.MethodGet,
		fmt.Sprintf("/api/v1/projects/%d/instances?page=1&page_size=20", c.projectID), nil, false)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<20))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("status %d", resp.StatusCode)
	}
	return nil
}

func (c *client) pushMetrics(worker, seq int) error {
	now := time.Now().Unix()
	samples := make([]map[string]any, 0, 6)
	names := []string{"cpu_usage", "load1", "mem_usage", "disk_usage", "net_rx_bytes", "net_tx_bytes"}
	for index, name := range names {
		samples = append(samples, map[string]any{
			"metric": name,
			"value":  float64((worker*7+seq+index)%100) / 10,
			"ts":     now,
		})
	}
	body, _ := json.Marshal(map[string]any{"samples": samples})
	resp, err := c.do(http.MethodPost, fmt.Sprintf("/api/v1/agents/%d/metrics", c.agentID), body, true)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("status %d", resp.StatusCode)
	}
	return nil
}

func (c *client) do(method, path string, body []byte, agent bool) (*http.Response, error) {
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequest(method, c.base+path, reader)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if agent {
		req.Header.Set("X-Agent-Token", c.agentToken)
	} else {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	return c.http.Do(req)
}

func report(total, errors int64, latency []time.Duration, wall time.Duration) {
	if len(latency) == 0 {
		fmt.Println("no requests completed")
		return
	}
	sort.Slice(latency, func(i, j int) bool { return latency[i] < latency[j] })
	percentile := func(p float64) time.Duration {
		index := int(float64(len(latency)-1) * p)
		return latency[index]
	}
	var sum time.Duration
	for _, value := range latency {
		sum += value
	}
	qps := float64(total)
	if wall > 0 {
		qps /= wall.Seconds()
	}
	fmt.Printf("requests=%d errors=%d qps=%.1f avg=%s p50=%s p95=%s p99=%s max=%s\n",
		total, errors, qps,
		(sum / time.Duration(len(latency))).Round(time.Millisecond),
		percentile(0.50).Round(time.Millisecond), percentile(0.95).Round(time.Millisecond),
		percentile(0.99).Round(time.Millisecond), latency[len(latency)-1].Round(time.Millisecond))
}
