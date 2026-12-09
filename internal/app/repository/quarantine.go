package repository

import (
	"bytes"
	"context"
	"encoding/hex"
	"fmt"
	"github.com/ProtonMail/go-crypto/openpgp"
	apperrors "github.com/tuxbuddy/manage-service/internal/pkg/errors"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
	"os"
	"strings"
	"time"
)

// quarantine.go — 包内容治理：GPG 公钥库存、包删除/隔离/清单导出。

// ---- GPG 公钥库存 ----

type GPGKeyView struct {
	ID           uint64    `json:"id"`
	RepositoryID uint64    `json:"repository_id"`
	Name         string    `json:"name"`
	Fingerprint  string    `json:"fingerprint"`
	CreatedAt    time.Time `json:"created_at"`
}

func (s *Service) RegisterGPGKey(ctx context.Context, operator *model.User, repositoryID uint64,
	name, publicKey string,
) (*GPGKeyView, error) {
	repo, err := s.load(ctx, repositoryID)
	if err != nil {
		return nil, err
	}
	if err := s.requireProjectAdmin(ctx, operator, repo.ProjectID); err != nil {
		return nil, err
	}
	publicKey = strings.TrimSpace(publicKey)
	if publicKey == "" {
		return nil, apperrors.BadRequest("public_key is required")
	}
	entities, err := openpgp.ReadArmoredKeyRing(bytes.NewReader([]byte(publicKey)))
	if err != nil {
		return nil, apperrors.BadRequest("public_key must be an ASCII-armored OpenPGP key")
	}
	if len(entities) == 0 || entities[0].PrimaryKey == nil {
		return nil, apperrors.BadRequest("public_key contains no key")
	}
	fingerprint := strings.ToUpper(hex.EncodeToString(entities[0].PrimaryKey.Fingerprint))
	key := &model.RepositoryGPGKey{
		RepositoryID: repositoryID, Name: strings.TrimSpace(name), Fingerprint: fingerprint,
		PublicKey: publicKey, CreatedAt: time.Now().UTC(),
	}
	if key.Name == "" {
		key.Name = fingerprint[len(fingerprint)-8:]
	}
	if err := s.gpgKeys.Create(ctx, key); err != nil {
		return nil, wrapDBError(err)
	}
	return &GPGKeyView{ID: key.ID, RepositoryID: key.RepositoryID, Name: key.Name,
		Fingerprint: key.Fingerprint, CreatedAt: key.CreatedAt}, nil
}

func (s *Service) ListGPGKeys(ctx context.Context, operator *model.User, repositoryID uint64) ([]*GPGKeyView, error) {
	repo, err := s.load(ctx, repositoryID)
	if err != nil {
		return nil, err
	}
	if _, err := s.projects.Get(ctx, operator, repo.ProjectID); err != nil {
		return nil, err
	}
	rows, err := s.gpgKeys.List(ctx, repositoryID)
	if err != nil {
		return nil, wrapDBError(err)
	}
	views := make([]*GPGKeyView, 0, len(rows))
	for _, row := range rows {
		views = append(views, &GPGKeyView{ID: row.ID, RepositoryID: row.RepositoryID,
			Name: row.Name, Fingerprint: row.Fingerprint, CreatedAt: row.CreatedAt})
	}
	return views, nil
}

func (s *Service) DeleteGPGKey(ctx context.Context, operator *model.User, repositoryID, keyID uint64) error {
	repo, err := s.load(ctx, repositoryID)
	if err != nil {
		return err
	}
	if err := s.requireProjectAdmin(ctx, operator, repo.ProjectID); err != nil {
		return err
	}
	key, err := s.gpgKeys.GetByID(ctx, keyID)
	if err != nil || key.RepositoryID != repositoryID {
		return apperrors.NotFound("gpg key not found")
	}
	if err := s.gpgKeys.Delete(ctx, keyID); err != nil {
		return wrapDBError(err)
	}
	return nil
}

// ---- 包删除/隔离 ----

func (s *Service) GetPackage(ctx context.Context, operator *model.User, repositoryID, packageID uint64) (*model.RepositoryPackage, error) {
	repo, err := s.load(ctx, repositoryID)
	if err != nil {
		return nil, err
	}
	if _, err := s.projects.Get(ctx, operator, repo.ProjectID); err != nil {
		return nil, err
	}
	pkg, err := s.pkgs.GetByID(ctx, packageID)
	if err != nil || pkg.RepositoryID != repositoryID {
		return nil, apperrors.NotFound("package not found")
	}
	return pkg, nil
}

func (s *Service) DeletePackage(ctx context.Context, operator *model.User, repositoryID, packageID uint64) (*TaskView, error) {
	repo, err := s.load(ctx, repositoryID)
	if err != nil {
		return nil, err
	}
	if err := s.requireProjectAdmin(ctx, operator, repo.ProjectID); err != nil {
		return nil, err
	}
	pkg, err := s.pkgs.GetByID(ctx, packageID)
	if err != nil || pkg.RepositoryID != repositoryID {
		return nil, apperrors.NotFound("package not found")
	}
	now := time.Now().UTC()
	task := &model.RepositoryTask{RepositoryID: repositoryID, Type: "repository_package_delete",
		Status: model.TaskStatusRunning, Total: 1, CreatedAt: now,
		StartedAt: &now, TriggerSource: model.TaskTriggerManual}
	if err := s.tasks.Create(ctx, task); err != nil {
		return nil, wrapDBError(err)
	}
	if pkg.Location != "" {
		if path, err := s.store.PackagePath(repositoryID, pkg.Location); err == nil {
			_ = os.Remove(path)
		}
	}
	if pkg.MetadataPath != "" {
		_ = os.Remove(pkg.MetadataPath)
	}
	if err := s.pkgs.Delete(ctx, packageID); err != nil {
		return nil, wrapDBError(err)
	}
	task.Status = model.TaskStatusSuccess
	task.Succeeded = 1
	task.Summary = fmt.Sprintf("deleted package %s-%s", pkg.Name, pkg.Version)
	task.FinishedAt = time.Now().UTC()
	_ = s.tasks.Update(ctx, task.ID, map[string]any{"status": task.Status, "summary": task.Summary,
		"succeeded": task.Succeeded, "finished_at": task.FinishedAt})
	s.appendTaskLog(ctx, repositoryID, task.ID, "info", task.Summary)
	return toTaskView(task), nil
}

func (s *Service) SetQuarantine(ctx context.Context, operator *model.User, repositoryID, packageID uint64,
	quarantined bool, reason string,
) error {
	repo, err := s.load(ctx, repositoryID)
	if err != nil {
		return err
	}
	if err := s.requireProjectAdmin(ctx, operator, repo.ProjectID); err != nil {
		return err
	}
	pkg, err := s.pkgs.GetByID(ctx, packageID)
	if err != nil || pkg.RepositoryID != repositoryID {
		return apperrors.NotFound("package not found")
	}
	if err := s.pkgs.SetQuarantine(ctx, packageID, quarantined, reason); err != nil {
		return wrapDBError(err)
	}
	quarantineRepo := dao.NewQuarantineRepository()
	now := time.Now().UTC()
	if quarantined {
		_ = quarantineRepo.Create(ctx, &model.RepositoryQuarantineRecord{
			RepositoryID: repositoryID, PackageID: packageID, Name: pkg.Name, Version: pkg.Version,
			Release: pkg.Release, Arch: pkg.Arch, Reason: reason,
			OperatorID: operator.ID, OperatorName: operator.Username, CreatedAt: now,
		})
	} else {
		_ = quarantineRepo.ReleaseLatest(ctx, repositoryID, packageID, operator.Username, now)
	}
	return nil
}

func (s *Service) ListQuarantine(ctx context.Context, operator *model.User, repositoryID uint64) ([]*model.RepositoryPackage, error) {
	repo, err := s.load(ctx, repositoryID)
	if err != nil {
		return nil, err
	}
	if _, err := s.projects.Get(ctx, operator, repo.ProjectID); err != nil {
		return nil, err
	}
	return s.pkgs.ListQuarantined(ctx, repositoryID)
}

// ExportInventory 导出包索引（JSON 列表由接口层编码）。
func (s *Service) ExportInventory(ctx context.Context, operator *model.User, repositoryID uint64) ([]*model.RepositoryPackage, error) {
	repo, err := s.load(ctx, repositoryID)
	if err != nil {
		return nil, err
	}
	if _, err := s.projects.Get(ctx, operator, repo.ProjectID); err != nil {
		return nil, err
	}
	return s.pkgs.ListAll(ctx, repositoryID)
}
