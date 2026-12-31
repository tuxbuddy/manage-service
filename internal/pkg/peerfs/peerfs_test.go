package peerfs

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type fakePeer struct {
	files      map[string][]byte
	deleted    map[string]int
	getCalls   int32
	putCalls   int32
	delCalls   int32
	failDelete bool
}

func newFakePeer(t *testing.T, port string) (*fakePeer, *httptest.Server) {
	t.Helper()
	fp := &fakePeer{files: map[string][]byte{}, deleted: map[string]int{}}
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != InternalPath {
			http.NotFound(w, r)
			return
		}
		path, ok := ValidateRequestPath(r.URL.Query().Get("path"))
		if !ok || !Verify(r.Method, path, r.Header.Get(HeaderTimestamp), r.Header.Get(HeaderSignature), time.Now()) {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		switch r.Method {
		case http.MethodGet:
			atomic.AddInt32(&fp.getCalls, 1)
			data, exists := fp.files[path]
			if !exists {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(data)
		case http.MethodPut:
			atomic.AddInt32(&fp.putCalls, 1)
			body, err := io.ReadAll(r.Body)
			if err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			fp.files[path] = body
			w.WriteHeader(http.StatusNoContent)
		case http.MethodDelete:
			atomic.AddInt32(&fp.delCalls, 1)
			if fp.failDelete {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			fp.deleted[path]++
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	})
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return fp, srv
}

func configureForPeer(t *testing.T, roots []string, srv *httptest.Server) {
	t.Helper()
	port := strings.TrimPrefix(srv.URL, "http://")
	Configure(Config{Secret: "peer-test-secret", Roots: roots, Discovery: port})
	t.Cleanup(Reset)
}

func TestEnsureLocalFetchesMissingFileFromPeer(t *testing.T) {
	root := t.TempDir()
	fp, srv := newFakePeer(t, "")
	configureForPeer(t, []string{root}, srv)

	target := filepath.Join(root, "objects", "ab", "file.bin")
	fp.files[target] = []byte("from-peer")
	if err := EnsureLocal(context.Background(), target); err != nil {
		t.Fatalf("EnsureLocal: %v", err)
	}
	got, err := os.ReadFile(target)
	if err != nil || string(got) != "from-peer" {
		t.Fatalf("local content = %q, err=%v", got, err)
	}
	calls := atomic.LoadInt32(&fp.getCalls)
	if err := EnsureLocal(context.Background(), target); err != nil {
		t.Fatalf("EnsureLocal second: %v", err)
	}
	if atomic.LoadInt32(&fp.getCalls) != calls {
		t.Fatalf("existing local file should not hit peer again")
	}
}

func TestEnsureLocalUnknownFileReturnsNotExist(t *testing.T) {
	root := t.TempDir()
	_, srv := newFakePeer(t, "")
	configureForPeer(t, []string{root}, srv)
	target := filepath.Join(root, "objects", "missing.bin")
	if err := EnsureLocal(context.Background(), target); err == nil || !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("want not-exist error, got %v", err)
	}
}

func TestEnsureLocalRejectsOutsideRoots(t *testing.T) {
	root := t.TempDir()
	fp, srv := newFakePeer(t, "")
	configureForPeer(t, []string{root}, srv)
	outside := filepath.Join(filepath.Dir(root), "outside-peerfs-test.txt")
	fp.files[outside] = []byte("secret")
	_ = EnsureLocal(context.Background(), outside)
	if _, err := os.Stat(outside); err == nil {
		t.Fatalf("file outside roots must not be materialized")
	}
	if atomic.LoadInt32(&fp.getCalls) != 0 {
		t.Fatalf("outside-root request must not reach peer")
	}
	if _, ok := ValidateRequestPath("/etc/passwd"); ok {
		t.Fatal("ValidateRequestPath accepted /etc/passwd")
	}
	if _, ok := ValidateRequestPath("relative/file"); ok {
		t.Fatal("ValidateRequestPath accepted relative path")
	}
}

func TestReplicatePushesFileToPeers(t *testing.T) {
	root := t.TempDir()
	fp, srv := newFakePeer(t, "")
	configureForPeer(t, []string{root}, srv)
	t.Setenv("POD_IP", "")
	target := filepath.Join(root, "objects", "ab", "artifact.bin")
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(target, []byte("artifact-payload"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := Replicate(context.Background(), target); err != nil {
		t.Fatalf("Replicate: %v", err)
	}
	if atomic.LoadInt32(&fp.putCalls) != 1 || string(fp.files[target]) != "artifact-payload" {
		t.Fatalf("peer putCalls=%d data=%q", fp.putCalls, string(fp.files[target]))
	}
	// 路径不在 roots 内不得外发。
	outside := filepath.Join(filepath.Dir(root), "outside-replicate.txt")
	if err := os.WriteFile(outside, []byte("secret"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Remove(outside) })
	if err := Replicate(context.Background(), outside); err != nil {
		t.Fatalf("outside Replicate: %v", err)
	}
	if atomic.LoadInt32(&fp.putCalls) != 1 {
		t.Fatalf("outside-root file must not replicate, calls=%d", fp.putCalls)
	}
}

func TestReplicateSkipsSelfEndpointByPODIP(t *testing.T) {
	root := t.TempDir()
	fp, srv := newFakePeer(t, "")
	configureForPeer(t, []string{root}, srv)
	t.Setenv("POD_IP", "127.0.0.1")
	target := filepath.Join(root, "self.bin")
	if err := os.WriteFile(target, []byte("self"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := Replicate(context.Background(), target); err != nil {
		t.Fatalf("Replicate: %v", err)
	}
	if atomic.LoadInt32(&fp.putCalls) != 0 {
		t.Fatalf("self endpoint should be skipped, putCalls=%d", fp.putCalls)
	}
}

func TestRemoveBroadcastsToPeers(t *testing.T) {
	root := t.TempDir()
	fp, srv := newFakePeer(t, "")
	configureForPeer(t, []string{root}, srv)
	target := filepath.Join(root, "a.bin")
	if err := os.WriteFile(target, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := Remove(context.Background(), target); err != nil {
		t.Fatalf("Remove: %v", err)
	}
	if _, err := os.Stat(target); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("local file still exists: %v", err)
	}
	if fp.deleted[target] != 1 {
		t.Fatalf("peer delete count = %d, want 1", fp.deleted[target])
	}
	// 非属主副本：本地不存在也必须广播删除，且成功。
	if err := Remove(context.Background(), target); err != nil {
		t.Fatalf("Remove non-owner: %v", err)
	}
	if fp.deleted[target] != 2 {
		t.Fatalf("peer delete count = %d, want 2", fp.deleted[target])
	}
}

func TestRemoveSurfacesPeerFailure(t *testing.T) {
	root := t.TempDir()
	fp, srv := newFakePeer(t, "")
	fp.failDelete = true
	configureForPeer(t, []string{root}, srv)
	target := filepath.Join(root, "a.bin")
	if err := Remove(context.Background(), target); err == nil {
		t.Fatal("want error when peer delete fails")
	}
}

func TestVerifyRejectsTamperingAndClockSkew(t *testing.T) {
	Configure(Config{Secret: "s", Roots: []string{t.TempDir()}})
	t.Cleanup(Reset)
	now := time.Unix(1700000000, 0)
	ts := "1700000000"
	sig := Sign(http.MethodGet, "/data/artifacts/x", ts)
	if !Verify(http.MethodGet, "/data/artifacts/x", ts, sig, now) {
		t.Fatal("valid signature rejected")
	}
	if Verify(http.MethodDelete, "/data/artifacts/x", ts, sig, now) {
		t.Fatal("method tamper accepted")
	}
	if Verify(http.MethodGet, "/data/artifacts/y", ts, sig, now) {
		t.Fatal("path tamper accepted")
	}
	if Verify(http.MethodGet, "/data/artifacts/x", ts, sig, now.Add(6*time.Minute)) {
		t.Fatal("expired signature accepted")
	}
}
