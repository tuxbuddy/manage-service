// openapi_csp_test.go issue #73：文档页内联脚本的 CSP 哈希与页面结构约束——
// 全局 script-src 'self' 不含 unsafe-inline，文档页靠 sha256 放行；
// 页面若新增/改动内联脚本，哈希运行时自动跟进，这里钉住「唯一脚本块 +
// 哈希可计算」两个前提。
package parity

import (
	"crypto/sha256"
	"encoding/base64"
	"strings"
	"testing"
)

func TestOpenAPIDocsScriptHash(t *testing.T) {
	// 页面只有一个内联脚本块（哈希覆盖完整；新增脚本块会破坏该前提）。
	if n := strings.Count(openapiDocsHTML, "<script>"); n != 1 {
		t.Fatalf("文档页 <script> 块数 = %d, want 1（新增脚本块需同步 CSP 口径）", n)
	}
	if n := strings.Count(openapiDocsHTML, "</script>"); n != 1 {
		t.Fatalf("文档页 </script> 块数 = %d, want 1", n)
	}

	got := OpenAPIDocsScriptHash()
	if !strings.HasPrefix(got, "sha256-") {
		t.Fatalf("hash = %q, want sha256- 前缀", got)
	}
	// 与手工提取 script 正文计算的哈希一致（浏览器按原始字节算同值）。
	start := strings.Index(openapiDocsHTML, "<script>") + len("<script>")
	end := strings.Index(openapiDocsHTML, "</script>")
	sum := sha256.Sum256([]byte(openapiDocsHTML[start:end]))
	want := "sha256-" + base64.StdEncoding.EncodeToString(sum[:])
	if got != want {
		t.Fatalf("hash = %q, want %q", got, want)
	}
	// 幂等（sync.Once）。
	if again := OpenAPIDocsScriptHash(); again != got {
		t.Fatalf("hash 不幂等: %q != %q", again, got)
	}
}
