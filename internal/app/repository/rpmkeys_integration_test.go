package repository

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/tuxbuddy/manage-service/internal/conf"
	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// TestRPMSignatureIntegration 使用真实 rpmkeys 校验签名。
// 需要 RPMKEYS_TEST_SIGNED_RPM（已签名 rpm）与 RPMKEYS_TEST_PUBLIC_KEY（armored 公钥）；
// 未设置或系统没有 rpmkeys 时跳过。RPM 工具链容器见 deploy/e2e/compose.yaml。
func TestRPMSignatureIntegration(t *testing.T) {
	rpmPath := os.Getenv("RPMKEYS_TEST_SIGNED_RPM")
	keyPath := os.Getenv("RPMKEYS_TEST_PUBLIC_KEY")
	if rpmPath == "" || keyPath == "" {
		t.Skip("RPMKEYS_TEST_SIGNED_RPM / RPMKEYS_TEST_PUBLIC_KEY are not set")
	}
	if _, err := exec.LookPath("rpmkeys"); err != nil {
		t.Skip("rpmkeys is not installed")
	}
	if err := db.Init(&conf.DatabaseConfig{Driver: "sqlite", DBName: ":memory:"}); err != nil {
		t.Fatalf("db init: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.AutoMigrate(); err != nil {
		t.Fatalf("automigrate: %v", err)
	}
	old := conf.GlobalConfig
	conf.GlobalConfig = &conf.Config{}
	t.Cleanup(func() { conf.GlobalConfig = old })

	keyData, err := os.ReadFile(keyPath)
	if err != nil {
		t.Fatalf("read public key: %v", err)
	}
	key := &model.RepositoryGPGKey{RepositoryID: 1, Name: "e2e", Fingerprint: "e2e",
		PublicKey: string(keyData)}
	if err := db.GetDB().Create(key).Error; err != nil {
		t.Fatalf("create gpg key: %v", err)
	}

	svc := NewService()
	if err := svc.verifyRPMSignature(context.Background(), 1, rpmPath); err != nil {
		t.Fatalf("valid signature rejected: %v", err)
	}

	// 篡改包体后必须失败。
	raw, err := os.ReadFile(rpmPath)
	if err != nil {
		t.Fatalf("read rpm: %v", err)
	}
	raw[len(raw)-8] ^= 0xff
	tampered := filepath.Join(t.TempDir(), "tampered.rpm")
	if err := os.WriteFile(tampered, raw, 0o644); err != nil {
		t.Fatalf("write tampered rpm: %v", err)
	}
	if err := svc.verifyRPMSignature(context.Background(), 1, tampered); err == nil {
		t.Fatal("tampered rpm accepted")
	}
}
