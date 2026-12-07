package repository

import (
	"context"
	"strings"

	"github.com/tuxbuddy/manage-service/internal/conf"
	apperrors "github.com/tuxbuddy/manage-service/internal/pkg/errors"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// DistributionNodes 返回仓库所在项目可用于分发的节点（旧 ListRepositoryDistributionNodes）。
func (s *Service) DistributionNodes(ctx context.Context, operator *model.User, repositoryID uint64) (
	[]*model.Agent, error,
) {
	repo, err := s.load(ctx, repositoryID)
	if err != nil {
		return nil, err
	}
	if _, err := s.projects.Get(ctx, operator, repo.ProjectID); err != nil {
		return nil, err
	}
	agents, err := s.agents.ListByProject(ctx, repo.ProjectID)
	if err != nil {
		return nil, wrapDBError(err)
	}
	return agents, nil
}

// GetStorageNode 返回单个存储节点详情。
func (s *Service) GetStorageNode(ctx context.Context, operator *model.User, nodeID uint64) (
	*model.RepositoryStorageNode, error,
) {
	node, err := dao.NewStorageNodeRepository().Get(ctx, nodeID)
	if err != nil {
		return nil, apperrors.NotFound("storage node not found")
	}
	if _, err := s.projects.Get(ctx, operator, node.ProjectID); err != nil {
		return nil, err
	}
	return node, nil
}

// GetAnalysis 返回单条仓库 AI 分析。
func (s *Service) GetAnalysis(ctx context.Context, operator *model.User, repositoryID, analysisID uint64) (
	*model.RepositoryAIAnalysis, error,
) {
	repo, err := s.load(ctx, repositoryID)
	if err != nil {
		return nil, err
	}
	if _, err := s.projects.Get(ctx, operator, repo.ProjectID); err != nil {
		return nil, err
	}
	row, err := dao.NewRepositoryAIRepository().Get(ctx, analysisID)
	if err != nil || row.RepositoryID != repositoryID {
		return nil, apperrors.NotFound("analysis not found")
	}
	return row, nil
}

// TaskLogs 返回某仓库任务的结构化日志。
func (s *Service) TaskLogs(ctx context.Context, operator *model.User, repositoryID, taskID uint64) (
	[]*model.RepositoryTaskLog, error,
) {
	repo, err := s.load(ctx, repositoryID)
	if err != nil {
		return nil, err
	}
	if _, err := s.projects.Get(ctx, operator, repo.ProjectID); err != nil {
		return nil, err
	}
	task, err := s.tasks.GetByID(ctx, taskID)
	if err != nil || task.RepositoryID != repositoryID {
		return nil, apperrors.NotFound("task not found")
	}
	rows, err := s.taskLogs.ListByTask(ctx, taskID)
	if err != nil {
		return nil, wrapDBError(err)
	}
	return rows, nil
}

// PackageUploadChunks 返回分片上传已接收的分片。
func (s *Service) PackageUploadChunks(ctx context.Context, operator *model.User, repositoryID, uploadID uint64) (
	*model.RepositoryUpload, []*model.RepositoryUploadChunk, error,
) {
	repo, err := s.load(ctx, repositoryID)
	if err != nil {
		return nil, nil, err
	}
	if _, err := s.projects.Get(ctx, operator, repo.ProjectID); err != nil {
		return nil, nil, err
	}
	upload, err := dao.NewRepositoryUploadRepository().Get(ctx, uploadID)
	if err != nil || upload.RepositoryID != repositoryID {
		return nil, nil, apperrors.NotFound("upload not found")
	}
	chunks, err := dao.NewRepositoryUploadRepository().ListChunks(ctx, uploadID)
	if err != nil {
		return nil, nil, wrapDBError(err)
	}
	return upload, chunks, nil
}

// QuarantineHistory 返回隔离/解除历史。
func (s *Service) QuarantineHistory(ctx context.Context, operator *model.User, repositoryID uint64,
	limit int,
) ([]*model.RepositoryQuarantineRecord, error) {
	repo, err := s.load(ctx, repositoryID)
	if err != nil {
		return nil, err
	}
	if _, err := s.projects.Get(ctx, operator, repo.ProjectID); err != nil {
		return nil, err
	}
	rows, err := dao.NewQuarantineRepository().List(ctx, repositoryID, limit)
	if err != nil {
		return nil, wrapDBError(err)
	}
	return rows, nil
}

// SigningKeyView 是仓库签名密钥库存条目。
type SigningKeyView struct {
	KeyID     string `json:"key_id"`
	KeyName   string `json:"key_name"`
	Revisions int64  `json:"revisions"`
	LastUsed  string `json:"last_used"`
	Current   bool   `json:"current"`
	PublicKey string `json:"public_key,omitempty"`
}

// SigningKeys 返回仓库实际使用过的签名密钥，并标记当前配置密钥。
func (s *Service) SigningKeys(ctx context.Context, operator *model.User, repositoryID uint64) (
	[]*SigningKeyView, error,
) {
	repo, err := s.load(ctx, repositoryID)
	if err != nil {
		return nil, err
	}
	if _, err := s.projects.Get(ctx, operator, repo.ProjectID); err != nil {
		return nil, err
	}
	rows, err := s.revisions.SigningKeys(ctx, repositoryID)
	if err != nil {
		return nil, wrapDBError(err)
	}
	out := make([]*SigningKeyView, 0, len(rows)+1)
	seen := map[string]bool{}
	for _, row := range rows {
		seen[row.KeyID] = true
		out = append(out, &SigningKeyView{KeyID: row.KeyID, KeyName: row.KeyName,
			Revisions: row.Revisions, LastUsed: row.LastUsed})
	}
	if conf.GlobalConfig != nil && strings.TrimSpace(conf.GlobalConfig.Repository.SigningKeyFile) != "" {
		signer, err := LoadSigner(conf.GlobalConfig.Repository.SigningKeyFile,
			conf.GlobalConfig.Repository.SigningKeyPassphrase, conf.GlobalConfig.Repository.SigningKeyName)
		if err == nil {
			if seen[signer.KeyID()] {
				for _, item := range out {
					if item.KeyID == signer.KeyID() {
						item.Current = true
						item.PublicKey = string(signer.PublicKey())
					}
				}
			} else {
				out = append(out, &SigningKeyView{KeyID: signer.KeyID(), KeyName: signer.KeyName(),
					Current: true, PublicKey: string(signer.PublicKey())})
			}
		}
	}
	return out, nil
}

// ValidationRow 是仓库包索引的校验结果。
type ValidationRow struct {
	PackageID   uint64 `json:"package_id"`
	Name        string `json:"name"`
	Version     string `json:"version"`
	Release     string `json:"release"`
	Arch        string `json:"arch"`
	Quarantined bool   `json:"quarantined"`
	Issues      string `json:"issues"`
}

// ValidationReport 检查包索引完整性：校验和、落盘路径、元数据、隔离状态。
func (s *Service) ValidationReport(ctx context.Context, operator *model.User, repositoryID uint64) (
	[]*ValidationRow, error,
) {
	repo, err := s.load(ctx, repositoryID)
	if err != nil {
		return nil, err
	}
	if _, err := s.projects.Get(ctx, operator, repo.ProjectID); err != nil {
		return nil, err
	}
	packages, err := s.pkgs.ListAll(ctx, repositoryID)
	if err != nil {
		return nil, wrapDBError(err)
	}
	out := make([]*ValidationRow, 0, len(packages))
	for _, pkg := range packages {
		issues := make([]string, 0, 4)
		if strings.TrimSpace(pkg.Checksum) == "" {
			issues = append(issues, "missing_checksum")
		}
		if strings.TrimSpace(pkg.Location) == "" {
			issues = append(issues, "missing_location")
		}
		if strings.TrimSpace(pkg.MetadataPath) == "" {
			issues = append(issues, "missing_metadata")
		}
		if strings.TrimSpace(pkg.UpstreamURL) == "" && pkg.Origin != "upload" {
			issues = append(issues, "missing_upstream_url")
		}
		if pkg.Quarantined {
			issues = append(issues, "quarantined")
		}
		if len(issues) == 0 {
			continue
		}
		out = append(out, &ValidationRow{
			PackageID: pkg.ID, Name: pkg.Name, Version: pkg.Version, Release: pkg.Release,
			Arch: pkg.Arch, Quarantined: pkg.Quarantined, Issues: strings.Join(issues, ","),
		})
	}
	return out, nil
}
