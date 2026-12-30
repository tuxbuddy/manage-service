package dao

import (
	"context"
	"crypto/sha256"
	"fmt"
	"time"

	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
	"gorm.io/gorm/clause"
)

// Acknowledgement loss must not create a second result. Only server-side
// identity is used for scoping, never agent-supplied tenant/asset fields.
func (r *PluginDataRepository) InsertEdgePlan(ctx context.Context, row *model.EdgePlanRun, uuid string) error {
	row.ResourceHash = fmt.Sprintf("%x", sha256.Sum256([]byte(uuid)))
	key := fmt.Sprintf("%d/%d/%s/%x", row.ProjectID, row.AgentID, row.ResourceHash, sha256.Sum256(row.Payload))
	row.ReplayKey = fmt.Sprintf("%x", sha256.Sum256([]byte(key)))
	return r.db.WithContext(ctx).Clauses(clause.OnConflict{Columns: []clause.Column{{Name: "replay_key"}}, DoNothing: true}).Create(row).Error
}

// EdgePlans only returns metadata for the same tenant, enrolled resource, and
// original observation window. Never select the plan's raw command output.
func (r *PluginDataRepository) EdgePlans(ctx context.Context, projectID, agentID uint64, uuid string, from, to time.Time) ([]model.EdgePlanRun, error) {
	var out []model.EdgePlanRun
	err := r.db.WithContext(ctx).Select("plan", "kind", "ok", "truncated", "observed_at", "received_at").
		Where("project_id = ? AND agent_id = ? AND resource_hash = ? AND observed_at >= ? AND observed_at <= ?", projectID, agentID, fmt.Sprintf("%x", sha256.Sum256([]byte(uuid))), from, to).
		Order("observed_at DESC, id DESC").Limit(6).Find(&out).Error
	return out, err
}

func (r *PluginDataRepository) DeleteEdgePlansBefore(ctx context.Context, cutoff time.Time) (int64, error) {
	return deleteBatched(ctx, r.db, "edge_plan_runs", "id", "received_at < ?", cutoff)
}
