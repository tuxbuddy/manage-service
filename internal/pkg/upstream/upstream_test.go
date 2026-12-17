package upstream

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/oekit/concurrency/breaker"
)

func TestCallSuccessDoesNotTripBreaker(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	}))
	defer srv.Close()
	b := breaker.NewBreaker("test-success", breaker.WithCooldown(time.Second))
	client := &http.Client{Timeout: 2 * time.Second}
	for i := 0; i < 50; i++ {
		if _, err := Call(context.Background(), b, client, 1<<20, "test",
			func() (*http.Request, error) {
				return http.NewRequestWithContext(context.Background(), http.MethodGet, srv.URL, nil)
			}); err != nil {
			t.Fatalf("call %d failed: %v", i, err)
		}
	}
}

func TestCall4xxIsAcceptableButDoesNotHideStatus(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte("bad"))
	}))
	defer srv.Close()
	b := breaker.NewBreaker("test-4xx", breaker.WithCooldown(time.Second))
	client := &http.Client{Timeout: 2 * time.Second}
	for i := 0; i < 50; i++ {
		_, err := Call(context.Background(), b, client, 1<<20, "test",
			func() (*http.Request, error) {
				return http.NewRequestWithContext(context.Background(), http.MethodGet, srv.URL, nil)
			})
		var se *StatusError
		if !errors.As(err, &se) || se.Code != http.StatusBadRequest {
			t.Fatalf("call %d err=%v, want StatusError 400", i, err)
		}
	}
}
