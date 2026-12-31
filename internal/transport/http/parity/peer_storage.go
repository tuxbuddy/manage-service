package parity

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/app/server"

	"github.com/tuxbuddy/manage-service/internal/pkg/peerfs"
)

// RegisterPeerStorage 注册副本间文件读取/删除/写穿复制端点（HMAC 签名校验，见 peerfs）。
func RegisterPeerStorage(h *server.Hertz) {
	h.GET(peerfs.InternalPath, peerStorageGet)
	h.DELETE(peerfs.InternalPath, peerStorageDelete)
	h.PUT(peerfs.InternalPath, peerStoragePut)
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

// peerStoragePut 接收其他副本写穿复制过来的文件：完整落临时文件后原子替换。
func peerStoragePut(_ context.Context, c *app.RequestContext) {
	path, ok := authorizedPeerPath(c)
	if !ok {
		return
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		c.AbortWithStatus(http.StatusInternalServerError)
		return
	}
	body, err := c.Body()
	if err != nil {
		c.AbortWithStatus(http.StatusBadRequest)
		return
	}
	tmp, err := os.CreateTemp(dir, ".peerfs-recv-*")
	if err != nil {
		c.AbortWithStatus(http.StatusInternalServerError)
		return
	}
	tmpName := tmp.Name()
	_, writeErr := tmp.Write(body)
	closeErr := tmp.Close()
	if writeErr != nil || closeErr != nil {
		_ = os.Remove(tmpName)
		c.AbortWithStatus(http.StatusInternalServerError)
		return
	}
	if err := os.Rename(tmpName, path); err != nil {
		_ = os.Remove(tmpName)
		c.AbortWithStatus(http.StatusInternalServerError)
		return
	}
	c.SetStatusCode(http.StatusNoContent)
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
