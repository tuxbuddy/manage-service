package agentrelease

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/tuxbuddy/manage-service/internal/conf"
	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

func newTestService(t *testing.T, mutate func(*conf.ReleaseConfig)) *Service {
	t.Helper()
	old := conf.GlobalConfig
	conf.GlobalConfig = &conf.Config{Release: conf.ReleaseConfig{
		Dir:              t.TempDir(),
		MaxArtifactBytes: 1 << 20,
		MaxManifestBytes: 1 << 20,
	}}
	if mutate != nil {
		mutate(&conf.GlobalConfig.Release)
	}
	t.Cleanup(func() { conf.GlobalConfig = old })
	return NewService()
}

func setupDB(t *testing.T) {
	t.Helper()
	if err := db.Init(&conf.DatabaseConfig{Driver: "sqlite", DBName: ":memory:"}); err != nil {
		t.Fatalf("db init: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.AutoMigrate(); err != nil {
		t.Fatalf("migrate: %v", err)
	}
}

// validManifestJSON 造一份结构合法的清单（签名内容不验真，控制面不持公钥）。
func validManifestJSON(t *testing.T, channel string) []byte {
	t.Helper()
	raw := map[string]any{
		"schema":       ManifestSchema,
		"channel":      channel,
		"generated_at": "2026-12-13T10:00:00Z",
		"releases": []map[string]any{
			{
				"version":   "0.3.0",
				"os":        "linux",
				"arch":      "arm64",
				"url":       "http://10.0.0.1:18080/api/v1/agent-releases/artifacts/abc123",
				"sha256":    strings.Repeat("a", 64),
				"size":      13208688,
				"signature": base64.StdEncoding.EncodeToString([]byte("sig")),
				"key_id":    "3f2a91c0b7d45e68",
			},
		},
	}
	b, err := json.Marshal(raw)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestPublishAndGetManifest(t *testing.T) {
	svc := newTestService(t, nil)
	raw := validManifestJSON(t, "stable")
	channel, releases, err := svc.PublishManifest(raw)
	if err != nil {
		t.Fatalf("publish: %v", err)
	}
	if channel != "stable" || releases != 1 {
		t.Fatalf("channel=%q releases=%d", channel, releases)
	}
	got, err := svc.GetManifest("stable")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if !bytes.Contains(got, []byte(ManifestSchema)) || !bytes.Contains(got, []byte(`"0.3.0"`)) {
		t.Fatalf("unexpected manifest: %s", got)
	}
	// 缺省 channel = stable。
	if _, err := svc.GetManifest(""); err != nil {
		t.Fatalf("default channel: %v", err)
	}
	// 未发布的 channel 报 NotFound。
	if _, err := svc.GetManifest("beta"); err == nil {
		t.Fatal("expected error for unpublished channel")
	}
	// 非法 channel 名被拒（不能穿越目录）。
	if _, err := svc.GetManifest("../etc"); err == nil {
		t.Fatal("expected invalid channel to be rejected")
	}
}

func TestPublishManifestRejectsInvalid(t *testing.T) {
	// JSON 往返后 releases 是 []any，取首条的辅助函数。
	entry := func(m map[string]any) map[string]any {
		return m["releases"].([]any)[0].(map[string]any)
	}
	cases := []struct {
		name   string
		mutate func(map[string]any)
	}{
		{"wrong schema", func(m map[string]any) { m["schema"] = "other/v1" }},
		{"bad channel", func(m map[string]any) { m["channel"] = "Stable!" }},
		{"missing releases", func(m map[string]any) { delete(m, "releases") }},
		{"bad entry sha256", func(m map[string]any) {
			entry(m)["sha256"] = "abc"
		}},
		{"non hex sha256", func(m map[string]any) {
			entry(m)["sha256"] = strings.Repeat("z", 64)
		}},
		{"missing signature", func(m map[string]any) {
			entry(m)["signature"] = ""
		}},
		{"bad base64 signature", func(m map[string]any) {
			entry(m)["signature"] = "!!!!"
		}},
		{"missing key id", func(m map[string]any) {
			entry(m)["key_id"] = ""
		}},
		{"ftp url", func(m map[string]any) {
			entry(m)["url"] = "ftp://dl.example.com/a"
		}},
		{"missing version", func(m map[string]any) {
			entry(m)["version"] = ""
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			svc := newTestService(t, nil)
			var raw map[string]any
			if err := json.Unmarshal(validManifestJSON(t, "stable"), &raw); err != nil {
				t.Fatal(err)
			}
			c.mutate(raw)
			body, err := json.Marshal(raw)
			if err != nil {
				t.Fatal(err)
			}
			if _, _, err := svc.PublishManifest(body); err == nil {
				t.Fatal("expected rejection")
			}
		})
	}

	// 非 JSON 与超限清单同样被拒。
	svc := newTestService(t, nil)
	if _, _, err := svc.PublishManifest([]byte("{broken")); err == nil {
		t.Fatal("expected malformed JSON to be rejected")
	}
	oversized := newTestService(t, func(c *conf.ReleaseConfig) { c.MaxManifestBytes = 16 })
	if _, _, err := oversized.PublishManifest(validManifestJSON(t, "stable")); err == nil {
		t.Fatal("expected oversized manifest to be rejected")
	}
}

func TestArtifactRoundtripAndGuards(t *testing.T) {
	svc := newTestService(t, nil)
	payload := []byte("fake-agent-binary")
	if err := svc.PutArtifact("abc123-0.3.0-arm64", int64(len(payload)), bytes.NewReader(payload)); err != nil {
		t.Fatalf("put: %v", err)
	}
	f, size, err := svc.OpenArtifact("abc123-0.3.0-arm64")
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer f.Close()
	got, _ := io.ReadAll(f)
	if size != int64(len(payload)) || !bytes.Equal(got, payload) {
		t.Fatalf("content mismatch size=%d", size)
	}

	// 路径穿越 / 非法文件名一律拒绝。
	for _, name := range []string{"../evil", "/abs/path", "a/b", "..", "", ".hidden"} {
		if err := svc.PutArtifact(name, 1, strings.NewReader("x")); err == nil {
			t.Fatalf("name %q accepted", name)
		}
		if _, _, err := svc.OpenArtifact(name); err == nil {
			t.Fatalf("open name %q accepted", name)
		}
	}

	// 不存在的制品报 NotFound。
	if _, _, err := svc.OpenArtifact("missing.bin"); err == nil {
		t.Fatal("expected not found")
	}

	// 声明超限直接拒绝。
	big := newTestService(t, func(c *conf.ReleaseConfig) { c.MaxArtifactBytes = 8 })
	if err := big.PutArtifact("big.bin", 100, strings.NewReader("0123456789")); err == nil {
		t.Fatal("expected declared oversize to be rejected")
	}
	// 未声明长度（chunked）时靠边写边计数兜底。
	if err := big.PutArtifact("big2.bin", -1, strings.NewReader("0123456789")); err == nil {
		t.Fatal("expected streamed oversize to be rejected")
	}
}

func TestRecordEventsIdempotentAndValidated(t *testing.T) {
	setupDB(t)
	svc := newTestService(t, nil)
	ctx := context.Background()

	events := []EventInput{
		{ID: "aaaaaaaaaaaaaaaa", Event: "replaced", ToVersion: "0.3.0", TS: time.Now().UTC()},
		{ID: "bbbbbbbbbbbbbbbb", Event: "succeeded", ToVersion: "0.3.0"},
	}
	inserted, err := svc.RecordEvents(ctx, 42, events)
	if err != nil {
		t.Fatalf("record: %v", err)
	}
	if inserted != 2 {
		t.Fatalf("inserted = %d, want 2", inserted)
	}

	// 断网重放同一批事件：唯一索引兜底，幂等为 0。
	inserted, err = svc.RecordEvents(ctx, 42, events)
	if err != nil {
		t.Fatalf("replay: %v", err)
	}
	if inserted != 0 {
		t.Fatalf("replay inserted = %d, want 0", inserted)
	}

	// 落库内容抽查（detail 超长截断）。
	long := strings.Repeat("d", 8000)
	if _, err := svc.RecordEvents(ctx, 42, []EventInput{{ID: "cccccccccccccccc", Event: "rolled_back", Detail: long}}); err != nil {
		t.Fatalf("record long detail: %v", err)
	}
	var row model.AgentSelfUpdateEvent
	if err := db.GetDB().Where("event_id = ?", "cccccccccccccccc").First(&row).Error; err != nil {
		t.Fatalf("read back: %v", err)
	}
	if len(row.Detail) != maxDetailBytes {
		t.Fatalf("detail len = %d, want %d", len(row.Detail), maxDetailBytes)
	}

	// 校验面。
	if _, err := svc.RecordEvents(ctx, 0, events); err == nil {
		t.Fatal("agent_id 0 rejected")
	}
	if _, err := svc.RecordEvents(ctx, 42, nil); err == nil {
		t.Fatal("empty events rejected")
	}
	if _, err := svc.RecordEvents(ctx, 42, []EventInput{{ID: "", Event: "replaced"}}); err == nil {
		t.Fatal("missing event id rejected")
	}
	if _, err := svc.RecordEvents(ctx, 42, []EventInput{{ID: "dddddddddddddddd", Event: "Not-Snake"}}); err == nil {
		t.Fatal("invalid event name rejected")
	}
	tooMany := make([]EventInput, maxEventsPerBatch+1)
	for i := range tooMany {
		tooMany[i] = EventInput{ID: strings.Repeat("e", 15) + string(rune('a'+i%26)), Event: "noop"}
	}
	if _, err := svc.RecordEvents(ctx, 42, tooMany); err == nil {
		t.Fatal("oversized batch rejected")
	}
}
