package repository

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/oekit/pkg/encoding"
	"github.com/oekit/pkg/stringx"
	apperrors "github.com/tuxbuddy/manage-service/internal/pkg/errors"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// storage_nodes.go — 存储节点/预检/节点注册/安装源/allowlist/迁移与远端推送。

// ---- 存储节点 / 预检 / 节点注册 / 安装源 / allowlist / 迁移 ----

type StorageNodeInput struct {
	Name     string `json:"name"`
	Kind     string `json:"kind"`
	BaseURL  string `json:"base_url"`
	RootPath string `json:"root_path"`
}

func (s *Service) CreateStorageNode(ctx context.Context, operator *model.User, projectID uint64,
	in StorageNodeInput,
) (*model.RepositoryStorageNode, error) {
	if err := s.requireProjectAdmin(ctx, operator, projectID); err != nil {
		return nil, err
	}
	kind := strings.ToLower(strings.TrimSpace(in.Kind))
	if kind == "" {
		kind = "local"
	}
	if kind != "local" && kind != "remote" {
		return nil, apperrors.BadRequest("kind must be local or remote")
	}
	name := strings.TrimSpace(in.Name)
	if name == "" {
		return nil, apperrors.BadRequest("name is required")
	}
	baseURL := strings.TrimSpace(in.BaseURL)
	if baseURL != "" && !isValidHTTPURL(baseURL) {
		return nil, apperrors.BadRequest("base_url must be an absolute http(s) url")
	}
	secret := ""
	if kind == "remote" {
		randomPart, err := stringx.RandomToken(24, stringx.TokenBase64RawURL)
		if err != nil {
			return nil, apperrors.Wrap(apperrors.CodeInternalError, "generate node token failed", err)
		}
		secret = "rnode_" + randomPart
	}
	node := &model.RepositoryStorageNode{
		ProjectID: projectID, Name: name, Kind: kind, BaseURL: baseURL,
		RootPath: strings.TrimSpace(in.RootPath), Secret: secret, Status: "unknown",
		CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC(),
	}
	if err := dao.NewStorageNodeRepository().Create(ctx, node); err != nil {
		return nil, wrapDBError(err)
	}
	return node, nil
}

func (s *Service) ListStorageNodes(ctx context.Context, operator *model.User, projectID uint64) ([]*model.RepositoryStorageNode, error) {
	if _, err := s.projects.Get(ctx, operator, projectID); err != nil {
		return nil, err
	}
	return dao.NewStorageNodeRepository().List(ctx, projectID)
}

func (s *Service) UpdateStorageNode(ctx context.Context, operator *model.User, nodeID uint64,
	name, baseURL, rootPath *string,
) (*model.RepositoryStorageNode, error) {
	repo := dao.NewStorageNodeRepository()
	node, err := repo.Get(ctx, nodeID)
	if err != nil {
		return nil, apperrors.NotFound("storage node not found")
	}
	if err := s.requireProjectAdmin(ctx, operator, node.ProjectID); err != nil {
		return nil, err
	}
	fields := map[string]any{"updated_at": time.Now().UTC()}
	if name != nil {
		fields["name"] = strings.TrimSpace(*name)
	}
	if baseURL != nil {
		trimmed := strings.TrimSpace(*baseURL)
		if trimmed != "" && !isValidHTTPURL(trimmed) {
			return nil, apperrors.BadRequest("base_url must be an absolute http(s) url")
		}
		fields["base_url"] = trimmed
	}
	if rootPath != nil {
		fields["root_path"] = strings.TrimSpace(*rootPath)
	}
	if err := repo.Update(ctx, nodeID, fields); err != nil {
		return nil, wrapDBError(err)
	}
	return repo.Get(ctx, nodeID)
}

func (s *Service) DeleteStorageNode(ctx context.Context, operator *model.User, nodeID uint64) error {
	repo := dao.NewStorageNodeRepository()
	node, err := repo.Get(ctx, nodeID)
	if err != nil {
		return apperrors.NotFound("storage node not found")
	}
	if err := s.requireProjectAdmin(ctx, operator, node.ProjectID); err != nil {
		return err
	}
	return wrapDBError(repo.Delete(ctx, nodeID))
}

// ProbeStorageNode 探测存储节点：local 检查目录可写，remote 发 HTTP 请求。
func (s *Service) ProbeStorageNode(ctx context.Context, operator *model.User, nodeID uint64) (*model.RepositoryStorageNode, error) {
	repo := dao.NewStorageNodeRepository()
	node, err := repo.Get(ctx, nodeID)
	if err != nil {
		return nil, apperrors.NotFound("storage node not found")
	}
	status, message := "success", "ok"
	if node.Kind == "local" {
		if strings.TrimSpace(node.RootPath) == "" {
			status, message = "failed", "root_path is required for local node"
		} else if err := os.MkdirAll(node.RootPath, 0o755); err != nil {
			status, message = "failed", err.Error()
		}
	} else if strings.TrimSpace(node.BaseURL) == "" {
		status, message = "failed", "base_url is required for remote node"
	} else if !isValidHTTPURL(node.BaseURL) {
		// 历史行可能带着非法地址（创建校验上线前写入）；直接判失败，
		// 不把错误请求交给 http.Client（Do(nil) 会 panic）。
		status, message = "failed", "base_url must be an absolute http(s) url"
	} else {
		req, reqErr := http.NewRequestWithContext(ctx, http.MethodGet, node.BaseURL, nil)
		client, clientErr := repositoryNodeClient()
		switch {
		case reqErr != nil:
			status, message = "failed", "invalid base_url: "+reqErr.Error()
		case clientErr != nil:
			status, message = "failed", clientErr.Error()
		case req == nil:
			status, message = "failed", "invalid base_url"
		default:
			if resp, err := client.Do(req); err != nil {
				status, message = "failed", err.Error()
			} else {
				_ = resp.Body.Close()
				if resp.StatusCode >= 400 {
					status, message = "failed", "HTTP "+strconv.Itoa(resp.StatusCode)
				}
			}
		}
	}
	now := time.Now().UTC()
	_ = repo.Update(ctx, nodeID, map[string]any{
		"status": status, "message": message, "last_probe_at": now, "updated_at": now,
	})
	return repo.Get(ctx, nodeID)
}

func (s *Service) Preflight(ctx context.Context, operator *model.User, repositoryID, nodeID uint64) (*model.RepositoryPreflightRecord, error) {
	repo, err := s.load(ctx, repositoryID)
	if err != nil {
		return nil, err
	}
	if err := s.requireProjectAdmin(ctx, operator, repo.ProjectID); err != nil {
		return nil, err
	}
	node, err := dao.NewStorageNodeRepository().Get(ctx, nodeID)
	if err != nil {
		return nil, apperrors.NotFound("storage node not found")
	}
	if node.ProjectID != repo.ProjectID {
		return nil, apperrors.BadRequest("storage node belongs to another project")
	}
	probed, err := s.ProbeStorageNode(ctx, operator, nodeID)
	if err != nil {
		return nil, err
	}
	status := "success"
	detail := "node reachable"
	if probed.Status != "success" {
		status = "failed"
		detail = probed.Message
	}
	record := &model.RepositoryPreflightRecord{RepositoryID: repositoryID, NodeID: nodeID,
		Status: status, Detail: detail, CreatedAt: time.Now().UTC()}
	if err := dao.NewPreflightRepository().Create(ctx, record); err != nil {
		return nil, wrapDBError(err)
	}
	return record, nil
}

func (s *Service) ListPreflight(ctx context.Context, operator *model.User, repositoryID uint64) ([]*model.RepositoryPreflightRecord, error) {
	repo, err := s.load(ctx, repositoryID)
	if err != nil {
		return nil, err
	}
	if _, err := s.projects.Get(ctx, operator, repo.ProjectID); err != nil {
		return nil, err
	}
	return dao.NewPreflightRepository().List(ctx, repositoryID)
}

func (s *Service) CreateEnrollment(ctx context.Context, operator *model.User, repositoryID, nodeID uint64,
	ttlHours int,
) (string, *model.RepositoryNodeEnrollment, error) {
	repo, err := s.load(ctx, repositoryID)
	if err != nil {
		return "", nil, err
	}
	if err := s.requireProjectAdmin(ctx, operator, repo.ProjectID); err != nil {
		return "", nil, err
	}
	if ttlHours <= 0 {
		ttlHours = 24
	}
	randomPart, err := stringx.RandomToken(24, stringx.TokenBase64RawURL)
	if err != nil {
		return "", nil, apperrors.Wrap(apperrors.CodeInternalError, "generate enrollment token failed", err)
	}
	plain := "nre_" + randomPart
	row := &model.RepositoryNodeEnrollment{
		RepositoryID: repositoryID, NodeID: nodeID,
		TokenHash: encoding.Sha256Hex([]byte(plain)), TokenPrefix: plain[:12],
		ExpiresAt: time.Now().UTC().Add(time.Duration(ttlHours) * time.Hour), CreatedAt: time.Now().UTC(),
	}
	if err := dao.NewEnrollmentRepository().Create(ctx, row); err != nil {
		return "", nil, wrapDBError(err)
	}
	return plain, row, nil
}

func (s *Service) ListEnrollments(ctx context.Context, operator *model.User, repositoryID uint64) ([]*model.RepositoryNodeEnrollment, error) {
	repo, err := s.load(ctx, repositoryID)
	if err != nil {
		return nil, err
	}
	if _, err := s.projects.Get(ctx, operator, repo.ProjectID); err != nil {
		return nil, err
	}
	return dao.NewEnrollmentRepository().List(ctx, repositoryID)
}

func (s *Service) CreateInstallSource(ctx context.Context, operator *model.User, repositoryID uint64,
	name, rawURL string,
) (*model.RepositoryInstallSource, error) {
	repo, err := s.load(ctx, repositoryID)
	if err != nil {
		return nil, err
	}
	if err := s.requireProjectAdmin(ctx, operator, repo.ProjectID); err != nil {
		return nil, err
	}
	rawURL = strings.TrimSpace(rawURL)
	if !isValidHTTPURL(rawURL) {
		return nil, apperrors.BadRequest("url must be a valid http(s) URL")
	}
	row := &model.RepositoryInstallSource{RepositoryID: repositoryID, Name: strings.TrimSpace(name),
		URL: rawURL, Enabled: true, CreatedAt: time.Now().UTC()}
	if err := dao.NewInstallSourceRepository().Create(ctx, row); err != nil {
		return nil, wrapDBError(err)
	}
	return row, nil
}

func (s *Service) ListInstallSources(ctx context.Context, operator *model.User, repositoryID uint64) ([]*model.RepositoryInstallSource, error) {
	repo, err := s.load(ctx, repositoryID)
	if err != nil {
		return nil, err
	}
	if _, err := s.projects.Get(ctx, operator, repo.ProjectID); err != nil {
		return nil, err
	}
	return dao.NewInstallSourceRepository().List(ctx, repositoryID)
}

func (s *Service) DeleteInstallSource(ctx context.Context, operator *model.User, repositoryID, sourceID uint64) error {
	repo, err := s.load(ctx, repositoryID)
	if err != nil {
		return err
	}
	if err := s.requireProjectAdmin(ctx, operator, repo.ProjectID); err != nil {
		return err
	}
	return wrapDBError(dao.NewInstallSourceRepository().Delete(ctx, sourceID, repositoryID))
}

func (s *Service) CreateAllowlist(ctx context.Context, operator *model.User, projectID uint64,
	pattern, note string,
) (*model.RepositoryRegistrationAllowlist, error) {
	if err := s.requireProjectAdmin(ctx, operator, projectID); err != nil {
		return nil, err
	}
	pattern = strings.TrimSpace(pattern)
	if pattern == "" {
		return nil, apperrors.BadRequest("pattern is required")
	}
	row := &model.RepositoryRegistrationAllowlist{ProjectID: projectID, Pattern: pattern,
		Note: strings.TrimSpace(note), CreatedAt: time.Now().UTC()}
	if err := dao.NewAllowlistRepository().Create(ctx, row); err != nil {
		return nil, wrapDBError(err)
	}
	return row, nil
}

func (s *Service) ListAllowlist(ctx context.Context, operator *model.User, projectID uint64) ([]*model.RepositoryRegistrationAllowlist, error) {
	if _, err := s.projects.Get(ctx, operator, projectID); err != nil {
		return nil, err
	}
	return dao.NewAllowlistRepository().List(ctx, projectID)
}

func (s *Service) DeleteAllowlist(ctx context.Context, operator *model.User, projectID, id uint64) error {
	if err := s.requireProjectAdmin(ctx, operator, projectID); err != nil {
		return err
	}
	return wrapDBError(dao.NewAllowlistRepository().Delete(ctx, id, projectID))
}

// MigrateRepository 把仓库目录迁移到本地存储节点；远程节点需要仓库 worker。
func (s *Service) MigrateRepository(ctx context.Context, operator *model.User, repositoryID, nodeID uint64) (*TaskView, error) {
	repo, err := s.load(ctx, repositoryID)
	if err != nil {
		return nil, err
	}
	lease, err := lockRepo(ctx, repositoryID)
	if err != nil {
		return nil, err
	}
	defer lease.Release()
	if err := s.requireProjectAdmin(ctx, operator, repo.ProjectID); err != nil {
		return nil, err
	}
	node, err := dao.NewStorageNodeRepository().Get(ctx, nodeID)
	if err != nil {
		return nil, apperrors.NotFound("storage node not found")
	}
	if node.ProjectID != repo.ProjectID {
		return nil, apperrors.BadRequest("storage node belongs to another project")
	}
	if node.Kind == "remote" {
		files, err := s.BuildFileManifest(repositoryID)
		if err != nil {
			return nil, wrapDBError(err)
		}
		return s.EnqueueNodeTask(ctx, operator, repositoryID, nodeID, "migrate",
			lease.FencingToken, NodeTaskPayload{RepositoryID: repositoryID, Files: files})
	}
	now := time.Now().UTC()
	task := &model.RepositoryTask{RepositoryID: repositoryID, Type: "repository_migrate",
		Status: model.TaskStatusRunning, Total: 1, CreatedAt: now, FencingToken: lease.FencingToken}
	if err := s.tasks.Create(ctx, task); err != nil {
		return nil, wrapDBError(err)
	}
	var migrateErr error
	switch node.Kind {
	case "local":
		if strings.TrimSpace(node.RootPath) == "" {
			migrateErr = errors.New("root_path is required for local storage node")
		} else {
			// fencing：迁移落盘收尾前校验租约仍归本持有者。
			if err := lease.Validate(ctx); err != nil {
				return nil, err
			}
			target := filepath.Join(node.RootPath, strconv.FormatUint(repositoryID, 10))
			migrateErr = copyTree(s.store.RepoRoot(repositoryID), target)
		}
	default:
		migrateErr = fmt.Errorf("unsupported storage node kind %q", node.Kind)
	}
	status := model.TaskStatusSuccess
	summary := "repository migrated to " + node.Name
	if migrateErr != nil {
		status = model.TaskStatusFailed
		summary = migrateErr.Error()
	}
	nowFinished := time.Now().UTC()
	_ = s.tasks.Update(ctx, task.ID, map[string]any{"status": status, "summary": summary,
		"finished_at": nowFinished, "succeeded": boolToInt(migrateErr == nil),
		"failed": boolToInt(migrateErr != nil)})
	task.Status, task.Summary, task.FinishedAt = status, summary, &nowFinished
	s.appendTaskLog(ctx, repositoryID, task.ID, "info", summary)
	return toTaskView(task), nil
}

func boolToInt(value bool) int32 {
	if value {
		return 1
	}
	return 0
}

// pushRepositoryToNode 把仓库目录逐文件 PUT 到远程仓库节点 worker。
func (s *Service) pushRepositoryToNode(ctx context.Context, node *model.RepositoryStorageNode, repositoryID uint64) error {
	root := s.store.RepoRoot(repositoryID)
	client, err := repositoryNodeClient()
	if err != nil {
		return err
	}
	files := 0
	err = filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if info.IsDir() || !info.Mode().IsRegular() {
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		file, err := os.Open(path)
		if err != nil {
			return err
		}
		endpoint := strings.TrimRight(node.BaseURL, "/") + "/api/v1/repository-node/import?path=" +
			url.QueryEscape(filepath.ToSlash(filepath.Join(strconv.FormatUint(repositoryID, 10), rel)))
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, file)
		if err != nil {
			_ = file.Close()
			return err
		}
		req.Header.Set("X-Repository-Node-Token", node.Secret)
		req.Header.Set("Content-Type", "application/octet-stream")
		req.ContentLength = info.Size()
		resp, err := client.Do(req)
		// 每轮立即关闭当前文件：defer 在 Walk 回调里会累积到整棵目录遍历结束，
		// 大仓库会随文件数线性占用 fd，触发 EMFILE（issue #165）。
		_ = file.Close()
		if err != nil {
			return err
		}
		_ = resp.Body.Close()
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return fmt.Errorf("import %s: HTTP %d", rel, resp.StatusCode)
		}
		files++
		return nil
	})
	if err != nil {
		return err
	}
	if files == 0 {
		return errors.New("repository directory is empty; publish before migrating")
	}
	return nil
}

func copyTree(src, dst string) error {
	info, err := os.Stat(src)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("source is not a directory")
	}
	return filepath.Walk(src, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		if info.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		if !info.Mode().IsRegular() {
			return nil
		}
		in, err := os.Open(path)
		if err != nil {
			return err
		}
		out, err := os.Create(target)
		if err != nil {
			_ = in.Close()
			return err
		}
		if _, err := io.Copy(out, in); err != nil {
			_ = out.Close()
			_ = in.Close()
			return err
		}
		_ = in.Close()
		return out.Close()
	})
}

// SyncRemote 让远程 repository-node 执行同步，并把返回的包索引写回控制面。

// NodeRepoView 是分发到某个存储节点的仓库。
type NodeRepoView struct {
	RepositoryID  uint64    `json:"repository_id"`
	Name          string    `json:"name"`
	PackageFormat string    `json:"package_format"`
	Arch          string    `json:"arch"`
	Status        string    `json:"status"`
	RevisionID    uint64    `json:"revision_id"`
	UpdatedAt     time.Time `json:"updated_at"`
}

// NodePreflightView 是某个存储节点上的空间检查记录。
type NodePreflightView struct {
	ID             uint64    `json:"id"`
	RepositoryID   uint64    `json:"repository_id"`
	RepositoryName string    `json:"repository_name"`
	Status         string    `json:"status"`
	Detail         string    `json:"detail"`
	CreatedAt      time.Time `json:"created_at"`
}

// NodeTaskRow 是某个存储节点上的远程任务（与 ClaimNodeTasks 的 NodeTaskView 区分：
// 那个面向 worker 领取，这个面向控制台列表）。
type NodeTaskRow struct {
	ID             uint64     `json:"id"`
	RepositoryID   uint64     `json:"repository_id"`
	RepositoryName string     `json:"repository_name"`
	Type           string     `json:"type"`
	Status         string     `json:"status"`
	Progress       int        `json:"progress"`
	Message        string     `json:"message"`
	CreatedAt      time.Time  `json:"created_at"`
	StartedAt      *time.Time `json:"started_at,omitempty"`
	FinishedAt     *time.Time `json:"finished_at,omitempty"`
}

// NodeOverview 是仓库节点页展开一个节点时要看的全部内容。
type NodeOverview struct {
	NodeID       uint64               `json:"node_id"`
	Repositories []*NodeRepoView      `json:"repositories"`
	Preflights   []*NodePreflightView `json:"preflights"`
	Tasks        []*NodeTaskRow       `json:"tasks"`
}

// NodeOverview 汇总某节点下的仓库分发、空间检查与最近任务。
// 原版仓库节点页对每个节点展开这三张表，新版此前只有节点本身的信息。
func (s *Service) NodeOverview(ctx context.Context, operator *model.User, projectID, nodeID uint64) (
	*NodeOverview, error,
) {
	if _, err := s.projects.Get(ctx, operator, projectID); err != nil {
		return nil, err
	}
	node, err := dao.NewStorageNodeRepository().Get(ctx, nodeID)
	if err != nil {
		return nil, apperrors.NotFound("storage node not found")
	}
	if node.ProjectID != projectID {
		return nil, apperrors.NotFound("storage node not found")
	}

	// 仓库名：三条查询都只按节点过滤，最后统一按 project 校验并回填名字。
	repoNames := map[uint64]*model.Repository{}
	loadRepo := func(id uint64) *model.Repository {
		if repo, ok := repoNames[id]; ok {
			return repo
		}
		repo, err := dao.NewRepositoryRepository().GetByID(ctx, id)
		if err != nil || repo == nil || repo.ProjectID != projectID {
			repoNames[id] = nil
			return nil
		}
		repoNames[id] = repo
		return repo
	}

	overview := &NodeOverview{NodeID: nodeID, Repositories: []*NodeRepoView{},
		Preflights: []*NodePreflightView{}, Tasks: []*NodeTaskRow{}}

	distributions, err := dao.NewStorageDistributionRepository().ListByNode(ctx, nodeID)
	if err != nil {
		return nil, wrapDBError(err)
	}
	for _, dist := range distributions {
		repo := loadRepo(dist.RepositoryID)
		if repo == nil {
			continue
		}
		overview.Repositories = append(overview.Repositories, &NodeRepoView{
			RepositoryID: repo.ID, Name: repo.Name, PackageFormat: repo.PackageFormat,
			Arch: repo.Arch, Status: dist.Status, RevisionID: dist.RevisionID, UpdatedAt: dist.UpdatedAt,
		})
	}

	preflights, err := dao.NewPreflightRepository().ListByNode(ctx, nodeID, 100)
	if err != nil {
		return nil, wrapDBError(err)
	}
	for _, record := range preflights {
		repo := loadRepo(record.RepositoryID)
		if repo == nil {
			continue
		}
		overview.Preflights = append(overview.Preflights, &NodePreflightView{
			ID: record.ID, RepositoryID: repo.ID, RepositoryName: repo.Name,
			Status: record.Status, Detail: record.Detail, CreatedAt: record.CreatedAt,
		})
	}

	tasks, err := dao.NewNodeTaskRepository().ListByNode(ctx, nodeID, 50)
	if err != nil {
		return nil, wrapDBError(err)
	}
	for _, task := range tasks {
		repo := loadRepo(task.RepositoryID)
		if repo == nil {
			continue
		}
		overview.Tasks = append(overview.Tasks, &NodeTaskRow{
			ID: task.ID, RepositoryID: repo.ID, RepositoryName: repo.Name, Type: task.Type,
			Status: task.Status, Progress: task.Progress, Message: task.Message,
			CreatedAt: task.CreatedAt, StartedAt: task.StartedAt, FinishedAt: task.FinishedAt,
		})
	}
	return overview, nil
}
