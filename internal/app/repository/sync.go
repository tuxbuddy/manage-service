package repository

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	apperrors "github.com/yi-nology/manage-service/internal/pkg/errors"
	"github.com/yi-nology/manage-service/internal/pkg/paging"
	"github.com/yi-nology/manage-service/internal/repo/db/model"
)

const (
	maxRepoMDSize       = 4 << 20
	maxPrimarySize      = 64 << 20
	primaryFetchTimeout = 60 * time.Second
)

// PackageView 包索引视图。
type PackageView struct {
	ID           uint64
	RepositoryID uint64
	Name         string
	Version      string
	Release      string
	Arch         string
	Location     string
	ChecksumType string
	Checksum     string
	Size         int64
	Summary      string
}

type repomdDoc struct {
	Data []struct {
		Type     string `xml:"type,attr"`
		Location struct {
			Href string `xml:"href,attr"`
		} `xml:"location"`
	} `xml:"data"`
}

type primaryPackage struct {
	Name    string `xml:"name"`
	Arch    string `xml:"arch"`
	Version struct {
		Epoch string `xml:"epoch,attr"`
		Ver   string `xml:"ver,attr"`
		Rel   string `xml:"rel,attr"`
	} `xml:"version"`
	Checksum struct {
		Type  string `xml:"type,attr"`
		Value string `xml:",chardata"`
	} `xml:"checksum"`
	Location struct {
		Href string `xml:"href,attr"`
	} `xml:"location"`
	Size struct {
		Package int64 `xml:"package,attr"`
	} `xml:"size"`
	Summary string `xml:"summary"`
}

type syncSourceDetail struct {
	SourceID  uint64 `json:"source_id"`
	Name      string `json:"name"`
	URL       string `json:"url"`
	Packages  int    `json:"packages"`
	Error     string `json:"error,omitempty"`
	ElapsedMs int64  `json:"elapsed_ms"`
}

// TriggerSync 同步 RPM 仓库的包索引（repomd → primary .gz），结果写入任务记录。
func (s *Service) TriggerSync(ctx context.Context, operator *model.User, repositoryID uint64) (*TaskView, error) {
	repo, err := s.load(ctx, repositoryID)
	if err != nil {
		return nil, err
	}
	if err := s.requireProjectAdmin(ctx, operator, repo.ProjectID); err != nil {
		return nil, err
	}
	if repo.PackageFormat != model.PackageFormatRPM && repo.PackageFormat != model.PackageFormatDEB {
		return nil, apperrors.BadRequest("package_format must be rpm or deb")
	}
	all, err := s.sources.ListByRepository(ctx, repositoryID)
	if err != nil {
		return nil, wrapDBError(err)
	}
	enabled := make([]*model.UpstreamSource, 0, len(all))
	for _, source := range all {
		if source.Enabled {
			enabled = append(enabled, source)
		}
	}

	task := &model.RepositoryTask{
		RepositoryID: repositoryID,
		Type:         model.TaskTypeRepositorySync,
		Status:       model.TaskStatusSuccess,
		Total:        int32(len(enabled)),
		CreatedAt:    time.Now().UTC(),
	}
	if err := s.tasks.Create(ctx, task); err != nil {
		return nil, wrapDBError(err)
	}

	client := &http.Client{Timeout: primaryFetchTimeout}
	var collected []*model.RepositoryPackage
	details := make([]syncSourceDetail, 0, len(enabled))
	for _, source := range enabled {
		start := time.Now()
		var pkgs []*model.RepositoryPackage
		var err error
		if repo.PackageFormat == model.PackageFormatDEB {
			pkgs, err = fetchDEBPackages(ctx, client, source.URL, repo.Arch, repositoryID)
		} else {
			pkgs, err = fetchRPMPackages(ctx, client, source.URL, repositoryID)
		}
		detail := syncSourceDetail{
			SourceID:  source.ID,
			Name:      source.Name,
			URL:       source.URL,
			ElapsedMs: time.Since(start).Milliseconds(),
		}
		if err != nil {
			detail.Error = truncate(err.Error(), 200)
			task.Failed++
		} else {
			detail.Packages = len(pkgs)
			task.Succeeded++
			collected = append(collected, pkgs...)
		}
		details = append(details, detail)
	}

	final := dedupePackages(collected)
	if err := s.pkgs.Replace(ctx, repositoryID, final); err != nil {
		return nil, wrapDBError(err)
	}

	switch {
	case task.Total == 0:
		task.Status = model.TaskStatusSuccess
		task.Summary = "no enabled sources"
	case task.Failed == 0:
		task.Status = model.TaskStatusSuccess
		task.Summary = fmt.Sprintf("%d packages from %d/%d sources", len(final), task.Succeeded, task.Total)
	case task.Succeeded == 0:
		task.Status = model.TaskStatusFailed
		task.Summary = fmt.Sprintf("0/%d sources synced", task.Total)
	default:
		task.Status = model.TaskStatusPartial
		task.Summary = fmt.Sprintf("%d packages from %d/%d sources", len(final), task.Succeeded, task.Total)
	}
	task.FinishedAt = time.Now().UTC()
	if detail, err := jsonMarshal(details); err == nil {
		task.Detail = detail
	}
	if err := s.tasks.Update(ctx, task.ID, map[string]any{
		"status":      task.Status,
		"summary":     task.Summary,
		"detail":      task.Detail,
		"succeeded":   task.Succeeded,
		"failed":      task.Failed,
		"finished_at": task.FinishedAt,
	}); err != nil {
		return nil, wrapDBError(err)
	}
	return toTaskView(task), nil
}

// ListPackages 分页查询仓库的包索引。
func (s *Service) ListPackages(ctx context.Context, operator *model.User, repositoryID uint64,
	page, pageSize int, keyword string) ([]*PackageView, int64, int, int, error) {
	repo, err := s.load(ctx, repositoryID)
	if err != nil {
		return nil, 0, 0, 0, err
	}
	if _, err := s.projects.Get(ctx, operator, repo.ProjectID); err != nil {
		return nil, 0, 0, 0, err
	}
	page, pageSize = paging.Normalize(page, pageSize, defaultPageSize, maxPageSize)
	pkgs, total, err := s.pkgs.List(ctx, repositoryID, page, pageSize, strings.TrimSpace(keyword))
	if err != nil {
		return nil, 0, page, pageSize, wrapDBError(err)
	}
	views := make([]*PackageView, 0, len(pkgs))
	for _, pkg := range pkgs {
		views = append(views, toPackageView(pkg))
	}
	return views, total, page, pageSize, nil
}

// fetchRPMPackages 拉取 baseurl 下的 repomd.xml 与 primary（仅 .gz）并解析包列表。
func fetchRPMPackages(ctx context.Context, client *http.Client, baseURL string, repositoryID uint64) ([]*model.RepositoryPackage, error) {
	base := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	repomdRaw, err := fetchBytes(ctx, client, base+"/repodata/repomd.xml", maxRepoMDSize)
	if err != nil {
		return nil, err
	}
	var repomd repomdDoc
	if err := xml.Unmarshal(repomdRaw, &repomd); err != nil {
		return nil, fmt.Errorf("parse repomd.xml: %w", err)
	}
	href := ""
	for _, data := range repomd.Data {
		if data.Type != "primary" {
			continue
		}
		if strings.HasSuffix(data.Location.Href, ".gz") {
			href = data.Location.Href
			break
		}
		if href == "" {
			return nil, fmt.Errorf("primary metadata is not gzip (%s); only .gz is supported for now", data.Location.Href)
		}
	}
	if href == "" {
		return nil, errors.New("repomd.xml has no primary metadata")
	}
	raw, err := fetchBytes(ctx, client, base+"/"+strings.TrimPrefix(href, "/"), maxPrimarySize)
	if err != nil {
		return nil, err
	}
	gz, err := gzip.NewReader(bytes.NewReader(raw))
	if err != nil {
		return nil, fmt.Errorf("open primary gzip: %w", err)
	}
	defer gz.Close()
	return parsePrimary(gz, repositoryID)
}

func fetchBytes(ctx context.Context, client *http.Client, url string, limit int64) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("GET %s: %s", url, resp.Status)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", url, err)
	}
	if int64(len(body)) > limit {
		return nil, fmt.Errorf("response of %s exceeds %d bytes", url, limit)
	}
	return body, nil
}

// parsePrimary 流式解析 primary.xml，提取包名、版本、架构、位置与校验和。
func parsePrimary(r io.Reader, repositoryID uint64) ([]*model.RepositoryPackage, error) {
	decoder := xml.NewDecoder(r)
	var pkgs []*model.RepositoryPackage
	for {
		token, err := decoder.Token()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("parse primary.xml: %w", err)
		}
		start, ok := token.(xml.StartElement)
		if !ok || start.Name.Local != "package" {
			continue
		}
		var item primaryPackage
		if err := decoder.DecodeElement(&item, &start); err != nil {
			return nil, fmt.Errorf("parse primary package: %w", err)
		}
		if item.Name == "" || item.Arch == "" || item.Version.Ver == "" {
			continue
		}
		pkgs = append(pkgs, &model.RepositoryPackage{
			RepositoryID: repositoryID,
			Name:         item.Name,
			Version:      item.Version.Ver,
			Release:      item.Version.Rel,
			Arch:         item.Arch,
			Location:     item.Location.Href,
			ChecksumType: item.Checksum.Type,
			Checksum:     strings.TrimSpace(item.Checksum.Value),
			Size:         item.Size.Package,
			Summary:      truncate(item.Summary, 512),
		})
	}
	return pkgs, nil
}

func dedupePackages(pkgs []*model.RepositoryPackage) []*model.RepositoryPackage {
	seen := make(map[string]struct{}, len(pkgs))
	out := make([]*model.RepositoryPackage, 0, len(pkgs))
	for _, pkg := range pkgs {
		key := pkg.Name + "\x00" + pkg.Version + "\x00" + pkg.Release + "\x00" + pkg.Arch
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, pkg)
	}
	return out
}

func jsonMarshal(v any) (string, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return "", err
	}
	return string(raw), nil
}

func toPackageView(pkg *model.RepositoryPackage) *PackageView {
	return &PackageView{
		ID:           pkg.ID,
		RepositoryID: pkg.RepositoryID,
		Name:         pkg.Name,
		Version:      pkg.Version,
		Release:      pkg.Release,
		Arch:         pkg.Arch,
		Location:     pkg.Location,
		ChecksumType: pkg.ChecksumType,
		Checksum:     pkg.Checksum,
		Size:         pkg.Size,
		Summary:      pkg.Summary,
	}
}

// fetchDEBPackages 同步 Debian 系上游源。
// 约定：源 URL 指向仓库的 dists/<suite> 目录（例如 https://deb.debian.org/debian/dists/trixie），
// 由 Release 的 Components 逐个拉取 binary-<arch>/Packages.gz。
func fetchDEBPackages(ctx context.Context, client *http.Client, baseURL, repoArch string,
	repositoryID uint64) ([]*model.RepositoryPackage, error) {
	base := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	releaseRaw, err := fetchBytes(ctx, client, base+"/Release", maxRepoMDSize)
	if err != nil {
		return nil, err
	}
	fields := parseDeb822Header(string(releaseRaw))
	arch := debArch(repoArch)
	if supported := fields["architectures"]; supported != "" && !containsWord(supported, arch) {
		return nil, fmt.Errorf("arch %s is not listed in Release Architectures (%s)", arch, supported)
	}
	componentList := strings.Fields(fields["components"])
	if len(componentList) == 0 {
		componentList = []string{"main"}
	}

	var all []*model.RepositoryPackage
	var lastErr error
	fetched := 0
	for _, component := range componentList {
		url := fmt.Sprintf("%s/%s/binary-%s/Packages.gz", base, component, arch)
		raw, err := fetchBytes(ctx, client, url, maxPrimarySize)
		if err != nil {
			lastErr = err
			continue
		}
		gz, err := gzip.NewReader(bytes.NewReader(raw))
		if err != nil {
			lastErr = fmt.Errorf("open %s: %w", url, err)
			continue
		}
		pkgs, err := parseDebPackages(gz, repositoryID)
		_ = gz.Close()
		if err != nil {
			lastErr = fmt.Errorf("parse %s: %w", url, err)
			continue
		}
		fetched++
		all = append(all, pkgs...)
	}
	if fetched == 0 {
		if lastErr == nil {
			lastErr = errors.New("no component could be fetched")
		}
		return nil, lastErr
	}
	return all, nil
}

// parseDebPackages 解析 Packages（deb822 段落）。
func parseDebPackages(r io.Reader, repositoryID uint64) ([]*model.RepositoryPackage, error) {
	raw, err := io.ReadAll(r)
	if err != nil {
		return nil, err
	}
	paragraphs := splitDebParagraphs(string(raw))
	pkgs := make([]*model.RepositoryPackage, 0, len(paragraphs))
	for _, paragraph := range paragraphs {
		fields := parseDeb822Header(paragraph)
		name := fields["package"]
		version := fields["version"]
		arch := fields["architecture"]
		if name == "" || version == "" || arch == "" {
			continue
		}
		size := int64(0)
		if value := fields["size"]; value != "" {
			_, _ = fmt.Sscanf(value, "%d", &size)
		}
		pkgs = append(pkgs, &model.RepositoryPackage{
			RepositoryID: repositoryID,
			Name:         name,
			Version:      version,
			Release:      "",
			Arch:         arch,
			Location:     fields["filename"],
			ChecksumType: "sha256",
			Checksum:     fields["sha256"],
			Size:         size,
			Summary:      truncate(firstLine(fields["description"]), 512),
		})
	}
	return pkgs, nil
}

// parseDeb822Header 解析 deb822 字段（键统一小写）；多行字段保留首行值。
func parseDeb822Header(content string) map[string]string {
	fields := make(map[string]string)
	for _, line := range strings.Split(content, "\n") {
		if strings.HasPrefix(line, " ") || strings.HasPrefix(line, "\t") {
			continue
		}
		key, value, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		fields[strings.ToLower(strings.TrimSpace(key))] = strings.TrimSpace(value)
	}
	return fields
}

func splitDebParagraphs(content string) []string {
	var paragraphs []string
	for _, part := range strings.Split(strings.ReplaceAll(content, "\r\n", "\n"), "\n\n") {
		if strings.TrimSpace(part) != "" {
			paragraphs = append(paragraphs, part)
		}
	}
	return paragraphs
}

// debArch 把仓库架构映射为 Debian 架构名。
func debArch(repoArch string) string {
	switch strings.ToLower(strings.TrimSpace(repoArch)) {
	case "x86_64", "amd64":
		return "amd64"
	case "aarch64", "arm64":
		return "arm64"
	default:
		return strings.ToLower(strings.TrimSpace(repoArch))
	}
}

func containsWord(list, word string) bool {
	for _, item := range strings.Fields(list) {
		if item == word {
			return true
		}
	}
	return false
}

func firstLine(value string) string {
	if idx := strings.IndexByte(value, '\n'); idx >= 0 {
		return strings.TrimSpace(value[:idx])
	}
	return strings.TrimSpace(value)
}
