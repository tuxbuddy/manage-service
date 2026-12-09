package parity

import (
	"strings"
	"testing"

	apperrors "github.com/tuxbuddy/manage-service/internal/pkg/errors"
)

// TestPluginNamePattern 与 agent 侧 executePluginAction 的插件名规则保持一致。
func TestPluginNamePattern(t *testing.T) {
	for _, ok := range []string{"demo", "demo-1", "sysinfo.collector", "A_b-1.2"} {
		if !pluginNamePattern.MatchString(ok) {
			t.Fatalf("valid name %q rejected", ok)
		}
	}
	long := "a" + strings.Repeat("b", 64)
	for _, bad := range []string{"", "我的插件", "../evil", "/abs/path", "..", "-lead", long} {
		if pluginNamePattern.MatchString(bad) {
			t.Fatalf("invalid name %q accepted", bad)
		}
	}
}

// TestNormalizePluginConfig 覆盖插件 YAML 校验：必须是 mapping。
func TestNormalizePluginConfig(t *testing.T) {
	got, err := normalizePluginConfig("\n  name: demo\ncron: '0 */5 * * * *'\n  ")
	if err != nil {
		t.Fatalf("valid config rejected: %v", err)
	}
	if strings.HasPrefix(got, "\n") || strings.HasSuffix(got, " ") {
		t.Fatalf("config not trimmed: %q", got)
	}
	cases := map[string]string{
		"":            "config (YAML) is required",
		"   ":         "config (YAML) is required",
		"a: [1":       "config (YAML) is invalid",
		"- a\n- b\n": "config (YAML) must be a mapping",
		"just-a-str":  "config (YAML) must be a mapping",
	}
	for raw, want := range cases {
		_, err := normalizePluginConfig(raw)
		if err == nil {
			t.Fatalf("config %q was accepted", raw)
		}
		if got := apperrors.MessageOf(err); got != want {
			t.Fatalf("config %q error = %q, want %q", raw, got, want)
		}
	}
	huge := "name: demo\ndescription: " + strings.Repeat("x", maxPluginConfigBytes)
	if _, err := normalizePluginConfig(huge); err == nil ||
		apperrors.MessageOf(err) != "config (YAML) is too large" {
		t.Fatalf("oversized config not rejected: %v", err)
	}
}

// TestNormalizePluginFilename 只保留文件名，避免 ../ 进入任务 payload 与审计日志。
func TestNormalizePluginFilename(t *testing.T) {
	cases := []struct{ plugin, filename, want string }{
		{"demo", "../escape.sh", "escape.sh"},
		{"demo", "a/b/c.bin", "c.bin"},
		{"demo", "  spaced.sh  ", "spaced.sh"},
		{"demo", "", "demo.bin"},
		{"demo", "..", "demo.bin"},
		{"demo", ".", "demo.bin"},
	}
	for _, c := range cases {
		if got := normalizePluginFilename(c.plugin, c.filename); got != c.want {
			t.Fatalf("normalizePluginFilename(%q, %q) = %q, want %q", c.plugin, c.filename, got, c.want)
		}
	}
	if got := normalizePluginFilename("demo", strings.Repeat("x", 300)); len(got) > 200 {
		t.Fatalf("filename not truncated: %d", len(got))
	}
}
