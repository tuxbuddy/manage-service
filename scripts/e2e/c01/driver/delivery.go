//go:build c01lab

// The three requests are made only to the disposable lab using the pinned
// simulator's registered identities. No real agent or execution is involved.
package main

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"time"
)

var errWithheld = errors.New("controlled omission")

type omitTransport struct {
	inner      http.RoundTripper
	beforeSend bool
	status     int
	calls      int
}

func (o *omitTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	o.calls++
	if o.beforeSend {
		if r.Body != nil {
			_ = r.Body.Close()
		}
		return nil, errWithheld
	}
	response, err := o.inner.RoundTrip(r)
	if err != nil {
		return nil, err
	}
	defer func() { _ = response.Body.Close() }()
	if _, err = io.Copy(io.Discard, response.Body); err != nil {
		return nil, err
	}
	o.status = response.StatusCode
	return nil, errWithheld
}

// Either discard one successful HTTP response before the caller can decode it,
// or hold back a result before it leaves the simulated agent. Never resubmit it.
func omit(a api, mode authMode, method, path string, body any, beforeSend bool) {
	client := *a.client
	o := &omitTransport{inner: client.Transport, beforeSend: beforeSend}
	if o.inner == nil {
		o.inner = http.DefaultTransport
	}
	client.Transport = o
	a.client = &client
	expected := http.StatusOK
	if beforeSend {
		expected = 0
	}
	if err := a.call(mode, method, path, body, nil); !errors.Is(err, errWithheld) || o.calls != 1 || o.status != expected {
		fatalf("did not observe the prescribed omission: calls=%d, status=%d", o.calls, o.status)
	}
}

func place(p *controls, label string) sample {
	user := p.user
	user.requestID = "c01-" + label
	path := fmt.Sprintf("/api/v1/projects/%d/ops-tasks", p.project)
	body := map[string]any{"action": "config_fetch", "agent_ids": []uint64{p.node},
		"payload": map[string]string{"simulation": "delivery", "request": user.requestID}}
	var x sample
	if label == "lost-create" {
		omit(user, authJWT, http.MethodPost, path, body, false)
		p.log("create-response-omitted", x, "HTTP 200")
	} else {
		var v controlView
		err := user.call(authJWT, http.MethodPost, path, body, &v)
		if err != nil || v.Task.ID == 0 || v.Task.Attempt != 1 || len(v.Task.Targets) != 1 || v.Task.Targets[0].Agent != p.node || v.Task.Targets[0].ID == 0 {
			fatalf("unexpected creation result for %s", label)
		}
		x = sample{v.Task.ID, v.Task.Attempt, v.Task.Targets[0].ID}
		p.log(label, x, "created")
	}
	path = fmt.Sprintf("/api/v1/agents/%d/ops-tasks?limit=5", p.node)
	if label == "lost-pull" {
		omit(p.agent, authAgent, http.MethodGet, path, nil, false)
		p.log("pull-response-omitted", x, "HTTP 200")
		return x
	}
	var result struct {
		List []struct {
			ID      uint64                               `json:"task_id"`
			Attempt int                                  `json:"attempt_id"`
			Target  uint64                               `json:"target_id"`
			Action  string                               `json:"action"`
			Payload struct{ Simulation, Request string } `json:"payload"`
		} `json:"list"`
	}
	if err := p.agent.call(authAgent, http.MethodGet, path, nil, &result); err != nil || len(result.List) != 1 {
		fatalf("missing or extra control delivery")
	}
	t := result.List[0]
	item := sample{t.ID, t.Attempt, t.Target}
	if t.Action != "config_fetch" || t.ID == 0 || t.Attempt != 1 || t.Target == 0 ||
		t.Payload.Simulation != "delivery" || t.Payload.Request != user.requestID || (x.task != 0 && x != item) {
		fatalf("mismatched task identity")
	}
	p.log(label+"-received", item, "received")
	effect(t.ID, t.Attempt, p.node, t.Target, false)
	return item
}

func refuse(p *controls, x sample, label string) {
	a := p.user
	a.requestID = "c01-" + label
	err := a.call(authJWT, http.MethodPost, fmt.Sprintf("/api/v1/ops-tasks/%d/retry", x.task), map[string]any{}, nil)
	if err != httpStatus(409) {
		fatalf("unknown retry not rejected")
	}
	p.log(label, x, "HTTP 409")
}

func runDelivery(a *api, s setupResult, c loadConfig) error {
	if a.base != "http://edge:18080" || len(s.nodes) != 12 {
		return errors.New("unexpected delivery environment")
	}
	var err error
	journal, err = os.OpenFile("/out/effects.tsv", os.O_CREATE|os.O_EXCL|os.O_WRONLY|os.O_APPEND, 0600)
	if err != nil {
		return err
	}
	defer func() { _ = journal.Close() }()
	events := newCSV("controls.csv")
	line(events, "at_us", "event", "task", "attempt", "agent", "target", "status")
	client := func(n int) *controls {
		p := &controls{user: *a, agent: *a, node: s.nodes[n].ID, project: c.project, events: events}
		p.agent.agentToken = s.nodes[n].token
		return p
	}
	creator, withoutDelivery, withoutReceipt := client(0), client(1), client(2)
	recovered := place(creator, "lost-create")
	creator.result(recovered, "success")
	creator.read(recovered, "create-confirm", true)
	x := place(withoutDelivery, "lost-pull")
	y := place(withoutReceipt, "lost-result")
	omit(withoutReceipt.agent, authAgent, http.MethodPost,
		fmt.Sprintf("/api/v1/agents/%d/ops-tasks/%d/result", withoutReceipt.node, y.target),
		map[string]string{"status": "success", "message": "withheld test receipt"}, true)
	withoutReceipt.log("result-withheld", y, "not sent")
	if err = journal.Sync(); err != nil {
		return err
	}
	withoutDelivery.read(x, "pull-initial", false)
	withoutReceipt.read(y, "receipt-initial", false)
	signal("ready-loss", "three cases")
	deadline := time.Now().Add(30 * time.Second)
	for {
		if _, e := os.Stat("/out/resume"); e == nil {
			break
		}
		if time.Now().After(deadline) {
			return errors.New("expected a stopped process")
		}
		time.Sleep(100 * time.Millisecond)
	}
	time.Sleep(120 * time.Second)
	withoutDelivery.read(x, "pull-120s", false)
	withoutReceipt.read(y, "receipt-120s", false)
	time.Sleep(530 * time.Second)
	deadline = time.Now().Add(180 * time.Second)
	for {
		left := withoutDelivery.read(x, "pull-wait", false)
		right := withoutReceipt.read(y, "receipt-wait", false)
		if left == "unknown/unknown" && right == "unknown/unknown" {
			break
		}
		if time.Now().After(deadline) {
			return errors.New("no timeout")
		}
		time.Sleep(3 * time.Second)
	}
	refuse(withoutDelivery, x, "pull-blocked")
	refuse(withoutReceipt, y, "receipt-blocked")
	withoutDelivery.read(x, "pull-reconcile", true)
	withoutReceipt.read(y, "receipt-reconcile", true)
	// Return the retained result only. No second execution, including after timeout.
	withoutReceipt.result(y, "success")
	withoutReceipt.read(y, "receipt-final", true)
	withoutDelivery.read(x, "pull-final", true)
	return nil
}
