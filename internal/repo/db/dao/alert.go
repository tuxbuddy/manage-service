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
	store := r.db.WithContext(ctx)
	enabled := rule.Enabled
	insert := func(tx *gorm.DB, row *model.AlertRule) error {
		if err := tx.Create(row).Error; err != nil || enabled {
			return err
		}
		// GORM substitutes default:true for a zero bool on insert. Never
		// expose that intermediate state to the evaluation worker.
		return tx.Model(row).UpdateColumn("enabled", false).Error
	}
	_, ownedByCaller := store.Statement.ConnPool.(gorm.TxCommitter)
	if store.Dialector.Name() != "sqlite" || ownedByCaller {
		if enabled {
			return store.Create(rule).Error
		}
		return store.Transaction(func(tx *gorm.DB) error { return insert(tx, rule) })
	}

	// An evaluation or an audit flush may own the SQLite writer. Only
	// replay after a failed BEGIN or a confirmed rollback. Keep IDs and
	// defaulted values private until COMMIT has been acknowledged.
	var pending model.AlertRule
	err := retrySQLiteWrite(ctx, nil, func() (bool, error) {
		pending = *rule
		return attemptWriteTransaction(store, func(tx *gorm.DB) error {
			return insert(tx, &pending)
		})
	})
	if err == nil {
		*rule = pending
	}
	return err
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

// EvaluationBounds 固定轮次上界，避免新写入延长扫描或当轮新建告警被误恢复。
func (r *AlertRepository) EvaluationBounds(ctx context.Context) (uint64, uint64, int, error) {
	var ids struct {
		RuleID, InstanceID uint64
		Expected           int
	}
	err := r.db.WithContext(ctx).Raw(`SELECT
  (SELECT COALESCE(MAX(id),0) FROM alert_rules) AS rule_id,
  (SELECT COALESCE(MAX(id),0) FROM alert_instances) AS instance_id,
  (SELECT COUNT(*) FROM alert_rules WHERE enabled = ?) AS expected`, true).Scan(&ids).Error
	return ids.RuleID, ids.InstanceID, ids.Expected, err
}

func (r *AlertRepository) EnabledRulesAfter(ctx context.Context, after, through uint64, limit int) ([]*model.AlertRule, error) {
	var rules []*model.AlertRule
	err := r.db.WithContext(ctx).Where("enabled = ? AND id > ? AND id <= ?", true, after, through).
		Order("id ASC").Limit(limit).Find(&rules).Error
	return rules, err
}

// FirstEvaluation returns the oldest enabled receipt at takeover, with
// never-evaluated rules first. Reading the timestamp column directly also
// preserves SQLite's time type, unlike the MIN() aggregate.
func (r *AlertRepository) FirstEvaluation(ctx context.Context) (time.Time, bool, error) {
	var rows []model.AlertRule
	err := r.db.WithContext(ctx).Select("last_evaluated_at").Where("enabled = ?", true).
		Order("CASE WHEN last_evaluated_at IS NULL THEN 0 ELSE 1 END, last_evaluated_at ASC").
		Limit(1).Find(&rows).Error
	if err != nil || len(rows) == 0 {
		return time.Time{}, false, err
	}
	if rows[0].LastEvaluatedAt == nil {
		return time.Time{}, true, nil
	}
	return *rows[0].LastEvaluatedAt, true, nil
}

func (r *AlertRepository) RecordEvaluation(ctx context.Context, ids []uint64, version uint64, status string, at time.Time) error {
	return r.db.WithContext(ctx).Model(&model.AlertRule{}).Where("id IN ? AND enabled = ? AND condition_version = ?", ids, true, version).
		Where("last_evaluated_at IS NULL OR last_evaluated_at <= ?", at).
		UpdateColumns(map[string]any{"last_evaluation": status, "last_evaluated_at": at}).Error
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

// Transition guards against a late diagnosis/worker overwriting a concurrent manual close.
func (r *AlertRepository) Transition(ctx context.Context, row *model.AlertInstance, fields map[string]any) (bool, error) {
	return r.updateWithEvent(ctx, row, fields, func(tx *gorm.DB) *gorm.DB {
		q := tx.Model(&model.AlertInstance{}).
			Where("id = ? AND state = ? AND miss_rounds = ? AND last_sample_unix = ?", row.ID, row.State, row.MissRounds, row.LastSampleUnix)
		if fields["resolution_reason"] == "observed" {
			q = q.Where("EXISTS (SELECT 1 FROM alert_rules WHERE id = ? AND enabled = ? AND condition_version = ?)", row.RuleID, true, row.ConditionVersion)
		}
		return q.UpdateColumns(fields)
	})
}

// LatestTargetInstance 按规则、节点、精确资源值去重与冷却。空标签仅匹配节点行。
func (r *AlertRepository) LatestTargetInstance(ctx context.Context, rule *model.AlertRule, agent *model.Agent, label, value string, openOnly bool) (*model.AlertInstance, error) {
	q := r.db.WithContext(ctx).Where("rule_id = ? AND agent_id = ? AND target_label = ?", rule.ID, agent.ID, label).
		Where("project_id = ? AND resource_id = ? AND condition_version = ?", rule.ProjectID, agent.AgentUUID, rule.ConditionVersion).
		Where("source = ? AND kind = ? AND threshold = ?", rule.Source, rule.Kind, rule.Threshold)
	if r.db.Name() == "mysql" {
		q = q.Where("BINARY target_value = BINARY ?", value)
	} else {
		q = q.Where("target_value = ?", value)
	}
	if openOnly {
		q = q.Where("state IN ?", []string{model.AlertStateFiring, model.AlertStateDiagnosing})
	}
	var row model.AlertInstance
	if err := q.Order("id DESC").First(&row).Error; err != nil {
		return nil, err
	}
	return &row, nil
}

// LatestOpenInstanceByFingerprint 同指纹开口告警（firing/diagnosing，倒序取
// 最新）：外部告警幂等去重面（issue #38）——同指纹只更新不重建。
func (r *AlertRepository) LatestOpenInstanceByFingerprint(ctx context.Context,
	projectID uint64, fingerprint string,
) (*model.AlertInstance, error) {
	var row model.AlertInstance
	q := r.db.WithContext(ctx).Where("source = ? AND project_id = ? AND state IN ?", model.AlertSourceExternal, projectID,
		[]string{model.AlertStateFiring, model.AlertStateDiagnosing})
	if r.db.Name() == "mysql" {
		q = q.Where("BINARY fingerprint = BINARY ?", fingerprint)
	} else {
		q = q.Where("fingerprint = ?", fingerprint)
	}
	err := q.Order("id DESC").First(&row).Error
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

// InstancesAfter 用 ID 游标，状态变化不会让下一批跳行。
func (r *AlertRepository) InstancesAfter(ctx context.Context, state string, after, through uint64, limit int) ([]*model.AlertInstance, error) {
	var rows []*model.AlertInstance
	q := r.db.WithContext(ctx).Where("state = ? AND id > ? AND id <= ?", state, after, through)
	if state == model.AlertStateFiring {
		q = q.Where("source <> ?", model.AlertSourceExternal).Omit("EvidenceJSON", "DetailJSON")
	}
	err := q.Order("id ASC").Limit(limit).Find(&rows).Error
	return rows, err
}

// DeleteInstancesBefore 保留期清理：只清终态（resolved/closed/failed）记录，
// 开口告警永不因保留期丢失。
func (r *AlertRepository) DeleteInstancesBefore(ctx context.Context, cutoff time.Time,
) (int64, error) {
	res := r.db.WithContext(ctx).
		Where("incident_id = 0 OR incident_id IN (SELECT id FROM incidents WHERE status = ?)", "closed").
		Where("state IN ? AND created_at < ?",
			[]string{model.AlertStateResolved, model.AlertStateClosed, model.AlertStateFailed}, cutoff).
		Delete(&model.AlertInstance{})
	return res.RowsAffected, res.Error
}

// ---- 通知渠道 ----

func (r *AlertRepository) CreateChannel(ctx context.Context, row *model.AlertChannel) error {
	if row.Enabled {
		return r.db.WithContext(ctx).Create(row).Error
	}
	// GORM applies the historical default:true even to an explicitly false
	// value on INSERT. The channel must never be visible as enabled.
	return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Create(row).Error; err != nil {
			return err
		}
		row.Enabled = false
		return tx.Model(row).UpdateColumn("enabled", false).Error
	})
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

func (r *AlertRepository) UpdateChannel(ctx context.Context, id, oldProject uint64, fields map[string]any) error {
	result := r.db.WithContext(ctx).Model(&model.AlertChannel{}).Where("id = ? AND project_id = ?", id, oldProject).Updates(fields)
	if result.Error != nil || result.RowsAffected == 1 {
		return result.Error
	}
	// On MySQL an unchanged UPDATE can legitimately report zero.
	var count int64
	if err := r.db.WithContext(ctx).Model(&model.AlertChannel{}).Where("id = ? AND project_id = ?", id, oldProject).Count(&count).Error; err != nil {
		return err
	}
	if count == 0 {
		return ErrDutyConflict
	}
	return nil
}

func (r *AlertRepository) DeleteChannel(ctx context.Context, id uint64) error {
	return r.db.WithContext(ctx).Delete(&model.AlertChannel{}, id).Error
}

// CloseOpen only closes the task binding that the caller actually inspected.
func (r *AlertRepository) CloseOpen(ctx context.Context, row *model.AlertInstance, fields map[string]any) (bool, error) {
	return r.updateWithEvent(ctx, row, fields, func(tx *gorm.DB) *gorm.DB {
		return tx.Model(&model.AlertInstance{}).
			Where("id = ? AND state = ? AND COALESCE(diagnosis_task_id, 0) = ?", row.ID, row.State, row.DiagnosisTaskID).Updates(fields)
	})
}

// RuleCoverage is project-wide even when the rule table is paginated.
// Recent includes attempted evaluations (including errors and no data).
type RuleCoverage struct {
	Enabled     int64 `json:"enabled"`
	Recent      int64 `json:"recent"`
	Failed      int64 `json:"failed"`
	NoData      int64 `json:"no_data"`
	NoAgents    int64 `json:"no_agents"`
	Pending     int64 `json:"pending"`
	Overdue     int64 `json:"overdue"`
	IntervalSec int   `gorm:"-" json:"interval_sec"`
}

func (r *AlertRepository) Coverage(ctx context.Context, projectID uint64, cutoff time.Time) (*RuleCoverage, error) {
	var out RuleCoverage
	err := r.db.WithContext(ctx).Model(&model.AlertRule{}).Where("project_id = ? AND enabled = ?", projectID, true).
		Select(`COUNT(*) AS enabled,
 COUNT(CASE WHEN last_evaluated_at >= ? THEN 1 END) AS recent,
 COUNT(CASE WHEN last_evaluated_at >= ? AND last_evaluation = 'error' THEN 1 END) AS failed,
 COUNT(CASE WHEN last_evaluated_at >= ? AND last_evaluation = 'no_data' THEN 1 END) AS no_data,
 COUNT(CASE WHEN last_evaluated_at >= ? AND last_evaluation = 'no_agents' THEN 1 END) AS no_agents,
 COUNT(CASE WHEN last_evaluated_at IS NULL THEN 1 END) AS pending,
 COUNT(CASE WHEN last_evaluated_at < ? THEN 1 END) AS overdue`, cutoff, cutoff, cutoff, cutoff, cutoff).Scan(&out).Error
	return &out, err
}
