package db

import (
	"testing"

	"github.com/tuxbuddy/manage-service/internal/conf"
)

// TestBackfillUserOIDCIssuer 存量 OIDC 绑定迁移：
//   - 旧模型空串 oidc_sub 归一为 NULL；
//   - 重复 sub 保留最早一行、其余解除绑定（避免回填撞唯一索引）；
//   - 配置 issuer 时回填 oidc_issuer；重复执行幂等。
func TestBackfillUserOIDCIssuer(t *testing.T) {
	setupMigrateDB(t)
	old := conf.GlobalConfig
	conf.GlobalConfig = &conf.Config{Auth: conf.AuthConfig{
		OIDC: conf.AuthOIDCConfig{IssuerURL: "https://issuer.example"},
	}}
	t.Cleanup(func() { conf.GlobalConfig = old })
	if err := Migrate(); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	insert := func(name, oidcSub string) {
		t.Helper()
		if err := DB.Exec(
			"INSERT INTO users (username, password_hash, status, oidc_sub) VALUES (?, ?, 1, ?)",
			name, "x", oidcSub).Error; err != nil {
			t.Fatalf("insert %s: %v", name, err)
		}
	}
	insert("local-empty", "")
	insert("bound-single", "999")
	insert("bound-dup-early", "123")
	insert("bound-dup-late", "123")
	if err := backfillUserOIDCIssuer(); err != nil {
		t.Fatalf("backfill: %v", err)
	}
	type row struct {
		Username   string
		OIDCIssuer *string `gorm:"column:oidc_issuer"`
		OIDCSub    *string `gorm:"column:oidc_sub"`
	}
	load := func(username string) row {
		t.Helper()
		var r row
		if err := DB.Raw("SELECT username, oidc_issuer, oidc_sub FROM users WHERE username = ?", username).
			Scan(&r).Error; err != nil {
			t.Fatalf("load %s: %v", username, err)
		}
		return r
	}
	if r := load("local-empty"); r.OIDCSub != nil || r.OIDCIssuer != nil {
		t.Fatalf("empty sub must be normalized to NULL: %+v", r)
	}
	if r := load("bound-single"); r.OIDCSub == nil || *r.OIDCSub != "999" ||
		r.OIDCIssuer == nil || *r.OIDCIssuer != "https://issuer.example" {
		t.Fatalf("single binding backfill wrong: %+v", r)
	}
	if r := load("bound-dup-early"); r.OIDCSub == nil || *r.OIDCSub != "123" ||
		r.OIDCIssuer == nil || *r.OIDCIssuer != "https://issuer.example" {
		t.Fatalf("earliest duplicate must be kept and backfilled: %+v", r)
	}
	if r := load("bound-dup-late"); r.OIDCSub != nil || r.OIDCIssuer != nil {
		t.Fatalf("later duplicate must be unbound: %+v", r)
	}
	// 幂等重跑。
	if err := backfillUserOIDCIssuer(); err != nil {
		t.Fatalf("backfill rerun: %v", err)
	}
	if r := load("bound-dup-late"); r.OIDCSub != nil {
		t.Fatalf("rerun must not change unbound duplicate: %+v", r)
	}
	if r := load("bound-single"); r.OIDCSub == nil || *r.OIDCSub != "999" ||
		r.OIDCIssuer == nil || *r.OIDCIssuer != "https://issuer.example" {
		t.Fatalf("rerun changed single binding: %+v", r)
	}
}
