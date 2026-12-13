// Package docs 嵌入对外发布的机读契约文件，供 HTTP 端点直读（issue #16）。
//
// 为什么不走运行期生成：生成器需要 Go 工具链与源码（go/packages），生产
// 镜像里两者都没有；入库文件由 CI 漂移测试保证与代码一致，直接嵌入即得
// 「与本次构建同源」的契约。
package docs

import _ "embed"

// openapiJSON 入库的 OpenAPI 3 契约原文。
// 重新生成：go test ./internal/transport/http/openapi -run TestOpenAPISpec -update
//
//go:embed openapi.json
var openapiJSON []byte

// OpenAPIJSON 返回入库的 OpenAPI 契约（含末尾换行，application/json 直出）。
func OpenAPIJSON() []byte {
	return openapiJSON
}
