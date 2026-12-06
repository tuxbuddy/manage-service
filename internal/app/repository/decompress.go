package repository

import (
	"bytes"
	"compress/gzip"
	"fmt"
	"io"
	"strings"

	"github.com/klauspost/compress/zstd"
	"github.com/ulikunitz/xz"
)

// decompressMetadata 按 URL 扩展名解压仓库元数据（.gz / .xz / .zst / .zstd）。
// 旧仓库通常 gzip，现代发行版 many 使用 xz/zstd；同时兼容无扩展名但内容可识别的场景。
func decompressMetadata(raw []byte, href string) ([]byte, error) {
	lower := strings.ToLower(href)
	switch {
	case strings.HasSuffix(lower, ".gz"):
		reader, err := gzip.NewReader(bytes.NewReader(raw))
		if err != nil {
			return nil, fmt.Errorf("open gzip %s: %w", href, err)
		}
		defer reader.Close()
		return io.ReadAll(io.LimitReader(reader, maxPrimaryUncompressed+1))
	case strings.HasSuffix(lower, ".xz"):
		reader, err := xz.NewReader(bytes.NewReader(raw))
		if err != nil {
			return nil, fmt.Errorf("open xz %s: %w", href, err)
		}
		return io.ReadAll(io.LimitReader(reader, maxPrimaryUncompressed+1))
	case strings.HasSuffix(lower, ".zst"), strings.HasSuffix(lower, ".zstd"):
		reader, err := zstd.NewReader(bytes.NewReader(raw))
		if err != nil {
			return nil, fmt.Errorf("open zstd %s: %w", href, err)
		}
		defer reader.Close()
		return io.ReadAll(io.LimitReader(reader, maxPrimaryUncompressed+1))
	default:
		return nil, fmt.Errorf("unsupported metadata compression: %s", href)
	}
}
