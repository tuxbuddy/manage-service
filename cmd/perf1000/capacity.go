package main

import (
	"encoding/json"
	"fmt"
	"math/rand"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"
)

type loadConfig struct {
	project                                              uint64
	heartbeat, metrics, telemetry, task, console, bucket time.Duration
	workers                                              int
}

type window struct {
	Name      string        `json:"name"`
	Duration  time.Duration `json:"duration_ns"`
	Terminals bool          `json:"terminals"`
	Burst     bool          `json:"burst"`
	Drain     bool          `json:"drain"`
}

type measurement struct {
	window
	Start        time.Time       `json:"start"`
	Wall         time.Duration   `json:"wall_ns"`
	Classes      []classRow      `json:"classes"`
	Curve        []curveRow      `json:"curve"`
	Fresh        freshnessReport `json:"freshness"`
	Queue        queueSummary    `json:"queue"`
	Baseline     queueSample     `json:"baseline"`
	Samples      []queueSample   `json:"samples"`
	ScrapeErrors int64           `json:"scrape_errors"`
}

// 隔离档位只面向新建空库。生成的凭据只留在相应节点的内存中。
func (a *api) newProject() (uint64, error) {
	var agents struct {
		List  []agentRef `json:"list"`
		Total *int       `json:"total"`
	}
	if err := a.call(authJWT, http.MethodGet, "/api/v1/agents?page=1&page_size=1", nil, &agents); err != nil {
		return 0, err
	}
	if agents.Total == nil || *agents.Total != 0 || len(agents.List) != 0 {
		return 0, fmt.Errorf("expected an empty agent inventory")
	}
	var p struct {
		Project struct {
			ID uint64 `json:"id"`
		} `json:"project"`
	}
	err := a.call(authJWT, http.MethodPost, "/api/v1/projects", map[string]string{"name": "perf1000-capacity"}, &p)
	if err != nil {
		return 0, err
	}
	if p.Project.ID == 0 {
		return 0, fmt.Errorf("no project ID")
	}
	return p.Project.ID, nil
}

func (s setupResult) validate(requireToken bool) error {
	seen := map[uint64]bool{}
	for _, n := range s.nodes {
		if n.ID == 0 || seen[n.ID] || (requireToken && n.token == "") {
			return fmt.Errorf("missing or duplicate identity")
		}
		seen[n.ID] = true
	}
	return nil
}

func runCapacity(a *api, s setupResult, c loadConfig, steady time.Duration, pre queueSample, out string) error {
	ledger := &taskLedger{Run: fmt.Sprintf("perf1000-%x", time.Now().UnixNano())}
	report := struct {
		Setup   setupResult    `json:"setup"`
		Pre     queueSample    `json:"pre_setup"`
		Params  map[string]any `json:"params"`
		Windows []measurement  `json:"windows"`
		Tasks   *taskLedger    `json:"tasks"`
	}{s, pre, map[string]any{
		"project_id": c.project, "heartbeat": c.heartbeat.String(), "metrics": c.metrics.String(),
		"telemetry": c.telemetry.String(), "task": c.task.String(), "console": c.console.String(),
		"workers": c.workers, "bucket": c.bucket.String(), "terminal_idle": "2s", "task_targets": min(10, len(s.nodes)),
	}, nil, ledger}
	for _, w := range []window{
		{Name: "warmup", Duration: 2 * c.heartbeat},
		{Name: "steady", Duration: steady},
		{Name: "terminal-off", Duration: 2 * c.heartbeat},
		{Name: "idle-terminal", Duration: 2 * c.heartbeat, Terminals: true},
		{Name: "recovery", Duration: 2 * c.heartbeat, Drain: true},
		{Name: "burst", Duration: c.heartbeat, Burst: true},
		{Name: "drain", Duration: 2 * c.heartbeat, Drain: true},
	} {
		fmt.Printf("phase: %s %s %s\n", w.Name, w.Duration, time.Now().UTC().Format(time.RFC3339))
		v := runWindow(a, s, c, w, ledger)
		report.Windows = append(report.Windows, v)
		fmt.Printf("phase: %s done wall=%v samples=%d gaps=%d fresh=%d drops=%.0f tasks=%d receipts=%d\n",
			w.Name, v.Wall, len(v.Samples), v.ScrapeErrors, v.Fresh.Agents, v.Queue.AuditDroppedDelta, len(ledger.Created), len(ledger.Receipts))
		raw, err := json.Marshal(report)
		if err != nil {
			return err
		}
		if err = os.WriteFile(out+".tmp", append(raw, '\n'), 0600); err != nil {
			return err
		}
		if err = os.Rename(out+".tmp", out); err != nil {
			return err
		}
	}
	return nil
}

// 只发出到期且属于本窗口的请求。慢请求跳过过期拍，实际请求数和尾部排空时间均留档。
func runWindow(a *api, s setupResult, c loadConfig, w window, ledger *taskLedger) measurement {
	v := measurement{window: w}
	rec := newRecorder()
	rec.bucket = c.bucket
	sample := func() {
		if q, err := a.scrapeMetrics(); err == nil {
			v.Samples = append(v.Samples, q)
		} else {
			v.ScrapeErrors++
		}
	}
	sample()
	if len(v.Samples) > 0 {
		v.Baseline = v.Samples[0]
	}
	v.Start = time.Now().UTC()
	rec.windowStart = time.Now()
	end := rec.windowStart.Add(w.Duration)
	var wg sync.WaitGroup
	every := func(offset, interval time.Duration, f func()) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for next := rec.windowStart.Add(offset); next.Before(end); {
				time.Sleep(time.Until(next))
				if !time.Now().Before(end) {
					return
				}
				f()
				next = next.Add(interval)
				if interval == 0 {
					next = time.Now()
				} else if lag := time.Since(next); lag > 0 {
					next = next.Add((lag/interval + 1) * interval)
				}
			}
		}()
	}
	every(5*time.Second, 5*time.Second, sample)
	for i, n := range s.nodes {
		node := *a
		if n.token != "" {
			node.agentToken = n.token
		}
		offset := func(d time.Duration) time.Duration {
			if w.Burst {
				return 0
			}
			return d * time.Duration(i) / time.Duration(len(s.nodes))
		}
		prefix := fmt.Sprintf("/api/v1/agents/%d/", n.ID)
		every(offset(c.heartbeat), c.heartbeat, func() {
			_ = rec.measure("ingest/heartbeat", func() error {
				return node.call(authAgent, http.MethodPost, prefix+"heartbeat", heartbeatBody(), nil)
			})
			pullTasks(&node, rec, ledger, n.ID, prefix)
		})
		if w.Drain {
			continue
		}
		every(offset(c.metrics), c.metrics, func() {
			body := metricsBody(i, i)
			_ = rec.measure("ingest/metrics", func() error { return node.call(authAgent, http.MethodPost, prefix+"metrics", body, nil) })
		})
		every(offset(c.telemetry), c.telemetry, func() {
			raw := telemetryBody(i)
			_ = rec.measure("ingest/telemetry", func() error { return node.call(authAgent, http.MethodPost, prefix+"plugin-data", raw, nil) })
		})
		if w.Terminals {
			every(offset(2*time.Second), 2*time.Second, func() {
				_ = rec.measure("terminal/idle", func() error {
					return node.call(authAgent, http.MethodGet, prefix+"terminal-work?limit=5", nil, nil)
				})
			})
		}
	}
	if !w.Drain {
		for worker := range c.workers {
			rng := rand.New(rand.NewSource(int64(worker) + 7))
			i := 0
			every(0, c.console, func() {
				class := []string{"query/instances", "query/overview", "asset/inventory", "asset/packages"}[i%4]
				i++
				path := fmt.Sprintf("/api/v1/projects/%d/%s", c.project, strings.TrimPrefix(class, "query/"))
				if strings.HasPrefix(class, "asset/") {
					path = fmt.Sprintf("/api/v1/agents/%d/%s", s.nodes[rng.Intn(len(s.nodes))].ID, strings.TrimPrefix(class, "asset/"))
				}
				if class == "query/instances" || class == "asset/packages" {
					path += "?page=1&page_size=20"
				}
				_ = rec.measure(class, func() error { return a.call(authJWT, http.MethodGet, path, nil, nil) })
			})
		}
		rng := rand.New(rand.NewSource(99))
		every(0, c.task, func() {
			targets := make([]uint64, 0, min(len(s.nodes), 10))
			for _, i := range rng.Perm(len(s.nodes))[:cap(targets)] {
				targets = append(targets, s.nodes[i].ID)
			}
			createTask(a, rec, ledger, w.Name, c.project, targets)
		})
	}
	time.Sleep(time.Until(end))
	wg.Wait()
	v.Wall = time.Since(rec.windowStart)
	sample()
	v.Queue = summarizeSamples(v.Samples, v.Baseline)
	v.Fresh = freshness(a)
	v.Classes = rec.rows(v.Wall)
	v.Curve = rec.curve(c.bucket)
	return v
}
