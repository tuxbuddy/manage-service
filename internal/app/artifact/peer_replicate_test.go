package artifact

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tuxbuddy/manage-service/internal/pkg/peerfs"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

func TestSaveReplicatesArtifactToPeer(t *testing.T) {
	svc := setup(t)
	const secret = "artifact-peer-test-secret"
	payload := []byte("peer-replica-artifact-payload")
	var calls int32
	var gotPath string
	var gotBody []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPut || r.URL.Path != peerfs.InternalPath {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		path, ok := peerfs.ValidateRequestPath(r.URL.Query().Get("path"))
		if !ok || !peerfs.Verify(r.Method, path, r.Header.Get(peerfs.HeaderTimestamp), r.Header.Get(peerfs.HeaderSignature), time.Now()) {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		atomic.AddInt32(&calls, 1)
		gotPath = path
		gotBody = body
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()
	peerfs.Configure(peerfs.Config{
		Secret:    secret,
		Roots:     []string{svc.root},
		Discovery: strings.TrimPrefix(srv.URL, "http://"),
	})
	t.Cleanup(peerfs.Reset)
	t.Setenv("POD_IP", "")
	operator := &model.User{ID: 1, Username: "admin", IsSuperAdmin: true, Status: 1}
	art, err := svc.Save(context.Background(), operator, 0, "name", "file.bin", "application/octet-stream",
		bytes.NewReader(payload), int64(len(payload)))
	if err != nil {
		t.Fatalf("Save: %v", err)
	}
	if atomic.LoadInt32(&calls) != 1 {
		t.Fatalf("peer put calls = %d, want 1", calls)
	}
	if gotPath != art.StoragePath || !bytes.Equal(gotBody, payload) {
		t.Fatalf("replicated path=%q body=%q, want path=%q payload", gotPath, gotBody, art.StoragePath)
	}
	// 本地 CAS 文件仍存在
	if _, err := svc.Get(context.Background(), art.ID); err != nil {
		t.Fatalf("Get: %v", err)
	}
}
