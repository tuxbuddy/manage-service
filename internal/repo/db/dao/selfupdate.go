package dao

import (
	"context"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// SelfUpdateRepository 自助升级事件（manage-agent#38 M4）。
type SelfUpdateRepository struct {
	db *gorm.DB
}

func NewSelfUpdateRepository() *SelfUpdateRepository {
	return &SelfUpdateRepository{db: db.GetDB()}
}

// InsertAll 批量幂等入账：同 (event_id, agent_id) 重复上报被唯一索引挡下，
// 返回实际新插入条数（重试补报不产生重复行）。
func (r *SelfUpdateRepository) InsertAll(ctx context.Context,
	events []*model.AgentSelfUpdateEvent,
) (int64, error) {
	if len(events) == 0 {
		return 0, nil
	}
	res := r.db.WithContext(ctx).
		Clauses(clause.OnConflict{DoNothing: true}).
		Create(events)
	if res.Error != nil {
		return 0, res.Error
	}
	return res.RowsAffected, nil
}

// ListByAgent 单节点事件流（倒序，分页）。
func (r *SelfUpdateRepository) ListByAgent(ctx context.Context, agentID uint64,
	limit, offset int,
) ([]*model.AgentSelfUpdateEvent, int64, error) {
	query := r.db.WithContext(ctx).Model(&model.AgentSelfUpdateEvent{}).
		Where("agent_id = ?", agentID)
	var total int64
	if err := query.Count(&total).Error; err != nil {
		return nil, 0, err
	}
	var rows []*model.AgentSelfUpdateEvent
	err := query.Order("id DESC").Offset(offset).Limit(limit).Find(&rows).Error
	return rows, total, err
}

// CountByAgentAndEvent 单节点按事件名计数（状态页签聚合用）。
func (r *SelfUpdateRepository) CountByAgentAndEvent(ctx context.Context,
	agentID uint64,
) (map[string]int64, error) {
	var rows []struct {
		Event string
		N     int64
	}
	err := r.db.WithContext(ctx).Model(&model.AgentSelfUpdateEvent{}).
		Select("event, COUNT(*) AS n").
		Where("agent_id = ?", agentID).
		Group("event").Scan(&rows).Error
	if err != nil {
		return nil, err
	}
	out := map[string]int64{}
	for _, row := range rows {
		out[row.Event] = row.N
	}
	return out, nil
}

// FleetStats 全 fleet 事件聚合：按事件名计数 + 上报过的节点数 + 最近事件。
func (r *SelfUpdateRepository) FleetStats(ctx context.Context, recentLimit int,
) (byEvent map[string]int64, agents int64, recent []*model.AgentSelfUpdateEvent, err error,
) {
	var rows []struct {
		Event string
		N     int64
	}
	err = r.db.WithContext(ctx).Model(&model.AgentSelfUpdateEvent{}).
		Select("event, COUNT(*) AS n").
		Group("event").Scan(&rows).Error
	if err != nil {
		return nil, 0, nil, err
	}
	byEvent = map[string]int64{}
	for _, row := range rows {
		byEvent[row.Event] = row.N
	}
	if err = r.db.WithContext(ctx).Model(&model.AgentSelfUpdateEvent{}).
		Distinct("agent_id").Count(&agents).Error; err != nil {
		return nil, 0, nil, err
	}
	if recentLimit > 0 {
		if err = r.db.WithContext(ctx).
			Order("id DESC").Limit(recentLimit).Find(&recent).Error; err != nil {
			return nil, 0, nil, err
		}
	}
	return byEvent, agents, recent, nil
}
