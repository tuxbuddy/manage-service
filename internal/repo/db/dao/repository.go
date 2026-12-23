package dao

import (
	"context"
	"time"

	"gorm.io/gorm"

	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// RepositoryRepository 软件仓库的持久化访问。
type RepositoryRepository struct {
	db *gorm.DB
}

func NewRepositoryRepository() *RepositoryRepository {
	return &RepositoryRepository{db: db.GetDB()}
}

func (r *RepositoryRepository) Create(ctx context.Context, repo *model.Repository) error {
	return r.db.WithContext(ctx).Create(repo).Error
}

func (r *RepositoryRepository) GetByID(ctx context.Context, id uint64) (*model.Repository, error) {
	var repo model.Repository
	if err := r.db.WithContext(ctx).First(&repo, id).Error; err != nil {
		return nil, err
	}
	return &repo, nil
}

// GetByMirrorPath 查询项目内指定镜像路径的仓库（用于唯一性预检）。
func (r *RepositoryRepository) GetByMirrorPath(ctx context.Context, projectID uint64, mirrorPath string) (*model.Repository, error) {
	var repo model.Repository
	if err := r.db.WithContext(ctx).
		Where("project_id = ? AND mirror_path = ?", projectID, mirrorPath).
		First(&repo).Error; err != nil {
		return nil, err
	}
	return &repo, nil
}

// ListByProject 分页查询项目下的仓库。
func (r *RepositoryRepository) ListByProject(ctx context.Context, projectID uint64, page, pageSize int,
	pkgFormat, keyword string) ([]*model.Repository, int64, error) {
	query := r.db.WithContext(ctx).Model(&model.Repository{}).Where("project_id = ?", projectID)
	if pkgFormat != "" {
		query = query.Where("package_format = ?", pkgFormat)
	}
	if keyword != "" {
		like := "%" + keyword + "%"
		query = query.Where("name LIKE ? OR mirror_path LIKE ?", like, like)
	}
	var total int64
	if err := query.Count(&total).Error; err != nil {
		return nil, 0, err
	}
	var repos []*model.Repository
	if err := query.Order("id DESC").
		Offset((page - 1) * pageSize).
		Limit(pageSize).
		Find(&repos).Error; err != nil {
		return nil, 0, err
	}
	return repos, total, nil
}

// CountByProject 统计项目下仓库数（概览用，避免 page_size=1 的列表查询）。
func (r *RepositoryRepository) CountByProject(ctx context.Context, projectID uint64) (int64, error) {
	var total int64
	if err := r.db.WithContext(ctx).Model(&model.Repository{}).
		Where("project_id = ?", projectID).Count(&total).Error; err != nil {
		return 0, err
	}
	return total, nil
}

func (r *RepositoryRepository) Update(ctx context.Context, id uint64, fields map[string]any) error {
	return r.db.WithContext(ctx).Model(&model.Repository{}).Where("id = ?", id).Updates(fields).Error
}

// SourceCounts 批量统计仓库的上游源数量。
func (r *RepositoryRepository) SourceCounts(ctx context.Context, repositoryIDs []uint64) (map[uint64]int32, error) {
	type row struct {
		RepositoryID uint64
		Total        int32
	}
	counts := make(map[uint64]int32, len(repositoryIDs))
	if len(repositoryIDs) == 0 {
		return counts, nil
	}
	var rows []row
	if err := r.db.WithContext(ctx).Model(&model.UpstreamSource{}).
		Select("repository_id, COUNT(*) AS total").
		Where("repository_id IN ?", repositoryIDs).
		Group("repository_id").
		Scan(&rows).Error; err != nil {
		return nil, err
	}
	for _, item := range rows {
		counts[item.RepositoryID] = item.Total
	}
	return counts, nil
}

// SourceRepository 上游源的持久化访问。
type SourceRepository struct {
	db *gorm.DB
}

func NewSourceRepository() *SourceRepository {
	return &SourceRepository{db: db.GetDB()}
}

func (r *SourceRepository) Create(ctx context.Context, source *model.UpstreamSource) error {
	return r.db.WithContext(ctx).Create(source).Error
}

func (r *SourceRepository) ListByRepository(ctx context.Context, repositoryID uint64) ([]*model.UpstreamSource, error) {
	var sources []*model.UpstreamSource
	if err := r.db.WithContext(ctx).
		Where("repository_id = ?", repositoryID).
		Order("id ASC").
		Find(&sources).Error; err != nil {
		return nil, err
	}
	return sources, nil
}

// TaskRepository 仓库任务记录的持久化访问。
type TaskRepository struct {
	db *gorm.DB
}

func NewTaskRepository() *TaskRepository {
	return &TaskRepository{db: db.GetDB()}
}

func (r *TaskRepository) Create(ctx context.Context, task *model.RepositoryTask) error {
	return r.db.WithContext(ctx).Create(task).Error
}

func (r *TaskRepository) Update(ctx context.Context, id uint64, fields map[string]any) error {
	return r.db.WithContext(ctx).Model(&model.RepositoryTask{}).Where("id = ?", id).Updates(fields).Error
}

// CancelIfActive 仅 pending/running 任务可取消（CAS）：已成功/失败的任务
// 不会被取消操作改写成 canceled，与完成上报的并发竞态由 RowsAffected 判定。
func (r *TaskRepository) CancelIfActive(ctx context.Context, id uint64, now time.Time) (bool, error) {
	res := r.db.WithContext(ctx).Model(&model.RepositoryTask{}).
		Where("id = ? AND status IN ?", id, []string{model.TaskStatusPending, model.TaskStatusRunning}).
		Updates(map[string]any{"status": model.TaskStatusCanceled, "summary": "canceled by user", "finished_at": now})
	return res.RowsAffected == 1, res.Error
}

// FinishIfActive 写入任务终态：仅当任务仍为 pending/running（未被并发取消）
// 时生效，避免完成上报覆盖取消态。
func (r *TaskRepository) FinishIfActive(ctx context.Context, id uint64, fields map[string]any) (bool, error) {
	res := r.db.WithContext(ctx).Model(&model.RepositoryTask{}).
		Where("id = ? AND status IN ?", id, []string{model.TaskStatusPending, model.TaskStatusRunning}).
		Updates(fields)
	return res.RowsAffected == 1, res.Error
}

func (r *TaskRepository) GetByID(ctx context.Context, id uint64) (*model.RepositoryTask, error) {
	var task model.RepositoryTask
	if err := r.db.WithContext(ctx).First(&task, id).Error; err != nil {
		return nil, err
	}
	return &task, nil
}

func (r *TaskRepository) ListByRepository(ctx context.Context, repositoryID uint64, page, pageSize int) ([]*model.RepositoryTask, int64, error) {
	return r.ListByRepositoryType(ctx, repositoryID, "", page, pageSize)
}

// ListByRepositoryType 在 COUNT 和 LIMIT 前应用任务类型，避免只对当页做过滤。
func (r *TaskRepository) ListByRepositoryType(ctx context.Context, repositoryID uint64, taskType string, page, pageSize int) ([]*model.RepositoryTask, int64, error) {
	query := r.db.WithContext(ctx).Model(&model.RepositoryTask{}).Where("repository_id = ?", repositoryID)
	if taskType != "" {
		query = query.Where("type = ?", taskType)
	}
	var total int64
	if err := query.Count(&total).Error; err != nil {
		return nil, 0, err
	}
	var tasks []*model.RepositoryTask
	if err := query.Order("id DESC").
		Offset((page - 1) * pageSize).
		Limit(pageSize).
		Find(&tasks).Error; err != nil {
		return nil, 0, err
	}
	return tasks, total, nil
}

// PackageRepository 包索引的持久化访问。
type PackageRepository struct {
	db *gorm.DB
}

func NewPackageRepository() *PackageRepository {
	return &PackageRepository{db: db.GetDB()}
}

// Replace 用一次同步结果整体替换某仓库的包索引（事务内删除后分批写入）。
// stampPackageCreatedAt 统一写入库时间：同步、上传、导入、批量应用四条路径都会经过
// Replace / Create，集中在这里避免以后新增入口漏写（零值才填，不覆盖已有时间）。
func stampPackageCreatedAt(pkgs []*model.RepositoryPackage) {
	now := time.Now().UTC()
	for _, pkg := range pkgs {
		if pkg != nil && pkg.CreatedAt.IsZero() {
			pkg.CreatedAt = now
		}
	}
}

func (r *PackageRepository) Replace(ctx context.Context, repositoryID uint64, pkgs []*model.RepositoryPackage) error {
	stampPackageCreatedAt(pkgs)
	return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		// 只替换同步来源；管理端上传/导入的包保留。
		if err := tx.Where("repository_id = ? AND (origin = ? OR origin = '')", repositoryID, "sync").
			Delete(&model.RepositoryPackage{}).Error; err != nil {
			return err
		}
		if len(pkgs) == 0 {
			return nil
		}
		return tx.CreateInBatches(pkgs, 200).Error
	})
}

func (r *PackageRepository) Create(ctx context.Context, pkg *model.RepositoryPackage) error {
	stampPackageCreatedAt([]*model.RepositoryPackage{pkg})
	return r.db.WithContext(ctx).Create(pkg).Error
}

func (r *PackageRepository) Update(ctx context.Context, id uint64, fields map[string]any) error {
	return r.db.WithContext(ctx).Model(&model.RepositoryPackage{}).Where("id = ?", id).Updates(fields).Error
}

func (r *PackageRepository) List(ctx context.Context, repositoryID uint64, page, pageSize int,
	keyword string) ([]*model.RepositoryPackage, int64, error) {
	query := r.db.WithContext(ctx).Model(&model.RepositoryPackage{}).Where("repository_id = ?", repositoryID)
	if keyword != "" {
		like := "%" + keyword + "%"
		query = query.Where("name LIKE ? OR summary LIKE ?", like, like)
	}
	var total int64
	if err := query.Count(&total).Error; err != nil {
		return nil, 0, err
	}
	var pkgs []*model.RepositoryPackage
	if err := query.Order("name ASC, version ASC, release ASC").
		Offset((page - 1) * pageSize).
		Limit(pageSize).
		Find(&pkgs).Error; err != nil {
		return nil, 0, err
	}
	return pkgs, total, nil
}

// ListAll 返回仓库全部包索引（发布元数据用，不再分页）。
func (r *PackageRepository) ListAll(ctx context.Context, repositoryID uint64) ([]*model.RepositoryPackage, error) {
	var pkgs []*model.RepositoryPackage
	if err := r.db.WithContext(ctx).
		Where("repository_id = ?", repositoryID).
		Order("name ASC, version ASC, release ASC, arch ASC").
		Find(&pkgs).Error; err != nil {
		return nil, err
	}
	return pkgs, nil
}

// RevisionRepository 发布版本的持久化访问。
type RevisionRepository struct {
	db *gorm.DB
}

func NewRevisionRepository() *RevisionRepository {
	return &RevisionRepository{db: db.GetDB()}
}

func (r *RevisionRepository) Create(ctx context.Context, revision *model.RepositoryRevision) error {
	return r.db.WithContext(ctx).Create(revision).Error
}

func (r *RevisionRepository) GetByID(ctx context.Context, id uint64) (*model.RepositoryRevision, error) {
	var revision model.RepositoryRevision
	if err := r.db.WithContext(ctx).First(&revision, id).Error; err != nil {
		return nil, err
	}
	return &revision, nil
}

// Latest 返回仓库最近一次发布版本。
func (r *RevisionRepository) Latest(ctx context.Context, repositoryID uint64) (*model.RepositoryRevision, error) {
	var revision model.RepositoryRevision
	if err := r.db.WithContext(ctx).
		Where("repository_id = ?", repositoryID).
		Order("id DESC").
		First(&revision).Error; err != nil {
		return nil, err
	}
	return &revision, nil
}

// GetByKey 按版本 key 查询发布版本。
func (r *RevisionRepository) GetByKey(ctx context.Context, repositoryID uint64, key string) (*model.RepositoryRevision, error) {
	var revision model.RepositoryRevision
	if err := r.db.WithContext(ctx).
		Where("repository_id = ? AND revision_key = ?", repositoryID, key).
		First(&revision).Error; err != nil {
		return nil, err
	}
	return &revision, nil
}

// SigningKeyUsage 是某仓库 revision 使用过的签名密钥统计。
type SigningKeyUsage struct {
	KeyID     string `json:"key_id"`
	KeyName   string `json:"key_name"`
	Revisions int64  `json:"revisions"`
	LastUsed  string `json:"last_used"`
}

func (r *RevisionRepository) SigningKeys(ctx context.Context, repositoryID uint64) ([]*SigningKeyUsage, error) {
	var rows []*SigningKeyUsage
	err := r.db.WithContext(ctx).Model(&model.RepositoryRevision{}).
		Select("signing_key_id AS key_id, signing_key_name AS key_name, COUNT(*) AS revisions, MAX(created_at) AS last_used").
		Where("repository_id = ? AND signing_key_id <> ''", repositoryID).
		Group("signing_key_id, signing_key_name").
		Order("last_used DESC").Scan(&rows).Error
	return rows, err
}

func (r *RevisionRepository) ListByRepository(ctx context.Context, repositoryID uint64,
	page, pageSize int) ([]*model.RepositoryRevision, int64, error) {
	query := r.db.WithContext(ctx).Model(&model.RepositoryRevision{}).Where("repository_id = ?", repositoryID)
	var total int64
	if err := query.Count(&total).Error; err != nil {
		return nil, 0, err
	}
	var revisions []*model.RepositoryRevision
	if err := query.Order("id DESC").
		Offset((page - 1) * pageSize).
		Limit(pageSize).
		Find(&revisions).Error; err != nil {
		return nil, 0, err
	}
	return revisions, total, nil
}

// DistributionRepository 节点下发记录的持久化访问。
type DistributionRepository struct {
	db *gorm.DB
}

func NewDistributionRepository() *DistributionRepository {
	return &DistributionRepository{db: db.GetDB()}
}

// Upsert 为 (repository, revision, agent) 建立下发记录；已存在时重置为 pending。
func (r *DistributionRepository) Upsert(ctx context.Context, distribution *model.RepositoryDistribution) error {
	return r.db.WithContext(ctx).
		Where("repository_id = ? AND revision_id = ? AND agent_id = ?",
			distribution.RepositoryID, distribution.RevisionID, distribution.AgentID).
		Assign(map[string]any{
			"status":  model.DistributionPending,
			"message": "",
		}).
		FirstOrCreate(distribution).Error
}

func (r *DistributionRepository) GetByID(ctx context.Context, id uint64) (*model.RepositoryDistribution, error) {
	var distribution model.RepositoryDistribution
	if err := r.db.WithContext(ctx).First(&distribution, id).Error; err != nil {
		return nil, err
	}
	return &distribution, nil
}

// ExistsByRevision 判断某个 revision 是否仍被节点分发引用；被引用时 GC 必须跳过。
func (r *DistributionRepository) ExistsByRevision(ctx context.Context, revisionID uint64) (bool, error) {
	var count int64
	err := r.db.WithContext(ctx).Model(&model.RepositoryDistribution{}).
		Where("revision_id = ?", revisionID).Count(&count).Error
	return count > 0, err
}

func (r *DistributionRepository) ListByRepository(ctx context.Context, repositoryID uint64,
	page, pageSize int) ([]*model.RepositoryDistribution, int64, error) {
	query := r.db.WithContext(ctx).Model(&model.RepositoryDistribution{}).Where("repository_id = ?", repositoryID)
	var total int64
	if err := query.Count(&total).Error; err != nil {
		return nil, 0, err
	}
	var items []*model.RepositoryDistribution
	if err := query.Order("id DESC").
		Offset((page - 1) * pageSize).
		Limit(pageSize).
		Find(&items).Error; err != nil {
		return nil, 0, err
	}
	return items, total, nil
}

// ListByAgent 返回节点的下发记录（含已应用的，便于 agent 幂等对账）。
func (r *DistributionRepository) ListByAgent(ctx context.Context, agentID uint64) ([]*model.RepositoryDistribution, error) {
	var items []*model.RepositoryDistribution
	if err := r.db.WithContext(ctx).
		Where("agent_id = ?", agentID).
		Order("id DESC").
		Find(&items).Error; err != nil {
		return nil, err
	}
	return items, nil
}

// Ack 更新指定节点的下发状态；只允许 applied / failed。
func (r *DistributionRepository) Ack(ctx context.Context, id, agentID uint64, status, message string) error {
	return r.db.WithContext(ctx).Model(&model.RepositoryDistribution{}).
		Where("id = ? AND agent_id = ?", id, agentID).
		Updates(map[string]any{"status": status, "message": message}).Error
}
