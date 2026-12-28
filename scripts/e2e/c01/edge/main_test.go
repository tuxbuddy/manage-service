package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"testing"
)

func TestRoundRobinAndNoReady(t *testing.T) {
	events, _ = os.CreateTemp(t.TempDir(), "edge")
	defer func() { _ = events.Close() }()
	sequence.Store(0)
	pool = nil
	for _, name := range []string{"r1", "r2", "r3"} {
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, name) }))
		defer ts.Close()
		u, _ := url.Parse(ts.URL)
		s := &server{name: name, proxy: httputil.NewSingleHostReverseProxy(u)}
		s.healthy.Store(true)
		pool = append(pool, s)
	}
	check := func(expected string, code int) {
		w := httptest.NewRecorder()
		serve(w, httptest.NewRequest(http.MethodGet, "/health", nil))
		if w.Code != code || w.Body.String() != expected {
			t.Fatalf("got %d %q", w.Code, w.Body.String())
		}
	}
	for _, name := range []string{"r1", "r2", "r3"} {
		check(name, 200)
	}
	mark(pool[0], false)
	check("r2", 200)
	mark(pool[1], false)
	mark(pool[2], false)
	check("no ready upstream\n", 503)
}
