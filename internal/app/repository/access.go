package repository

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"fmt"
	"strings"
	"time"

	apperrors "github.com/tuxbuddy/manage-service/internal/pkg/errors"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// StorageNodeAccess 是远程仓库节点的接入信息与安装/升级指令。
// 指令里的 server/node-id/token 均为真实值，可直接在节点主机执行。
type StorageNodeAccess struct {
	NodeID         uint64 `json:"node_id"`
	NodeName       string `json:"node_name"`
	Kind           string `json:"kind"`
	ServerURL      string `json:"server_url"`
	Token          string `json:"token,omitempty"`
	RootPath       string `json:"root_path"`
	EnrollURL      string `json:"enroll_url"`
	InstallCommand string `json:"install_command"`
	UpgradeCommand string `json:"upgrade_command"`
}

// RotateStorageNodeSecret 轮换远程节点接入令牌；旧令牌立即失效。
// 手动注册/节点重装时使用，返回新令牌（只在此刻可见）。
func (s *Service) RotateStorageNodeSecret(ctx context.Context, operator *model.User, nodeID uint64) (
	*model.RepositoryStorageNode, string, error,
) {
	repo := dao.NewStorageNodeRepository()
	node, err := repo.Get(ctx, nodeID)
	if err != nil {
		return nil, "", apperrors.NotFound("storage node not found")
	}
	if err := s.requireProjectAdmin(ctx, operator, node.ProjectID); err != nil {
		return nil, "", err
	}
	if node.Kind != "remote" {
		return nil, "", apperrors.BadRequest("only remote storage nodes use an access token")
	}
	buf := make([]byte, 24)
	if _, err := rand.Read(buf); err != nil {
		return nil, "", apperrors.Wrap(apperrors.CodeInternalError, "generate node token failed", err)
	}
	secret := "rnode_" + base64.RawURLEncoding.EncodeToString(buf)
	if err := repo.Update(ctx, nodeID, map[string]any{
		"secret":     secret,
		"status":     "unknown",
		"message":    "token rotated, waiting for heartbeat",
		"updated_at": time.Now().UTC(),
	}); err != nil {
		return nil, "", wrapDBError(err)
	}
	node.Secret = secret
	return node, secret, nil
}

// StorageNodeAccess 返回节点的接入信息（不轮换令牌），用于安装/升级入口。
func (s *Service) StorageNodeAccess(ctx context.Context, operator *model.User, nodeID uint64,
	baseURL string,
) (*model.RepositoryStorageNode, *StorageNodeAccess, error) {
	node, err := dao.NewStorageNodeRepository().Get(ctx, nodeID)
	if err != nil {
		return nil, nil, apperrors.NotFound("storage node not found")
	}
	if err := s.requireProjectAdmin(ctx, operator, node.ProjectID); err != nil {
		return nil, nil, err
	}
	return node, BuildStorageNodeAccess(node, baseURL, node.Secret), nil
}

// BuildStorageNodeAccess 渲染安装/升级指令；local 节点不返回令牌与指令。
func BuildStorageNodeAccess(node *model.RepositoryStorageNode, baseURL, token string) *StorageNodeAccess {
	base := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	root := strings.TrimSpace(node.RootPath)
	if root == "" {
		root = "/var/lib/manage-storage"
	}
	access := &StorageNodeAccess{
		NodeID: node.ID, NodeName: node.Name, Kind: node.Kind,
		ServerURL: base, RootPath: root, Token: token,
	}
	if base != "" {
		access.EnrollURL = base + "/api/v1/repository-node/enroll"
	}
	if node.Kind != "remote" {
		return access
	}
	access.InstallCommand = fmt.Sprintf(
		"# 在节点主机执行（需已放置 manage-storage-node 二进制）\n"+
			"sudo install -d -m 0750 %s\n"+
			"sudo manage-storage-node --control-plane %s --node-id %d --token %s --root %s",
		root, base, node.ID, token, root,
	)
	access.UpgradeCommand = "# 用新二进制覆盖后重启\n" +
		"sudo install -m 0755 ./manage-storage-node /usr/local/bin/manage-storage-node\n" +
		"sudo systemctl restart manage-storage-node"
	return access
}
