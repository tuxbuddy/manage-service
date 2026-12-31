package parity

import (
	"context"
	"net/http"
	"os"
	"time"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/app/server"

	"github.com/tuxbuddy/manage-service/internal/pkg/peerfs"
)

// RegisterPeerStorage 注册副本间文件读取/删除端点（HMAC 签名校验，见 peerfs）。
func RegisterPeerStorage(h *server.Hertz) {
	h.GET(peerfs.InternalPath, peerStorageGet)
	h.DELETE(peerfs.InternalPath, peerStorageDelete)
}

func authorizedPeerPath(c *app.RequestContext) (string, bool) {
	path, ok := peerfs.ValidateRequestPath(c.Query("path"))
	if !ok {
		c.AbortWithStatus(http.StatusForbidden)
		return "", false
	}
	if !peerfs.Verify(string(c.Method()), path,
		string(c.GetHeader(peerfs.HeaderTimestamp)),
		string(c.GetHeader(peerfs.HeaderSignature)), time.Now()) {
		c.AbortWithStatus(http.StatusForbidden)
		return "", false
	}
	return path, true
}

func peerStorageGet(_ context.Context, c *app.RequestContext) {
	path, ok := authorizedPeerPath(c)
	if !ok {
		return
	}
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() {
		c.AbortWithStatus(http.StatusNotFound)
		return
	}
	app.ServeFileUncompressed(c, path)
}

func peerStorageDelete(_ context.Context, c *app.RequestContext) {
	path, ok := authorizedPeerPath(c)
	if !ok {
		return
	}
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		c.AbortWithStatus(http.StatusInternalServerError)
		return
	}
	c.SetStatusCode(http.StatusNoContent)
}
