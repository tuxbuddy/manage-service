package main

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/pem"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	tuxbuddy "github.com/tuxbuddy/manage-service/sdk"
)

func TestHostCommand(t *testing.T) {
	key := "msk_" + strings.Repeat("a", 43)
	var calls atomic.Int32
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Header.Get("X-API-Key") != key || r.Header.Get("Authorization") != "" || r.URL.Path != "/api/v1/agent-observations" {
			t.Error("credential or route mismatch")
		}
		if r.URL.Query().Get("project_id") != "7" {
			w.Header().Set("X-Request-Id", "trace-7")
			w.WriteHeader(403)
			_, _ = w.Write([]byte(`{"code":1003,"message":"private detail"}`))
			return
		}
		now := time.Now().Unix()
		a := tuxbuddy.Observation{ID: 41, ProjectID: 7, ClusterID: 2, AgentUUID: "node-a", Arch: "x86_64", Status: "allowed", AgentInstalled: true, Online: true, LastSeenAt: now}
		items := []tuxbuddy.Observation{a}
		if r.URL.Query().Get("agent_ids") == "41,42" {
			b := a
			b.ID = 42
			b.AgentUUID = "node-b"
			b.Arch = "aarch64"
			b.LastSeenAt = now - 300
			items = append(items, b)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": tuxbuddy.Snapshot{SchemaVersion: 1, ProjectID: 7, ObservedAt: now, Items: items}})
	}))
	defer s.Close()
	env := map[string]string{"TUXBUDDY_URL": s.URL, "TUXBUDDY_API_KEY": key, "FUXI_TARGET_ENV": "dev"}
	test := func(rc int, input string, args ...string) output {
		t.Helper()
		var buf bytes.Buffer
		code := run(t.Context(), args, func(k string) string { return env[k] }, strings.NewReader(input), &buf)
		var res output
		if code != rc || json.Unmarshal(buf.Bytes(), &res) != nil || res.Ready != (rc == 0) || res.Kind != "host_preflight" ||
			strings.Contains(buf.String(), key) || strings.Contains(buf.String(), "private detail") || strings.Contains(buf.String(), "node-a") {
			t.Fatalf("rc=%d expected=%d, invalid or unsafe output", code, rc)
		}
		return res
	}
	r := test(0, "", "-loopback-http", "-project", "7", "-agents", "41")
	if r.ValidUntil == 0 || r.Results[0].Reason != tuxbuddy.Ready {
		t.Fatal("successful result missing expiry")
	}
	r = test(2, "", "-loopback-http", "-plan", "../../examples/hosts.json")
	if r.ValidUntil != 0 || len(r.Results) != 2 || r.Results[1].Reason != tuxbuddy.StaleHeartbeat {
		t.Fatal("unexpected heartbeat result")
	}
	r = test(2, "", "-loopback-http", "-fuxi", "../../examples/fuxi.json")
	if len(r.Units) != 2 || r.Skipped != 1 || r.Environment != "dev" {
		t.Fatal("missing coverage information")
	}
	delete(env, "TUXBUDDY_API_KEY")
	env["TUXBUDDY_TOKEN"] = key
	test(0, "", "-loopback-http", "-fuxi", "../../examples/fuxi.json", "-unit", "worker")
	delete(env, "TUXBUDDY_TOKEN")
	file := filepath.Join(t.TempDir(), "key")
	if err := os.WriteFile(file, []byte(key+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	env["TUXBUDDY_API_KEY_FILE"] = file
	test(0, `{"project_id":7,"targets":[{"agent_id":41}]}`, "-loopback-http", "-plan", "-")
	r = test(1, "", "-loopback-http", "-project", "9", "-agents", "41")
	if r.Error != "forbidden" || r.Code != 1003 || r.Status != 403 || r.TraceID != "trace-7" {
		t.Fatal("service diagnostics missing")
	}
	before := calls.Load()
	env["FUXI_TARGET_ENV"] = "prod"
	test(1, "", "-loopback-http", "-fuxi", "../../examples/fuxi.json")
	test(1, `{"project_id":7,"targets":[{"agent_id":41}],"url":"https://invalid"}`, "-loopback-http", "-plan", "-")
	for _, flags := range [][]string{
		{}, {"-plan", "-", "-fuxi", "-"}, {"-unit", "abc"}, {"-project", "7", "-agents", "41"},
		{"-loopback-http", "-project", "7", "-agents", "41,41"}, {"-loopback-http", "-project", "7", "-agents", "bad"},
		{"-api-key", key}, {"-plan", "missing.json"}, {"-agents", "01"}, {"-version", "extra"},
	} {
		test(1, "", flags...)
	}
	env["TUXBUDDY_TOKEN"] = "human bearer"
	test(1, "", "-loopback-http", "-project", "7", "-agents", "41")
	delete(env, "TUXBUDDY_API_KEY_FILE")
	test(1, "", "-loopback-http", "-project", "7", "-agents", "41")
	if calls.Load() != before {
		t.Fatal("invalid input reached service")
	}
}

func TestCLIHelpAndErrors(t *testing.T) {
	for _, arg := range []string{"-help", "-version"} {
		var b bytes.Buffer
		if run(t.Context(), []string{arg}, nil, nil, &b) != 0 || b.Len() == 0 {
			t.Fatal("missing help or version")
		}
	}
	for err, want := range map[error]string{
		context.Canceled: "canceled", context.DeadlineExceeded: "deadline_exceeded", tuxbuddy.ErrCredential: "credential",
		tuxbuddy.ErrRateLimited: "rate_limited", tuxbuddy.ErrInvalidResponse: "invalid_response", tuxbuddy.ErrNotFound: "not_found",
		tuxbuddy.ErrUnauthorized: "unauthorized", errors.New("do not print"): "unavailable",
	} {
		if got := category(err); got != want {
			t.Errorf("%s / %s", got, want)
		}
	}
}

func TestCLIPrivateCA(t *testing.T) {
	var hits atomic.Int32
	s := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		now := time.Now().Unix()
		_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": tuxbuddy.Snapshot{
			SchemaVersion: 1, ProjectID: 7, ObservedAt: now, Items: []tuxbuddy.Observation{{
				ID: 41, ProjectID: 7, Status: "allowed", AgentInstalled: true, Online: true, LastSeenAt: now,
			}},
		}})
	}))
	defer s.Close()
	file := filepath.Join(t.TempDir(), "private.pem")
	ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: s.Certificate().Raw})
	if err := os.WriteFile(file, ca, 0600); err != nil {
		t.Fatal(err)
	}
	vars := map[string]string{"TUXBUDDY_API_KEY": "msk_" + strings.Repeat("c", 43), "TUXBUDDY_URL": s.URL}
	invoke := func() int {
		var out bytes.Buffer
		return run(t.Context(), []string{"-project", "7", "-agents", "41"}, func(k string) string { return vars[k] }, nil, &out)
	}
	if invoke() != 1 || hits.Load() != 0 {
		t.Fatal("untrusted certificate reached application")
	}
	vars["TUXBUDDY_CA_FILE"] = file
	if invoke() != 0 || hits.Load() != 1 {
		t.Fatal("trusted CA did not enable HTTPS request")
	}
}

func TestProjectKeyBatchAndBindings(t *testing.T) {
	keys := map[string]string{"7": "msk_" + strings.Repeat("a", 43), "8": "msk_" + strings.Repeat("b", 43)}
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		project := r.URL.Query().Get("project_id")
		if r.Header.Get("X-API-Key") != keys[project] || keys[project] == "" {
			t.Error("project key mismatch")
			w.WriteHeader(403)
			return
		}
		now := time.Now().Unix()
		v := tuxbuddy.Observation{ID: 41, ProjectID: 7, ClusterID: 2, AgentUUID: "node-a", Arch: "x86_64", AgentInstalled: true, Online: true, LastSeenAt: now, Status: "allowed"}
		if project == "8" {
			v.ID = 42
			v.ProjectID = 8
			v.AgentUUID = "node-b"
			v.Arch = "arm64"
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": tuxbuddy.Snapshot{SchemaVersion: 1, ProjectID: v.ProjectID, ObservedAt: now, Items: []tuxbuddy.Observation{v}}})
	}))
	defer srv.Close()
	dir := t.TempDir()
	env := map[string]string{"TUXBUDDY_URL": srv.URL, "FUXI_TARGET_ENV": "dev", "TUXBUDDY_PROJECT_KEY_DIR": dir}
	raw, err := os.ReadFile("../../examples/fuxi.json")
	if err != nil {
		t.Fatal(err)
	}
	mixed := strings.Replace(string(raw), `"project": 7, "agent": 42`, `"project": 8, "agent": 42`, 1)
	invoke := func(input string, rc int, extra ...string) map[string]any {
		t.Helper()
		var b bytes.Buffer
		actual := run(t.Context(), append([]string{"-loopback-http", "-fuxi", "-"}, extra...), func(k string) string { return env[k] }, strings.NewReader(input), &b)
		var doc map[string]any
		if actual != rc || json.Unmarshal(b.Bytes(), &doc) != nil || doc["ready"] != (rc == 0) || strings.Contains(b.String(), "node-") || strings.Contains(b.String(), "msk_") {
			t.Fatalf("exit %d want %d, or unsafe evidence", actual, rc)
		}
		return doc
	}
	for _, id := range []string{"7", "8"} {
		invoke(mixed, 1, "-batch")
		if calls.Load() != 0 {
			t.Fatal("partial credential lookup reached server")
		}
		if err := os.WriteFile(filepath.Join(dir, id), []byte(keys[id]), 0600); err != nil {
			t.Fatal(err)
		}
	}
	got := invoke(mixed, 0, "-batch")
	if got["kind"] != "host_preflight_batch" || len(got["projects"].([]any)) != 2 || calls.Load() != 2 {
		t.Fatal("missing coverage")
	}
	blocked := strings.Replace(mixed, `"agent": 42`, `"agent":42, "arch":"amd64"`, 1)
	invoke(blocked, 2, "-batch")
	env["TUXBUDDY_BINDINGS_FILE"] = "../../examples/bindings.json"
	invoke(string(raw), 0, "-unit", "worker")
	before := calls.Load()
	invoke(mixed, 1, "-batch")
	env["TUXBUDDY_API_KEY"] = keys["7"]
	invoke(string(raw), 1, "-unit", "worker")
	delete(env, "TUXBUDDY_API_KEY")
	env["TUXBUDDY_PROJECT_ID"] = "8"
	invoke(string(raw), 1, "-unit", "worker")
	if before != calls.Load() {
		t.Fatal("policy failure reached service")
	}
}
