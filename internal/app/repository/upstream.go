package repository

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	apperrors "github.com/tuxbuddy/manage-service/internal/pkg/errors"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
	"gorm.io/gorm"
	"regexp"
	"strings"
	"time"
)

// upstream.go — 上游 Profile、包过滤、批量应用与删除/安装预览。

var packageNamePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:+@/-]*$`)

// rpmOSFamilies 支持包格式为 rpm 的 agent OS family（os-release ID 或其派生值）。
// 与 agent 侧 inventory 采集覆盖的 rpm 系发行版保持一致。
var rpmOSFamilies = map[string]bool{
	"rhel": true, "centos": true, "opencloudos": true,
	"rocky": true, "almalinux": true, "kylin": true, "fedora": true,
}

// ---- 上游 Profile / 包过滤 ----

type ProfileInput struct {
	Name            string   `json:"name"`
	SystemProduct   string   `json:"system_product"`
	ProductVersion  string   `json:"product_version"`
	Channel         string   `json:"channel"`
	URLTemplate     string   `json:"url_template"`
	PackageFormat   string   `json:"package_format"`
	Arch            string   `json:"arch"`
	IncludePackages []string `json:"include_packages"`
	ExcludePackages []string `json:"exclude_packages"`
	// SupportedVersions/SupportedArchitectures：空数组=不限制；deb 模板（dists 目录）
	// 与架构无关，supported_architectures 给 x86_64/aarch64 即可，引擎内做 deb 架构映射。
	SupportedVersions      []string `json:"supported_versions"`
	SupportedArchitectures []string `json:"supported_architectures"`
	Description            string   `json:"description"`
	Enabled                bool     `json:"enabled"`
}

func (s *Service) ListUpstreamProfiles(ctx context.Context, operator *model.User, projectID uint64) ([]*model.RepositoryUpstreamProfile, error) {
	if _, err := s.projects.Get(ctx, operator, projectID); err != nil {
		return nil, err
	}
	return dao.NewUpstreamProfileRepository().List(ctx, projectID)
}

func (s *Service) CreateUpstreamProfile(ctx context.Context, operator *model.User, projectID uint64,
	in ProfileInput,
) (*model.RepositoryUpstreamProfile, error) {
	if err := s.requireProjectAdmin(ctx, operator, projectID); err != nil {
		return nil, err
	}
	if strings.TrimSpace(in.Name) == "" || strings.TrimSpace(in.URLTemplate) == "" {
		return nil, apperrors.BadRequest("name and url_template are required")
	}
	include, _ := json.Marshal(in.IncludePackages)
	exclude, _ := json.Marshal(in.ExcludePackages)
	row := &model.RepositoryUpstreamProfile{
		ProjectID: projectID, Name: strings.TrimSpace(in.Name), SystemProduct: in.SystemProduct,
		ProductVersion: in.ProductVersion, Channel: in.Channel, URLTemplate: in.URLTemplate,
		PackageFormat: in.PackageFormat, Arch: in.Arch, IncludePackages: string(include),
		ExcludePackages:        string(exclude),
		SupportedVersions:      marshalJSONStrings(in.SupportedVersions),
		SupportedArchitectures: marshalJSONStrings(in.SupportedArchitectures),
		Description:            in.Description, Enabled: in.Enabled,
		CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC(),
	}
	if err := dao.NewUpstreamProfileRepository().Create(ctx, row); err != nil {
		return nil, wrapDBError(err)
	}
	return row, nil
}

func (s *Service) GetUpstreamProfile(ctx context.Context, operator *model.User, profileID uint64) (
	*model.RepositoryUpstreamProfile, error,
) {
	row, err := dao.NewUpstreamProfileRepository().Get(ctx, profileID)
	if err != nil {
		return nil, apperrors.NotFound("upstream profile not found")
	}
	// 内置模板（project 0）是全项目可见的只读参考数据，不做项目归属校验。
	if row.ProjectID == 0 {
		return row, nil
	}
	if _, err := s.projects.Get(ctx, operator, row.ProjectID); err != nil {
		return nil, err
	}
	return row, nil
}

// ensureProfileMutable 内置模板只读：更新/删除只能作用于项目自有模板。
func ensureProfileMutable(row *model.RepositoryUpstreamProfile) error {
	if row.Builtin || row.ProjectID == 0 {
		return apperrors.Forbidden("builtin upstream profile is read-only")
	}
	return nil
}

func (s *Service) UpdateUpstreamProfile(ctx context.Context, operator *model.User, profileID uint64,
	in ProfileInput,
) (*model.RepositoryUpstreamProfile, error) {
	repo := dao.NewUpstreamProfileRepository()
	row, err := repo.Get(ctx, profileID)
	if err != nil {
		return nil, apperrors.NotFound("upstream profile not found")
	}
	if err := ensureProfileMutable(row); err != nil {
		return nil, err
	}
	if err := s.requireProjectAdmin(ctx, operator, row.ProjectID); err != nil {
		return nil, err
	}
	include, _ := json.Marshal(in.IncludePackages)
	exclude, _ := json.Marshal(in.ExcludePackages)
	fields := map[string]any{
		"name": in.Name, "system_product": in.SystemProduct, "product_version": in.ProductVersion,
		"channel": in.Channel, "url_template": in.URLTemplate, "package_format": in.PackageFormat,
		"arch": in.Arch, "include_packages": string(include), "exclude_packages": string(exclude),
		"supported_versions":      marshalJSONStrings(in.SupportedVersions),
		"supported_architectures": marshalJSONStrings(in.SupportedArchitectures),
		"description":             in.Description, "enabled": in.Enabled, "updated_at": time.Now().UTC(),
	}
	if err := repo.Update(ctx, profileID, fields); err != nil {
		return nil, wrapDBError(err)
	}
	return repo.Get(ctx, profileID)
}

func (s *Service) DeleteUpstreamProfile(ctx context.Context, operator *model.User, profileID uint64) error {
	repo := dao.NewUpstreamProfileRepository()
	row, err := repo.Get(ctx, profileID)
	if err != nil {
		return apperrors.NotFound("upstream profile not found")
	}
	if err := ensureProfileMutable(row); err != nil {
		return err
	}
	if err := s.requireProjectAdmin(ctx, operator, row.ProjectID); err != nil {
		return err
	}
	return wrapDBError(repo.Delete(ctx, profileID))
}

func (s *Service) SetPackageFilters(ctx context.Context, operator *model.User, repositoryID uint64,
	include, exclude []string,
) error {
	repo, err := s.load(ctx, repositoryID)
	if err != nil {
		return err
	}
	if err := s.requireProjectAdmin(ctx, operator, repo.ProjectID); err != nil {
		return err
	}
	includeJSON, _ := json.Marshal(include)
	excludeJSON, _ := json.Marshal(exclude)
	return wrapDBError(s.repos.Update(ctx, repositoryID, map[string]any{
		"include_packages": string(includeJSON), "exclude_packages": string(excludeJSON),
	}))
}

// BatchApplyItem 批量建仓/更新条目。
type BatchApplyItem struct {
	Name                  string `json:"name"`
	PackageFormat         string `json:"package_format"`
	Arch                  string `json:"arch"`
	MirrorPath            string `json:"mirror_path"`
	Description           string `json:"description"`
	SystemProduct         string `json:"system_product"`
	ProductVersion        string `json:"product_version"`
	RepoType              string `json:"type"`
	GPGPolicy             string `json:"gpg_policy"`
	SyncMode              string `json:"sync_mode"`
	BandwidthLimitBytes   int64  `json:"bandwidth_limit_bytes"`
	MaxParallelDownloads  int    `json:"max_parallel_downloads"`
	MetadataSigningKeyRef string `json:"metadata_signing_key_ref"`
	AllowUpload           *bool  `json:"allow_upload"`
	PrimaryStorageNodeID  string `json:"primary_storage_node_id"`
}

// BatchApply 批量创建或更新仓库；按 mirror_path 匹配已有仓库。
func (s *Service) BatchApply(ctx context.Context, operator *model.User, projectID uint64,
	items []BatchApplyItem,
) ([]*View, []string, error) {
	if err := s.requireProjectAdmin(ctx, operator, projectID); err != nil {
		return nil, nil, err
	}
	if len(items) == 0 || len(items) > 200 {
		return nil, nil, apperrors.BadRequest("items must contain 1..200 entries")
	}
	created := make([]*View, 0, len(items))
	failures := make([]string, 0)
	for _, item := range items {
		existing, err := s.repos.GetByMirrorPath(ctx, projectID, item.MirrorPath)
		if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
			failures = append(failures, item.Name+": "+err.Error())
			continue
		}
		if existing != nil {
			fields := map[string]any{"name": item.Name, "description": item.Description,
				"package_format": item.PackageFormat, "arch": item.Arch, "updated_at": time.Now().UTC(),
				"system_product": item.SystemProduct, "product_version": item.ProductVersion,
				"repo_type": item.RepoType, "gpg_policy": item.GPGPolicy, "sync_mode": item.SyncMode,
				"bandwidth_limit_bytes":    item.BandwidthLimitBytes,
				"max_parallel_downloads":   item.MaxParallelDownloads,
				"metadata_signing_key_ref": item.MetadataSigningKeyRef}
			if err := s.repos.Update(ctx, existing.ID, fields); err != nil {
				failures = append(failures, item.Name+": "+err.Error())
				continue
			}
			view, err := s.Get(ctx, operator, existing.ID)
			if err != nil {
				failures = append(failures, item.Name+": "+err.Error())
				continue
			}
			created = append(created, view)
			continue
		}
		view, err := s.Create(ctx, operator, projectID, CreateInput{
			Name: item.Name, PackageFormat: item.PackageFormat, Arch: item.Arch,
			MirrorPath: item.MirrorPath, Description: item.Description,
			SystemProduct: item.SystemProduct, ProductVersion: item.ProductVersion,
			RepoType: item.RepoType, GPGPolicy: item.GPGPolicy, SyncMode: item.SyncMode,
			BandwidthLimitBytes:   item.BandwidthLimitBytes,
			MaxParallelDownloads:  item.MaxParallelDownloads,
			MetadataSigningKeyRef: item.MetadataSigningKeyRef,
			AllowUpload:           item.AllowUpload, PrimaryStorageNodeID: item.PrimaryStorageNodeID,
		})
		if err != nil {
			failures = append(failures, item.Name+": "+err.Error())
			continue
		}
		created = append(created, view)
	}
	return created, failures, nil
}

// PreviewPackageDelete 返回删除影响，供前端确认。
func (s *Service) PreviewPackageDelete(ctx context.Context, operator *model.User, repositoryID, packageID uint64) (*model.RepositoryPackage, error) {
	return s.GetPackage(ctx, operator, repositoryID, packageID)
}

// InstallPreview 是包安装预检结果。
type InstallPreview struct {
	Command    string   `json:"command"`
	Compatible bool     `json:"compatible"`
	Agents     []uint64 `json:"agents"`
	Warnings   []string `json:"warnings"`
}

func (s *Service) PreviewPackageInstall(ctx context.Context, operator *model.User, repositoryID uint64,
	agentIDs []uint64, packages []string, action string,
) (*InstallPreview, error) {
	repo, err := s.load(ctx, repositoryID)
	if err != nil {
		return nil, err
	}
	if err := s.requireProjectAdmin(ctx, operator, repo.ProjectID); err != nil {
		return nil, err
	}
	if len(packages) == 0 {
		return nil, apperrors.BadRequest("packages is required")
	}
	for _, name := range packages {
		if !packageNamePattern.MatchString(name) {
			return nil, apperrors.BadRequest("invalid package name: " + name)
		}
	}
	preview := &InstallPreview{Agents: agentIDs, Compatible: true}
	manager := "dnf"
	if repo.PackageFormat == model.PackageFormatDEB {
		manager = "apt-get"
	}
	verb := "install"
	if strings.EqualFold(action, "remove") {
		verb = "remove"
	}
	preview.Command = fmt.Sprintf("%s %s -y -- %s", manager, verb, strings.Join(packages, " "))
	for _, agentID := range agentIDs {
		agent, err := s.agents.GetByID(ctx, agentID)
		if err != nil {
			preview.Warnings = append(preview.Warnings, fmt.Sprintf("agent %d not found", agentID))
			preview.Compatible = false
			continue
		}
		if agent.ProjectID != repo.ProjectID {
			preview.Warnings = append(preview.Warnings, fmt.Sprintf("agent %d belongs to another project", agentID))
			preview.Compatible = false
		}
		if repo.PackageFormat == model.PackageFormatRPM &&
			!rpmOSFamilies[agent.OSFamily] {
			preview.Warnings = append(preview.Warnings,
				fmt.Sprintf("agent %d OS family %s may not support RPM/dnf", agentID, agent.OSFamily))
		}
		if repo.PackageFormat == model.PackageFormatDEB &&
			agent.OSFamily != "" && agent.OSFamily != "debian" && agent.OSFamily != "ubuntu" {
			preview.Warnings = append(preview.Warnings,
				fmt.Sprintf("agent %d OS family %s may not support DEB/apt", agentID, agent.OSFamily))
		}
	}
	return preview, nil
}

// TaskLogsText 返回任务日志纯文本。
