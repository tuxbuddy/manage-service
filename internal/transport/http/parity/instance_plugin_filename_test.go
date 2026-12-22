package parity

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func TestNormalizePluginFilenameTruncatesOnUTF8Boundary(t *testing.T) {
	name := normalizePluginFilename("demo", strings.Repeat("插件文件", 100)+".rpm")
	if !utf8.ValidString(name) {
		t.Fatalf("filename is not valid UTF-8: %q", name)
	}
	if len(name) > 200 {
		t.Fatalf("filename too long: %d bytes", len(name))
	}
	if name == "" || strings.ContainsRune(name, '/') {
		t.Fatalf("unexpected filename: %q", name)
	}
}
