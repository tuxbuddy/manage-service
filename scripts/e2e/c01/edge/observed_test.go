package main

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestRoundRobinAmongLiveMembers(t *testing.T) {
	pool = []*server{{name: "r1"}, {name: "r2"}, {name: "r3"}}
	defer func() { pool = nil }()
	if selectLive(false) != nil {
		t.Fatal("routed without healthy members")
	}
	for down := range pool {
		for i, s := range pool {
			s.healthy.Store(i != down)
		}
		counts := make(map[string]int)
		for range 1000 {
			counts[selectLive(false).name]++
		}
		if len(counts) != 2 || counts[pool[down].name] != 0 {
			t.Fatal(counts)
		}
		for _, n := range counts {
			if n != 500 {
				t.Fatal(counts)
			}
		}
	}
	for _, s := range pool {
		s.healthy.Store(true)
	}
	if selectLive(true) != pool[2] {
		t.Fatal("unexpected metrics target")
	}
}

func TestInternalNotifications(t *testing.T) {
	var buf bytes.Buffer
	mux := receiver(&buf)
	payload := `{"receiver":"lab","alerts":[{"status":"firing","labels":{"job":"control","instance":"edge:18081","alertname":"AuditBacklog","extra":"omit-me"},"startsAt":"2026-12-28T12:00:00Z"}]}`
	post := func(body string, code int) {
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/receive", strings.NewReader(body)))
		if w.Code != code {
			t.Fatal(w.Code)
		}
	}
	post("{}", 400)
	post(strings.ReplaceAll(payload, "control", "replicas"), 400)
	post(strings.ReplaceAll(payload, "edge:18081", "r1:18080"), 400)
	post(strings.ReplaceAll(payload, "AuditBacklog", "other"), 400)
	if buf.Len() != 0 {
		t.Fatal("wrote bad notification")
	}
	post(payload, 204)
	if !strings.Contains(buf.String(), "\tcontrol\tedge:18081\tAuditBacklog\tfiring\t") || strings.Contains(buf.String(), "omit-me") {
		t.Fatal(buf.String())
	}
	post(strings.NewReplacer("control", "replicas", "edge:18081", "r1:18080", "AuditBacklog", "ReplicaUnavailable").Replace(payload), 204)
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/fixture", nil))
	if !strings.Contains(w.Body.String(), "app_audit_queue_depth 1024") || !strings.Contains(w.Body.String(), "app_audit_queue_dropped_total 1") {
		t.Fatal("missing positive control")
	}
}
