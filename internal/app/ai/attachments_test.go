package ai

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
	"unicode/utf8"
)

// TestExtractPDFTextDrainsLargeOutputAndCaps 回归：pdftotext 输出超过截断上限
// 时，父进程必须继续排空 stdout 管道（只保留前 limit+1 字节），否则子进程
// 写满管道会一直阻塞到 20s 超时。
func TestExtractPDFTextDrainsLargeOutputAndCaps(t *testing.T) {
	dir := t.TempDir()
	script := filepath.Join(dir, "pdftotext")
	// 256KB 输出，远大于管道缓冲与 limit=1024。
	body := "#!/bin/sh\nhead -c 262144 /dev/zero | tr '\\0' 'a'\n"
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatalf("write fake pdftotext: %v", err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	data, err := extractPDFTextContext(ctx, "fake.pdf", 1024)
	if err != nil {
		t.Fatalf("extractPDFTextContext: %v", err)
	}
	if len(data) != 1025 {
		t.Fatalf("captured %d bytes, want limit+1=1025", len(data))
	}
	if data[0] != 'a' {
		t.Fatalf("unexpected content %q", data[:1])
	}
}

// TestTruncateUTF8BytesKeepsRuneBoundary 截断必须停留在完整 rune 边界。
func TestTruncateUTF8BytesKeepsRuneBoundary(t *testing.T) {
	// 字节布局：a(1) b(1) 你(3) 好(3)
	in := []byte("ab你好")
	cases := []struct {
		limit int64
		want  string
	}{
		{0, ""},
		{1, "a"},
		{2, "ab"},
		{4, "ab"},  // 4 落在「你」中间，回退到边界
		{5, "ab你"}, // 5 恰好是「好」起点
		{99, "ab你好"},
	}
	for _, tc := range cases {
		got := truncateUTF8Bytes(in, tc.limit)
		if string(got) != tc.want {
			t.Fatalf("limit %d: got %q, want %q", tc.limit, got, tc.want)
		}
		if !utf8.Valid(got) {
			t.Fatalf("limit %d: result is not valid UTF-8", tc.limit)
		}
	}
}
