package tuxbuddy

import (
	"crypto/x509"
	"encoding/pem"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPrivateCABundle(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { sendSample(w) }))
	defer srv.Close()
	file := filepath.Join(t.TempDir(), "private-ca.pem")
	key := WithAPIKey(fixtureKey("k"))
	assertBad := func(url string, opts ...Option) {
		t.Helper()
		if _, err := NewClient(url, append([]Option{key}, opts...)...); !errors.Is(err, ErrInvalidArgument) || strings.Contains(err.Error(), file) {
			t.Fatal("invalid CA options or path disclosure")
		}
	}
	assertBad(srv.URL, WithCAFile(file))
	cert := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})
	for _, payload := range [][]byte{nil, []byte("invalid"), append(make([]byte, 1<<20), cert...)} {
		if err := os.WriteFile(file, payload, 0600); err != nil {
			t.Fatal(err)
		}
		assertBad(srv.URL, WithCAFile(file))
	}
	if err := os.WriteFile(file, cert, 0600); err != nil {
		t.Fatal(err)
	}
	assertBad("http://127.0.0.1", WithLoopbackHTTP(), WithCAFile(file))
	assertBad(srv.URL, WithCAFile(file), WithHTTPClient(srv.Client()))
	assertBad(srv.URL, WithHTTPClient(srv.Client()), WithCAFile(file))
	assertBad(srv.URL, WithCAFile(file), WithCAFile(file))
	c, err := NewClient(srv.URL, key, WithCAFile(file))
	if err != nil {
		t.Fatal(err)
	}
	tr := c.http.Transport.(*http.Transport)
	defer tr.CloseIdleConnections()
	cfg := tr.TLSClientConfig
	if cfg.InsecureSkipVerify || cfg.RootCAs == nil {
		t.Fatal("TLS verification must be enabled")
	}
	if _, err := srv.Certificate().Verify(x509.VerifyOptions{DNSName: "wrong.invalid", Roots: cfg.RootCAs}); err == nil {
		t.Fatal("hostname mismatch accepted")
	}
	if _, err := c.ObserveAgents(t.Context(), Query{ProjectID: 7, AgentIDs: []int64{41}}); err != nil {
		t.Fatal(err)
	}
}
