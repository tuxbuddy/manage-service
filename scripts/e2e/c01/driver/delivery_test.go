//go:build c01lab

package main

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

func TestOmitRequestAndResponseSeparately(t *testing.T) {
	var hits atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer target.Close()
	for _, before := range []bool{true, false} {
		transport := &omitTransport{inner: target.Client().Transport, beforeSend: before}
		c := http.Client{Transport: transport}
		resp, err := c.Post(target.URL, "application/json", nil)
		if resp != nil || !errors.Is(err, errWithheld) || transport.calls != 1 {
			t.Fatal("omission not isolated")
		}
		if before && (hits.Load() != 0 || transport.status != 0) {
			t.Fatal("request reached server")
		}
		if !before && (hits.Load() != 1 || transport.status != 200) {
			t.Fatal("response not observed")
		}
	}
}
