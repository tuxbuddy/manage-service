package upstream

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/oekit/concurrency/breaker"
)

func TestCallRejectsOversizedSuccessResponse(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("0123456789abcdefX"))
	}))
	defer srv.Close()
	b := breaker.NewBreaker("test-oversize", breaker.WithCooldown(time.Second))
	raw, err := Call(context.Background(), b, &http.Client{Timeout: 2 * time.Second}, 16, "test",
		func() (*http.Request, error) {
			return http.NewRequestWithContext(context.Background(), http.MethodGet, srv.URL, nil)
		})
	if err == nil || !strings.Contains(err.Error(), "exceeds 16 bytes") {
		t.Fatalf("err = %v, want oversized response error", err)
	}
	if raw != nil {
		t.Fatalf("raw = %q, want nil on oversized response", raw)
	}
}

func TestCallAllowsExactLimitSuccessResponse(t *testing.T) {
	body := "0123456789abcdef"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(body))
	}))
	defer srv.Close()
	b := breaker.NewBreaker("test-exact", breaker.WithCooldown(time.Second))
	raw, err := Call(context.Background(), b, &http.Client{Timeout: 2 * time.Second}, int64(len(body)), "test",
		func() (*http.Request, error) {
			return http.NewRequestWithContext(context.Background(), http.MethodGet, srv.URL, nil)
		})
	if err != nil {
		t.Fatalf("exact-limit response failed: %v", err)
	}
	if string(raw) != body {
		t.Fatalf("raw = %q, want %q", raw, body)
	}
}

func TestCallOversizedErrorKeepsStatusError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
		_, _ = w.Write([]byte(strings.Repeat("E", 2000)))
	}))
	defer srv.Close()
	b := breaker.NewBreaker("test-err-oversize", breaker.WithCooldown(time.Second))
	_, err := Call(context.Background(), b, &http.Client{Timeout: 2 * time.Second}, 16, "test",
		func() (*http.Request, error) {
			return http.NewRequestWithContext(context.Background(), http.MethodGet, srv.URL, nil)
		})
	var se *StatusError
	if !errors.As(err, &se) || se.Code != http.StatusBadGateway {
		t.Fatalf("err = %v, want StatusError 502", err)
	}
	if len(se.Body) > errBodyLimit {
		t.Fatalf("error body len = %d, want <= %d", len(se.Body), errBodyLimit)
	}
}
