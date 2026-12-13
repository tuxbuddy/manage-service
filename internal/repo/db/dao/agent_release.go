package dao

import (
	"context"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// AgentReleaseEventRepository agent 自助升级事件的写入面。
type AgentReleaseEventRepository struct {
	db *gorm.DB
}

func NewAgentReleaseEventRepository() *AgentReleaseEventRepository {
	return &AgentReleaseEventRepository{db: db.GetDB()}
}

// InsertIgnoreDuplicates 批量写入；(agent_id, event_id) 冲突时跳过。
//
// agent 侧断网重放会把同一批事件再报一次，靠这个唯一索引做到幂等 ——
// 返回值是实际新插入的条数。
func (r *AgentReleaseEventRepository) InsertIgnoreDuplicates(ctx context.Context,
	events []*model.AgentSelfUpdateEvent) (int64, error) {
	if len(events) == 0 {
		return 0, nil
	}
	res := r.db.WithContext(ctx).
		Clauses(clause.OnConflict{DoNothing: true}).
		Create(events)
	return res.RowsAffected, res.Error
}
