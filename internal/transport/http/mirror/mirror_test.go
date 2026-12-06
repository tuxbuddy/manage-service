package mirror

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cloudwego/hertz/pkg/app/server"
	"github.com/cloudwego/hertz/pkg/common/ut"

	apprepo "github.com/yi-nology/manage-service/internal/app/repository"
)

func TestMirrorServesCurrentAndPinnedRevisions(t *testing.T) {
	root := t.TempDir()
	store := apprepo.NewStore(root, 0)
	const repositoryID = uint64(7)
	revisionDir := filepath.Join(store.RepoRoot(repositoryID), "revisions", "rev-1")
	if err := os.MkdirAll(filepath.Join(revisionDir, "repodata"), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	content := []byte("<repomd/>")
	if err := os.WriteFile(filepath.Join(revisionDir, "repodata", "repomd.xml"), content, 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
	if err := store.SwitchCurrent(repositoryID, "rev-1"); err != nil {
		t.Fatalf("switch current: %v", err)
	}

	h := server.New()
	NewHandler(store).Register(h)

	rec := ut.PerformRequest(h.Engine, http.MethodGet, "/repo/7/current/repodata/repomd.xml", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("current status = %d body %s", rec.Code, rec.Body.String())
	}
	if rec.Body.String() != string(content) {
		t.Fatalf("current body = %q", rec.Body.String())
	}
	if got := rec.Header().Get("Cache-Control"); !strings.Contains(got, "max-age=60") {
		t.Fatalf("current cache-control = %q", got)
	}

	rec = ut.PerformRequest(h.Engine, http.MethodGet, "/repo/7/revisions/rev-1/repodata/repomd.xml", nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Header().Get("Cache-Control"), "immutable") {
		t.Fatalf("pinned status = %d cache %q", rec.Code, rec.Header().Get("Cache-Control"))
	}

	rec = ut.PerformRequest(h.Engine, http.MethodGet, "/repo/7/current/repodata/missing.xml", nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("missing file status = %d", rec.Code)
	}
	rec = ut.PerformRequest(h.Engine, http.MethodGet, "/repo/7/current/..%2F..%2Fsecret", nil)
	if rec.Code == http.StatusOK {
		t.Fatalf("traversal was served: %s", rec.Body.String())
	}
	rec = ut.PerformRequest(h.Engine, http.MethodGet, "/repo/7/revisions/rev-404/repodata/repomd.xml", nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("missing revision status = %d", rec.Code)
	}
}
