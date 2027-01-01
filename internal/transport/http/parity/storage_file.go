package parity

import (
	"context"
	"errors"
	"fmt"
	"mime"
	"path"
	"strconv"
	"strings"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/protocol/consts"

	"github.com/tuxbuddy/manage-service/internal/pkg/blob"
	"github.com/tuxbuddy/manage-service/internal/pkg/peerfs"
)

// serveStorageFile 发送存储位置串（ref）指向的文件：
//   - 本地路径：本地缺失时经 peerfs 向其他副本按需拉取，再交给 Hertz 发送；
//   - 对象引用（s3://…）：从对象存储流式转发（支持单段 Range）。
//
// 覆盖 /data 下 artifacts / publish / releases / AI 附件等文件。
func serveStorageFile(ctx context.Context, c *app.RequestContext, ref string) {
	if !blob.IsObjectRef(ref) {
		_ = peerfs.EnsureLocal(ctx, ref)
		app.ServeFileUncompressed(c, ref)
		return
	}
	serveObjectRef(ctx, c, ref)
}

// serveObjectRef 从对象存储转发内容。
func serveObjectRef(ctx context.Context, c *app.RequestContext, ref string) {
	info, err := blob.Stat(ctx, ref)
	if err != nil {
		writeStorageError(c, err)
		return
	}
	c.Header("Accept-Ranges", "bytes")
	c.Header("Content-Type", storageContentType(ref))
	if rangeHeader := string(c.Request.Header.Peek("Range")); rangeHeader != "" {
		start, end, ok := parseByteRange(rangeHeader, info.Size)
		if !ok {
			c.Header("Content-Range", fmt.Sprintf("bytes */%d", info.Size))
			c.SetStatusCode(consts.StatusRequestedRangeNotSatisfiable)
			return
		}
		length := end - start + 1
		rc, err := blob.OpenRange(ctx, ref, start, length)
		if err != nil {
			writeStorageError(c, err)
			return
		}
		c.Header("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, info.Size))
		c.SetStatusCode(consts.StatusPartialContent)
		c.SetBodyStream(rc, int(length))
		return
	}
	rc, _, err := blob.Open(ctx, ref)
	if err != nil {
		writeStorageError(c, err)
		return
	}
	c.SetBodyStream(rc, int(info.Size))
}

func writeStorageError(c *app.RequestContext, err error) {
	if errors.Is(err, blob.ErrNotFound) {
		c.SetStatusCode(consts.StatusNotFound)
		c.SetBodyString("object not found")
		return
	}
	c.SetStatusCode(consts.StatusInternalServerError)
	c.SetBodyString("storage error")
}

// storageContentType 按对象 key 的扩展名推断 Content-Type。
func storageContentType(ref string) string {
	if ct := mime.TypeByExtension(path.Ext(ref)); ct != "" {
		return ct
	}
	return "application/octet-stream"
}

// parseByteRange 解析单段 Range 头（bytes=start-end / bytes=start- / bytes=-suffix）。
func parseByteRange(header string, size int64) (start, end int64, ok bool) {
	if size <= 0 {
		return 0, 0, false
	}
	header = strings.TrimSpace(header)
	if !strings.HasPrefix(header, "bytes=") {
		return 0, 0, false
	}
	spec := strings.TrimSpace(strings.TrimPrefix(header, "bytes="))
	if i := strings.IndexByte(spec, ','); i >= 0 {
		spec = strings.TrimSpace(spec[:i])
	}
	from, to, found := strings.Cut(spec, "-")
	if !found {
		return 0, 0, false
	}
	from, to = strings.TrimSpace(from), strings.TrimSpace(to)
	switch {
	case from == "" && to == "":
		return 0, 0, false
	case from == "":
		// 后缀区间：最后 N 个字节。
		n, err := strconv.ParseInt(to, 10, 64)
		if err != nil || n <= 0 {
			return 0, 0, false
		}
		if n > size {
			n = size
		}
		return size - n, size - 1, true
	default:
		s, err := strconv.ParseInt(from, 10, 64)
		if err != nil || s < 0 || s >= size {
			return 0, 0, false
		}
		if to == "" {
			return s, size - 1, true
		}
		e, err := strconv.ParseInt(to, 10, 64)
		if err != nil || e < s {
			return 0, 0, false
		}
		if e >= size {
			e = size - 1
		}
		return s, e, true
	}
}
