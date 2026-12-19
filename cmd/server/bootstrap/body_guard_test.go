package bootstrap

import (
	"testing"

	"github.com/tuxbuddy/manage-service/internal/conf"
)

func testConfig() *conf.Config {
	return &conf.Config{
		Artifact: conf.ArtifactConfig{
			MaxBytes:   2 << 30,
			ChunkBytes: 8 << 20,
		},
		PluginData: conf.PluginDataConfig{MaxPayloadBytes: 20 << 20},
	}
}

// TestEarlyBodyLimit issue #102：早拒阈值 = max(32 MiB, 分片, 插件载荷)，
// 配置放大常规载荷时跟随放大不误伤。
func TestEarlyBodyLimit(t *testing.T) {
	cfg := testConfig()
	if got := earlyBodyLimit(cfg); got != 32<<20 {
		t.Fatalf("default early limit = %d, want 32 MiB", got)
	}
	cfg.Artifact.ChunkBytes = 64 << 20
	if got := earlyBodyLimit(cfg); got != 64<<20 {
		t.Fatalf("chunk-dominated early limit = %d, want 64 MiB", got)
	}
	cfg.Artifact.ChunkBytes = 8 << 20
	cfg.PluginData.MaxPayloadBytes = 48 << 20
	if got := earlyBodyLimit(cfg); got != 48<<20 {
		t.Fatalf("plugin-dominated early limit = %d, want 48 MiB", got)
	}
}

// TestBigBodyExempt issue #102：只有大体积上传路由豁免早拒
// （物料 multipart / 分片 PUT / 发布制品 / 节点物料 multipart），
// 普通写路由（含节点注册、心跳）不豁免。
func TestBigBodyExempt(t *testing.T) {
	exempt := []struct {
		method, path string
	}{
		{"POST", "/api/v1/artifacts"},
		{"PUT", "/api/v1/artifacts/uploads/up-123/chunks/7"},
		{"POST", "/api/v1/agent-releases/artifacts"},
		{"POST", "/api/v1/agents/42/artifacts"},
	}
	for _, c := range exempt {
		if !bigBodyExempt(c.method, c.path) {
			t.Fatalf("%s %s must be exempt", c.method, c.path)
		}
	}
	notExempt := []struct {
		method, path string
	}{
		{"GET", "/api/v1/artifacts"},
		{"DELETE", "/api/v1/artifacts/1"},
		{"POST", "/api/v1/artifacts/uploads/up-123/complete"},
		{"GET", "/api/v1/agent-releases/artifacts/foo.rpm"},
		{"POST", "/api/v1/agents/register"},
		{"POST", "/api/v1/agents/42/heartbeat"},
		{"POST", "/api/v1/agents/42/artifacts/9/download"},
		{"POST", "/api/v1/agents/not-an-id/artifacts"},
		{"PUT", "/api/v1/artifacts/uploads/up-123"},
	}
	for _, c := range notExempt {
		if bigBodyExempt(c.method, c.path) {
			t.Fatalf("%s %s must NOT be exempt", c.method, c.path)
		}
	}
}
