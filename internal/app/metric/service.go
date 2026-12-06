// Package metric 实现节点指标上报、查询与清理。
package metric

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"gorm.io/gorm"

	projectsvc "github.com/yi-nology/manage-service/internal/app/project"
	"github.com/yi-nology/manage-service/internal/conf"
	apperrors "github.com/yi-nology/manage-service/internal/pkg/errors"
	"github.com/yi-nology/manage-service/internal/repo/db/dao"
	"github.com/yi-nology/manage-service/internal/repo/db/model"
)

const maxBatch = 5000

type Service struct {
	metrics  *dao.MetricRepository
	agents   *dao.AgentRepository
	projects *projectsvc.Service
	ch       *clickhouseStore
}

func NewService() *Service {
	svc := &Service{
		metrics:  dao.NewMetricRepository(),
		agents:   dao.NewAgentRepository(),
		projects: projectsvc.NewService(),
	}
	if conf.GlobalConfig != nil && conf.GlobalConfig.ClickHouse.URL != "" {
		if store, err := newClickHouseStore(conf.GlobalConfig.ClickHouse); err == nil {
			svc.ch = store
		}
	}
	return svc
}

type Sample struct {
	Metric string            `json:"metric"`
	Value  float64           `json:"value"`
	Tags   map[string]string `json:"tags"`
	TS     int64             `json:"ts"`
}

// Ingest 由 agent 上报；ts 缺省为服务端当前时间。
func (s *Service) Ingest(ctx context.Context, agentID uint64, samples []Sample) error {
	agent, err := s.agents.GetByID(ctx, agentID)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return apperrors.NotFound("agent not found")
		}
		return apperrors.Wrap(apperrors.CodeDBError, "database error", err)
	}
	if agent.Status != model.AgentStatusAllowed || !agent.AgentInstalled {
		return apperrors.Forbidden("agent is blocked or not installed")
	}
	if len(samples) == 0 {
		return apperrors.BadRequest("samples is required")
	}
	if len(samples) > maxBatch {
		return apperrors.BadRequest(fmt.Sprintf("at most %d samples per batch", maxBatch))
	}
	now := time.Now().UTC()
	rows := make([]*model.MetricSample, 0, len(samples))
	for _, sample := range samples {
		name := strings.TrimSpace(sample.Metric)
		if name == "" || len(name) > 64 {
			continue
		}
		ts := now
		if sample.TS > 0 {
			ts = time.Unix(sample.TS, 0).UTC()
			// 容忍少量时钟漂移，拒绝明显未来时间。
			if ts.After(now.Add(10 * time.Minute)) {
				ts = now
			}
		}
		rows = append(rows, &model.MetricSample{
			AgentID: agentID, Metric: name, Value: sample.Value, Tags: encodeTags(sample.Tags), TS: ts,
		})
	}
	if len(rows) == 0 {
		return apperrors.BadRequest("no valid samples")
	}
	if s.ch != nil {
		if err := s.ch.Insert(ctx, rows); err != nil {
			return apperrors.Wrap(apperrors.CodeDBError, "insert metrics failed", err)
		}
		return nil
	}
	if err := s.metrics.Insert(ctx, rows); err != nil {
		return apperrors.Wrap(apperrors.CodeDBError, "insert metrics failed", err)
	}
	return nil
}

type Query struct {
	ProjectID uint64
	AgentID   uint64
	Metric    string
	From      time.Time
	To        time.Time
	Limit     int
}

func (s *Service) Query(ctx context.Context, operator *model.User, q Query) ([]*model.MetricSample, error) {
	if _, err := s.projects.Get(ctx, operator, q.ProjectID); err != nil {
		return nil, err
	}
	if q.AgentID > 0 {
		agent, err := s.agents.GetByID(ctx, q.AgentID)
		if err != nil {
			return nil, apperrors.NotFound("agent not found")
		}
		if agent.ProjectID != q.ProjectID {
			return nil, apperrors.BadRequest("agent does not belong to the project")
		}
	}
	if s.ch != nil {
		agentIDs, err := s.projectAgentIDs(ctx, q.ProjectID, q.AgentID)
		if err != nil {
			return nil, err
		}
		rows, err := s.ch.Query(ctx, agentIDs, strings.TrimSpace(q.Metric), q.From, q.To, q.Limit)
		if err != nil {
			return nil, apperrors.Wrap(apperrors.CodeDBError, "query metrics failed", err)
		}
		return rows, nil
	}
	rows, err := s.metrics.Query(ctx, q.ProjectID, q.AgentID, strings.TrimSpace(q.Metric),
		q.From, q.To, q.Limit)
	if err != nil {
		return nil, apperrors.Wrap(apperrors.CodeDBError, "query metrics failed", err)
	}
	return rows, nil
}

func (s *Service) Names(ctx context.Context, operator *model.User, projectID uint64) ([]string, error) {
	if _, err := s.projects.Get(ctx, operator, projectID); err != nil {
		return nil, err
	}
	if s.ch != nil {
		agentIDs, err := s.projectAgentIDs(ctx, projectID, 0)
		if err != nil {
			return nil, err
		}
		names, err := s.ch.Names(ctx, agentIDs)
		if err != nil {
			return nil, apperrors.Wrap(apperrors.CodeDBError, "list metric names failed", err)
		}
		return names, nil
	}
	names, err := s.metrics.Names(ctx, projectID)
	if err != nil {
		return nil, apperrors.Wrap(apperrors.CodeDBError, "list metric names failed", err)
	}
	return names, nil
}

func (s *Service) Latest(ctx context.Context, operator *model.User, agentID uint64) ([]*model.MetricSample, error) {
	agent, err := s.agents.GetByID(ctx, agentID)
	if err != nil {
		return nil, apperrors.NotFound("agent not found")
	}
	if _, err := s.projects.Get(ctx, operator, agent.ProjectID); err != nil {
		return nil, err
	}
	if s.ch != nil {
		return s.ch.Latest(ctx, agentID)
	}
	return s.metrics.Latest(ctx, agentID)
}

// projectAgentIDs 返回项目内节点 ID；agentID>0 时校验归属。
func (s *Service) projectAgentIDs(ctx context.Context, projectID, agentID uint64) ([]uint64, error) {
	if agentID > 0 {
		return []uint64{agentID}, nil
	}
	agents, err := s.agents.ListByProject(ctx, projectID)
	if err != nil {
		return nil, apperrors.Wrap(apperrors.CodeDBError, "list project agents failed", err)
	}
	ids := make([]uint64, 0, len(agents))
	for _, agent := range agents {
		ids = append(ids, agent.ID)
	}
	return ids, nil
}

// PurgeBefore 清理历史采样点（运维定时任务可调用）。
func (s *Service) PurgeBefore(ctx context.Context, cutoff time.Time) (int64, error) {
	if s.ch != nil {
		if err := s.ch.PurgeBefore(ctx, cutoff); err != nil {
			return 0, err
		}
		return 0, nil
	}
	return s.metrics.DeleteBefore(ctx, cutoff)
}

func encodeTags(tags map[string]string) string {
	if len(tags) == 0 {
		return ""
	}
	parts := make([]string, 0, len(tags))
	for key, value := range tags {
		parts = append(parts, key+"="+value)
	}
	return strings.Join(parts, ",")
}
