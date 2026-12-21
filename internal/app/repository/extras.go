package repository

import (
	"context"
	"errors"
	"net/url"
	"os"
	"strings"
	"time"

	"gorm.io/gorm"

	apperrors "github.com/tuxbuddy/manage-service/internal/pkg/errors"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// isValidHTTPURL 只接受带合法 scheme 与 host 的绝对 http(s) 地址。
func isValidHTTPURL(raw string) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	return err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Host != ""
}

// extras.go — 仓库删除、上游源 CRUD 与库存导入/确认。

// Delete 删除仓库及其关联元数据/文件；有运行中任务时拒绝。
func (s *Service) Delete(ctx context.Context, operator *model.User, repositoryID uint64) error {
	repo, err := s.load(ctx, repositoryID)
	if err != nil {
		return err
	}
	if err := s.requireProjectAdmin(ctx, operator, repo.ProjectID); err != nil {
		return err
	}
	tasks, _, err := s.tasks.ListByRepository(ctx, repositoryID, 1, 50)
	if err != nil {
		return wrapDBError(err)
	}
	for _, task := range tasks {
		if task.Status == model.TaskStatusRunning || task.Status == "pending" {
			return apperrors.Conflict("repository has running tasks")
		}
	}
	for _, cleanup := range []func(context.Context) error{
		func(ctx context.Context) error { return s.distributions.DeleteByRepository(ctx, repositoryID) },
		func(ctx context.Context) error { return s.revisions.DeleteByRepository(ctx, repositoryID) },
		func(ctx context.Context) error { return s.pkgs.DeleteByRepository(ctx, repositoryID) },
		func(ctx context.Context) error { return s.taskLogs.DeleteByRepository(ctx, repositoryID) },
		func(ctx context.Context) error { return s.tasks.DeleteByRepository(ctx, repositoryID) },
		func(ctx context.Context) error { return s.schedules.DeleteByRepository(ctx, repositoryID) },
		func(ctx context.Context) error { return s.sources.DeleteByRepository(ctx, repositoryID) },
		func(ctx context.Context) error {
			// AI 分析历史含问答全文，仓库删掉后必须一起清理，避免成为孤儿数据。
			return dao.NewRepositoryAIRepository().DeleteByRepository(ctx, repositoryID)
		},
	} {
		if err := cleanup(ctx); err != nil {
			return wrapDBError(err)
		}
	}
	if err := s.repos.Delete(ctx, repositoryID); err != nil {
		return wrapDBError(err)
	}
	_ = os.RemoveAll(s.store.RepoRoot(repositoryID))
	return nil
}

type SourceUpdate struct {
	Name          *string
	URL           *string
	PackageFormat *string
	Arch          *string
	Description   *string
	Enabled       *bool
}

func (s *Service) UpdateSource(ctx context.Context, operator *model.User, repositoryID, sourceID uint64,
	in SourceUpdate,
) (*SourceView, error) {
	repo, err := s.load(ctx, repositoryID)
	if err != nil {
		return nil, err
	}
	if err := s.requireProjectAdmin(ctx, operator, repo.ProjectID); err != nil {
		return nil, err
	}
	source, err := s.sources.GetByID(ctx, sourceID)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, apperrors.NotFound("source not found")
		}
		return nil, wrapDBError(err)
	}
	if source.RepositoryID != repositoryID {
		return nil, apperrors.NotFound("source not found")
	}
	fields := map[string]any{}
	if in.Name != nil {
		fields["name"] = strings.TrimSpace(*in.Name)
	}
	if in.URL != nil {
		value := strings.TrimSpace(*in.URL)
		if !isValidHTTPURL(value) {
			return nil, apperrors.BadRequest("source URL must be a valid http(s) URL")
		}
		fields["url"] = value
	}
	if in.PackageFormat != nil {
		fields["package_format"] = strings.ToLower(strings.TrimSpace(*in.PackageFormat))
	}
	if in.Arch != nil {
		fields["arch"] = strings.TrimSpace(*in.Arch)
	}
	if in.Description != nil {
		fields["description"] = strings.TrimSpace(*in.Description)
	}
	if in.Enabled != nil {
		fields["enabled"] = *in.Enabled
	}
	if len(fields) == 0 {
		return toSourceView(source), nil
	}
	fields["updated_at"] = time.Now().UTC()
	if err := s.sources.Update(ctx, sourceID, fields); err != nil {
		return nil, wrapDBError(err)
	}
	updated, err := s.sources.GetByID(ctx, sourceID)
	if err != nil {
		return nil, wrapDBError(err)
	}
	return toSourceView(updated), nil
}

func (s *Service) DeleteSource(ctx context.Context, operator *model.User, repositoryID, sourceID uint64) error {
	repo, err := s.load(ctx, repositoryID)
	if err != nil {
		return err
	}
	if err := s.requireProjectAdmin(ctx, operator, repo.ProjectID); err != nil {
		return err
	}
	if err := s.sources.Delete(ctx, sourceID, repositoryID); err != nil {
		return wrapDBError(err)
	}
	return nil
}

// ---- 库存导入 ----

type InventoryRow struct {
	Name     string `json:"name"`
	Version  string `json:"version"`
	Release  string `json:"release"`
	Arch     string `json:"arch"`
	Summary  string `json:"summary"`
	Size     int64  `json:"size"`
	Checksum string `json:"checksum"`
}

type InventoryImportPreview struct {
	Total   int            `json:"total"`
	Matched int            `json:"matched"`
	Missing []InventoryRow `json:"missing"`
	Updates []InventoryRow `json:"updates"`
}

func (s *Service) PreviewInventoryImport(ctx context.Context, operator *model.User, repositoryID uint64,
	rows []InventoryRow,
) (*InventoryImportPreview, error) {
	if _, err := s.ExportInventory(ctx, operator, repositoryID); err != nil {
		return nil, err
	}
	existing, err := s.pkgs.ListAll(ctx, repositoryID)
	if err != nil {
		return nil, wrapDBError(err)
	}
	byKey := make(map[string]*model.RepositoryPackage, len(existing))
	for _, pkg := range existing {
		byKey[inventoryKey(pkg.Name, pkg.Version, pkg.Release, pkg.Arch)] = pkg
	}
	preview := &InventoryImportPreview{Total: len(rows)}
	for _, row := range rows {
		if _, ok := byKey[inventoryKey(row.Name, row.Version, row.Release, row.Arch)]; ok {
			preview.Matched++
			preview.Updates = append(preview.Updates, row)
		} else {
			preview.Missing = append(preview.Missing, row)
		}
	}
	return preview, nil
}

func (s *Service) ConfirmInventoryImport(ctx context.Context, operator *model.User, repositoryID uint64,
	rows []InventoryRow, mode string,
) (int, int, error) {
	if _, err := s.ExportInventory(ctx, operator, repositoryID); err != nil {
		return 0, 0, err
	}
	existing, err := s.pkgs.ListAll(ctx, repositoryID)
	if err != nil {
		return 0, 0, wrapDBError(err)
	}
	byKey := make(map[string]*model.RepositoryPackage, len(existing))
	for _, pkg := range existing {
		byKey[inventoryKey(pkg.Name, pkg.Version, pkg.Release, pkg.Arch)] = pkg
	}
	updated, missing := 0, 0
	for _, row := range rows {
		pkg, ok := byKey[inventoryKey(row.Name, row.Version, row.Release, row.Arch)]
		if !ok {
			if strings.EqualFold(mode, "upsert") {
				created := &model.RepositoryPackage{
					RepositoryID: repositoryID, Name: row.Name, Version: row.Version,
					Release: row.Release, Arch: row.Arch, Summary: row.Summary, Size: row.Size,
					Checksum: row.Checksum, ChecksumType: "sha256", Origin: "import",
				}
				if err := s.pkgs.Create(ctx, created); err != nil {
					return updated, missing, wrapDBError(err)
				}
				updated++
				continue
			}
			missing++
			continue
		}
		fields := map[string]any{}
		if strings.TrimSpace(row.Summary) != "" {
			fields["summary"] = row.Summary
		}
		if row.Size > 0 {
			fields["size"] = row.Size
		}
		if strings.TrimSpace(row.Checksum) != "" {
			fields["checksum"] = row.Checksum
			fields["checksum_type"] = "sha256"
		}
		if len(fields) == 0 {
			continue
		}
		if err := s.pkgs.Update(ctx, pkg.ID, fields); err != nil {
			return updated, missing, wrapDBError(err)
		}
		updated++
	}
	return updated, missing, nil
}

func inventoryKey(name, version, release, arch string) string {
	return strings.Join([]string{strings.TrimSpace(name), strings.TrimSpace(version),
		strings.TrimSpace(release), strings.TrimSpace(arch)}, "|")
}
