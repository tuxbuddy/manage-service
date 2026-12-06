package repository

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// verifyRPMSignature 在仓库登记了 GPG 公钥且系统有 rpmkeys 时校验 RPM 包头签名。
// 没有公钥或没有 rpmkeys（非 RPM 主机）时跳过，保持旧行为。
// 校验失败的包不会进入索引，并在同步任务中记录失败原因（等价于隔离）。
func (s *Service) verifyRPMSignature(ctx context.Context, repositoryID uint64, path string) error {
	if !strings.HasSuffix(strings.ToLower(path), ".rpm") {
		return nil
	}
	keys, err := s.gpgKeys.List(ctx, repositoryID)
	if err != nil || len(keys) == 0 {
		return nil
	}
	rpmkeys, err := exec.LookPath("rpmkeys")
	if err != nil {
		return nil
	}
	dbDir, err := os.MkdirTemp("", "manage-rpmdb-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dbDir)
	for _, key := range keys {
		keyFile := filepath.Join(dbDir, fmt.Sprintf("key-%d.asc", key.ID))
		if err := os.WriteFile(keyFile, []byte(key.PublicKey), 0o600); err != nil {
			return err
		}
		cmd := exec.CommandContext(ctx, rpmkeys, "--dbpath", dbDir, "--import", keyFile)
		if output, err := cmd.CombinedOutput(); err != nil {
			return fmt.Errorf("import GPG key %s: %v (%s)", key.Name, err, truncate(string(output), 200))
		}
	}
	cmd := exec.CommandContext(ctx, rpmkeys, "--dbpath", dbDir, "--checksig", path)
	output, err := cmd.CombinedOutput()
	message := string(output)
	if err != nil || (!strings.Contains(message, "digests signatures OK") &&
		!strings.Contains(message, "digests OK")) {
		return fmt.Errorf("RPM signature is not valid: %s", truncate(strings.TrimSpace(message), 200))
	}
	return nil
}
