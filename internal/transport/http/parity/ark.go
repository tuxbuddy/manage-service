package parity

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"io"
	"os"
	"strings"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/app/server"

	authsvc "github.com/tuxbuddy/manage-service/internal/app/auth"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
)

func RegisterArkAccess(h *server.Hertz) {
	h.POST("/internal/v1/ark/access", ArkAccess)
}

// ArkAccess accepts a dedicated service credential. Neither a console session,
// the read-only inventory API key nor the reverse context token can use it.
func ArkAccess(ctx context.Context, c *app.RequestContext) {
	c.Header("Cache-Control", "no-store")
	key := os.Getenv("ARK_ACCESS_TOKEN")
	if len(key) < 32 || key == os.Getenv("ARK_CONTEXT_TOKEN") || key == os.Getenv("ARK_LOGOUT_KEY") ||
		subtle.ConstantTimeCompare(c.GetHeader("Authorization"), []byte("Bearer "+key)) != 1 {
		c.AbortWithStatus(401)
		return
	}
	var req struct {
		Source   string `json:"source"`
		Issuer   string `json:"issuer"`
		Subject  string `json:"subject"`
		Project  string `json:"project_id"`
		Overview bool   `json:"overview"`
	}
	raw := c.Request.Body()
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if len(raw) > 4096 || d.Decode(&req) != nil || d.Decode(new(any)) != io.EOF || req.Subject == "" || len(req.Subject) > 255 ||
		strings.TrimSpace(req.Subject) != req.Subject || len(req.Project) > 20 {
		c.AbortWithStatus(400)
		return
	}
	auth := authsvc.Default()
	if req.Source == "" || req.Source != os.Getenv("ARK_CONTEXT_SOURCE") || !auth.MatchesOIDCIssuer(req.Issuer) {
		c.AbortWithStatus(403)
		return
	}
	access, err := dao.NewUserRepository().ArkAccess(ctx, req.Issuer, req.Subject, req.Project, req.Overview)
	if err != nil {
		c.AbortWithStatus(503)
		return
	}
	c.JSON(200, access)
}
