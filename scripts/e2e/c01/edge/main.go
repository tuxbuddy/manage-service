// Command edge is the internal round-robin load balancer for the C01 lab.
// It has no host ports and accepts no upstream configuration or retry policy.
package main

import (
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type server struct {
	name             string
	proxy            *httputil.ReverseProxy
	healthy          atomic.Bool
	requests, failed atomic.Uint64
}

var sequence atomic.Uint64
var pool []*server
var events *os.File
var guard sync.Mutex

func emit(format string, args ...any) {
	guard.Lock()
	defer guard.Unlock()
	if _, err := fmt.Fprintf(events, format+"\n", args...); err != nil {
		log.Fatal("edge evidence unavailable")
	}
}

func mark(s *server, up bool) {
	if s.healthy.Swap(up) != up {
		emit("%d\t%s\thealth\t%t", time.Now().UnixMilli(), s.name, up)
	}
}

func member(name string) *server {
	u, err := url.Parse("http://" + name + ":18080")
	if err != nil {
		panic(err)
	}
	s := &server{name: name}
	p := httputil.NewSingleHostReverseProxy(u)
	p.Transport = &http.Transport{MaxIdleConns: 1024, MaxIdleConnsPerHost: 1024, IdleConnTimeout: 60 * time.Second, ResponseHeaderTimeout: 14 * time.Second, DisableCompression: true}
	p.ErrorLog = log.New(io.Discard, "", 0)
	p.ErrorHandler = func(w http.ResponseWriter, r *http.Request, _ error) {
		// Never replay an ambiguous write, even when a healthy peer remains.
		s.failed.Add(1)
		mark(s, false)
		kind := "other"
		if r.URL.Path == "/health" {
			kind = "probe"
		} else if strings.Contains(r.URL.Path, "/ops-tasks") {
			kind = "task"
		}
		emit("%d\t%s\ttransport\t%s-%s", time.Now().UnixMilli(), name, r.Method, kind)
		http.Error(w, "upstream unavailable", http.StatusBadGateway)
	}
	if observed {
		p.ModifyResponse = upstreamStatus(s)
	}
	s.proxy = p
	go func() {
		c := &http.Client{Timeout: time.Second}
		tick := time.NewTicker(100 * time.Millisecond)
		defer tick.Stop()
		for range tick.C {
			resp, e := c.Get(u.String() + "/health")
			if e != nil {
				mark(s, false)
				continue
			}
			_, e = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
			mark(s, e == nil && resp.StatusCode == http.StatusOK)
		}
	}()
	return s
}

func serve(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/ready" {
		for _, s := range pool {
			if !s.healthy.Load() {
				http.Error(w, "starting", http.StatusServiceUnavailable)
				return
			}
		}
		w.WriteHeader(http.StatusOK)
		return
	}
	if observed {
		s := selectLive(r.URL.Path == "/metrics")
		if s == nil {
			emit("%d\t-\tno-backend\t1", time.Now().UnixMilli())
			http.Error(w, "no ready upstream", http.StatusServiceUnavailable)
			return
		}
		s.requests.Add(1)
		w.Header().Set("X-C01-Replica", s.name)
		s.proxy.ServeHTTP(w, r)
		return
	}
	start := int(sequence.Add(1)-1) % len(pool)
	// Keep B01's per-process metrics on a single replica. The separate observer
	// records all three directly and keeps stopped processes as unavailable.
	if r.URL.Path == "/metrics" {
		start = 2
	}
	for i := range pool {
		s := pool[(start+i)%len(pool)]
		if s.healthy.Load() {
			s.requests.Add(1)
			w.Header().Set("X-C01-Replica", s.name)
			s.proxy.ServeHTTP(w, r)
			return
		}
	}
	emit("%d\t-\tno-backend\t1", time.Now().UnixMilli())
	http.Error(w, "no ready upstream", http.StatusServiceUnavailable)
}
func main() {
	observed = os.Getenv("C01_OBSERVED") == "yes"
	if observed {
		go collect()
	}
	var err error
	events, err = os.OpenFile("/out/edge.tsv", os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		log.Fatal("cannot create edge log")
	}
	defer func() { _ = events.Close() }()
	for _, name := range []string{"r1", "r2", "r3"} {
		pool = append(pool, member(name))
	}
	go func() {
		for now := range time.NewTicker(time.Second).C {
			for _, s := range pool {
				emit("%d\t%s\tinterval\t%d\t%d", now.UnixMilli(), s.name, s.requests.Swap(0), s.failed.Swap(0))
			}
		}
	}()
	srv := &http.Server{Addr: ":18080", Handler: http.HandlerFunc(serve), ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 20 * time.Second, WriteTimeout: 25 * time.Second, IdleTimeout: 90 * time.Second}
	log.Fatal(srv.ListenAndServe())
}
