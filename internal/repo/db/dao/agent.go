package dao

import (
	"context"
	"strings"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// AgentRepository 受管节点资产的持久化访问。
type AgentRepository struct {
	db *gorm.DB
}

func NewAgentRepository() *AgentRepository {
	return &AgentRepository{db: db.GetDB()}
}

func (r *AgentRepository) Create(ctx context.Context, agent *model.Agent) error {
	return r.db.WithContext(ctx).Create(agent).Error
}

func (r *AgentRepository) GetByID(ctx context.Context, id uint64) (*model.Agent, error) {
	var agent model.Agent
	if err := r.db.WithContext(ctx).First(&agent, id).Error; err != nil {
		return nil, err
	}
	return &agent, nil
}

// GetByIDs 一次取回一批节点（PK IN 查询）；缺失的 id 不在返回值里。
// 运维/命令批量下发此前逐个 GetByID，500 节点 = 500 次 PK 查询。
func (r *AgentRepository) GetByIDs(ctx context.Context, ids []uint64) (map[uint64]*model.Agent, error) {
	out := make(map[uint64]*model.Agent, len(ids))
	if len(ids) == 0 {
		return out, nil
	}
	var agents []*model.Agent
	if err := r.db.WithContext(ctx).Where("id IN ?", ids).Find(&agents).Error; err != nil {
		return nil, err
	}
	for _, agent := range agents {
		out[agent.ID] = agent
	}
	return out, nil
}

func (r *AgentRepository) GetByUUID(ctx context.Context, agentUUID string) (*model.Agent, error) {
	var agent model.Agent
	if err := r.db.WithContext(ctx).Where("agent_uuid = ?", agentUUID).First(&agent).Error; err != nil {
		return nil, err
	}
	return &agent, nil
}

func (r *AgentRepository) GetByIP(ctx context.Context, ip string) (*model.Agent, error) {
	var agent model.Agent
	if err := r.db.WithContext(ctx).Where("ip = ?", ip).First(&agent).Error; err != nil {
		return nil, err
	}
	return &agent, nil
}

func (r *AgentRepository) GetByMAC(ctx context.Context, mac string) (*model.Agent, error) {
	var agent model.Agent
	if err := r.db.WithContext(ctx).Where("mac = ?", mac).First(&agent).Error; err != nil {
		return nil, err
	}
	return &agent, nil
}

// UpdateRegistration 刷新注册信息与最后心跳时间。
func (r *AgentRepository) UpdateRegistration(ctx context.Context, id uint64, fields map[string]any) error {
	return r.db.WithContext(ctx).Model(&model.Agent{}).Where("id = ?", id).Updates(fields).Error
}

// HeartbeatWrite distinguishes a skipped statement from a changed row.
// Stored is populated only by a database supporting UPDATE ... RETURNING.
type HeartbeatWrite struct {
	Applied bool
	Stored  *model.Agent
}

// ReturnsHeartbeat reports whether the write can supply the response itself.
func (r *AgentRepository) ReturnsHeartbeat() bool {
	return r.db.Name() == "postgres"
}

// Touch 刷新最后心跳时间、agent 版本、终端能力开关与最近一次心跳的运行时
// 观测块快照。persistenceJSON / edgeJSON 为原样 JSON 文本：空串即清空该块
// （最新快照里没有它），非空即整体覆盖。terminalEnabled 三态：nil = 本次
// 心跳未上报（旧版本 agent），保留旧值不动；非 nil = 覆盖为上报值
// （issue #96，manage-agent#115 字段契约 terminal_enabled bool omitempty）。
// fileManagerEnabled 同为三态：nil = 本次心跳未上报（旧版本 agent），保留旧值不动；
// 非 nil = 覆盖为上报值（字段契约 file_manager_enabled bool omitempty）。
// 仅写入仍然允许接入的节点。调用方须区分写入成功和没有匹配行。
func (r *AgentRepository) Touch(ctx context.Context, id uint64, seenAt time.Time,
	agentVersion, persistenceJSON, edgeJSON string, terminalEnabled, fileManagerEnabled *bool,
) (HeartbeatWrite, error) {
	fields := map[string]any{
		"last_seen_at":           seenAt,
		"persistence_stats_json": persistenceJSON,
		"edge_status_json":       edgeJSON,
	}
	if agentVersion != "" {
		fields["agent_version"] = agentVersion
	}
	if terminalEnabled != nil {
		fields["terminal_enabled"] = *terminalEnabled
	}
	if fileManagerEnabled != nil {
		fields["file_manager_enabled"] = *fileManagerEnabled
	}
	// The observed time and all of its associated fields advance together.
	// A delayed writer from a previous request or replica must not undo it.
	var row model.Agent
	q := r.db.WithContext(ctx).Model(&row).
		Where("id = ? AND status = ? AND last_seen_at <= ?", id, model.AgentStatusAllowed, seenAt)
	if r.ReturnsHeartbeat() {
		// Same projection as GetForHeartbeat. Read back the actual stored
		// values (including server timestamps and BEFORE trigger changes).
		if err := q.Statement.Parse(&row); err != nil {
			return HeartbeatWrite{}, err
		}
		cols := make([]clause.Column, 0, len(q.Statement.Schema.DBNames))
		for _, name := range q.Statement.Schema.DBNames {
			if name != "description" {
				cols = append(cols, clause.Column{Name: name})
			}
		}
		q = q.Clauses(clause.Returning{Columns: cols})
	}
	res := q.Updates(fields)
	if res.Error != nil || res.RowsAffected != 1 {
		return HeartbeatWrite{}, res.Error
	}
	result := HeartbeatWrite{Applied: true}
	if r.ReturnsHeartbeat() {
		result.Stored = &row
	}
	return result, nil
}

// SameHeartbeatTick allows MySQL's zero changed-row result when the database
// already contains the same millisecond timestamp and the caller also verifies
// every requested value. A skipped write elsewhere is not proof of storage.
func (r *AgentRepository) SameHeartbeatTick(stored, received time.Time) bool {
	return r.db.Name() == "mysql" && stored.Equal(received.Truncate(time.Millisecond))
}

func (r *AgentRepository) UpdateStatus(ctx context.Context, id uint64, status string) error {
	return r.db.WithContext(ctx).Model(&model.Agent{}).Where("id = ?", id).Update("status", status).Error
}

// UpdateFields 更新可变字段（归属、负责人、资产信息等）。
func (r *AgentRepository) UpdateFields(ctx context.Context, id uint64, fields map[string]any) error {
	if len(fields) == 0 {
		return nil
	}
	return r.db.WithContext(ctx).Model(&model.Agent{}).Where("id = ?", id).Updates(fields).Error
}

// Delete 删除节点资产记录。
//
// 只删 agents 行会留下节点侧的孤儿数据：IP 映射、软件包/补丁/插件清单、节点证书
// 仍指向已不存在的节点；主键复用时新节点还会凭空继承这些记录。
// 操作历史类数据（命令执行记录、运维任务目标、指标采样）属于留痕，保留不删。
func (r *AgentRepository) Delete(ctx context.Context, id uint64) error {
	return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		for _, row := range []any{
			&model.InstanceIPMapping{},
			&model.InstancePackage{},
			&model.InstancePatch{},
			&model.InstancePlugin{},
			&model.InstanceSystemArg{},
			&model.InstanceUser{},
			&model.InstanceNIC{},
			&model.InstanceDisk{},
			&model.InstancePCIDevice{},
			&model.InstancePluginData{},
			&model.EdgePlanRun{},
			&model.VulnerabilityFinding{},
			&model.AgentCertificate{},
		} {
			if err := tx.Where("agent_id = ?", id).Delete(row).Error; err != nil {
				return err
			}
		}
		return tx.Delete(&model.Agent{}, id).Error
	})
}

// AgentAuthState 是 agent token 鉴权所需的最小列（避免 SELECT * 读取大 JSON 列）。
type AgentAuthState struct {
	ID                 uint64
	ProjectID          uint64
	AgentInstalled     bool
	Status             string
	AuthTokenHash      string
	AuthTokenExpiresAt *time.Time
}

// AuthStateByID 查询鉴权所需最小列。
func (r *AgentRepository) AuthStateByID(ctx context.Context, id uint64) (*AgentAuthState, error) {
	var row AgentAuthState
	if err := r.db.WithContext(ctx).Model(&model.Agent{}).
		Select("id", "project_id", "agent_installed", "status", "auth_token_hash", "auth_token_expires_at").
		Where("id = ?", id).Take(&row).Error; err != nil {
		return nil, err
	}
	return &row, nil
}

// AgentAccessState 是节点接入校验（blocked/installed/项目归属）所需最小列。
type AgentAccessState struct {
	ProjectID      uint64 `gorm:"column:project_id"`
	Status         string `gorm:"column:status"`
	AgentInstalled bool   `gorm:"column:agent_installed"`
}

// IsSQLiteReadBusy identifies contention on this repository's database.
// Only the caller can determine whether the request has already written anything.
func (r *AgentRepository) IsSQLiteReadBusy(err error) bool {
	return r.db.Name() == "sqlite" && db.IsSQLiteBusy(err)
}

// AccessStateByID 查询节点准入/安装状态（窄列）。
func (r *AgentRepository) AccessStateByID(ctx context.Context, id uint64) (*AgentAccessState, error) {
	var row AgentAccessState
	if err := r.db.WithContext(ctx).Model(&model.Agent{}).
		Select("project_id", "status", "agent_installed").Where("id = ?", id).Take(&row).Error; err != nil {
		return nil, err
	}
	return &row, nil
}

// GetForHeartbeat 读取已提交的观测块，与本次心跳比较后决定能否省略写入。
// 显式对比数据库状态，避免换副本、缓存重启或事务回滚让内存快照失真。
func (r *AgentRepository) GetForHeartbeat(ctx context.Context, id uint64) (*model.Agent, error) {
	var agent model.Agent
	if err := r.db.WithContext(ctx).
		Omit("description").
		Where("id = ?", id).Take(&agent).Error; err != nil {
		return nil, err
	}
	return &agent, nil
}

// AgentIDsByProject 只取项目下节点 ID（指标/遥测查询构造 IN 列表用，避免加载整行）。
func (r *AgentRepository) AgentIDsByProject(ctx context.Context, projectID uint64) ([]uint64, error) {
	var ids []uint64
	if err := r.db.WithContext(ctx).Model(&model.Agent{}).
		Where("project_id = ?", projectID).Order("id ASC").Pluck("id", &ids).Error; err != nil {
		return nil, err
	}
	return ids, nil
}

// ProjectIDByID 只取节点归属项目（指标 Latest 权限校验用）。
func (r *AgentRepository) ProjectIDByID(ctx context.Context, id uint64) (uint64, error) {
	var row struct {
		ProjectID uint64 `gorm:"column:project_id"`
	}
	if err := r.db.WithContext(ctx).Model(&model.Agent{}).
		Select("project_id").Where("id = ?", id).Take(&row).Error; err != nil {
		return 0, err
	}
	return row.ProjectID, nil
}

// AgentUUIDByID 只取节点 UUID（BPF 遥测 resource_id 回填用）。
func (r *AgentRepository) AgentUUIDByID(ctx context.Context, id uint64) (string, error) {
	var row struct {
		AgentUUID string `gorm:"column:agent_uuid"`
	}
	if err := r.db.WithContext(ctx).Model(&model.Agent{}).
		Select("agent_uuid").Where("id = ?", id).Take(&row).Error; err != nil {
		return "", err
	}
	return row.AgentUUID, nil
}

// ListBriefByProject 返回项目下告警评估/入站匹配所需的窄字段节点列表
// （id/uuid/project/status/installed/hostname/ip），避免每条规则重复全行加载。
// DistinctProjectIDs 返回当前有节点归属的全部项目 ID（漏洞定时调度按项目
// 逐个扫描用；无节点项目无扫描对象，跳过）。
func (r *AgentRepository) DistinctProjectIDs(ctx context.Context) ([]uint64, error) {
	var ids []uint64
	err := r.db.WithContext(ctx).Model(&model.Agent{}).
		Distinct("project_id").Order("project_id ASC").Pluck("project_id", &ids).Error
	return ids, err
}

func (r *AgentRepository) ListBriefByProject(ctx context.Context, projectID uint64) ([]*model.Agent, error) {
	var agents []*model.Agent
	if err := r.db.WithContext(ctx).
		Select("id", "agent_uuid", "project_id", "status", "agent_installed", "hostname", "ip").
		Where("project_id = ?", projectID).Order("id ASC").Find(&agents).Error; err != nil {
		return nil, err
	}
	return agents, nil
}

// ListBriefByProjects 同 ListBriefByProject，跨项目集合一次装载（告警评估
// 引擎每轮按项目去重后单次读取、R 条规则共享，manage-service#94——此前每条
// 规则各全行加载一次项目节点）。
func (r *AgentRepository) ListBriefByProjects(ctx context.Context, projectIDs []uint64) ([]*model.Agent, error) {
	if len(projectIDs) == 0 {
		return nil, nil
	}
	var agents []*model.Agent
	if err := r.db.WithContext(ctx).
		Select("id", "agent_uuid", "project_id", "status", "agent_installed", "hostname", "ip").
		Where("project_id IN ?", projectIDs).Order("id ASC").Find(&agents).Error; err != nil {
		return nil, err
	}
	return agents, nil
}

// ListByProject 返回项目下全部节点（导出用）。
func (r *AgentRepository) ListByProject(ctx context.Context, projectID uint64) ([]*model.Agent, error) {
	var agents []*model.Agent
	if err := r.db.WithContext(ctx).Where("project_id = ?", projectID).Order("id ASC").Find(&agents).Error; err != nil {
		return nil, err
	}
	return agents, nil
}

// AgentOverviewCounts 是项目概览聚合结果（口径与 instance.Overview 一致）。
type AgentOverviewCounts struct {
	MachineCount      int64 `gorm:"column:machine_count"`
	PhysicalCount     int64 `gorm:"column:physical_count"`
	VirtualCount      int64 `gorm:"column:virtual_count"`
	AgentInstalled    int64 `gorm:"column:agent_installed_count"`
	PhysicalInstalled int64 `gorm:"column:physical_installed_count"`
	VirtualInstalled  int64 `gorm:"column:virtual_installed_count"`
	AgentMissing      int64 `gorm:"column:agent_missing_count"`
	BlockedCount      int64 `gorm:"column:blocked_count"`
	OnlineCount       int64 `gorm:"column:online_count"`
	OfflineCount      int64 `gorm:"column:offline_count"`
}

// overviewOnlineWindowExpr 返回「最近心跳在窗口内」的 SQL 条件与参数。
// SQLite 的时间列格式不统一，沿用 onlineCondition 的 epoch 秒比较；其余方言
// 直接比较时间列（驱动统一会话时区）。
func (r *AgentRepository) overviewOnlineWindowExpr(cutoff time.Time) (string, []any) {
	if r.db != nil && r.db.Dialector != nil && r.db.Dialector.Name() == "sqlite" {
		return "COALESCE(CAST(strftime('%s', last_seen_at) AS INTEGER), 0) >= ?", []any{cutoff.Unix()}
	}
	return "last_seen_at >= ?", []any{cutoff}
}

// OverviewCounts 用单条聚合 SQL 计算项目概览计数，替代「全量 SELECT * agents
// 后在 Go 侧循环」。口径与旧实现一致：
//   - blocked 节点计入 offline_count，不计 online；
//   - 其余节点：已安装 agent 且 last_seen_at 在离线阈值内为 online，否则 offline；
//   - init_count 即未安装 agent 的资产数（agent_missing_count）。
func (r *AgentRepository) OverviewCounts(ctx context.Context, projectID uint64, offlineThreshold time.Duration) (*AgentOverviewCounts, error) {
	cutoff := time.Now().UTC().Add(-offlineThreshold)
	windowExpr, windowArgs := r.overviewOnlineWindowExpr(cutoff)
	aggregateSQL := `COUNT(*) AS machine_count,
		COALESCE(SUM(CASE WHEN server_sub_type = 'physical' THEN 1 ELSE 0 END), 0) AS physical_count,
		COALESCE(SUM(CASE WHEN server_sub_type = 'virtual' THEN 1 ELSE 0 END), 0) AS virtual_count,
		COALESCE(SUM(CASE WHEN agent_installed = ? THEN 1 ELSE 0 END), 0) AS agent_installed_count,
		COALESCE(SUM(CASE WHEN agent_installed = ? AND server_sub_type = 'physical' THEN 1 ELSE 0 END), 0) AS physical_installed_count,
		COALESCE(SUM(CASE WHEN agent_installed = ? AND server_sub_type = 'virtual' THEN 1 ELSE 0 END), 0) AS virtual_installed_count,
		COALESCE(SUM(CASE WHEN agent_installed = ? THEN 0 ELSE 1 END), 0) AS agent_missing_count,
		COALESCE(SUM(CASE WHEN status = ? THEN 1 ELSE 0 END), 0) AS blocked_count,
		COALESCE(SUM(CASE WHEN status = ? THEN 0 WHEN agent_installed = ? AND ` + windowExpr + ` THEN 1 ELSE 0 END), 0) AS online_count,
		COALESCE(SUM(CASE WHEN status = ? THEN 1 WHEN agent_installed = ? AND ` + windowExpr + ` THEN 0 ELSE 1 END), 0) AS offline_count`
	args := []any{
		true, true, true, true,
		model.AgentStatusBlocked,
		model.AgentStatusBlocked, true,
	}
	args = append(args, windowArgs...)
	args = append(args, model.AgentStatusBlocked, true)
	args = append(args, windowArgs...)
	var out AgentOverviewCounts
	if err := r.db.WithContext(ctx).Model(&model.Agent{}).
		Select(aggregateSQL, args...).
		Where("project_id = ?", projectID).
		Scan(&out).Error; err != nil {
		return nil, err
	}
	return &out, nil
}

// CountByProject 统计项目下节点数（含未分配时 projectID=0）。
func (r *AgentRepository) CountByProject(ctx context.Context, projectID uint64) (int64, error) {
	var total int64
	err := r.db.WithContext(ctx).Model(&model.Agent{}).Where("project_id = ?", projectID).Count(&total).Error
	return total, err
}

// CountByStatus 统计项目内各准入状态数量。
func (r *AgentRepository) CountByStatus(ctx context.Context, projectID uint64) (map[string]int64, error) {
	type row struct {
		Status string
		Total  int64
	}
	var rows []row
	query := r.db.WithContext(ctx).Model(&model.Agent{}).Select("status, COUNT(*) AS total").Group("status")
	if projectID > 0 {
		query = query.Where("project_id = ?", projectID)
	}
	if err := query.Scan(&rows).Error; err != nil {
		return nil, err
	}
	out := make(map[string]int64, len(rows))
	for _, item := range rows {
		out[item.Status] = item.Total
	}
	return out, nil
}

// CountByCluster 统计项目内各集群的节点数（cluster_id=0 表示未分组）。
// 集群视图此前对每个集群重新 ListByProject 全量拉取后在内存里数数，
// C 个集群 = C 次全表；一条 GROUP BY 即可。
func (r *AgentRepository) CountByCluster(ctx context.Context, projectID uint64) (map[uint64]int64, error) {
	type row struct {
		ClusterID uint64
		Total     int64
	}
	var rows []row
	if err := r.db.WithContext(ctx).Model(&model.Agent{}).
		Select("cluster_id, COUNT(*) AS total").
		Where("project_id = ?", projectID).
		Group("cluster_id").
		Scan(&rows).Error; err != nil {
		return nil, err
	}
	out := make(map[uint64]int64, len(rows))
	for _, item := range rows {
		out[item.ClusterID] = item.Total
	}
	return out, nil
}

// AgentFilter 是主机列表的查询条件。
//
// OnlineState 与准入状态 Status 是两个维度：Status 是「是否准入」（allowed/blocked），
// OnlineState 是「当前是否在线」（online/offline，按心跳新鲜度推导）。
// 原版控制台的「Agent 状态」下拉给的就是在线状态，原先前端把它塞进 keyword，
// 于是「设备在线」永远查不出数据。
type AgentFilter struct {
	// Status 是准入状态：allowed / blocked。
	Status string
	// Keyword 模糊匹配主机名 / IP / MAC / 固资编号 / SN。
	Keyword string
	// AssetID 是固资编号（独立条件，不与 Keyword 混用）。
	AssetID string
	// ServerSubType 是设备类型：physical / virtual / unknown。
	ServerSubType string
	// OnlineState 是在线状态：online / offline。
	OnlineState string
	// OnlineCutoff 是判定「在线」的心跳时间下界；OnlineState 非空时必填。
	OnlineCutoff time.Time
	// ClusterID 是归属环境；0 表示不限。
	ClusterID uint64
	// OSName / OSKernel 是发行版与内核版本的模糊匹配。
	OSName   string
	OSKernel string
}

// List 分页查询；status 精确过滤，keyword 模糊匹配主机名 / IP / MAC。
func (r *AgentRepository) List(ctx context.Context, page, pageSize int, status, keyword string) ([]*model.Agent, int64, error) {
	return r.ListScoped(ctx, page, pageSize, AgentFilter{Status: status, Keyword: keyword}, nil, true)
}

// onlineCondition 返回「在线」判定条件与参数。
//
// SQLite 的时间列存的是原始文本，写入方不同格式也不同（gorm 写 'T' 分隔带时区，
// 其它工具可能写空格分隔的 UTC 串），直接拿字符串比大小会把在线主机误判成离线。
// 统一折算成 epoch 秒再比，跨格式、跨时区都成立；无法解析的时间按 0（远古）处理，
// 即视为离线，与 Overview 的保守口径一致。
func (r *AgentRepository) onlineCondition(cutoff time.Time) (string, []any) {
	if r.db != nil && r.db.Dialector != nil && r.db.Dialector.Name() == "sqlite" {
		return "(agent_installed = ? AND status = ? AND " +
				"COALESCE(CAST(strftime('%s', last_seen_at) AS INTEGER), 0) >= ?)",
			[]any{true, model.AgentStatusAllowed, cutoff.Unix()}
	}
	// MySQL 等按 DATETIME 存储的库：驱动写入与绑定都会按会话时区归一，直接比较即可。
	return "(agent_installed = ? AND status = ? AND last_seen_at >= ?)",
		[]any{true, model.AgentStatusAllowed, cutoff}
}

// ListScoped 按项目范围分页查询。
// all=true 表示超级管理员视角；projectIDs 为空且 all=false 时返回空集。
func (r *AgentRepository) ListScoped(ctx context.Context, page, pageSize int, filter AgentFilter,
	projectIDs []uint64, all bool,
) ([]*model.Agent, int64, error) {
	if !all && len(projectIDs) == 0 {
		return []*model.Agent{}, 0, nil
	}
	query := r.db.WithContext(ctx).Model(&model.Agent{})
	if !all {
		query = query.Where("project_id IN ?", projectIDs)
	}
	if filter.ClusterID > 0 {
		query = query.Where("cluster_id = ?", filter.ClusterID)
	}
	if filter.Status != "" {
		query = query.Where("status = ?", filter.Status)
	}
	if filter.Keyword != "" {
		like := "%" + filter.Keyword + "%"
		query = query.Where("hostname LIKE ? OR ip LIKE ? OR mac LIKE ? OR asset_id LIKE ? OR sn LIKE ?",
			like, like, like, like, like)
	}
	if filter.AssetID != "" {
		query = query.Where("asset_id LIKE ?", "%"+filter.AssetID+"%")
	}
	if filter.ServerSubType != "" {
		query = query.Where("server_sub_type = ?", filter.ServerSubType)
	}
	// 在线状态不落库，按「已装 agent + 准入 allowed + 心跳在窗口内」推导，
	// 与 Service.onlineOf / Overview 的口径完全一致。
	switch filter.OnlineState {
	case model.AgentOnline:
		cond, args := r.onlineCondition(filter.OnlineCutoff)
		query = query.Where(cond, args...)
	case model.AgentOffline:
		cond, args := r.onlineCondition(filter.OnlineCutoff)
		query = query.Where("NOT "+cond, args...)
	}
	if filter.OSName = strings.TrimSpace(filter.OSName); filter.OSName != "" {
		query = query.Where("os_name LIKE ?", "%"+filter.OSName+"%")
	}
	if filter.OSKernel = strings.TrimSpace(filter.OSKernel); filter.OSKernel != "" {
		query = query.Where("os_kernel LIKE ?", "%"+filter.OSKernel+"%")
	}

	var total int64
	if err := query.Count(&total).Error; err != nil {
		return nil, 0, err
	}

	var agents []*model.Agent
	if err := query.Order("id DESC").
		Offset((page - 1) * pageSize).
		Limit(pageSize).
		Find(&agents).Error; err != nil {
		return nil, 0, err
	}
	return agents, total, nil
}

// RegisterTokenRepository 一次性注册令牌的持久化访问。
type RegisterTokenRepository struct {
	db *gorm.DB
}

func NewRegisterTokenRepository() *RegisterTokenRepository {
	return &RegisterTokenRepository{db: db.GetDB()}
}

func (r *RegisterTokenRepository) Create(ctx context.Context, token *model.AgentRegisterToken) error {
	return r.db.WithContext(ctx).Create(token).Error
}

func (r *RegisterTokenRepository) GetByHash(ctx context.Context, hash string) (*model.AgentRegisterToken, error) {
	var token model.AgentRegisterToken
	if err := r.db.WithContext(ctx).Where("token_hash = ?", hash).First(&token).Error; err != nil {
		return nil, err
	}
	return &token, nil
}

// Consume 原子占用令牌：只有未使用过的令牌能成功一次。
func (r *RegisterTokenRepository) Consume(ctx context.Context, id uint64, usedAt time.Time) (bool, error) {
	result := r.db.WithContext(ctx).Model(&model.AgentRegisterToken{}).
		Where("id = ? AND used_at IS NULL", id).
		Update("used_at", usedAt)
	if result.Error != nil {
		return false, result.Error
	}
	return result.RowsAffected == 1, nil
}

func (r *RegisterTokenRepository) BindAgent(ctx context.Context, id, agentID uint64) error {
	return r.db.WithContext(ctx).Model(&model.AgentRegisterToken{}).
		Where("id = ?", id).
		Update("used_by_agent_id", agentID).Error
}

func (r *RegisterTokenRepository) List(ctx context.Context, page, pageSize int) ([]*model.AgentRegisterToken, int64, error) {
	query := r.db.WithContext(ctx).Model(&model.AgentRegisterToken{})
	var total int64
	if err := query.Count(&total).Error; err != nil {
		return nil, 0, err
	}
	var tokens []*model.AgentRegisterToken
	if err := query.Order("id DESC").
		Offset((page - 1) * pageSize).
		Limit(pageSize).
		Find(&tokens).Error; err != nil {
		return nil, 0, err
	}
	return tokens, total, nil
}

// DistinctValues 返回节点某列去重值，支持项目范围。
func (r *AgentRepository) DistinctValues(ctx context.Context, column string, projectIDs []uint64,
	all bool,
) ([]string, error) {
	switch column {
	case "os_name", "os_kernel", "os_family", "os_version_id":
	default:
		return nil, nil
	}
	query := r.db.WithContext(ctx).Model(&model.Agent{}).Distinct(column)
	if !all {
		if len(projectIDs) == 0 {
			return []string{}, nil
		}
		query = query.Where("project_id IN ?", projectIDs)
	}
	var values []string
	err := query.Where(column+" <> ''").Order(column).Pluck(column, &values).Error
	return values, err
}

// ObserveByIDs 一条查询同时校验项目归属和目标集合。只加载观察所需的列，
// 不读令牌、网络地址、负责人或体积较大的心跳扩展块。
func (r *AgentRepository) ObserveByIDs(ctx context.Context, projectID uint64, ids []int64) ([]model.Agent, error) {
	var rows []model.Agent
	err := r.db.WithContext(ctx).
		Select("id", "project_id", "cluster_id", "agent_uuid", "arch", "agent_version",
			"agent_installed", "status", "last_seen_at").
		Where("project_id = ? AND id IN ?", projectID, ids).
		Order("id").Find(&rows).Error
	return rows, err
}

// OpsPullState is a single database snapshot for one poll. An empty
// answer is never cached, so a later poll rechecks both access and work.
type OpsPullState struct {
	Status         string
	AgentInstalled bool
	HasPending     bool
}

func (r *AgentRepository) OpsPullState(ctx context.Context, id uint64) (*OpsPullState, error) {
	// Limit this existence check to the (agent_id, status) index. For a
	// positive result LeaseTargets must still claim the individual rows.
	pending := r.db.WithContext(ctx).Model(&model.OpsTaskTarget{}).
		Select("1").Where("agent_id = ? AND status = ?", id, model.OpsTargetPending)
	var row OpsPullState
	if err := r.db.WithContext(ctx).Model(&model.Agent{}).
		Select("status, agent_installed, EXISTS (?) AS has_pending", pending).
		Where("id = ?", id).Take(&row).Error; err != nil {
		return nil, err
	}
	return &row, nil
}
