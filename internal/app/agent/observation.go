package agent

import (
	"context"
	"math"
	"time"

	authsvc "github.com/tuxbuddy/manage-service/internal/app/auth"
	apperrors "github.com/tuxbuddy/manage-service/internal/pkg/errors"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// MaxObservationAgents 限制一次预检的查询规模。每批独立取样。
const MaxObservationAgents = 100

// Observation 是给发布系统的最小主机观察值。时间为 Unix 秒，0 表示未采集。
type Observation struct {
	ID             int64  `json:"id"`
	ProjectID      int64  `json:"project_id"`
	ClusterID      int64  `json:"cluster_id"`
	AgentUUID      string `json:"agent_uuid"`
	Arch           string `json:"arch"`
	AgentVersion   string `json:"agent_version"`
	Status         string `json:"status"`
	AgentInstalled bool   `json:"agent_installed"`
	Online         bool   `json:"online"`
	LastSeenAt     int64  `json:"last_seen_at"`
}

// ObservationSnapshot 缺失与不属于本项目的目标均不返回。消费者按请求 ID 核对完整性。
type ObservationSnapshot struct {
	SchemaVersion int32         `json:"schema_version"`
	ProjectID     int64         `json:"project_id"`
	ObservedAt    int64         `json:"observed_at"`
	Items         []Observation `json:"items"`
}

// ObserveAgents 只接受服务身份。即使是旧通用 scope，指定项目后也不允许跨项目观察。
func (s *Service) ObserveAgents(ctx context.Context, projectID int64, ids []int64) (*ObservationSnapshot, error) {
	sa, ok := authsvc.ServiceAccountFrom(ctx)
	if !ok || !authsvc.AllowsServiceRequest(sa, "read", true) {
		return nil, apperrors.Forbidden("service account required")
	}
	if projectID <= 0 || len(ids) == 0 || len(ids) > MaxObservationAgents {
		return nil, apperrors.BadRequest("project_id and 1..100 agent_ids are required")
	}
	if sa.ProjectID != 0 && sa.ProjectID != uint64(projectID) {
		return nil, apperrors.Forbidden("project is outside the service account scope")
	}
	seen := make(map[int64]bool, len(ids))
	for _, id := range ids {
		if id <= 0 || seen[id] {
			return nil, apperrors.BadRequest("agent_ids must be unique positive integers")
		}
		seen[id] = true
	}
	rows, err := s.repo.ObserveByIDs(ctx, uint64(projectID), ids)
	if err != nil {
		return nil, wrapDBError(err)
	}
	now := time.Now()
	snap := &ObservationSnapshot{
		SchemaVersion: 1, ProjectID: projectID, ObservedAt: now.Unix(),
		Items: make([]Observation, 0, len(rows)),
	}
	for i := range rows {
		a := &rows[i]
		if a.ClusterID > math.MaxInt64 {
			return nil, apperrors.InternalError("invalid agent cluster ID")
		}
		var heartbeat int64
		if !a.LastSeenAt.IsZero() {
			heartbeat = a.LastSeenAt.Unix()
		}
		snap.Items = append(snap.Items, Observation{
			ID: int64(a.ID), ProjectID: int64(a.ProjectID), ClusterID: int64(a.ClusterID),
			AgentUUID: a.AgentUUID, Arch: a.Arch, AgentVersion: a.AgentVersion,
			Status: a.Status, AgentInstalled: a.AgentInstalled,
			Online: s.onlineAt(a, now) == model.AgentOnline, LastSeenAt: heartbeat,
		})
	}
	return snap, nil
}
