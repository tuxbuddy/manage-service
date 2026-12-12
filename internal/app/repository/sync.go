package repository

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/oekit/concurrency/fanout"

	apperrors "github.com/tuxbuddy/manage-service/internal/pkg/errors"
	"github.com/tuxbuddy/manage-service/internal/pkg/paging"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

const (
	maxRepoMDSize          = 4 << 20
	maxPrimarySize         = 64 << 20
	maxPrimaryUncompressed = 256 << 20
	primaryFetchTimeout    = 60 * time.Second
	packageDownloadTimeout = 10 * time.Minute
	maxPayloadErrorsInTask = 20
)

// PackageView 包索引视图。
type PackageView struct {
	ID           uint64
	RepositoryID uint64
	Name         string
	Version      string
	Release      string
	Epoch        string
	Arch         string
	Location     string
	UpstreamURL  string
	ChecksumType string
	Checksum     string
	Size         int64
	Summary      string
	// Origin 是包来源（sync / upload），原版仓库详情的「来源」列；此前只在模型里，没透出。
	Origin string
	// CreatedAt 入库时间；历史数据为零值，前端显示 '-'。
	CreatedAt time.Time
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

// parsedPackage 是解析结果 + 待落盘的上游原始元数据。
type parsedPackage struct {
	pkg         *model.RepositoryPackage
	metadata    []byte
	metadataExt string
}

type syncSourceDetail struct {
	SourceID      uint64 `json:"source_id"`
	Name          string `json:"name"`
	URL           string `json:"url"`
	Packages      int    `json:"packages"`
	Downloaded    int    `json:"downloaded"`
	PayloadFailed int    `json:"payload_failed"`
	Error         string `json:"error,omitempty"`
	ElapsedMs     int64  `json:"elapsed_ms"`
}

type syncDetail struct {
	Sources       []syncSourceDetail `json:"sources"`
	PayloadErrors []string           `json:"payload_errors,omitempty"`
}

// TriggerSync 同步仓库：拉取上游包索引、下载并校验包体，最后整体替换包索引。
// 元数据文件与包体都落在镜像目录，发布时直接使用。
//
// 这里只服务「有人手动点同步」的入口（接口、重试、异步同步）；定时调度走
// triggerSync 并显式传 schedule，否则任务总览会把手动同步误标成「定时」。
func (s *Service) TriggerSync(ctx context.Context, operator *model.User, repositoryID uint64) (*TaskView, error) {
	return s.triggerSync(ctx, operator, repositoryID, model.TaskTriggerManual)
}

// triggerSync 是 TriggerSync 的实现，trigger 记录本次同步的触发来源。
func (s *Service) triggerSync(ctx context.Context, operator *model.User, repositoryID uint64,
	trigger string,
) (*TaskView, error) {
	repo, err := s.load(ctx, repositoryID)
	if err != nil {
		return nil, err
	}
	lease, err := acquireRepoLease(ctx, repositoryID)
	if err != nil {
		return nil, err
	}
	defer lease.Release()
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

	startedAt := time.Now().UTC()
	task := &model.RepositoryTask{
		RepositoryID:  repositoryID,
		Type:          model.TaskTypeRepositorySync,
		Status:        model.TaskStatusRunning,
		Total:         int32(len(enabled)),
		CreatedAt:     startedAt,
		StartedAt:     &startedAt,
		TriggerSource: trigger,
	}
	if err := s.tasks.Create(ctx, task); err != nil {
		return nil, wrapDBError(err)
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	s.registerCancel(task.ID, cancel)
	defer s.unregisterCancel(task.ID)
	s.appendTaskLog(ctx, repositoryID, task.ID, "info",
		fmt.Sprintf("sync started with %d enabled sources", len(enabled)))

	collected, details, payloadErrors := s.syncSources(ctx, repo, repositoryID, task, enabled)

	if ctx.Err() != nil {
		return s.finishCanceledSync(ctx, task, repositoryID), nil
	}
	final := dedupePackages(collected)
	// 关键写前的 fencing 校验：租约过期被接管后，旧持有者不得覆盖新持有者的包索引。
	if err := lease.VerifyFencing(ctx); err != nil {
		_ = s.tasks.Update(ctx, task.ID, map[string]any{
			"status":      model.TaskStatusFailed,
			"summary":     err.Error(),
			"failed":      int32(1),
			"finished_at": time.Now().UTC(),
		})
		return nil, err
	}
	if err := s.pkgs.Replace(ctx, repositoryID, flattenPackages(final)); err != nil {
		if ctx.Err() != nil {
			return s.finishCanceledSync(ctx, task, repositoryID), nil
		}
		return nil, wrapDBError(err)
	}

	summarizeSync(task, final, details)
	if ctx.Err() != nil {
		return s.finishCanceledSync(ctx, task, repositoryID), nil
	}
	task.FinishedAt = time.Now().UTC()
	if detail, err := json.Marshal(syncDetail{Sources: details, PayloadErrors: payloadErrors}); err == nil {
		task.Detail = string(detail)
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
	s.appendTaskLog(ctx, repositoryID, task.ID, "info", "sync finished: "+task.Summary)
	return toTaskView(task), nil
}

// syncSources 逐启用源抓取索引、落盘包体，聚合采集结果与逐源明细。
// task.Succeeded/Failed 计数在此推进；payloadErrors 截到
// maxPayloadErrorsInTask（任务 detail 的容量护栏）。
func (s *Service) syncSources(ctx context.Context, repo *model.Repository, repositoryID uint64,
	task *model.RepositoryTask, enabled []*model.UpstreamSource,
) ([]*parsedPackage, []syncSourceDetail, []string) {
	client := &http.Client{Timeout: primaryFetchTimeout}
	downloadClient := &http.Client{Timeout: packageDownloadTimeout}
	var collected []*parsedPackage
	details := make([]syncSourceDetail, 0, len(enabled))
	var payloadErrors []string
	for _, source := range enabled {
		start := time.Now()
		var parsed []*parsedPackage
		var err error
		if repo.PackageFormat == model.PackageFormatDEB {
			parsed, err = fetchDEBPackages(ctx, client, source.URL, repo.Arch, repositoryID)
			for _, item := range parsed {
				if item.pkg.Suite == "" {
					item.pkg.Suite = debSuiteFromURL(source.URL)
				}
				if item.pkg.Component == "" {
					item.pkg.Component = "main"
				}
			}
		} else {
			parsed, err = fetchRPMPackages(ctx, client, source.URL, repositoryID)
		}
		parsed = filterParsedPackages(repo, parsed)
		detail := syncSourceDetail{
			SourceID: source.ID,
			Name:     source.Name,
			URL:      source.URL,
		}
		if err != nil {
			detail.Error = truncate(err.Error(), 200)
			detail.ElapsedMs = time.Since(start).Milliseconds()
			task.Failed++
			details = append(details, detail)
			continue
		}
		detail.Packages = len(parsed)
		kept, failures := s.materialize(ctx, downloadClient, repositoryID, parsed)
		detail.Downloaded = len(kept)
		detail.PayloadFailed = len(failures)
		for _, item := range failures {
			if len(payloadErrors) < maxPayloadErrorsInTask {
				payloadErrors = append(payloadErrors, truncate(item, 300))
			}
		}
		collected = append(collected, kept...)
		detail.ElapsedMs = time.Since(start).Milliseconds()
		task.Succeeded++
		details = append(details, detail)
	}
	return collected, details, payloadErrors
}

// summarizeSync 依据逐源明细与去重结果给出任务终态与摘要（纯函数）。
func summarizeSync(task *model.RepositoryTask, final []*parsedPackage, details []syncSourceDetail) {
	payloadFailures := 0
	downloaded := 0
	for _, detail := range details {
		payloadFailures += detail.PayloadFailed
		downloaded += detail.Downloaded
	}
	switch {
	case task.Total == 0:
		task.Status = model.TaskStatusSuccess
		task.Summary = "no enabled sources"
	case task.Succeeded == 0:
		task.Status = model.TaskStatusFailed
		task.Summary = fmt.Sprintf("0/%d sources synced", task.Total)
	case len(final) == 0:
		task.Status = model.TaskStatusFailed
		task.Summary = fmt.Sprintf("no packages mirrored (%d payload failures)", payloadFailures)
	case task.Failed > 0 || payloadFailures > 0:
		task.Status = model.TaskStatusPartial
		task.Summary = fmt.Sprintf("%d packages from %d/%d sources, %d payload failures",
			len(final), task.Succeeded, task.Total, payloadFailures)
	default:
		task.Status = model.TaskStatusSuccess
		task.Summary = fmt.Sprintf("%d packages from %d/%d sources (%d payloads mirrored)",
			len(final), task.Succeeded, task.Total, downloaded)
	}
}

// finishCanceledSync 把被取消的同步任务收敛为 canceled。
func (s *Service) finishCanceledSync(_ context.Context, task *model.RepositoryTask,
	repositoryID uint64,
) *TaskView {
	now := time.Now().UTC()
	task.Status = model.TaskStatusCanceled
	task.Summary = "canceled by user"
	task.FinishedAt = now
	_ = s.tasks.Update(context.Background(), task.ID, map[string]any{
		"status": task.Status, "summary": task.Summary, "finished_at": now,
	})
	s.appendTaskLog(context.Background(), repositoryID, task.ID, "warn", "sync canceled")
	return toTaskView(task)
}

// materialize 落盘元数据与包体；只有两者都成功的包才进入索引。
func (s *Service) materialize(ctx context.Context, client *http.Client, repositoryID uint64,
	parsed []*parsedPackage,
) ([]*parsedPackage, []string) {
	workers := s.downloadWorkers
	if workers <= 0 {
		workers = defaultDownloadWorkers
	}
	// fanout.Map 限并发扇出：结果按输入序、单项失败不拖垮其余、fn panic 收编
	// 进汇总错误。此前每个包起一个 goroutine（3 万包 = 3 万 goroutine 瞬间拉起）。
	results, mapErr := fanout.Map(ctx, parsed, workers,
		func(ctx context.Context, candidate *parsedPackage) (materializeResult, error) {
			return s.materializeOne(ctx, client, repositoryID, candidate), nil
		})

	kept := make([]*parsedPackage, 0, len(parsed))
	var failures []string
	for _, item := range results {
		if item.pkg != nil {
			kept = append(kept, item.pkg)
		} else if item.err != "" {
			failures = append(failures, item.err)
		}
	}
	// mapErr 只在 fn panic / ctx 取消时有值；此时对应项 result 为零值（上面
	// 两个分支都接不住），从汇总错误补记失败清单，避免静默丢包。
	var agg *fanout.Error
	if errors.As(mapErr, &agg) {
		for _, it := range agg.Failed {
			name := parsed[it.Index].pkg.Name
			failures = append(failures, fmt.Sprintf("%s: %v", name, it.Err))
		}
	}
	return kept, failures
}

// materializeResult 是单个包的落盘结果。
type materializeResult struct {
	pkg *parsedPackage
	err string
}

// materializeOne 落盘单个包：写元数据 → 下载包体（限长+校验和）→ RPM 签名校验
// （失败进入隔离区但仍保留索引）。
func (s *Service) materializeOne(ctx context.Context, client *http.Client, repositoryID uint64,
	candidate *parsedPackage,
) materializeResult {
	metaName := fmt.Sprintf("%s-%s.%s", candidate.metadataExt, hashBytes(candidate.metadata), candidate.metadataExt)
	metaPath, err := s.store.WriteMetadata(repositoryID, metaName, candidate.metadata)
	if err != nil {
		return materializeResult{err: fmt.Sprintf("%s: write metadata: %v", candidate.pkg.Name, err)}
	}
	dest, err := s.store.PackagePath(repositoryID, candidate.pkg.Location)
	if err != nil {
		return materializeResult{err: fmt.Sprintf("%s: invalid location %q: %v",
			candidate.pkg.Name, candidate.pkg.Location, err)}
	}
	downloadCtx, cancel := context.WithTimeout(ctx, packageDownloadTimeout)
	defer cancel()
	if _, err := s.store.Download(downloadCtx, client, candidate.pkg.UpstreamURL,
		candidate.pkg.ChecksumType, candidate.pkg.Checksum, candidate.pkg.Size, dest); err != nil {
		return materializeResult{err: fmt.Sprintf("%s: %v", candidate.pkg.Name, err)}
	}
	if err := s.verifyRPMSignature(ctx, repositoryID, dest); err != nil {
		candidate.pkg.Quarantined = true
		candidate.pkg.QuarantineReason = err.Error()
		candidate.pkg.MetadataPath = metaPath
		return materializeResult{pkg: candidate}
	}
	candidate.pkg.MetadataPath = metaPath
	return materializeResult{pkg: candidate}
}

func hashBytes(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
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

// fetchRPMPackages 拉取 baseurl 下的 repomd.xml 与 primary 并解析包列表。
// primary 支持 gzip / xz / zstd（按扩展名选择解压器）。
func fetchRPMPackages(ctx context.Context, client *http.Client, baseURL string,
	repositoryID uint64) ([]*parsedPackage, error) {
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
		href = data.Location.Href
		break
	}
	if href == "" {
		return nil, errors.New("repomd.xml has no primary metadata")
	}
	primaryURL, err := joinURL(base, href)
	if err != nil {
		return nil, err
	}
	raw, err := fetchBytes(ctx, client, primaryURL, maxPrimarySize)
	if err != nil {
		return nil, err
	}
	decoded, err := decompressMetadata(raw, href)
	if err != nil {
		return nil, err
	}
	return parsePrimary(bytes.NewReader(decoded), repositoryID, base)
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

// parsePrimary 流式解析 primary.xml，保留每个 <package> 的原始 XML 供发布复用。
func parsePrimary(r io.Reader, repositoryID uint64, baseURL string) ([]*parsedPackage, error) {
	data, err := io.ReadAll(io.LimitReader(r, maxPrimaryUncompressed+1))
	if err != nil {
		return nil, fmt.Errorf("read primary.xml: %w", err)
	}
	if len(data) > maxPrimaryUncompressed {
		return nil, fmt.Errorf("primary.xml exceeds %d bytes", maxPrimaryUncompressed)
	}

	decoder := xml.NewDecoder(bytes.NewReader(data))
	var pkgs []*parsedPackage
	for {
		before := decoder.InputOffset()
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
		end := decoder.InputOffset()
		if item.Name == "" || item.Arch == "" || item.Version.Ver == "" || item.Location.Href == "" {
			continue
		}
		raw := trimToElementStart(data[before:end], "package")
		if raw == nil {
			return nil, fmt.Errorf("locate raw primary package %s", item.Name)
		}
		location := strings.TrimPrefix(strings.TrimSpace(item.Location.Href), "/")
		localHref := "packages/" + location
		rewritten, err := rewriteLocationHref(raw, localHref)
		if err != nil {
			return nil, fmt.Errorf("rewrite location of %s: %w", item.Name, err)
		}
		upstream, err := joinURL(baseURL, location)
		if err != nil {
			return nil, err
		}
		epoch := strings.TrimSpace(item.Version.Epoch)
		if epoch == "" {
			epoch = "0"
		}
		pkgs = append(pkgs, &parsedPackage{
			pkg: &model.RepositoryPackage{
				RepositoryID: repositoryID,
				Name:         item.Name,
				Version:      item.Version.Ver,
				Release:      item.Version.Rel,
				Epoch:        epoch,
				Arch:         item.Arch,
				Location:     location,
				UpstreamURL:  upstream,
				ChecksumType: strings.ToLower(item.Checksum.Type),
				Checksum:     strings.TrimSpace(item.Checksum.Value),
				Size:         item.Size.Package,
				Summary:      truncate(item.Summary, 512),
			},
			metadata:    rewritten,
			metadataExt: "xml",
		})
	}
	return pkgs, nil
}

// trimToElementStart 去掉 <package> 前的空白/注释，返回精确的元素字节。
func trimToElementStart(raw []byte, name string) []byte {
	marker := []byte("<" + name)
	idx := bytes.Index(raw, marker)
	if idx < 0 {
		return nil
	}
	return raw[idx:]
}

// rewriteLocationHref 把 package 元素里的 <location href="..."> 改成镜像内路径。
func rewriteLocationHref(element []byte, href string) ([]byte, error) {
	loc := bytes.Index(element, []byte("<location"))
	if loc < 0 {
		return nil, errors.New("missing <location>")
	}
	rel := element[loc:]
	tagEnd := bytes.IndexByte(rel, '>')
	if tagEnd < 0 {
		return nil, errors.New("unterminated <location>")
	}
	tag := rel[:tagEnd+1]
	hrefIdx := bytes.Index(tag, []byte(`href="`))
	if hrefIdx < 0 {
		return nil, errors.New("missing href attribute")
	}
	valueStart := hrefIdx + len(`href="`)
	valueEnd := bytes.IndexByte(tag[valueStart:], '"')
	if valueEnd < 0 {
		return nil, errors.New("unterminated href attribute")
	}
	var out bytes.Buffer
	out.Grow(len(element) + len(href))
	out.Write(element[:loc])
	out.Write(tag[:valueStart])
	out.WriteString(escapeXMLAttr(href))
	out.Write(tag[valueStart+valueEnd:])
	out.Write(rel[tagEnd+1:])
	return out.Bytes(), nil
}

func escapeXMLAttr(value string) string {
	replacer := strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", `"`, "&quot;")
	return replacer.Replace(value)
}

// dedupePackages 按 name/version/release/arch 去重，保留先出现的源。
func dedupePackages(pkgs []*parsedPackage) []*parsedPackage {
	seen := make(map[string]struct{}, len(pkgs))
	out := make([]*parsedPackage, 0, len(pkgs))
	for _, pkg := range pkgs {
		key := pkg.pkg.Name + "\x00" + pkg.pkg.Version + "\x00" + pkg.pkg.Release + "\x00" + pkg.pkg.Arch
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, pkg)
	}
	return out
}

func flattenPackages(pkgs []*parsedPackage) []*model.RepositoryPackage {
	out := make([]*model.RepositoryPackage, 0, len(pkgs))
	for _, pkg := range pkgs {
		out = append(out, pkg.pkg)
	}
	return out
}

func toPackageView(pkg *model.RepositoryPackage) *PackageView {
	return &PackageView{
		ID:           pkg.ID,
		RepositoryID: pkg.RepositoryID,
		Name:         pkg.Name,
		Version:      pkg.Version,
		Release:      pkg.Release,
		Epoch:        pkg.Epoch,
		Arch:         pkg.Arch,
		Location:     pkg.Location,
		UpstreamURL:  pkg.UpstreamURL,
		ChecksumType: pkg.ChecksumType,
		Checksum:     pkg.Checksum,
		Size:         pkg.Size,
		Summary:      pkg.Summary,
		Origin:       pkg.Origin,
		CreatedAt:    pkg.CreatedAt,
	}
}

// fetchDEBPackages 同步 Debian 系上游源。
// 约定：源 URL 指向仓库的 dists/<suite> 目录（例如 https://deb.debian.org/debian/dists/trixie），
// 由 Release 的 Components 逐个拉取 binary-<arch>/Packages.gz。
func fetchDEBPackages(ctx context.Context, client *http.Client, baseURL, repoArch string,
	repositoryID uint64) ([]*parsedPackage, error) {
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
	poolBase := debPoolBase(base)

	var all []*parsedPackage
	var lastErr error
	fetched := 0
	for _, component := range componentList {
		var raw []byte
		selectedURL := ""
		for _, filename := range []string{"Packages.gz", "Packages.xz", "Packages.zst"} {
			url := fmt.Sprintf("%s/%s/binary-%s/%s", base, component, arch, filename)
			body, err := fetchBytes(ctx, client, url, maxPrimarySize)
			if err != nil {
				lastErr = err
				continue
			}
			raw = body
			selectedURL = url
			break
		}
		if len(raw) == 0 {
			continue
		}
		decoded, err := decompressMetadata(raw, selectedURL)
		if err != nil {
			lastErr = err
			continue
		}
		pkgs, err := parseDebPackages(bytes.NewReader(decoded), repositoryID, poolBase)
		if err != nil {
			lastErr = fmt.Errorf("parse %s: %w", selectedURL, err)
			continue
		}
		for _, pkg := range pkgs {
			pkg.pkg.Component = component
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

// parseDebPackages 解析 Packages（deb822 段落），保留原始段落并改写 Filename。
func parseDebPackages(r io.Reader, repositoryID uint64, poolBase string) ([]*parsedPackage, error) {
	raw, err := io.ReadAll(io.LimitReader(r, maxPrimaryUncompressed+1))
	if err != nil {
		return nil, err
	}
	if len(raw) > maxPrimaryUncompressed {
		return nil, fmt.Errorf("Packages exceeds %d bytes", maxPrimaryUncompressed)
	}
	paragraphs := splitDebParagraphs(string(raw))
	pkgs := make([]*parsedPackage, 0, len(paragraphs))
	for _, paragraph := range paragraphs {
		fields := parseDeb822Header(paragraph)
		name := fields["package"]
		version := fields["version"]
		arch := fields["architecture"]
		filename := strings.TrimPrefix(strings.TrimSpace(fields["filename"]), "/")
		if name == "" || version == "" || arch == "" || filename == "" {
			continue
		}
		size := int64(0)
		if value := fields["size"]; value != "" {
			_, _ = fmt.Sscanf(value, "%d", &size)
		}
		upstream, err := joinURL(poolBase, filename)
		if err != nil {
			return nil, err
		}
		rewritten, err := rewriteDebFilename(paragraph, "packages/"+filename)
		if err != nil {
			return nil, fmt.Errorf("rewrite Filename of %s: %w", name, err)
		}
		pkgs = append(pkgs, &parsedPackage{
			pkg: &model.RepositoryPackage{
				RepositoryID: repositoryID,
				Name:         name,
				Version:      version,
				Release:      "",
				Arch:         arch,
				Location:     filename,
				UpstreamURL:  upstream,
				ChecksumType: "sha256",
				Checksum:     strings.ToLower(strings.TrimSpace(fields["sha256"])),
				Size:         size,
				Summary:      truncate(firstLine(fields["description"]), 512),
			},
			metadata:    []byte(rewritten + "\n\n"),
			metadataExt: "deb822",
		})
	}
	return pkgs, nil
}

// rewriteDebFilename 替换 deb822 段落的 Filename 字段值。
func rewriteDebFilename(paragraph, value string) (string, error) {
	lines := strings.Split(strings.ReplaceAll(paragraph, "\r\n", "\n"), "\n")
	found := false
	for i, line := range lines {
		key, _, ok := strings.Cut(line, ":")
		if !ok || !strings.EqualFold(strings.TrimSpace(key), "Filename") {
			continue
		}
		lines[i] = "Filename: " + value
		found = true
		break
	}
	if !found {
		return "", errors.New("missing Filename field")
	}
	return strings.Join(lines, "\n"), nil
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

// debPoolBase 从 dists/<suite> 基地址推导 pool 根地址。
func debPoolBase(distsURL string) string {
	parsed, err := url.Parse(distsURL)
	if err != nil {
		return distsURL
	}
	if idx := strings.Index(parsed.Path, "/dists/"); idx >= 0 {
		parsed.Path = parsed.Path[:idx]
	}
	return strings.TrimRight(parsed.String(), "/")
}

// joinURL 在保留 query 的前提下，把相对路径拼接到底地址。
func joinURL(base, rel string) (string, error) {
	parsed, err := url.Parse(strings.TrimSpace(base))
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		return "", fmt.Errorf("invalid base URL %q", base)
	}
	clean, err := cleanRelativePath(strings.TrimLeft(strings.TrimSpace(rel), "/"))
	if err != nil {
		return "", err
	}
	parsed.Path = strings.TrimRight(parsed.Path, "/") + "/" + clean
	parsed.RawPath = ""
	return parsed.String(), nil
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

func debSuiteFromURL(rawURL string) string {
	parts := strings.Split(strings.TrimRight(rawURL, "/"), "/")
	if len(parts) == 0 {
		return "stable"
	}
	suite := parts[len(parts)-1]
	if suite == "" || strings.EqualFold(suite, "dists") {
		return "stable"
	}
	return suite
}
