package repository

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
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
