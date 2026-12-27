// Package repository 私有软件仓库与上游源。
//
// 包格式（package_format）从第一阶段就显式区分 rpm / deb：
//   - 仓库、上游源与后续的同步任务都带格式信息；
//   - 节点侧安装命令、元数据生成、签名方式按格式分流。
//
// 权限沿用项目模型：项目管理员可建仓、改名、加源；项目成员只读；超级管理员全量可见。
package repository

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"gorm.io/gorm"

	authsvc "github.com/tuxbuddy/manage-service/internal/app/auth"
	projectsvc "github.com/tuxbuddy/manage-service/internal/app/project"
	"github.com/tuxbuddy/manage-service/internal/conf"
	apperrors "github.com/tuxbuddy/manage-service/internal/pkg/errors"
	"github.com/tuxbuddy/manage-service/internal/pkg/ids"
	"github.com/tuxbuddy/manage-service/internal/pkg/paging"
	"github.com/tuxbuddy/manage-service/internal/pkg/taskcancel"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"

	"github.com/oekit/pkg/stringx"
)

const (
	defaultPageSize = 20
	maxPageSize     = 100
)

// Service 软件仓库域服务。
type Service struct {
	repos           *dao.RepositoryRepository
	sources         *dao.SourceRepository
	tasks           *dao.TaskRepository
	pkgs            *dao.PackageRepository
	revisions       *dao.RevisionRepository
	distributions   *dao.DistributionRepository
	agents          *dao.AgentRepository
	projects        *projectsvc.Service
	store           *Store
	downloadWorkers int
	publicBaseURL   string
	taskLogs        *dao.TaskLogRepository
	schedules       *dao.ScheduleRepository
	gpgKeys         *dao.GPGKeyRepository
	nodeTasks       *dao.NodeTaskRepository

	// cancelFuncs 进行中任务的取消注册表（进程内单源 internal/pkg/taskcancel）。
	cancelFuncs *taskcancel.Registry[uint64]

	// exec 本地长任务执行池（issue #11 执行层）：本地存储仓库的 sync/publish
	// 独立限流 + panic 隔离；远程节点的长任务走 repository_node_tasks 队列，
	// 不经过本池。
	exec *LocalExecutor
}

func NewService() *Service {
	publishRoot := "./data/publish"
	maxPackageBytes := defaultMaxPackageBytes
	workers := defaultDownloadWorkers
	publicBaseURL := ""
	if conf.GlobalConfig != nil {
		if conf.GlobalConfig.Repository.PublishRoot != "" {
			publishRoot = conf.GlobalConfig.Repository.PublishRoot
		}
		if conf.GlobalConfig.Repository.MaxPackageBytes > 0 {
			maxPackageBytes = conf.GlobalConfig.Repository.MaxPackageBytes
		}
		if conf.GlobalConfig.Repository.DownloadWorkers > 0 {
			workers = conf.GlobalConfig.Repository.DownloadWorkers
		}
		publicBaseURL = strings.TrimRight(conf.GlobalConfig.Repository.PublicBaseURL, "/")
	}
	return &Service{
		repos:           dao.NewRepositoryRepository(),
		sources:         dao.NewSourceRepository(),
		tasks:           dao.NewTaskRepository(),
		pkgs:            dao.NewPackageRepository(),
		revisions:       dao.NewRevisionRepository(),
		distributions:   dao.NewDistributionRepository(),
		agents:          dao.NewAgentRepository(),
		taskLogs:        dao.NewTaskLogRepository(),
		schedules:       dao.NewScheduleRepository(),
		gpgKeys:         dao.NewGPGKeyRepository(),
		nodeTasks:       dao.NewNodeTaskRepository(),
		cancelFuncs:     taskcancel.New[uint64](),
		exec:            NewLocalExecutor(localWorkersFromConf()),
		projects:        projectsvc.NewService(),
		store:           NewStore(publishRoot, maxPackageBytes),
		downloadWorkers: workers,
		publicBaseURL:   publicBaseURL,
	}
}

// Default 返回进程级共享实例。同步/发布的取消注册表（cancelFuncs）与定时
// 调度器必须落在同一实例上才能互相命中——此前 parity 层每请求 NewService()，
// "取消任务"永远找不到在途 sync 的 cancel；构造是纯配置读取，可安全共享。
func Default() *Service {
	defaultOnce.Do(func() {
		defaultService = NewService()
	})
	return defaultService
}

var (
	defaultOnce    sync.Once
	defaultService *Service
)

// TaskView 仓库任务视图。
type TaskView struct {
	ID           uint64    `json:"id"`
	RepositoryID uint64    `json:"repository_id"`
	Type         string    `json:"type"`
	Status       string    `json:"status"`
	Summary      string    `json:"summary"`
	Total        int32     `json:"total"`
	Succeeded    int32     `json:"succeeded"`
	Failed       int32     `json:"failed"`
	CreatedAt    time.Time `json:"created_at"`
	FinishedAt   time.Time `json:"finished_at"`
	// 原版任务总览的「执行节点 / 失败摘要」。
	StorageNodeID   uint64 `json:"storage_node_id"`
	StorageNodeName string `json:"storage_node_name,omitempty"`
	FailureSummary  string `json:"failure_summary,omitempty"`
	// 原版任务总览的「开始时间 / 触发方式」。
	StartedAt *time.Time `json:"started_at,omitempty"`
	Trigger   string     `json:"trigger,omitempty"`
}

// View 仓库视图。
type View struct {
	ID                    uint64    `json:"id"`
	ProjectID             uint64    `json:"project_id"`
	Name                  string    `json:"name"`
	PackageFormat         string    `json:"package_format"`
	Arch                  string    `json:"arch"`
	MirrorPath            string    `json:"mirror_path"`
	Description           string    `json:"description"`
	Status                string    `json:"status"`
	SourceCount           int32     `json:"source_count"`
	SystemProduct         string    `json:"system_product"`
	ProductVersion        string    `json:"product_version"`
	RepoType              string    `json:"type"`
	GPGPolicy             string    `json:"gpg_policy"`
	SyncMode              string    `json:"sync_mode"`
	BandwidthLimitBytes   int64     `json:"bandwidth_limit_bytes"`
	MaxParallelDownloads  int       `json:"max_parallel_downloads"`
	MetadataSigningKeyRef string    `json:"metadata_signing_key_ref"`
	AllowUpload           bool      `json:"allow_upload"`
	PrimaryStorageNodeID  string    `json:"primary_storage_node_id"`
	CreatedAt             time.Time `json:"created_at"`
	UpdatedAt             time.Time `json:"updated_at"`
	// 控制台列表聚合字段（原版「软件包数量 / 当前内容大小 / 最近同步 / 当前发布版本」）。
	PackageCount      int64      `json:"package_count"`
	ContentBytes      int64      `json:"content_bytes"`
	LastSyncAt        *time.Time `json:"last_sync_at,omitempty"`
	PublishedRevision string     `json:"published_revision,omitempty"`
}

// SourceView 上游源视图。
type SourceView struct {
	ID           uint64    `json:"id"`
	RepositoryID uint64    `json:"repository_id"`
	Name         string    `json:"name"`
	URL          string    `json:"url"`
	Enabled      bool      `json:"enabled"`
	CreatedAt    time.Time `json:"created_at"`
}

// CreateInput 建仓入参。
type CreateInput struct {
	Name                  string
	PackageFormat         string
	Arch                  string
	MirrorPath            string
	Description           string
	SystemProduct         string
	ProductVersion        string
	RepoType              string
	GPGPolicy             string
	SyncMode              string
	BandwidthLimitBytes   int64
	MaxParallelDownloads  int
	MetadataSigningKeyRef string
	AllowUpload           *bool
	PrimaryStorageNodeID  string
}

// Create 建仓（项目管理员或超级管理员）。
func (s *Service) Create(ctx context.Context, operator *model.User, projectID uint64, in CreateInput) (*View, error) {
	if err := s.requireProjectAdmin(ctx, operator, projectID); err != nil {
		return nil, err
	}

	name := strings.TrimSpace(in.Name)
	if name == "" {
		return nil, apperrors.BadRequest("repository name is required")
	}
	if len([]rune(name)) > 128 {
		return nil, apperrors.BadRequest("repository name is too long")
	}
	format := strings.ToLower(strings.TrimSpace(in.PackageFormat))
	if format != model.PackageFormatRPM && format != model.PackageFormatDEB {
		return nil, apperrors.BadRequest("package_format must be rpm or deb")
	}
	arch := strings.TrimSpace(in.Arch)
	if arch == "" || len(arch) > 32 {
		return nil, apperrors.BadRequest("arch is required (e.g. x86_64 / aarch64 / noarch)")
	}
	mirrorPath := strings.TrimSpace(in.MirrorPath)
	if mirrorPath == "" || !strings.HasPrefix(mirrorPath, "/") {
		return nil, apperrors.BadRequest("mirror_path must start with /")
	}

	existing, err := s.repos.GetByMirrorPath(ctx, projectID, mirrorPath)
	if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, wrapDBError(err)
	}
	if existing != nil {
		return nil, apperrors.Conflict("mirror_path already exists in project")
	}

	repo := &model.Repository{
		ProjectID:             projectID,
		Name:                  name,
		PackageFormat:         format,
		Arch:                  arch,
		MirrorPath:            mirrorPath,
		Description:           strings.TrimSpace(in.Description),
		Status:                model.RepositoryStatusEnabled,
		SystemProduct:         strings.TrimSpace(in.SystemProduct),
		ProductVersion:        strings.TrimSpace(in.ProductVersion),
		RepoType:              strings.TrimSpace(in.RepoType),
		GPGPolicy:             strings.TrimSpace(in.GPGPolicy),
		SyncMode:              strings.TrimSpace(in.SyncMode),
		BandwidthLimitBytes:   in.BandwidthLimitBytes,
		MaxParallelDownloads:  in.MaxParallelDownloads,
		MetadataSigningKeyRef: strings.TrimSpace(in.MetadataSigningKeyRef),
		PrimaryStorageNodeID:  strings.TrimSpace(in.PrimaryStorageNodeID),
		AllowUpload:           true,
	}
	if in.AllowUpload != nil {
		repo.AllowUpload = *in.AllowUpload
	}
	if err := s.repos.Create(ctx, repo); err != nil {
		return nil, wrapDBError(err)
	}
	return toView(repo, 0), nil
}

// List 分页查询项目下的仓库。
func (s *Service) List(ctx context.Context, operator *model.User, projectID uint64, page, pageSize int,
	pkgFormat, keyword string) ([]*View, int64, int, int, error) {
	if _, err := s.projects.Get(ctx, operator, projectID); err != nil {
		return nil, 0, 0, 0, err
	}
	page, pageSize = paging.Normalize(page, pageSize, defaultPageSize, maxPageSize)
	pkgFormat = strings.ToLower(strings.TrimSpace(pkgFormat))
	if pkgFormat != "" && pkgFormat != model.PackageFormatRPM && pkgFormat != model.PackageFormatDEB {
		return nil, 0, page, pageSize, apperrors.BadRequest("package_format must be rpm or deb")
	}
	repos, total, err := s.repos.ListByProject(ctx, projectID, page, pageSize, pkgFormat, strings.TrimSpace(keyword))
	if err != nil {
		return nil, 0, page, pageSize, wrapDBError(err)
	}
	repoIDs := make([]uint64, 0, len(repos))
	for _, repo := range repos {
		repoIDs = append(repoIDs, repo.ID)
	}
	counts, err := s.repos.SourceCounts(ctx, repoIDs)
	if err != nil {
		return nil, 0, page, pageSize, wrapDBError(err)
	}
	views := make([]*View, 0, len(repos))
	for _, repo := range repos {
		views = append(views, toView(repo, counts[repo.ID]))
	}
	// 聚合：包数量 / 内容大小 / 最近同步 / 当前发布版本（列表与单查共用）。
	s.enrichStats(ctx, views)
	return views, total, page, pageSize, nil
}

// Get 查询单个仓库。
func (s *Service) Get(ctx context.Context, operator *model.User, repositoryID uint64) (*View, error) {
	bound, err := authsvc.ReadProject(ctx, authsvc.ScopeReadRepositories)
	if err != nil {
		return nil, err
	}
	repo, err := s.load(ctx, repositoryID)
	if err != nil {
		return nil, err
	}
	if _, err := s.projects.Get(ctx, operator, repo.ProjectID); err != nil {
		return nil, err
	}
	counts, err := s.repos.SourceCounts(ctx, []uint64{repo.ID})
	if err != nil {
		return nil, wrapDBError(err)
	}
	view := toView(repo, counts[repo.ID])
	// 单查同样要带统计，否则详情页概览会说「软件包 0 / 尚未发布」，
	// 而列表里同一个仓库显示正确——同一个 View，不该有两种口径。
	s.enrichStats(ctx, []*View{view})
	if bound != 0 {
		return &View{ID: view.ID, ProjectID: view.ProjectID, Name: view.Name, PackageFormat: view.PackageFormat, Arch: view.Arch,
			Status: view.Status, PackageCount: view.PackageCount, LastSyncAt: view.LastSyncAt, PublishedRevision: view.PublishedRevision}, nil
	}
	return view, nil
}

// enrichStats 批量补齐仓库的包数量、内容大小、最近同步时间与当前发布版本。
func (s *Service) enrichStats(ctx context.Context, views []*View) {
	if len(views) == 0 {
		return
	}
	ids := make([]uint64, 0, len(views))
	for _, view := range views {
		ids = append(ids, view.ID)
	}
	statsRepo := dao.NewRepositoryStatsRepository()
	pkgStats, _ := statsRepo.PackageStats(ctx, ids)
	lastSync, _ := statsRepo.LastSync(ctx, ids)
	published, _ := statsRepo.PublishedRevisions(ctx, ids)
	for _, view := range views {
		if stat, ok := pkgStats[view.ID]; ok {
			view.PackageCount = stat.PackageCount
			view.ContentBytes = stat.ContentBytes
		}
		if at, ok := lastSync[view.ID]; ok && !at.IsZero() {
			value := at
			view.LastSyncAt = &value
		}
		view.PublishedRevision = published[view.ID]
	}
}

// Update 修改仓库（项目管理员或超级管理员）。
func (s *Service) Update(ctx context.Context, operator *model.User, repositoryID uint64,
	name, description, status string) (*View, error) {
	return s.UpdateFull(ctx, operator, repositoryID, UpdateInput{
		Name: name, Description: description, Status: status,
	})
}

// UpdateInput 是仓库全量更新入参；旧契约字段与名称/描述/状态一起保存。
type UpdateInput struct {
	Name                  string
	Description           string
	Status                string
	SystemProduct         string
	ProductVersion        string
	RepoType              string
	GPGPolicy             string
	SyncMode              string
	BandwidthLimitBytes   int64
	MaxParallelDownloads  int
	MetadataSigningKeyRef string
	AllowUpload           *bool
	PrimaryStorageNodeID  string
}

// UpdateFull 更新仓库基础信息和旧契约元数据。
func (s *Service) UpdateFull(ctx context.Context, operator *model.User, repositoryID uint64,
	in UpdateInput,
) (*View, error) {
	repo, err := s.load(ctx, repositoryID)
	if err != nil {
		return nil, err
	}
	if err := s.requireProjectAdmin(ctx, operator, repo.ProjectID); err != nil {
		return nil, err
	}
	fields := map[string]any{"description": strings.TrimSpace(in.Description)}
	if name := strings.TrimSpace(in.Name); name != "" {
		if len([]rune(name)) > 128 {
			return nil, apperrors.BadRequest("repository name is too long")
		}
		fields["name"] = name
	}
	if status := strings.TrimSpace(in.Status); status != "" {
		if status != model.RepositoryStatusEnabled && status != model.RepositoryStatusDisabled {
			return nil, apperrors.BadRequest("status must be enabled or disabled")
		}
		fields["status"] = status
	}
	if in.SystemProduct != "" {
		fields["system_product"] = strings.TrimSpace(in.SystemProduct)
	}
	if in.ProductVersion != "" {
		fields["product_version"] = strings.TrimSpace(in.ProductVersion)
	}
	if in.RepoType != "" {
		fields["repo_type"] = strings.TrimSpace(in.RepoType)
	}
	if in.GPGPolicy != "" {
		fields["gpg_policy"] = strings.TrimSpace(in.GPGPolicy)
	}
	if in.SyncMode != "" {
		fields["sync_mode"] = strings.TrimSpace(in.SyncMode)
	}
	if in.BandwidthLimitBytes > 0 {
		fields["bandwidth_limit_bytes"] = in.BandwidthLimitBytes
	}
	if in.MaxParallelDownloads > 0 {
		fields["max_parallel_downloads"] = in.MaxParallelDownloads
	}
	if in.MetadataSigningKeyRef != "" {
		fields["metadata_signing_key_ref"] = strings.TrimSpace(in.MetadataSigningKeyRef)
	}
	if in.AllowUpload != nil {
		fields["allow_upload"] = *in.AllowUpload
	}
	if in.PrimaryStorageNodeID != "" {
		fields["primary_storage_node_id"] = strings.TrimSpace(in.PrimaryStorageNodeID)
	}
	if err := s.repos.Update(ctx, repositoryID, fields); err != nil {
		return nil, wrapDBError(err)
	}
	return s.Get(ctx, operator, repositoryID)
}

// CreateSource 添加上游源（项目管理员或超级管理员）。
func (s *Service) CreateSource(ctx context.Context, operator *model.User, repositoryID uint64,
	name, rawURL string) (*SourceView, error) {
	repo, err := s.load(ctx, repositoryID)
	if err != nil {
		return nil, err
	}
	if err := s.requireProjectAdmin(ctx, operator, repo.ProjectID); err != nil {
		return nil, err
	}
	name = strings.TrimSpace(name)
	if name == "" {
		return nil, apperrors.BadRequest("source name is required")
	}
	rawURL = strings.TrimSpace(rawURL)
	parsed, err := url.Parse(rawURL)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
		return nil, apperrors.BadRequest("url must be a valid http(s) URL")
	}
	source := &model.UpstreamSource{RepositoryID: repositoryID, Name: name, URL: rawURL, Enabled: true}
	if err := s.sources.Create(ctx, source); err != nil {
		return nil, wrapDBError(err)
	}
	return toSourceView(source), nil
}

// ListSources 查询上游源（项目成员或超级管理员）。
func (s *Service) ListSources(ctx context.Context, operator *model.User, repositoryID uint64) ([]*SourceView, error) {
	repo, err := s.load(ctx, repositoryID)
	if err != nil {
		return nil, err
	}
	if _, err := s.projects.Get(ctx, operator, repo.ProjectID); err != nil {
		return nil, err
	}
	sources, err := s.sources.ListByRepository(ctx, repositoryID)
	if err != nil {
		return nil, wrapDBError(err)
	}
	views := make([]*SourceView, 0, len(sources))
	for _, source := range sources {
		views = append(views, toSourceView(source))
	}
	return views, nil
}

// TriggerCheck 同步检查仓库全部启用源的可达性，结果写入任务记录。
func (s *Service) TriggerCheck(ctx context.Context, operator *model.User, repositoryID uint64) (*TaskView, error) {
	repo, err := s.load(ctx, repositoryID)
	if err != nil {
		return nil, err
	}
	if err := s.requireProjectAdmin(ctx, operator, repo.ProjectID); err != nil {
		return nil, err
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
		Type:          model.TaskTypeRepositoryCheck,
		Status:        model.TaskStatusSuccess,
		Total:         int32(len(enabled)),
		CreatedAt:     startedAt,
		StartedAt:     &startedAt,
		TriggerSource: model.TaskTriggerManual,
	}
	if err := s.tasks.Create(ctx, task); err != nil {
		return nil, wrapDBError(err)
	}

	checks := make([]sourceCheck, 0, len(enabled))
	client := &http.Client{Timeout: 10 * time.Second}
	for _, source := range enabled {
		checks = append(checks, probeSource(ctx, client, source, &task.Succeeded, &task.Failed))
	}

	switch {
	case task.Total == 0:
		task.Status = model.TaskStatusSuccess
		task.Summary = "no enabled sources"
	case task.Failed == 0:
		task.Status = model.TaskStatusSuccess
		task.Summary = fmt.Sprintf("%d/%d sources reachable", task.Succeeded, task.Total)
	case task.Succeeded == 0:
		task.Status = model.TaskStatusFailed
		task.Summary = fmt.Sprintf("0/%d sources reachable", task.Total)
	default:
		task.Status = model.TaskStatusPartial
		task.Summary = fmt.Sprintf("%d/%d sources reachable", task.Succeeded, task.Total)
	}
	now := time.Now().UTC()
	task.FinishedAt = &now
	if detail, err := json.Marshal(checks); err == nil {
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
	return toTaskView(task), nil
}

// ListTasks 分页查询仓库任务。
func (s *Service) ListTasks(ctx context.Context, operator *model.User, repositoryID uint64,
	page, pageSize int) ([]*TaskView, int64, int, int, error) {
	return s.ListFilteredTasks(ctx, operator, repositoryID, TaskFilter{}, page, pageSize)
}

// TaskFilter 可指定期望的归属项目和任务类型。零值兼容原有查询。
type TaskFilter struct {
	ProjectID uint64
	Type      string
}

// ListFilteredTasks 在返回任务前校验仓库所属项目，并在分页前按任务类型筛选。
func (s *Service) ListFilteredTasks(ctx context.Context, operator *model.User, repositoryID uint64,
	filter TaskFilter, page, pageSize int) ([]*TaskView, int64, int, int, error) {
	bound, err := authsvc.ReadProject(ctx, authsvc.ScopeReadRepositories)
	if err != nil {
		return nil, 0, 0, 0, err
	}
	repo, err := s.load(ctx, repositoryID)
	if err != nil {
		return nil, 0, 0, 0, err
	}
	if _, err := s.projects.Get(ctx, operator, repo.ProjectID); err != nil {
		return nil, 0, 0, 0, err
	}
	if filter.ProjectID != 0 && filter.ProjectID != repo.ProjectID {
		return nil, 0, 0, 0, apperrors.NotFound("repository not found")
	}
	page, pageSize = paging.Normalize(page, pageSize, defaultPageSize, maxPageSize)
	tasks, total, err := s.tasks.ListByRepositoryType(ctx, repositoryID, strings.TrimSpace(filter.Type), page, pageSize)
	if err != nil {
		return nil, 0, page, pageSize, wrapDBError(err)
	}
	if bound != 0 {
		views := make([]*TaskView, 0, len(tasks))
		for _, t := range tasks {
			v := toTaskView(t)
			views = append(views, &TaskView{ID: v.ID, RepositoryID: v.RepositoryID, Type: v.Type, Status: v.Status, Total: v.Total,
				Succeeded: v.Succeeded, Failed: v.Failed, CreatedAt: v.CreatedAt, FinishedAt: v.FinishedAt})
		}
		return views, total, page, pageSize, nil
	}
	// 执行节点名称映射（原版「执行节点」列）。
	nodeNames := map[uint64]string{}
	if nodes, nodeErr := dao.NewStorageNodeRepository().List(ctx, repo.ProjectID); nodeErr == nil {
		for _, node := range nodes {
			nodeNames[node.ID] = node.Name
		}
	}
	views := make([]*TaskView, 0, len(tasks))
	for _, task := range tasks {
		view := toTaskView(task)
		if name, ok := nodeNames[task.StorageNodeID]; ok {
			view.StorageNodeName = name
		}
		views = append(views, view)
	}
	return views, total, page, pageSize, nil
}

// sourceCheck 单个上游源的检查结果（写入任务 detail）。
type sourceCheck struct {
	SourceID   uint64 `json:"source_id"`
	Name       string `json:"name"`
	URL        string `json:"url"`
	Status     string `json:"status"`
	HTTPStatus int    `json:"http_status,omitempty"`
	Error      string `json:"error,omitempty"`
	ElapsedMs  int64  `json:"elapsed_ms"`
}

// probeSource 请求上游源（限制只读前 2KB），HTTP < 400 视为可达。
func probeSource(ctx context.Context, client *http.Client, source *model.UpstreamSource,
	succeeded, failed *int32) sourceCheck {
	start := time.Now()
	check := sourceCheck{SourceID: source.ID, Name: source.Name, URL: source.URL}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, source.URL, nil)
	if err != nil {
		check.Status = "failed"
		check.Error = truncate(err.Error(), 200)
		check.ElapsedMs = time.Since(start).Milliseconds()
		*failed++
		return check
	}
	req.Header.Set("Range", "bytes=0-2047")
	resp, err := client.Do(req)
	check.ElapsedMs = time.Since(start).Milliseconds()
	if err != nil {
		check.Status = "failed"
		check.Error = truncate(err.Error(), 200)
		*failed++
		return check
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 2048))
	check.HTTPStatus = resp.StatusCode
	if resp.StatusCode < 400 {
		check.Status = "ok"
		*succeeded++
	} else {
		check.Status = "failed"
		check.Error = resp.Status
		*failed++
	}
	return check
}

// truncate 收敛 oekit stringx 单源（字节预算：错误文案落库列宽）。
func truncate(s string, max int) string {
	out, _ := stringx.TruncBytes(s, max)
	return out
}

func toTaskView(task *model.RepositoryTask) *TaskView {
	return &TaskView{
		ID:             task.ID,
		RepositoryID:   task.RepositoryID,
		Type:           task.Type,
		Status:         task.Status,
		Summary:        task.Summary,
		Total:          task.Total,
		Succeeded:      task.Succeeded,
		Failed:         task.Failed,
		CreatedAt:      task.CreatedAt,
		FinishedAt:     derefFinishedAt(task),
		StorageNodeID:  task.StorageNodeID,
		FailureSummary: failureSummary(task),
		StartedAt:      task.StartedAt,
		Trigger:        task.TriggerSource,
	}
}

// derefFinishedAt 视图层解引用（TaskView 对外契约保持非指针；
// 未完成任务序列化为零值，与既有行为一致）。
func derefFinishedAt(task *model.RepositoryTask) time.Time {
	if task == nil || task.FinishedAt == nil {
		return time.Time{}
	}
	return *task.FinishedAt
}

// failureSummary 取失败任务的失败原因摘要（Detail 优先，截断 200 字符）。
func failureSummary(task *model.RepositoryTask) string {
	if task == nil || task.Failed == 0 {
		return ""
	}
	summary := strings.TrimSpace(task.Detail)
	if summary == "" {
		summary = strings.TrimSpace(task.Summary)
	}
	if len(summary) > 200 {
		summary = truncate(summary, 200) + "…"
	}
	return summary
}

// requireProjectAdmin 语义单源 projectsvc.RequireAdmin。
func (s *Service) requireProjectAdmin(ctx context.Context, operator *model.User, projectID uint64) error {
	return s.projects.RequireAdmin(ctx, operator, projectID)
}

func (s *Service) load(ctx context.Context, repositoryID uint64) (*model.Repository, error) {
	repo, err := s.repos.GetByID(ctx, repositoryID)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, apperrors.NotFound("repository not found")
		}
		return nil, wrapDBError(err)
	}
	return repo, nil
}

// ParseRepositoryID 解析路径中的仓库 ID。
func ParseRepositoryID(raw string) (uint64, error) {
	id, err := ids.Parse(raw)
	if err != nil {
		return 0, apperrors.BadRequest("repository_id must be a positive integer")
	}
	return id, nil
}

// ParseProjectID 解析路径中的项目 ID（语义单源 ids.ParseProject；gen handler 引用面保留）。
func ParseProjectID(raw string) (uint64, error) {
	return ids.ParseProject(raw)
}

func toView(repo *model.Repository, sourceCount int32) *View {
	return &View{
		ID:                    repo.ID,
		ProjectID:             repo.ProjectID,
		Name:                  repo.Name,
		PackageFormat:         repo.PackageFormat,
		Arch:                  repo.Arch,
		MirrorPath:            repo.MirrorPath,
		Description:           repo.Description,
		Status:                repo.Status,
		SourceCount:           sourceCount,
		SystemProduct:         repo.SystemProduct,
		ProductVersion:        repo.ProductVersion,
		RepoType:              repo.RepoType,
		GPGPolicy:             repo.GPGPolicy,
		SyncMode:              repo.SyncMode,
		BandwidthLimitBytes:   repo.BandwidthLimitBytes,
		MaxParallelDownloads:  repo.MaxParallelDownloads,
		MetadataSigningKeyRef: repo.MetadataSigningKeyRef,
		AllowUpload:           repo.AllowUpload,
		PrimaryStorageNodeID:  repo.PrimaryStorageNodeID,
		CreatedAt:             repo.CreatedAt,
		UpdatedAt:             repo.UpdatedAt,
	}
}

func toSourceView(source *model.UpstreamSource) *SourceView {
	return &SourceView{
		ID:           source.ID,
		RepositoryID: source.RepositoryID,
		Name:         source.Name,
		URL:          source.URL,
		Enabled:      source.Enabled,
		CreatedAt:    source.CreatedAt,
	}
}

// wrapDBError 语义单源 apperrors.WrapDB（nil 透传）。
func wrapDBError(err error) error {
	return apperrors.WrapDB(err)
}

// StoreRoot 返回仓库落盘根目录（迁移/测试用）。
func (s *Service) StoreRoot(repositoryID uint64) string { return s.store.RepoRoot(repositoryID) }
