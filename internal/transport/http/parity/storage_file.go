package parity

import (
	"context"

	"github.com/cloudwego/hertz/pkg/app"

	"github.com/tuxbuddy/manage-service/internal/pkg/peerfs"
)

// serveStorageFile 在本地缺失文件时经 peerfs 向其他副本按需拉取，再交给 Hertz 发送。
// 覆盖 /data 下 artifacts / publish / releases / AI 附件等 per-replica 卷上的文件。
func serveStorageFile(ctx context.Context, c *app.RequestContext, path string) {
	_ = peerfs.EnsureLocal(ctx, path)
	app.ServeFileUncompressed(c, path)
}
