package tuxbuddy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// Syntactic fixtures only. The integration suite mints disposable credentials.
func fixtureKey(ch string) string { return "msk_" + strings.Repeat(ch, 43) }

func newTestClient(t *testing.T, h http.HandlerFunc, opts ...Option) *Client {
	t.Helper()
	srv := httptest.NewTLSServer(h)
	t.Cleanup(srv.Close)
	c, err := NewClient(srv.URL+"/gateway/", append([]Option{WithHTTPClient(srv.Client()), WithAPIKey(fixtureKey("x"))}, opts...)...)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func sendSample(w http.ResponseWriter) {
	_, s := sample(time.Now().Unix())
	_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": s})
}

func TestHTTPPreflightAndRotation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "key")
	var seen atomic.Int32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := int(seen.Add(1))
		if r.Method != "GET" || r.URL.Path != "/gateway/api/v1/agent-observations" || r.URL.Query().Get("project_id") != "7" ||
			r.URL.Query().Get("agent_ids") != "41" || r.Header.Get("X-Request-Id") != "trace-01" ||
			r.Header.Get("X-API-Key") != fixtureKey(fmt.Sprint(n)) || r.Header.Get("Cookie") != "" || r.Header.Get("Authorization") != "" {
			t.Error("unexpected wire request")
		}
		sendSample(w)
	}))
	defer srv.Close()
	c, err := NewClient(srv.URL+"/gateway/", WithHTTPClient(srv.Client()), WithAPIKeySource(APIKeyFile(path)))
	if err != nil {
		t.Fatal(err)
	}
	p, _ := sample(time.Now().Unix())
	ctx := WithRequestID(t.Context(), "trace-01")
	if _, err := Preflight(ctx, c, p); !errors.Is(err, ErrCredential) {
		t.Fatal("missing file must stop before I/O")
	}
	for _, k := range []string{"1", "2"} {
		if err := os.WriteFile(path, []byte(fixtureKey(k)+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
		r, err := Preflight(ctx, c, p)
		if err != nil || !r.ReadyAt(time.Now()) {
			t.Fatalf("%+v, %v", r, err)
		}
	}
	if seen.Load() != 2 {
		t.Fatalf("requests = %d", seen.Load())
	}
}

func TestHTTPRejectsInsecureConfiguration(t *testing.T) {
	for _, url := range []string{"", "http://example.org", "http://localhost", "file:///tmp", "https://user:pass@example.org",
		"https://example.org:", "https://example.org:65536", "https://example.org:0", "https://example.org/?token=abc", "https://example.org/#x", "https://example.org/../api",
		"https://example.org//api", "https://example.org/a%2fb", "https:///x", "https://x/\\host"} {
		if _, err := NewClient(url, WithLoopbackHTTP(), WithAPIKey(fixtureKey("a"))); !errors.Is(err, ErrInvalidArgument) {
			t.Errorf("accepted %q", url)
		}
	}
	if _, err := NewClient("http://127.0.0.1:1234", WithAPIKey(fixtureKey("a"))); err == nil {
		t.Fatal("loopback must be explicit")
	}
	for _, opt := range []Option{nil, WithAPIKey(""), WithAPIKey("Bearer " + fixtureKey("a")), WithAPIKey(fixtureKey("a") + "\r\n"),
		WithAPIKey(fixtureKey("/")), WithHTTPClient(nil), WithAPIKeySource(nil), WithTimeout(-1), WithMaxAttempts(0), WithMaxAttempts(4)} {
		if _, err := NewClient("https://example.org", opt); err == nil {
			t.Fatal("invalid option succeeded")
		}
	}
	if _, err := NewClient("https://example.org"); !errors.Is(err, ErrCredential) {
		t.Fatal("missing credentials")
	}
	if id := RequestID(WithRequestID(t.Context(), fixtureKey("s"))); id != "" {
		t.Fatal("accepted key as trace")
	}
}

func TestHTTPDoesNotFollowRedirectOrEchoSecrets(t *testing.T) {
	var forwarded atomic.Int32
	dst := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { forwarded.Add(1) }))
	defer dst.Close()
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Request-ID", fixtureKey("x"))
		w.Header().Set("Location", dst.URL)
		w.WriteHeader(307)
		_, _ = w.Write([]byte(fixtureKey("x")))
	}, WithMaxAttempts(3))
	_, err := c.ObserveAgents(t.Context(), Query{7, []int64{41}})
	if !errors.Is(err, ErrInvalidResponse) || strings.Contains(err.Error(), "msk_") || forwarded.Load() != 0 {
		t.Fatal("unsafe redirect handling")
	}
	_, err = APIKeySource(func(context.Context) (string, error) { return "", errors.New(fixtureKey("x")) }).Load(t.Context())
	if err != ErrCredential {
		t.Fatal("provider error was exposed")
	}
}

func TestHTTPClassifiesErrorsAndRejectsInvalidEvidence(t *testing.T) {
	_, s := sample(time.Now().Unix())
	body, _ := json.Marshal(map[string]any{"code": 0, "data": s})
	good := string(body)
	for _, tc := range []struct {
		name    string
		status  int
		payload string
		kind    error
	}{
		{"business", 200, `{"code":1003,"message":"private"}`, ErrForbidden},
		{"unauthorized", 401, `{"code":0}`, ErrUnauthorized},
		{"plain proxy", 502, "private", ErrUnavailable},
		{"unknown path", 404, "", ErrNotFound},
		{"rate", 429, `{"code":1008}`, ErrRateLimited},
		{"empty", 200, "", ErrInvalidResponse},
		{"missing-code", 200, `{"data":{}}`, ErrInvalidResponse},
		{"null", 200, `{"code":0,"data":null}`, ErrInvalidResponse},
		{"trailing", 200, good + "{}", ErrInvalidResponse},
		{"wrong identity", 200, strings.Replace(good, `"id":41`, `"id":49`, 1), ErrInvalidResponse},
		{"missing online", 200, strings.Replace(good, `"online":true`, `"unused":true`, 1), ErrInvalidResponse},
		{"bad type", 200, strings.Replace(good, `"online":true`, `"online":"online"`, 1), ErrInvalidResponse},
		{"null installed", 200, strings.Replace(good, `"agent_installed":true`, `"agent_installed":null`, 1), ErrInvalidResponse},
		{"too large", 200, good + strings.Repeat(" ", maxBody), ErrInvalidResponse},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("X-Request-ID", "req.99")
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.payload))
			})
			_, err := c.ObserveAgents(t.Context(), Query{7, []int64{41}})
			if !errors.Is(err, tc.kind) || strings.Contains(err.Error(), "private") {
				t.Fatalf("%v", err)
			}
			if tc.name == "business" {
				var e *Error
				if !errors.As(err, &e) || e.TraceID != "req.99" || e.Code != 1003 || e.Status != 200 {
					t.Fatal("missing error metadata")
				}
			}
		})
	}
}

func TestHTTPRetryBudgetAndCancellation(t *testing.T) {
	q := Query{7, []int64{41}}
	var attempts atomic.Int32
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if attempts.Add(1) == 1 {
			w.WriteHeader(503)
			return
		}
		sendSample(w)
	}, WithMaxAttempts(2))
	if _, err := c.ObserveAgents(t.Context(), q); err != nil || attempts.Load() != 2 {
		t.Fatalf("retry: %v", err)
	}
	for _, status := range []int{429, 401, 403} {
		attempts.Store(0)
		c = newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
			attempts.Add(1)
			w.Header().Set("Retry-After", "60")
			w.WriteHeader(status)
		}, WithMaxAttempts(3), WithTimeout(time.Second))
		_, err := c.ObserveAgents(t.Context(), q)
		var e *Error
		if !errors.As(err, &e) || attempts.Load() != 1 || e.RetryAfter != time.Minute {
			t.Fatalf("status %d retried: %v", status, err)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := c.ObserveAgents(ctx, q); !errors.Is(err, context.Canceled) || attempts.Load() != 1 {
		t.Fatal("cancellation ignored")
	}
	now := time.Now().UTC().Truncate(time.Second)
	if retryAfter(now.Add(time.Minute).Format(http.TimeFormat), now) != time.Minute {
		t.Fatal("HTTP-date ignored")
	}
}

func TestHTTPConcurrentReuse(t *testing.T) {
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) { sendSample(w) })
	var wg sync.WaitGroup
	for i := 0; i < 12; i++ {
		wg.Go(func() {
			if _, err := c.ObserveAgents(t.Context(), Query{7, []int64{41}}); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
}
