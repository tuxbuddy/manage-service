// Package mirror 对外提供已发布的仓库文件（元数据、签名与包体）。
//
// 节点不经过控制台鉴权，直接按 URL 拉取：
//
//	GET /repo/<repository_id>/current/<path>
//	GET /repo/<repository_id>/revisions/<revision_key>/<path>
//
// current 跟随发布时原子切换的软链；revisions 路径不可变，适合固定版本分发。
package mirror

import (
	"context"
	"os"
	"path/filepath"
	"strings"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/app/server"

	apprepo "github.com/tuxbuddy/manage-service/internal/app/repository"
	"github.com/tuxbuddy/manage-service/internal/pkg/peerfs"
)

// Handler 提供发布目录的只读文件服务。
type Handler struct {
	store *apprepo.Store
}

func NewHandler(store *apprepo.Store) *Handler {
	return &Handler{store: store}
}

// Register 注册公开仓库路由（无 JWT，节点直接访问）。
func (h *Handler) Register(r *server.Hertz) {
	r.GET("/repo/:repository_id/current/*filepath", h.serveCurrent)
	r.HEAD("/repo/:repository_id/current/*filepath", h.serveCurrent)
	r.GET("/repo/:repository_id/revisions/:revision_key/*filepath", h.serveRevision)
	r.HEAD("/repo/:repository_id/revisions/:revision_key/*filepath", h.serveRevision)
}

func (h *Handler) serveCurrent(_ context.Context, ctx *app.RequestContext) {
	h.serve(ctx, "current")
}

func (h *Handler) serveRevision(_ context.Context, ctx *app.RequestContext) {
	h.serve(ctx, string(ctx.Param("revision_key")))
}

func (h *Handler) serve(ctx *app.RequestContext, revisionKey string) {
	repositoryID, err := apprepo.ParseRepositoryID(string(ctx.Param("repository_id")))
	if err != nil {
		ctx.AbortWithStatus(404)
		return
	}
	rel := strings.TrimPrefix(string(ctx.Param("filepath")), "/")
	if rel == "" {
		ctx.AbortWithStatus(404)
		return
	}
	target, err := h.store.ResolveFile(repositoryID, revisionKey, rel)
	if err != nil {
		ctx.AbortWithStatus(404)
		return
	}
	// 发布树在 per-replica /data 上时，本地缺失可从其他副本按需拉取（issue #180）。
	_ = peerfs.EnsureLocal(context.Background(), target)
	info, err := os.Stat(target)
	if err != nil || !info.Mode().IsRegular() {
		ctx.AbortWithStatus(404)
		return
	}

	if revisionKey == "current" {
		ctx.Header("Cache-Control", "public, max-age=60")
	} else {
		ctx.Header("Cache-Control", "public, max-age=31536000, immutable")
	}
	if contentType := contentTypeFor(target); contentType != "" {
		ctx.Header("Content-Type", contentType)
	}
	// 不走 ctx.File 的按需 gzip：仓库 payload 本身已压缩，gzip 只会烧 CPU 并把 <file>.hertzgzip 写进发布树。
	app.ServeFileUncompressed(ctx, target)
}

func contentTypeFor(name string) string {
	switch strings.ToLower(filepath.Ext(name)) {
	case ".gz":
		return "application/gzip"
	case ".xml":
		return "application/xml"
	case ".asc", ".gpg":
		return "application/pgp-signature"
	default:
		return ""
	}
}
