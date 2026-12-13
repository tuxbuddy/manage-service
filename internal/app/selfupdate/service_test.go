package selfupdate

import (
	"context"
	"encoding/base64"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tuxbuddy/manage-service/internal/conf"
	apperrors "github.com/tuxbuddy/manage-service/internal/pkg/errors"
	"github.com/tuxbuddy/manage-service/internal/repo/db"
)

// validManifest 构造结构合法的清单（签名只校验形态，无需真实 ed25519）。
func validManifest() string {
	sha := strings.Repeat("ab12", 16) // 64 hex
	sig := base64.StdEncoding.EncodeToString([]byte("signature-bytes"))
	entry := func(version, arch string) string {
		return fmt.Sprintf(`{"version":%q,"os":"linux","arch":%q,"url":"https://releases.example.com/%s/manage-agent","sha256":%q,"size":1024,"signature":%q,"key_id":"de410e182810a520","released_at":"2026-12-12T00:00:00Z","min_agent_version":"0.1.0","notes":"n"}`,
			version, arch, version, sha, sig)
	}
	return `{"schema":"agent-release-manifest/v1","channel":"stable","generated_at":"2026-12-13T00:00:00Z","releases":[` +
		entry("1.0.0", "amd64") + `,` + entry("1.1.0", "amd64") + `,` + entry("0.9.0", "arm64") + `]}`
}

func setup(t *testing.T) *Service {
	t.Helper()
	if err := db.Init(&conf.DatabaseConfig{Driver: "sqlite", DBName: ":memory:"}); err != nil {
		t.Fatalf("db init: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.AutoMigrate(); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	old := conf.GlobalConfig
	conf.GlobalConfig = &conf.Config{}
	t.Cleanup(func() { conf.GlobalConfig = old })
	return NewService()
}

func writeManifestFile(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "manifest.json")
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write manifest: %v", err)
	}
	return path
}

func TestManifestNotConfigured(t *testing.T) {
	svc := setup(t)
	if _, _, err := svc.Manifest(context.Background()); !apperrors.IsAppError(err) {
		t.Fatalf("unconfigured manifest err = %v, want app error", err)
	}
}

func TestManifestFromPath(t *testing.T) {
	svc := setup(t)
	conf.GlobalConfig.AgentRelease = conf.AgentReleaseConfig{
		ManifestPath: writeManifestFile(t, validManifest()),
	}
	raw, source, err := svc.Manifest(context.Background())
	if err != nil {
		t.Fatalf("manifest: %v", err)
	}
	if source != "path" || !strings.Contains(string(raw), ManifestSchema) {
		t.Fatalf("source=%q body=%.80s", source, raw)
	}
}

// 结构校验：坏 schema / 非 https 直链 / 缺 sha256 一律拒绝（不转发坏清单）。
func TestManifestValidationRejects(t *testing.T) {
	cases := map[string]string{
		"bad schema": `{"schema":"other/v9","channel":"stable","releases":[` +
			`{"version":"1.0.0","os":"linux","arch":"amd64","url":"https://x.example/a","sha256":"` +
			strings.Repeat("a", 64) + `","signature":"c2ln","key_id":"k"}]}`,
		"http url": `{"schema":"agent-release-manifest/v1","channel":"stable","releases":[` +
			`{"version":"1.0.0","os":"linux","arch":"amd64","url":"http://insecure/a","sha256":"` +
			strings.Repeat("a", 64) + `","signature":"c2ln","key_id":"k"}]}`,
		"missing sha256": `{"schema":"agent-release-manifest/v1","channel":"stable","releases":[` +
			`{"version":"1.0.0","os":"linux","arch":"amd64","url":"https://x.example/a","signature":"c2ln","key_id":"k"}]}`,
		"empty releases": `{"schema":"agent-release-manifest/v1","channel":"stable","releases":[]}`,
		"not json":       `{`,
	}
	for name, content := range cases {
		t.Run(name, func(t *testing.T) {
			svc := setup(t)
			conf.GlobalConfig.AgentRelease = conf.AgentReleaseConfig{
				ManifestPath: writeManifestFile(t, content),
			}
			if _, _, err := svc.Manifest(context.Background()); err == nil {
				t.Fatal("invalid manifest accepted")
			}
		})
	}
}

// 上游模式：缓存命中不回源；ttl=0 每次回源；上游断开时降级用陈旧缓存。
func TestManifestUpstreamCacheAndStale(t *testing.T) {
	svc := setup(t)
	var hits atomic.Int64
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		_, _ = w.Write([]byte(validManifest()))
	}))
	defer upstream.Close()

	conf.GlobalConfig.AgentRelease = conf.AgentReleaseConfig{
		ManifestURL: upstream.URL, CacheTTLSec: 60,
	}
	ctx := context.Background()
	if _, source, err := svc.Manifest(ctx); err != nil || source != "url" {
		t.Fatalf("first fetch: source=%q err=%v", source, err)
	}
	if _, _, err := svc.Manifest(ctx); err != nil {
		t.Fatalf("cached fetch: %v", err)
	}
	if got := hits.Load(); got != 1 {
		t.Fatalf("upstream hits = %d, want 1 (cache hit)", got)
	}

	// ttl=0 绕过缓存读取（模拟过期）：上游断开 → 有缓存就用陈旧数据并标注 stale。
	conf.GlobalConfig.AgentRelease.CacheTTLSec = 0
	upstream.Close()
	raw, source, err := svc.Manifest(ctx)
	if err != nil || !strings.HasPrefix(source, "stale:") || !strings.Contains(string(raw), ManifestSchema) {
		t.Fatalf("stale fallback: source=%q err=%v", source, err)
	}
}

// Ingest：有效条目入账、重复上报幂等去重、坏条目逐条拒绝。
func TestIngestIdempotentAndRejected(t *testing.T) {
	svc := setup(t)
	ctx := context.Background()
	now := time.Now().UTC()
	batch := []Event{
		{ID: "aaaa000000000001", TS: now, Event: EventFetched, Channel: "stable"},
		{ID: "aaaa000000000002", TS: now, Event: EventSucceeded,
			FromVersion: "1.0.0", ToVersion: "1.1.0", SHA256: "ABCD", Channel: "stable"},
		{ID: "", TS: now, Event: EventNoop},                         // 缺 id
		{ID: "aaaa000000000003", TS: now, Event: "made_up_event"},   // 未知事件
		{ID: "aaaa000000000004", TS: time.Time{}, Event: EventNoop}, // 缺 ts
	}
	got, err := svc.Ingest(ctx, 42, batch)
	if err != nil {
		t.Fatalf("ingest: %v", err)
	}
	if got.Accepted != 2 || got.Duplicates != 0 || len(got.Rejected) != 3 {
		t.Fatalf("first ingest = %+v", got)
	}
	// 重放同一批：前两条计入 duplicates，坏条目仍拒绝。
	got, err = svc.Ingest(ctx, 42, batch)
	if err != nil {
		t.Fatalf("re-ingest: %v", err)
	}
	if got.Accepted != 0 || got.Duplicates != 2 || len(got.Rejected) != 3 {
		t.Fatalf("replay ingest = %+v", got)
	}
	rows, total, err := svc.ListByAgent(ctx, 42, 1, 20)
	if err != nil || total != 2 || len(rows) != 2 {
		t.Fatalf("list = %d rows total=%d err=%v", len(rows), total, err)
	}
	// 事件字段原样落库（契约保真），sha256 规范为小写。
	if rows[0].Event != EventSucceeded || rows[0].ToVer != "1.1.0" ||
		strings.ToLower(rows[0].SHA256) != rows[0].SHA256 {
		t.Fatalf("row = %+v", rows[0])
	}
}

// Status：清单最新版本按平台取最高（与 agent 端选择一致）+ fleet 事件聚合。
func TestStatusLatestAndFleet(t *testing.T) {
	svc := setup(t)
	conf.GlobalConfig.AgentRelease = conf.AgentReleaseConfig{
		ManifestPath: writeManifestFile(t, validManifest()),
	}
	ctx := context.Background()
	if _, err := svc.Ingest(ctx, 7, []Event{
		{ID: "b000000000000001", TS: time.Now().UTC(), Event: EventSucceeded, ToVersion: "1.1.0"},
		{ID: "b000000000000002", TS: time.Now().UTC(), Event: EventRolledBack, ToVersion: "1.1.0"},
	}); err != nil {
		t.Fatalf("ingest: %v", err)
	}
	mf, fleet, err := svc.Status(ctx, 10)
	if err != nil {
		t.Fatalf("status: %v", err)
	}
	if !mf.Configured || mf.Channel != "stable" || mf.ReleaseCount != 3 {
		t.Fatalf("manifest status = %+v", mf)
	}
	wantLatest := map[string]string{"amd64": "1.1.0", "arm64": "0.9.0"}
	for _, l := range mf.Latest {
		if wantLatest[l.Arch] != l.Version {
			t.Fatalf("latest[%s] = %s, want %s", l.Arch, l.Version, wantLatest[l.Arch])
		}
	}
	if len(mf.Latest) != 2 {
		t.Fatalf("latest = %+v", mf.Latest)
	}
	if fleet.Total != 2 || fleet.AgentsReporting != 1 ||
		fleet.ByEvent[EventSucceeded] != 1 || fleet.ByEvent[EventRolledBack] != 1 {
		t.Fatalf("fleet = %+v", fleet)
	}
	if len(fleet.Recent) != 2 {
		t.Fatalf("recent = %+v", fleet.Recent)
	}
}

// CompareVersions 与 agent 端语义一致的关键样例。
func TestCompareVersions(t *testing.T) {
	cases := []struct {
		a, b string
		want int
	}{
		{"1.0.0", "1.0.0", 0},
		{"1.0", "1.0.0", 0},
		{"1.1.0", "1.0.9", 1},
		{"1.0.0-alpha", "1.0.0", -1},
		{"1.0.0-alpha.2", "1.0.0-alpha.1", 1},
		{"v2.0.0", "1.9.9", 1},
		{"dev", "0.0.1", -1},
	}
	for _, tc := range cases {
		if got := CompareVersions(tc.a, tc.b); got != tc.want {
			t.Errorf("CompareVersions(%q, %q) = %d, want %d", tc.a, tc.b, got, tc.want)
		}
	}
}
