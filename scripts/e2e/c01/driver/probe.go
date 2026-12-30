//go:build c01lab

// Compiled only in a temporary copy of the pinned B01 simulator.
package main

import (
	"encoding/csv"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"time"
)

var journal *os.File
var boundary sync.Once

// One unconditional line per local effect. Never suppress a second delivery.
func effect(id uint64, attempt int, agent, target uint64, canHold bool) {
	now := time.Now().UnixMicro()
	if _, err := fmt.Fprintf(journal, "%d\t%d\t%d\t%d\t%d\n", now, id, attempt, agent, target); err != nil {
		fatalf("append effect failed")
	}
	if !canHold {
		return
	}
	if _, err := os.Stat("/out/armed"); err == nil {
		selected := false
		boundary.Do(func() { selected = true })
		if !selected {
			return
		}
		if err := journal.Sync(); err != nil {
			fatalf("effect sync")
		}
		signal("held", fmt.Sprintf("%d\t%d\t%d\t%d\t%d", now, id, attempt, agent, target))
		for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); {
			if _, err := os.Stat("/out/resume"); err == nil {
				signal("resumed", strconv.FormatInt(time.Now().UnixMicro(), 10))
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		fatalf("fault injection did not release held receipt")
	}
}

func signal(name, value string) {
	path := filepath.Join("/out", name)
	if os.WriteFile(path+".tmp", []byte(value+"\n"), 0600) != nil || os.Rename(path+".tmp", path) != nil {
		fatalf("cannot write marker")
	}
}
func newCSV(name string) *csv.Writer {
	f, e := os.OpenFile("/out/"+name, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0600)
	if e != nil {
		fatalf("cannot create observer file")
	}
	return csv.NewWriter(f)
}
func line(w *csv.Writer, values ...any) {
	row := make([]string, len(values))
	for i, v := range values {
		row[i] = fmt.Sprint(v)
	}
	if w.Write(row) != nil {
		fatalf("cannot write observer row")
	}
	w.Flush()
	if w.Error() != nil {
		fatalf("observer flush failed")
	}
}

// Record the client-visible result, independently of the LB's own health state.
func observe(a *api) func() {
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(4)
	go func() {
		defer wg.Done()
		w := newCSV("availability.csv")
		line(w, "start_us", "end_us", "status", "replica")
		c := &http.Client{Timeout: 2 * time.Second}
		t := time.NewTicker(time.Second / 10)
		defer t.Stop()
		for {
			select {
			case <-stop:
				return
			case <-t.C:
			}
			start := time.Now().UnixMicro()
			status, member := 0, "-"
			r, e := c.Get(a.base + "/health")
			if e == nil {
				_, err := io.Copy(io.Discard, r.Body)
				_ = r.Body.Close()
				if err == nil {
					status = r.StatusCode
					member = r.Header.Get("X-C01-Replica")
				}
			}
			line(w, start, time.Now().UnixMicro(), status, member)
		}
	}()
	for _, host := range []string{"r1", "r2", "r3"} {
		go func() {
			defer wg.Done()
			client := newAPI("http://" + host + ":18080")
			client.client.Timeout = 3 * time.Second
			w := newCSV(host + ".csv")
			line(w, "at_us", "available", "audit_depth", "dropped_total", "rss_bytes", "accepted", "duplicate", "stale")
			t := time.NewTicker(5 * time.Second)
			defer t.Stop()
			for {
				start := time.Now().UnixMicro()
				s, err := client.scrapeMetrics()
				if err != nil {
					line(w, start, 0, "", "", "", "", "", "")
				} else {
					line(w, start, 1, int64(s.AuditDepth), int64(s.AuditDropped), int64(s.ResidentBytes), int64(s.Accepted), int64(s.Duplicates), int64(s.Stale))
				}
				select {
				case <-stop:
					return
				case <-t.C:
				}
			}
		}()
	}
	return func() { close(stop); wg.Wait() }
}

type controlView struct {
	Task struct {
		ID      uint64 `json:"id"`
		Attempt int    `json:"attempt_id"`
		Status  string `json:"status"`
		Targets []struct {
			ID     uint64
			Agent  uint64 `json:"agent_id"`
			Status string
		} `json:"targets"`
	} `json:"task"`
}
type sample struct {
	task    uint64
	attempt int
	target  uint64
}
type controls struct {
	user, agent   api
	node, project uint64
	first, late   sample
	events        *csv.Writer
	done          chan struct{}
}

func (p *controls) log(stage string, x sample, state string) {
	line(p.events, time.Now().UnixMicro(), stage, x.task, x.attempt, p.node, x.target, state)
}
func (p *controls) order(label string, prior uint64) sample {
	a := p.user
	a.requestID = "c01-" + label
	path := fmt.Sprintf("/api/v1/projects/%d/ops-tasks", p.project)
	var body any = map[string]any{"action": "config_fetch", "agent_ids": []uint64{p.node}, "payload": map[string]string{"simulation": "c01-proof"}}
	if prior > 0 {
		path = fmt.Sprintf("/api/v1/ops-tasks/%d/retry", prior)
		body = map[string]any{}
	}
	var v controlView
	if err := a.call(authJWT, http.MethodPost, path, body, &v); err != nil {
		fatalf("control %s failed: %v", label, err)
	}
	var tasks struct {
		List []struct {
			ID      uint64 `json:"task_id"`
			Attempt int    `json:"attempt_id"`
			Target  uint64 `json:"target_id"`
			Action  string `json:"action"`
			Payload struct {
				Simulation string `json:"simulation"`
			} `json:"payload"`
		} `json:"list"`
	}
	err := p.agent.call(authAgent, http.MethodGet, fmt.Sprintf("/api/v1/agents/%d/ops-tasks?limit=5", p.node), nil, &tasks)
	if err != nil || len(tasks.List) != 1 {
		fatalf("unexpected probe delivery count %d", len(tasks.List))
	}
	t := tasks.List[0]
	if t.ID == 0 || t.ID != v.Task.ID || t.Attempt < 1 || t.Attempt != v.Task.Attempt || t.Target == 0 || t.Action != "config_fetch" || t.Payload.Simulation != "c01-proof" {
		fatalf("refusing unexpected control")
	}
	x := sample{t.ID, t.Attempt, t.Target}
	p.log(label, x, "received")
	return x
}
func (p *controls) result(x sample, status string) {
	if err := p.agent.call(authAgent, http.MethodPost, fmt.Sprintf("/api/v1/agents/%d/ops-tasks/%d/result", p.node, x.target), map[string]string{"status": status, "message": "local lab receipt"}, nil); err != nil {
		fatalf("probe callback failed: %v", err)
	}
	p.log("result", x, status)
}
func (p *controls) read(x sample, label string, reconcile bool) string {
	var v controlView
	a := p.user
	method, path := http.MethodGet, fmt.Sprintf("/api/v1/ops-tasks/%d", x.task)
	var body any
	if reconcile {
		method = http.MethodPost
		path = fmt.Sprintf("/api/v1/tasks/ops/%d/reconcile", x.task)
		a.requestID = "c01-" + label
		body = map[string]any{}
	}
	if err := a.call(authJWT, method, path, body, &v); err != nil {
		fatalf("probe view %s: %v", label, err)
	}
	t := v.Task
	if t.ID != x.task || t.Attempt != x.attempt || len(t.Targets) != 1 || t.Targets[0].ID != x.target || t.Targets[0].Agent != p.node {
		fatalf("wrong probe identity")
	}
	state := t.Status + "/" + t.Targets[0].Status
	p.log(label, x, state)
	return state
}
func (p *controls) recoverLate(smoke bool) {
	defer close(p.done)
	x := p.late
	if !smoke {
		time.Sleep(650 * time.Second)
		stop := time.Now().Add(145 * time.Second)
		for p.read(x, "wait", false) != "unknown/unknown" {
			if time.Now().After(stop) {
				fatalf("unknown not observed")
			}
			time.Sleep(2 * time.Second)
		}
		a := p.user
		a.requestID = "c01-blocked"
		err := a.call(authJWT, http.MethodPost, fmt.Sprintf("/api/v1/ops-tasks/%d/retry", x.task), map[string]any{}, nil)
		if err != httpStatus(409) && fmt.Sprint(err) != "business code 1005" {
			fatalf("retry of uncertain outcome was not refused as conflict: %v", err)
		}
		p.log("blocked", x, err.Error())
		p.read(x, "pre-late", true)
	} else {
		time.Sleep(15 * time.Second)
	}
	p.result(x, "success")
	p.read(x, "post-late", true)
}
func beginControls(a *api, node agentRef, project uint64, smoke bool) *controls {
	var err error
	journal, err = os.OpenFile("/out/effects.tsv", os.O_CREATE|os.O_EXCL|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		fatalf("cannot start journal")
	}
	p := &controls{user: *a, agent: *a, node: node.ID, project: project, events: newCSV("controls.csv"), done: make(chan struct{})}
	p.agent.agentToken = node.token
	line(p.events, "at_us", "event", "task", "attempt", "agent", "target", "status")
	p.first = p.order("failed", 0)
	p.result(p.first, "failed") // Deliberate refusal before a local effect.
	p.read(p.first, "initial", false)
	p.late = p.order("late", 0)
	effect(p.late.task, p.late.attempt, node.ID, p.late.target, false)
	go p.recoverLate(smoke)
	return p
}
func (p *controls) finish() {
	<-p.done
	next := p.order("retry", p.first.task)
	if next.task == p.first.task || next.attempt != p.first.attempt+1 {
		fatalf("wrong retry generation")
	}
	effect(next.task, next.attempt, p.node, next.target, false)
	p.result(next, "success")
	p.read(next, "post-retry", false)
	if journal.Sync() != nil || journal.Close() != nil {
		fatalf("journal flush failed")
	}
}
