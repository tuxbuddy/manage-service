package dao

import (
	"context"
	"time"

	"gorm.io/gorm"

	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// PluginDataRepository 旧 agent 插件数据。
type PluginDataRepository struct {
	db *gorm.DB
}

func NewPluginDataRepository() *PluginDataRepository {
	return &PluginDataRepository{db: db.GetDB()}
}

// Insert 批量写入插件指标；调用方负责分批。
func (r *PluginDataRepository) Insert(ctx context.Context, rows []*model.InstancePluginData) error {
	if len(rows) == 0 {
		return nil
	}
	return r.db.WithContext(ctx).CreateInBatches(rows, 500).Error
}

// List 查询节点插件数据，按时间倒序；latest 由服务层按 metric 去重。
func (r *PluginDataRepository) List(ctx context.Context, agentID uint64, plugin, group, keyword string,
	limit int,
) ([]*model.InstancePluginData, error) {
	query := r.db.WithContext(ctx).Where("agent_id = ?", agentID)
	if plugin != "" {
		query = query.Where("plugin = ?", plugin)
	}
	if group != "" {
		query = query.Where("group_name = ?", group)
	}
	if keyword != "" {
		like := "%" + keyword + "%"
		query = query.Where("metric_name LIKE ? OR str_value LIKE ?", like, like)
	}
	if limit <= 0 || limit > 5000 {
		limit = 1000
	}
	var rows []*model.InstancePluginData
	err := query.Order("ts DESC, id DESC").Limit(limit).Find(&rows).Error
	return rows, err
}

// Groups 返回节点上报过的插件/分组及最新时间。
type PluginGroup struct {
	Plugin    string `json:"plugin"`
	GroupName string `json:"group_name"`
	Count     int64  `json:"count"`
	// LastTS 用字符串接收，兼容 SQLite 返回 string、MySQL 返回 time.Time 的差异。
	LastTS string `json:"last_ts"`
}

func (r *PluginDataRepository) Groups(ctx context.Context, agentID uint64) ([]*PluginGroup, error) {
	var rows []*PluginGroup
	err := r.db.WithContext(ctx).Model(&model.InstancePluginData{}).
		Select("plugin, group_name, COUNT(*) AS count, MAX(ts) AS last_ts").
		Where("agent_id = ?", agentID).
		Group("plugin, group_name").
		Order("plugin ASC, group_name ASC").
		Scan(&rows).Error
	return rows, err
}

// DeleteBefore 分批清理过期插件数据（#98）：插件数据是追加型大表，单语句
// DELETE 会长时间持写锁阻塞全部写路径；id IN 子查询写法兼容 SQLite/MySQL。
func (r *PluginDataRepository) DeleteBefore(ctx context.Context, cutoff time.Time) (int64, error) {
	return deleteBatched(ctx, r.db, "instance_plugin_data", "id", "ts < ?", cutoff)
}
