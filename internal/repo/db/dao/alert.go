package dao

import (
	"context"
	"time"

	"gorm.io/gorm"

	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// AlertRepository 内核异常告警（issue #10）：规则 CRUD 与告警实例的
// 去重 / 冷却 / 状态收敛查询。
type AlertRepository struct {
	db *gorm.DB
}

func NewAlertRepository() *AlertRepository {
	return &AlertRepository{db: db.GetDB()}
}

// ---- 规则 ----

func (r *AlertRepository) CreateRule(ctx context.Context, rule *model.AlertRule) error {
	return r.db.WithContext(ctx).Create(rule).Error
}

func (r *AlertRepository) GetRule(ctx context.Context, id uint64) (*model.AlertRule, error) {
	var rule model.AlertRule
	if err := r.db.WithContext(ctx).First(&rule, id).Error; err != nil {
		return nil, err
	}
	return &rule, nil
}

// ListRules 项目维度规则列表（含禁用规则；倒序）。
func (r *AlertRepository) ListRules(ctx context.Context, projectID uint64,
	limit, offset int,
) ([]*model.AlertRule, int64, error) {
	query := r.db.WithContext(ctx).Model(&model.AlertRule{}).Where("project_id = ?", projectID)
	var total int64
	if err := query.Count(&total).Error; err != nil {
		return nil, 0, err
	}
	var rules []*model.AlertRule
	err := query.Order("id DESC").Offset(offset).Limit(limit).Find(&rules).Error
	return rules, total, err
}

// ListEnabledRules 全量启用的规则（评估引擎逐轮拉取；行数有界——规则由
// 控制台人工管理，量级远小于遥测数据）。
func (r *AlertRepository) ListEnabledRules(ctx context.Context, limit int,
) ([]*model.AlertRule, error) {
	if limit <= 0 || limit > 1000 {
		limit = 500
	}
	var rules []*model.AlertRule
	err := r.db.WithContext(ctx).Where("enabled = ?", true).
		Order("id ASC").Limit(limit).Find(&rules).Error
	return rules, err
}

func (r *AlertRepository) UpdateRule(ctx context.Context, id uint64, fields map[string]any) error {
	return r.db.WithContext(ctx).Model(&model.AlertRule{}).Where("id = ?", id).Updates(fields).Error
}

func (r *AlertRepository) DeleteRule(ctx context.Context, id uint64) error {
	return r.db.WithContext(ctx).Delete(&model.AlertRule{}, id).Error
}

// ---- 告警实例 ----

func (r *AlertRepository) CreateInstance(ctx context.Context, row *model.AlertInstance) error {
	return r.db.WithContext(ctx).Create(row).Error
}

func (r *AlertRepository) GetInstance(ctx context.Context, id uint64) (*model.AlertInstance, error) {
	var row model.AlertInstance
	if err := r.db.WithContext(ctx).First(&row, id).Error; err != nil {
		return nil, err
	}
	return &row, nil
}

func (r *AlertRepository) UpdateInstance(ctx context.Context, id uint64, fields map[string]any) error {
	return r.db.WithContext(ctx).Model(&model.AlertInstance{}).Where("id = ?", id).Updates(fields).Error
}

// LatestOpenInstance 该规则 + 节点当前开口（firing/diagnosing）的告警：
// 存在即去重（同一异常不重复建告警行）。
func (r *AlertRepository) LatestOpenInstance(ctx context.Context, ruleID, agentID uint64,
) (*model.AlertInstance, error) {
	var row model.AlertInstance
	err := r.db.WithContext(ctx).
		Where("rule_id = ? AND agent_id = ? AND state IN ?",
			ruleID, agentID, []string{model.AlertStateFiring, model.AlertStateDiagnosing}).
		Order("id DESC").First(&row).Error
	if err != nil {
		return nil, err
	}
	return &row, nil
}

// LatestInstance 该规则 + 节点最近一条告警（任意状态）：冷却窗口判断用。
func (r *AlertRepository) LatestInstance(ctx context.Context, ruleID, agentID uint64,
) (*model.AlertInstance, error) {
	var row model.AlertInstance
	err := r.db.WithContext(ctx).
		Where("rule_id = ? AND agent_id = ?", ruleID, agentID).
		Order("id DESC").First(&row).Error
	if err != nil {
		return nil, err
	}
	return &row, nil
}

// LatestOpenInstanceByFingerprint 同指纹开口告警（firing/diagnosing，倒序取
// 最新）：外部告警幂等去重面（issue #38）——同指纹只更新不重建。
func (r *AlertRepository) LatestOpenInstanceByFingerprint(ctx context.Context,
	fingerprint string,
) (*model.AlertInstance, error) {
	var row model.AlertInstance
	err := r.db.WithContext(ctx).
		Where("fingerprint = ? AND state IN ?", fingerprint,
			[]string{model.AlertStateFiring, model.AlertStateDiagnosing}).
		Order("id DESC").First(&row).Error
	if err != nil {
		return nil, err
	}
	return &row, nil
}

// ListInstances 项目维度告警列表（状态 / 节点过滤可选，倒序）。
func (r *AlertRepository) ListInstances(ctx context.Context, projectID uint64,
	state string, agentID uint64, limit, offset int,
) ([]*model.AlertInstance, int64, error) {
	query := r.db.WithContext(ctx).Model(&model.AlertInstance{}).Where("project_id = ?", projectID)
	if state != "" {
		query = query.Where("state = ?", state)
	}
	if agentID > 0 {
		query = query.Where("agent_id = ?", agentID)
	}
	var total int64
	if err := query.Count(&total).Error; err != nil {
		return nil, 0, err
	}
	var rows []*model.AlertInstance
	err := query.Order("id DESC").Offset(offset).Limit(limit).Find(&rows).Error
	return rows, total, err
}

// ListInstancesByState 全项目域按状态拉取（诊断完成回写用，系统侧）。
func (r *AlertRepository) ListInstancesByState(ctx context.Context, state string, limit int,
) ([]*model.AlertInstance, error) {
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	var rows []*model.AlertInstance
	err := r.db.WithContext(ctx).Where("state = ?", state).
		Order("id ASC").Limit(limit).Find(&rows).Error
	return rows, err
}

// DeleteInstancesBefore 保留期清理：只清终态（resolved/failed）记录，
// 开口告警永不因保留期丢失。
func (r *AlertRepository) DeleteInstancesBefore(ctx context.Context, cutoff time.Time,
) (int64, error) {
	res := r.db.WithContext(ctx).
		Where("state IN ? AND created_at < ?",
			[]string{model.AlertStateResolved, model.AlertStateFailed}, cutoff).
		Delete(&model.AlertInstance{})
	return res.RowsAffected, res.Error
}

// ---- 通知渠道 ----

func (r *AlertRepository) CreateChannel(ctx context.Context, row *model.AlertChannel) error {
	return r.db.WithContext(ctx).Create(row).Error
}

func (r *AlertRepository) GetChannel(ctx context.Context, id uint64) (*model.AlertChannel, error) {
	var row model.AlertChannel
	if err := r.db.WithContext(ctx).First(&row, id).Error; err != nil {
		return nil, err
	}
	return &row, nil
}

func (r *AlertRepository) ListChannels(ctx context.Context) ([]*model.AlertChannel, error) {
	var rows []*model.AlertChannel
	err := r.db.WithContext(ctx).Order("id ASC").Find(&rows).Error
	return rows, err
}

func (r *AlertRepository) ListEnabledChannels(ctx context.Context) ([]*model.AlertChannel, error) {
	var rows []*model.AlertChannel
	err := r.db.WithContext(ctx).Where("enabled = ?", true).Order("id ASC").Find(&rows).Error
	return rows, err
}

func (r *AlertRepository) UpdateChannel(ctx context.Context, id uint64, fields map[string]any) error {
	return r.db.WithContext(ctx).Model(&model.AlertChannel{}).Where("id = ?", id).Updates(fields).Error
}

func (r *AlertRepository) DeleteChannel(ctx context.Context, id uint64) error {
	return r.db.WithContext(ctx).Delete(&model.AlertChannel{}, id).Error
}
