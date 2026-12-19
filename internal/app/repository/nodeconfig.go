package repository

import (
	"context"
	"errors"
	"fmt"
	"path"
	"strconv"
	"strings"
	"time"

	"gorm.io/gorm"

	apperrors "github.com/tuxbuddy/manage-service/internal/pkg/errors"
	"github.com/tuxbuddy/manage-service/internal/pkg/paging"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// NodeConfigFile 是节点侧需要落盘的一个文件。
type NodeConfigFile struct {
	Path    string `json:"path"`
	Content string `json:"content"`
	Mode    string `json:"mode"`
}

// NodeConfig 是按包格式渲染的节点仓库配置（rpm → yum.repos.d，deb → sources.list.d）。
type NodeConfig struct {
	RepositoryID   uint64           `json:"repository_id"`
	RepositoryName string           `json:"repository_name"`
	PackageFormat  string           `json:"package_format"`
	Arch           string           `json:"arch"`
	Revision       string           `json:"revision"`
	RevisionURL    string           `json:"revision_url"`
	Signed         bool             `json:"signed"`
	GPGKeyPath     string           `json:"gpg_key_path,omitempty"`
	GPGKey         string           `json:"gpg_key,omitempty"`
	Files          []NodeConfigFile `json:"files"`
	Commands       []string         `json:"commands"`
}

// DistributionView 节点下发记录视图。
type DistributionView struct {
	ID            uint64
	RepositoryID  uint64
	RevisionID    uint64
	RevisionKey   string
	AgentID       uint64
	AgentHostname string
	Status        string
	Message       string
	CreatedAt     time.Time
	UpdatedAt     time.Time
}

// CreateDistributionInput 创建下发的入参。
type CreateDistributionInput struct {
	AgentIDs    []uint64
	RevisionKey string
}

// AgentRepositoryConfigView 是 agent 拉取到的仓库期望状态。
type AgentRepositoryConfigView struct {
	DistributionID uint64      `json:"distribution_id"`
	RepositoryID   uint64      `json:"repository_id"`
	RepositoryName string      `json:"repository_name"`
	PackageFormat  string      `json:"package_format"`
	Revision       string      `json:"revision"`
	Status         string      `json:"status"`
	Message        string      `json:"message,omitempty"`
	Config         *NodeConfig `json:"config,omitempty"`
	Error          string      `json:"error,omitempty"`
}

// NodeConfig 返回仓库最新（或指定）发布版本的节点配置。
func (s *Service) NodeConfig(ctx context.Context, operator *model.User, repositoryID uint64, revisionKey,
	requestBase string,
) (*NodeConfig, error) {
	repo, err := s.load(ctx, repositoryID)
	if err != nil {
		return nil, err
	}
	if _, err := s.projects.Get(ctx, operator, repo.ProjectID); err != nil {
		return nil, err
	}
	revision, err := s.loadRevision(ctx, repositoryID, revisionKey)
	if err != nil {
		return nil, err
	}
	return s.renderNodeConfig(repo, revision, s.effectiveBaseURL(requestBase), strings.TrimSpace(revisionKey) != "")
}

// CreateDistribution 把指定版本下发给一组节点；重复下发会重置为 pending。
func (s *Service) CreateDistribution(ctx context.Context, operator *model.User, repositoryID uint64,
	in CreateDistributionInput,
) ([]*DistributionView, error) {
	repo, err := s.load(ctx, repositoryID)
	if err != nil {
		return nil, err
	}
	if err := s.requireProjectAdmin(ctx, operator, repo.ProjectID); err != nil {
		return nil, err
	}
	revision, err := s.loadRevision(ctx, repositoryID, in.RevisionKey)
	if err != nil {
		return nil, err
	}
	if len(in.AgentIDs) == 0 {
		return nil, apperrors.BadRequest("agent_ids is required")
	}
	seen := make(map[uint64]struct{}, len(in.AgentIDs))
	views := make([]*DistributionView, 0, len(in.AgentIDs))
	for _, agentID := range in.AgentIDs {
		if _, ok := seen[agentID]; ok {
			continue
		}
		seen[agentID] = struct{}{}
		agent, err := s.agents.GetByID(ctx, agentID)
		if err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return nil, apperrors.NotFound(fmt.Sprintf("agent %d not found", agentID))
			}
			return nil, wrapDBError(err)
		}
		if agent.Status == model.AgentStatusBlocked {
			return nil, apperrors.BadRequest(fmt.Sprintf("agent %s is blocked", agent.Hostname))
		}
		if !formatMatchesAgent(repo.PackageFormat, agent.OSFamily) {
			return nil, apperrors.BadRequest(fmt.Sprintf("agent %s (%s) cannot consume %s repositories",
				agent.Hostname, agent.OSFamily, repo.PackageFormat))
		}
		if !archMatchesAgent(repo.Arch, agent.Arch) {
			return nil, apperrors.BadRequest(fmt.Sprintf("agent %s arch %s does not match repository arch %s",
				agent.Hostname, agent.Arch, repo.Arch))
		}
		distribution := &model.RepositoryDistribution{
			RepositoryID: repositoryID,
			RevisionID:   revision.ID,
			AgentID:      agentID,
			Status:       model.DistributionPending,
		}
		if err := s.distributions.Upsert(ctx, distribution); err != nil {
			return nil, wrapDBError(err)
		}
		views = append(views, &DistributionView{
			ID:            distribution.ID,
			RepositoryID:  repositoryID,
			RevisionID:    revision.ID,
			RevisionKey:   revision.RevisionKey,
			AgentID:       agent.ID,
			AgentHostname: agent.Hostname,
			Status:        model.DistributionPending,
			CreatedAt:     time.Now().UTC(),
			UpdatedAt:     time.Now().UTC(),
		})
	}
	return views, nil
}

// ListDistributions 分页查询仓库下发记录（项目成员可读）。
func (s *Service) ListDistributions(ctx context.Context, operator *model.User, repositoryID uint64,
	page, pageSize int) ([]*DistributionView, int64, int, int, error) {
	repo, err := s.load(ctx, repositoryID)
	if err != nil {
		return nil, 0, 0, 0, err
	}
	if _, err := s.projects.Get(ctx, operator, repo.ProjectID); err != nil {
		return nil, 0, 0, 0, err
	}
	page, pageSize = paging.Normalize(page, pageSize, defaultPageSize, maxPageSize)
	items, total, err := s.distributions.ListByRepository(ctx, repositoryID, page, pageSize)
	if err != nil {
		return nil, 0, page, pageSize, wrapDBError(err)
	}

	revisionKeys := make(map[uint64]string)
	agentNames := make(map[uint64]string)
	for _, item := range items {
		if _, ok := revisionKeys[item.RevisionID]; !ok {
			if revision, err := s.revisions.GetByID(ctx, item.RevisionID); err == nil {
				revisionKeys[item.RevisionID] = revision.RevisionKey
			}
		}
		if _, ok := agentNames[item.AgentID]; !ok {
			if agent, err := s.agents.GetByID(ctx, item.AgentID); err == nil {
				agentNames[item.AgentID] = agent.Hostname
			}
		}
	}
	views := make([]*DistributionView, 0, len(items))
	for _, item := range items {
		views = append(views, &DistributionView{
			ID:            item.ID,
			RepositoryID:  item.RepositoryID,
			RevisionID:    item.RevisionID,
			RevisionKey:   revisionKeys[item.RevisionID],
			AgentID:       item.AgentID,
			AgentHostname: agentNames[item.AgentID],
			Status:        item.Status,
			Message:       item.Message,
			CreatedAt:     item.CreatedAt,
			UpdatedAt:     item.UpdatedAt,
		})
	}
	return views, total, page, pageSize, nil
}

// AgentRepositoryConfigs 返回 agent 的仓库期望状态与可直接落盘的配置。
func (s *Service) AgentRepositoryConfigs(ctx context.Context, agentID uint64,
	requestBase string,
) ([]*AgentRepositoryConfigView, error) {
	state, err := s.agents.AccessStateByID(ctx, agentID)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, apperrors.NotFound("agent not found")
		}
		return nil, wrapDBError(err)
	}
	if state.Status == model.AgentStatusBlocked {
		return nil, apperrors.Forbidden("agent is blocked")
	}
	distributions, err := s.distributions.ListByAgent(ctx, agentID)
	if err != nil {
		return nil, wrapDBError(err)
	}
	base := s.effectiveBaseURL(requestBase)
	views := make([]*AgentRepositoryConfigView, 0, len(distributions))
	for _, distribution := range distributions {
		if distribution.Status == model.DistributionLegacy {
			continue
		}
		repo, err := s.repos.GetByID(ctx, distribution.RepositoryID)
		if err != nil {
			continue
		}
		revision, err := s.revisions.GetByID(ctx, distribution.RevisionID)
		if err != nil {
			continue
		}
		view := &AgentRepositoryConfigView{
			DistributionID: distribution.ID,
			RepositoryID:   repo.ID,
			RepositoryName: repo.Name,
			PackageFormat:  repo.PackageFormat,
			Revision:       revision.RevisionKey,
			Status:         distribution.Status,
			Message:        distribution.Message,
		}
		config, err := s.renderNodeConfig(repo, revision, base, true)
		if err != nil {
			view.Error = truncate(err.Error(), 300)
		} else {
			view.Config = config
		}
		views = append(views, view)
	}
	return views, nil
}

// AckDistribution 记录 agent 对下发配置的应用结果。
func (s *Service) AckDistribution(ctx context.Context, agentID, distributionID uint64, status, message string) error {
	status = strings.ToLower(strings.TrimSpace(status))
	if status != model.DistributionApplied && status != model.DistributionFailed {
		return apperrors.BadRequest("status must be applied or failed")
	}
	state, err := s.agents.AccessStateByID(ctx, agentID)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return apperrors.NotFound("agent not found")
		}
		return wrapDBError(err)
	}
	if state.Status == model.AgentStatusBlocked {
		return apperrors.Forbidden("agent is blocked")
	}
	distribution, err := s.distributions.GetByID(ctx, distributionID)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return apperrors.NotFound("distribution not found")
		}
		return wrapDBError(err)
	}
	if distribution.AgentID != agentID {
		return apperrors.NotFound("distribution not found")
	}
	if err := s.distributions.Ack(ctx, distributionID, agentID, status, truncate(strings.TrimSpace(message), 500)); err != nil {
		return wrapDBError(err)
	}
	return nil
}

func (s *Service) renderNodeConfig(repo *model.Repository, revision *model.RepositoryRevision, base string,
	pinned bool,
) (*NodeConfig, error) {
	if repo.PackageFormat != revision.PackageFormat {
		return nil, fmt.Errorf("revision format %s does not match repository format %s",
			revision.PackageFormat, repo.PackageFormat)
	}
	revPath := "current"
	if pinned {
		revPath = "revisions/" + revision.RevisionKey
	}
	revisionURL := fmt.Sprintf("%s/repo/%d/%s", strings.TrimRight(base, "/"), repo.ID, revPath)
	name := "manage-repo-" + strconv.FormatUint(repo.ID, 10)
	config := &NodeConfig{
		RepositoryID:   repo.ID,
		RepositoryName: repo.Name,
		PackageFormat:  repo.PackageFormat,
		Arch:           repo.Arch,
		Revision:       revision.RevisionKey,
		RevisionURL:    revisionURL,
		Signed:         revision.Signed,
	}

	switch repo.PackageFormat {
	case model.PackageFormatRPM:
		gpgPath := "/etc/pki/rpm-gpg/RPM-GPG-KEY-" + revision.SigningKeyName
		repoFile := fmt.Sprintf("[%s]\nname=%s\nbaseurl=%s\nenabled=1\n", name,
			sanitizeConfigValue(repo.Name), revisionURL)
		if revision.Signed {
			key, err := s.store.ReadRevisionFile(repo.ID, revision.RevisionKey,
				path.Join("keys", "RPM-GPG-KEY-"+revision.SigningKeyName))
			if err != nil {
				return nil, fmt.Errorf("read signing public key: %w", err)
			}
			config.GPGKeyPath = gpgPath
			config.GPGKey = string(key)
			repoFile += fmt.Sprintf("gpgcheck=1\nrepo_gpgcheck=1\ngpgkey=file://%s\n", gpgPath)
			config.Files = append(config.Files, NodeConfigFile{Path: gpgPath, Content: string(key), Mode: "0644"})
		} else {
			repoFile += "gpgcheck=0\nrepo_gpgcheck=0\n"
		}
		config.Files = append(config.Files, NodeConfigFile{
			Path: "/etc/yum.repos.d/" + name + ".repo", Content: repoFile, Mode: "0644",
		})
		config.Commands = []string{"dnf makecache"}
	case model.PackageFormatDEB:
		keyPath := "/usr/share/keyrings/" + name + ".asc"
		sourcesPath := "/etc/apt/sources.list.d/" + name + ".list"
		sources := fmt.Sprintf("deb %s stable main\n", revisionURL)
		if revision.Signed {
			key, err := s.store.ReadRevisionFile(repo.ID, revision.RevisionKey,
				path.Join("keys", revision.SigningKeyName+".asc"))
			if err != nil {
				return nil, fmt.Errorf("read signing public key: %w", err)
			}
			config.GPGKeyPath = keyPath
			config.GPGKey = string(key)
			sources = fmt.Sprintf("deb [signed-by=%s] %s stable main\n", keyPath, revisionURL)
			config.Files = append(config.Files, NodeConfigFile{Path: keyPath, Content: string(key), Mode: "0644"})
		}
		config.Files = append(config.Files, NodeConfigFile{Path: sourcesPath, Content: sources, Mode: "0644"})
		config.Commands = []string{"apt-get update"}
	default:
		return nil, fmt.Errorf("unsupported package format %q", repo.PackageFormat)
	}
	return config, nil
}

func (s *Service) effectiveBaseURL(requestBase string) string {
	if s.publicBaseURL != "" {
		return s.publicBaseURL
	}
	return strings.TrimRight(strings.TrimSpace(requestBase), "/")
}

func formatMatchesAgent(packageFormat, osFamily string) bool {
	osFamily = strings.ToLower(strings.TrimSpace(osFamily))
	if osFamily == "" {
		return true
	}
	if packageFormat == model.PackageFormatDEB {
		return osFamily == "debian"
	}
	return osFamily != "debian"
}

// archMatchesAgent 统一 rpm/deb 架构命名；repo 为 noarch 时不做限制。
func archMatchesAgent(repoArch, agentArch string) bool {
	repoArch = strings.ToLower(strings.TrimSpace(repoArch))
	agentArch = strings.ToLower(strings.TrimSpace(agentArch))
	if repoArch == "" || repoArch == "noarch" || agentArch == "" {
		return true
	}
	return debArch(repoArch) == debArch(agentArch)
}

// sanitizeConfigValue 去掉会把单行 repo 配置写坏的控制字符。
func sanitizeConfigValue(value string) string {
	value = strings.ReplaceAll(value, "\r", " ")
	value = strings.ReplaceAll(value, "\n", " ")
	if strings.TrimSpace(value) == "" {
		return "repository"
	}
	return strings.TrimSpace(value)
}

func toDistributionView(item *model.RepositoryDistribution) *DistributionView {
	return &DistributionView{
		ID:           item.ID,
		RepositoryID: item.RepositoryID,
		RevisionID:   item.RevisionID,
		AgentID:      item.AgentID,
		Status:       item.Status,
		Message:      item.Message,
		CreatedAt:    item.CreatedAt,
		UpdatedAt:    item.UpdatedAt,
	}
}
