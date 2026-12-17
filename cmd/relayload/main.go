// Command relayload 是中继全链路并发流压测工具（tuxbuddy/manage#20）：
// 以 streams 个并发 HTTP/1.1 长连接持续请求中继入口端口。每个 worker 建立
// 一条 TCP 连接 → relay 入口节点的单条 yamux 会话上保持一条 stream，1000
// 个 worker 即单 yamux 会话 1000 条并发活跃流；随后在各自 stream 上循环
// 发送 keep-alive 请求，统计吞吐与延迟分位。
//
// 用法：
//
//	go run ./cmd/relayload -addr 127.0.0.1:18090 -streams 1000 -duration 10s \
//	  -json-out perf.json
package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type report struct {
	Addr           string             `json:"addr"`
	Path           string             `json:"path"`
	Streams        int                `json:"streams"`
	DurationSec    float64            `json:"duration_sec"`
	RequestsTotal  int64              `json:"requests_total"`
	SuccessTotal   int64              `json:"success_total"`
	ErrorsTotal    int64              `json:"errors_total"`
	ErrorSamples   []string           `json:"error_samples,omitempty"`
	BytesTotal     int64              `json:"bytes_total"`
	ThroughputMBps float64            `json:"throughput_mbps"`
	QPS            float64            `json:"qps"`
	PeakConcurrent int64              `json:"peak_concurrent"`
	DialRetries    int64              `json:"dial_retries_total"`
	LatencyMs      map[string]float64 `json:"latency_ms"`
}

func main() {
	var (
		addr        = flag.String("addr", "127.0.0.1:18090", "relay entry ingress address")
		path        = flag.String("path", "/", "HTTP path to request")
		host        = flag.String("host", "relay-echo", "HTTP Host header")
		streams     = flag.Int("streams", 1000, "concurrent streams (one persistent TCP connection per worker)")
		duration    = flag.Duration("duration", 10*time.Second, "load duration")
		reqTimeout  = flag.Duration("request-timeout", 30*time.Second, "per-request/dial timeout")
		jsonOut     = flag.String("json-out", "", "write machine-readable report to this path")
		dialRetries = flag.Int("dial-retries", 5, "retries per stream when initial TCP dial is reset by the local port proxy")
	)
	flag.Parse()
	if *streams <= 0 {
		*streams = 1
	}
	if *duration <= 0 {
		fmt.Fprintln(os.Stderr, "-duration must be positive")
		os.Exit(2)
	}
	if !strings.HasPrefix(*path, "/") {
		*path = "/" + *path
	}

	var (
		requests atomic.Int64
		success  atomic.Int64
		errors   atomic.Int64
		bytesIn  atomic.Int64
		active   atomic.Int64
		peak     atomic.Int64
		retries  atomic.Int64
		errMu    sync.Mutex
		errs     []string
	)
	updatePeak := func(v int64) {
		for {
			p := peak.Load()
			if v <= p || peak.CompareAndSwap(p, v) {
				return
			}
		}
	}
	recordErr := func(err error) {
		if err == nil {
			return
		}
		errMu.Lock()
		if len(errs) < 20 {
			errs = append(errs, err.Error())
		}
		errMu.Unlock()
	}

	latencies := make([][]time.Duration, *streams)
	startGate := make(chan struct{})
	runGate := make(chan struct{})
	var ready sync.WaitGroup
	ready.Add(*streams)
	var workers sync.WaitGroup
	workers.Add(*streams)

	for i := 0; i < *streams; i++ {
		idx := i
		go func() {
			defer workers.Done()
			<-startGate
			d := net.Dialer{Timeout: *reqTimeout}
			var conn net.Conn
			var err error
			for attempt := 0; attempt <= *dialRetries; attempt++ {
				conn, err = d.Dial("tcp", *addr)
				if err == nil {
					break
				}
				if attempt < *dialRetries {
					retries.Add(1)
					time.Sleep(time.Duration(50*(attempt+1)) * time.Millisecond)
				}
			}
			if err != nil {
				errors.Add(1)
				recordErr(fmt.Errorf("dial: %w", err))
				ready.Done()
				return
			}
			defer conn.Close()
			// 连接建立即建立对应 relay stream（入口 accept 后立即 OPEN）；
			// 占位计数让 peak_concurrent 精确等于已建立的并发 stream 数。
			cur := active.Add(1)
			updatePeak(cur)
			ready.Done()
			<-runGate

			br := bufio.NewReader(conn)
			bw := bufio.NewWriter(conn)
			deadline := time.Now().Add(*duration)
			local := make([]time.Duration, 0, 64)
			for time.Now().Before(deadline) {
				reqStart := time.Now()
				if err := conn.SetDeadline(time.Now().Add(*reqTimeout)); err != nil {
					errors.Add(1)
					recordErr(fmt.Errorf("set deadline: %w", err))
					break
				}
				req := fmt.Sprintf("GET %s HTTP/1.1\r\nHost: %s\r\nUser-Agent: relayload/1.0\r\nConnection: keep-alive\r\n\r\n", *path, *host)
				if _, err := bw.WriteString(req); err != nil {
					errors.Add(1)
					recordErr(fmt.Errorf("write request: %w", err))
					break
				}
				if err := bw.Flush(); err != nil {
					errors.Add(1)
					recordErr(fmt.Errorf("flush request: %w", err))
					break
				}
				resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodGet})
				if err != nil {
					errors.Add(1)
					recordErr(fmt.Errorf("read response: %w", err))
					break
				}
				body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
				_ = resp.Body.Close()
				elapsed := time.Since(reqStart)
				requests.Add(1)
				if err != nil {
					errors.Add(1)
					recordErr(fmt.Errorf("read body: %w", err))
					break
				}
				if resp.StatusCode != http.StatusOK {
					errors.Add(1)
					recordErr(fmt.Errorf("unexpected status %d", resp.StatusCode))
					break
				}
				if !bytes.Contains(body, []byte("relay-echo-ok")) {
					errors.Add(1)
					recordErr(fmt.Errorf("unexpected body %q", truncate(string(body), 80)))
					break
				}
				success.Add(1)
				bytesIn.Add(int64(len(body)))
				local = append(local, elapsed)
			}
			active.Add(-1)
			latencies[idx] = local
		}()
	}
	// 先让全部 worker 建立连接（stream 活跃数=streams），再统一开闸发请求。
	close(startGate)
	ready.Wait()
	wallStart := time.Now()
	close(runGate)
	workers.Wait()
	wall := time.Since(wallStart)

	var all []time.Duration
	for _, chunk := range latencies {
		all = append(all, chunk...)
	}
	sort.Slice(all, func(i, j int) bool { return all[i] < all[j] })

	durSec := wall.Seconds()
	if durSec <= 0 {
		durSec = 0.000001
	}
	rep := report{
		Addr: *addr, Path: *path, Streams: *streams, DurationSec: round3(durSec),
		RequestsTotal: requests.Load(), SuccessTotal: success.Load(),
		ErrorsTotal: errors.Load(), BytesTotal: bytesIn.Load(),
		ThroughputMBps: round2(float64(bytesIn.Load()) * 8 / 1e6 / durSec),
		QPS:            round2(float64(requests.Load()) / durSec),
		PeakConcurrent: peak.Load(),
		DialRetries:    retries.Load(),
		LatencyMs:      latencySummary(all),
	}
	errMu.Lock()
	rep.ErrorSamples = append([]string(nil), errs...)
	errMu.Unlock()

	raw, _ := json.MarshalIndent(rep, "", "  ")
	fmt.Println(string(raw))
	if *jsonOut != "" {
		if err := os.WriteFile(*jsonOut, append(raw, '\n'), 0o644); err != nil {
			fmt.Fprintf(os.Stderr, "write json report: %v\n", err)
			os.Exit(1)
		}
	}
	if rep.ErrorsTotal > 0 || rep.SuccessTotal == 0 {
		os.Exit(1)
	}
}

func latencySummary(sorted []time.Duration) map[string]float64 {
	if len(sorted) == 0 {
		return map[string]float64{}
	}
	pct := func(p float64) float64 {
		if len(sorted) == 1 {
			return round2(float64(sorted[0].Microseconds()) / 1000)
		}
		idx := int(float64(len(sorted)-1) * p)
		if idx < 0 {
			idx = 0
		}
		if idx >= len(sorted) {
			idx = len(sorted) - 1
		}
		return round2(float64(sorted[idx].Microseconds()) / 1000)
	}
	return map[string]float64{
		"min": pct(0), "p50": pct(0.50), "p90": pct(0.90), "p95": pct(0.95),
		"p99": pct(0.99), "max": pct(1),
	}
}

func round2(v float64) float64 {
	return float64(int64(v*100+0.5)) / 100
}

func round3(v float64) float64 {
	return float64(int64(v*1000+0.5)) / 1000
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}
