// Package agent 实现受管节点（agent）资产域：注册、心跳、查询与准入状态。
//
// 语义对齐 TMS asset-manager：
//   - 只有 allowed 的节点可以注册与心跳；
//   - blocked 节点在控制面恒为离线；
//   - 在线状态由 last_seen_at 与离线阈值推导，不落库。
package agent

import (
	"context"
	"errors"
	"net"
	"strconv"
	"strings"
	"time"

	"gorm.io/gorm"

	"github.com/yi-nology/manage-service/internal/conf"
	apperrors "github.com/yi-nology/manage-service/internal/pkg/errors"
	"github.com/yi-nology/manage-service/internal/repo/db/dao"
	"github.com/yi-nology/manage-service/internal/repo/db/model"
)

const (
	defaultOfflineThreshold = 180 * time.Second
	defaultPageSize         = 20
	maxPageSize             = 100
)

// Service 受管节点资产域服务。
type Service struct {
	repo             *dao.AgentRepository
	offlineThreshold time.Duration
}

// NewService 构造服务；离线阈值来自 conf.GlobalConfig（缺省 180 秒）。
func NewService() *Service {
	threshold := defaultOfflineThreshold
	if conf.GlobalConfig != nil && conf.GlobalConfig.Agent.OfflineThresholdSec > 0 {
		threshold = time.Duration(conf.GlobalConfig.Agent.OfflineThresholdSec) * time.Second
	}
	return &Service{repo: dao.NewAgentRepository(), offlineThreshold: threshold}
}

// RegisterInput 节点注册入参。
type RegisterInput struct {
	AgentUUID    string
	Hostname     string
	IP           string
	MAC          string
	OSName       string
	OSFamily     string
	OSVersionID  string
	Arch         string
	AgentVersion string
}

// View 返回给接口层的节点视图，Online 为服务端推导值。
type View struct {
	ID           uint64
	AgentUUID    string
	Hostname     string
	IP           string
	MAC          string
	OSName       string
	OSFamily     string
	OSVersionID  string
	Arch         string
	AgentVersion string
	Status       string
	Online       string
	RegisteredAt time.Time
	LastSeenAt   time.Time
}

// Register 注册或幂等更新节点。
func (s *Service) Register(ctx context.Context, in RegisterInput) (*View, error) {
	in.AgentUUID = strings.TrimSpace(in.AgentUUID)
	in.Hostname = strings.TrimSpace(in.Hostname)
	in.IP = strings.TrimSpace(in.IP)
	in.MAC = normalizeMAC(in.MAC)

	if in.AgentUUID == "" {
		return nil, apperrors.BadRequest("agent_uuid is required")
	}
	if in.MAC == "" {
		return nil, apperrors.BadRequest("mac is required")
	}
	if in.IP != "" && net.ParseIP(in.IP) == nil {
		return nil, apperrors.BadRequest("ip is not a valid address")
	}

	existing, err := s.repo.GetByUUID(ctx, in.AgentUUID)
	if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, wrapDBError(err)
	}
	now := time.Now().UTC()
	if existing != nil {
		if existing.Status != model.AgentStatusAllowed {
			return nil, apperrors.Forbidden("agent is blocked")
		}
		fields := map[string]any{
			"hostname":      in.Hostname,
			"ip":            in.IP,
			"mac":           in.MAC,
			"os_name":       in.OSName,
			"os_family":     in.OSFamily,
			"os_version_id": in.OSVersionID,
			"arch":          in.Arch,
			"agent_version": in.AgentVersion,
			"last_seen_at":  now,
		}
		if err := s.repo.UpdateRegistration(ctx, existing.ID, fields); err != nil {
			return nil, wrapDBError(err)
		}
		return s.Get(ctx, existing.ID)
	}

	// 同一 MAC 已注册到其他 uuid：拒绝，避免一台机器出现两条资产。
	byMAC, err := s.repo.GetByMAC(ctx, in.MAC)
	if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, wrapDBError(err)
	}
	if byMAC != nil && byMAC.AgentUUID != in.AgentUUID {
		return nil, apperrors.Conflict("mac is already registered to another agent")
	}

	agent := &model.Agent{
		AgentUUID:    in.AgentUUID,
		Hostname:     in.Hostname,
		IP:           in.IP,
		MAC:          in.MAC,
		OSName:       in.OSName,
		OSFamily:     in.OSFamily,
		OSVersionID:  in.OSVersionID,
		Arch:         in.Arch,
		AgentVersion: in.AgentVersion,
		Status:       model.AgentStatusAllowed,
		RegisteredAt: now,
		LastSeenAt:   now,
	}
	if err := s.repo.Create(ctx, agent); err != nil {
		return nil, wrapDBError(err)
	}
	return s.toView(agent), nil
}

// Heartbeat 刷新节点心跳。
func (s *Service) Heartbeat(ctx context.Context, agentID uint64, agentVersion string) (*View, error) {
	current, err := s.repo.GetByID(ctx, agentID)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, apperrors.NotFound("agent not found")
		}
		return nil, wrapDBError(err)
	}
	if current.Status != model.AgentStatusAllowed {
		return nil, apperrors.Forbidden("agent is blocked")
	}
	if err := s.repo.Touch(ctx, agentID, time.Now().UTC(), strings.TrimSpace(agentVersion)); err != nil {
		return nil, wrapDBError(err)
	}
	return s.Get(ctx, agentID)
}

// Get 查询单个节点。
func (s *Service) Get(ctx context.Context, agentID uint64) (*View, error) {
	agent, err := s.repo.GetByID(ctx, agentID)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, apperrors.NotFound("agent not found")
		}
		return nil, wrapDBError(err)
	}
	return s.toView(agent), nil
}

// List 分页查询节点；返回归一化后的 page / pageSize 便于接口层回显。
func (s *Service) List(ctx context.Context, page, pageSize int, status, keyword string) ([]*View, int64, int, int, error) {
	page, pageSize = normalizePaging(page, pageSize)
	status = strings.TrimSpace(status)
	if status != "" && status != model.AgentStatusAllowed && status != model.AgentStatusBlocked {
		return nil, 0, page, pageSize, apperrors.BadRequest("status must be allowed or blocked")
	}
	agents, total, err := s.repo.List(ctx, page, pageSize, status, strings.TrimSpace(keyword))
	if err != nil {
		return nil, 0, page, pageSize, wrapDBError(err)
	}
	views := make([]*View, 0, len(agents))
	for _, agent := range agents {
		views = append(views, s.toView(agent))
	}
	return views, total, page, pageSize, nil
}

// UpdateStatus 修改节点准入状态。
func (s *Service) UpdateStatus(ctx context.Context, agentID uint64, status string) (*View, error) {
	status = strings.TrimSpace(status)
	if status != model.AgentStatusAllowed && status != model.AgentStatusBlocked {
		return nil, apperrors.BadRequest("status must be allowed or blocked")
	}
	if _, err := s.repo.GetByID(ctx, agentID); err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, apperrors.NotFound("agent not found")
		}
		return nil, wrapDBError(err)
	}
	if err := s.repo.UpdateStatus(ctx, agentID, status); err != nil {
		return nil, wrapDBError(err)
	}
	return s.Get(ctx, agentID)
}

// ParseID 解析路径中的节点 ID。
func ParseID(raw string) (uint64, error) {
	id, err := strconv.ParseUint(strings.TrimSpace(raw), 10, 64)
	if err != nil || id == 0 {
		return 0, apperrors.BadRequest("agent_id must be a positive integer")
	}
	return id, nil
}

func (s *Service) toView(agent *model.Agent) *View {
	return &View{
		ID:           agent.ID,
		AgentUUID:    agent.AgentUUID,
		Hostname:     agent.Hostname,
		IP:           agent.IP,
		MAC:          agent.MAC,
		OSName:       agent.OSName,
		OSFamily:     agent.OSFamily,
		OSVersionID:  agent.OSVersionID,
		Arch:         agent.Arch,
		AgentVersion: agent.AgentVersion,
		Status:       agent.Status,
		Online:       s.onlineOf(agent),
		RegisteredAt: agent.RegisteredAt,
		LastSeenAt:   agent.LastSeenAt,
	}
}

// onlineOf 推导在线状态：非 allowed 恒离线；超过离线阈值未心跳判离线。
func (s *Service) onlineOf(agent *model.Agent) string {
	if agent.Status != model.AgentStatusAllowed {
		return model.AgentOffline
	}
	if time.Since(agent.LastSeenAt) > s.offlineThreshold {
		return model.AgentOffline
	}
	return model.AgentOnline
}

func normalizeMAC(mac string) string {
	return strings.ToLower(strings.TrimSpace(mac))
}

func normalizePaging(page, pageSize int) (int, int) {
	if page <= 0 {
		page = 1
	}
	if pageSize <= 0 {
		pageSize = defaultPageSize
	}
	if pageSize > maxPageSize {
		pageSize = maxPageSize
	}
	return page, pageSize
}

func wrapDBError(err error) error {
	return apperrors.Wrap(apperrors.CodeDBError, "database error", err)
}
