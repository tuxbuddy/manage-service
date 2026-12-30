package main

import (
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"sync"
	"time"
)

// This opt-in follow-up balances only across live members. Keep the original
// selection algorithm available to reproduce the first cut's 2:1 distribution.
var observed bool

func selectLive(metrics bool) *server {
	var live [3]*server
	count := 0
	for _, s := range pool {
		if !s.healthy.Load() {
			continue
		}
		if metrics && s.name == "r3" {
			return s
		}
		live[count] = s
		count++
	}
	if count == 0 {
		return nil
	}
	return live[(sequence.Add(1)-1)%uint64(count)]
}

func upstreamStatus(s *server) func(*http.Response) error {
	return func(resp *http.Response) error {
		if resp.StatusCode >= http.StatusBadRequest {
			emit("%d\t%s\tupstream\t%d", time.Now().UnixMilli(), s.name, resp.StatusCode)
		}
		return nil
	}
}

// Receive only the local Alertmanager's test events on a separate internal
// port. No downstream integrations, request bodies or arbitrary labels logged.
func receiver(out io.Writer) http.Handler {
	var mu sync.Mutex
	mux := http.NewServeMux()
	mux.HandleFunc("GET /fixture", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
		_, _ = io.WriteString(w, "app_audit_queue_depth 1024\napp_audit_queue_dropped_total 1\n")
	})
	mux.HandleFunc("POST /receive", func(w http.ResponseWriter, r *http.Request) {
		var payload struct {
			Receiver string
			Alerts   []struct {
				Status   string
				Labels   map[string]string
				StartsAt time.Time
			}
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&payload); err != nil ||
			payload.Receiver != "lab" || len(payload.Alerts) == 0 {
			http.Error(w, "invalid event", http.StatusBadRequest)
			return
		}
		for _, a := range payload.Alerts {
			job, instance, name := a.Labels["job"], a.Labels["instance"], a.Labels["alertname"]
			valid := job == "control" && instance == "edge:18081" ||
				job == "replicas" && (instance == "r1:18080" || instance == "r2:18080" || instance == "r3:18080")
			if !valid || (name != "AuditBacklog" && name != "AuditDrop" && name != "ReplicaUnavailable") ||
				(a.Status != "firing" && a.Status != "resolved") || a.StartsAt.IsZero() {
				http.Error(w, "unexpected labels", http.StatusBadRequest)
				return
			}
		}
		mu.Lock()
		defer mu.Unlock()
		for _, a := range payload.Alerts {
			_, err := fmt.Fprintf(out, "%d\t%s\t%s\t%s\t%s\t%d\n", time.Now().UnixMilli(),
				a.Labels["job"], a.Labels["instance"], a.Labels["alertname"], a.Status, a.StartsAt.UnixMilli())
			if err != nil {
				http.Error(w, "recording failed", http.StatusInternalServerError)
				return
			}
		}
		w.WriteHeader(http.StatusNoContent)
	})
	return mux
}

func collect() {
	file, err := os.OpenFile("/out/notifications.tsv", os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		log.Fatal("cannot create notification log")
	}
	defer func() { _ = file.Close() }()
	srv := &http.Server{Addr: ":18081", Handler: receiver(file), ReadHeaderTimeout: 3 * time.Second,
		ReadTimeout: 5 * time.Second, WriteTimeout: 5 * time.Second, IdleTimeout: 60 * time.Second}
	log.Fatal(srv.ListenAndServe())
}
