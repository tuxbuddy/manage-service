package repository

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// TestStorageNodeBaseURLValidation 存储节点 base_url 只接受 http(s) 绝对地址：
// 创建与更新都要拒绝非法地址（远程节点探测与迁移会直接拿它发请求）。
func TestStorageNodeBaseURLValidation(t *testing.T) {
	svc, admin, projectID := newUploadTestEnv(t, ":memory:")
	ctx := context.Background()

	for _, bad := range []string{"ftp://example.com/repo", "not-a-url", "http://", "https:///missing-host"} {
		if _, err := svc.CreateStorageNode(ctx, admin, projectID, StorageNodeInput{
			Name: "bad-node", Kind: "remote", BaseURL: bad,
		}); err == nil || !strings.Contains(err.Error(), "base_url") {
			t.Fatalf("create remote node with base_url %q = %v, want base_url validation error", bad, err)
		}
	}
	// local 节点不要求 base_url。
	local, err := svc.CreateStorageNode(ctx, admin, projectID, StorageNodeInput{
		Name: "local-node", Kind: "local", RootPath: t.TempDir(),
	})
	if err != nil {
		t.Fatalf("create local node: %v", err)
	}
	node, err := svc.CreateStorageNode(ctx, admin, projectID, StorageNodeInput{
		Name: "remote-node", Kind: "remote", BaseURL: "http://127.0.0.1:19090/base",
	})
	if err != nil {
		t.Fatalf("create remote node: %v", err)
	}
	badURL := "ftp://example.com"
	if _, err := svc.UpdateStorageNode(ctx, admin, node.ID, nil, &badURL, nil); err == nil ||
		!strings.Contains(err.Error(), "base_url") {
		t.Fatalf("update with invalid base_url = %v, want validation error", err)
	}
	goodURL := "https://example.com/repo/"
	updated, err := svc.UpdateStorageNode(ctx, admin, node.ID, nil, &goodURL, nil)
	if err != nil || updated.BaseURL != goodURL {
		t.Fatalf("update with valid base_url = %+v err %v", updated, err)
	}
	if _, err := svc.UpdateStorageNode(ctx, admin, local.ID, nil, &badURL, nil); err == nil {
		t.Fatal("update local node with invalid base_url succeeded")
	}
}

// TestProbeStorageNodeRemoteReachable 远程节点可访问时探测返回 success。
func TestProbeStorageNodeRemoteReachable(t *testing.T) {
	svc, admin, projectID := newUploadTestEnv(t, ":memory:")
	ctx := context.Background()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	node, err := svc.CreateStorageNode(ctx, admin, projectID, StorageNodeInput{
		Name: "reachable", Kind: "remote", BaseURL: srv.URL,
	})
	if err != nil {
		t.Fatalf("create remote node: %v", err)
	}
	probed, err := svc.ProbeStorageNode(ctx, admin, node.ID)
	if err != nil || probed.Status != "success" {
		t.Fatalf("probe = %+v err %v, want success", probed, err)
	}
}

// TestProbeStorageNodeLegacyInvalidURL 历史行里的非法 base_url（创建校验上线前写入）
// 必须探测为 failed 而不是 panic（旧实现忽略 NewRequest 错误后 Do(nil) 直接崩）。
func TestProbeStorageNodeLegacyInvalidURL(t *testing.T) {
	svc, admin, projectID := newUploadTestEnv(t, ":memory:")
	ctx := context.Background()
	node, err := svc.CreateStorageNode(ctx, admin, projectID, StorageNodeInput{
		Name: "legacy-bad", Kind: "remote", BaseURL: "http://127.0.0.1:19090",
	})
	if err != nil {
		t.Fatalf("create remote node: %v", err)
	}
	if err := dao.NewStorageNodeRepository().Update(ctx, node.ID, map[string]any{
		"base_url": "http://invalid",
	}); err != nil {
		t.Fatalf("corrupt base_url: %v", err)
	}
	probed, err := svc.ProbeStorageNode(ctx, admin, node.ID)
	if err != nil {
		t.Fatalf("probe: %v", err)
	}
	if probed.Status != "failed" || !strings.Contains(probed.Message, "base_url") {
		t.Fatalf("probe legacy invalid = %+v, want failed with base_url message", probed)
	}
	if probed.Status == "" || probed.Message == "" {
		t.Fatalf("probe result incomplete: %+v", probed)
	}
}

// openFDCount 统计当前进程打开的 fd 数（Linux /proc/self/fd，macOS /dev/fd）。
func openFDCount() int {
	dir := "/proc/self/fd"
	if _, err := os.Stat(dir); err != nil {
		dir = "/dev/fd"
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return -1
	}
	return len(entries)
}

// TestPushRepositoryToNodeClosesEachFile 校验 issue #165：Walk 回调内
// 每个上传文件用完即关，遍历多文件目录时 fd 数不随文件数累积。
func TestPushRepositoryToNodeClosesEachFile(t *testing.T) {
	svc, _, _ := newUploadTestEnv(t, ":memory:")
	const repoID = uint64(4242)
	const files = 80
	payload := []byte(strings.Repeat("x", 256))
	pkgDir := filepath.Join(svc.store.RepoRoot(repoID), "packages")
	if err := os.MkdirAll(pkgDir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	for i := 0; i < files; i++ {
		name := filepath.Join(pkgDir, fmt.Sprintf("pkg-%03d.rpm", i))
		if err := os.WriteFile(name, payload, 0o644); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}

	var peak atomic.Int64
	var received atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n, _ := io.Copy(io.Discard, r.Body)
		received.Add(n)
		if cur := openFDCount(); cur > 0 {
			for {
				old := peak.Load()
				if int64(cur) <= old || peak.CompareAndSwap(old, int64(cur)) {
					break
				}
			}
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	baseline := openFDCount()
	if baseline < 0 {
		t.Skip("fd directory unavailable")
	}
	node := &model.RepositoryStorageNode{BaseURL: srv.URL, Secret: "test-secret"}
	if err := svc.pushRepositoryToNode(context.Background(), node, repoID); err != nil {
		t.Fatalf("pushRepositoryToNode: %v", err)
	}
	if got, want := received.Load(), int64(files*len(payload)); got != want {
		t.Fatalf("received bytes = %d, want %d", got, want)
	}
	growth := int(peak.Load()) - baseline
	if growth > 20 {
		t.Fatalf("fd growth during walk = %d (baseline=%d peak=%d files=%d); files not closed per iteration",
			growth, baseline, peak.Load(), files)
	}
}
