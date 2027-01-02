// Package agent 实现受管节点（agent）资产域：注册、心跳、查询与准入状态。
//
// 语义对齐 TMS asset-manager：
//   - 只有 allowed 的节点可以注册与心跳；
//   - blocked 节点在控制面恒为离线；
//   - 在线状态由 last_seen_at 与离线阈值推导，不落库。
package agent

import (
	"github.com/oekit/pkg/slicex"

	"context"
	"crypto/subtle"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net"
	"path"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"gorm.io/gorm"

	"github.com/oekit/authx/uidgen"
	authsvc "github.com/tuxbuddy/manage-service/internal/app/auth"
	commandsvc "github.com/tuxbuddy/manage-service/internal/app/command"
	opssvc "github.com/tuxbuddy/manage-service/internal/app/ops"
	projectsvc "github.com/tuxbuddy/manage-service/internal/app/project"
	"github.com/tuxbuddy/manage-service/internal/conf"
	"github.com/tuxbuddy/manage-service/internal/pkg/csvx"
	apperrors "github.com/tuxbuddy/manage-service/internal/pkg/errors"
	"github.com/tuxbuddy/manage-service/internal/pkg/ids"
	"github.com/tuxbuddy/manage-service/internal/pkg/ingestguard"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
	"github.com/tuxbuddy/manage-service/internal/repo/redis"
)

const (
	// DefaultOfflineThreshold 是节点在线判定的缺省窗口；conf 可覆盖。
	DefaultOfflineThreshold = 180 * time.Second
	defaultPageSize         = 20
	maxPageSize             = 100
)

// OfflineThreshold 返回节点在线判定窗口（AGENT_OFFLINE_THRESHOLD_SEC 可
// 覆盖，缺省 180s）。导出为包级函数供跨域复用同一口径（issue #96：终端
// 创建会话门禁按同一阈值判定节点离线）。
func OfflineThreshold() time.Duration {
	if conf.GlobalConfig != nil && conf.GlobalConfig.Agent.OfflineThresholdSec > 0 {
		return time.Duration(conf.GlobalConfig.Agent.OfflineThresholdSec) * time.Second
	}
	return DefaultOfflineThreshold
}

// Service 受管节点资产域服务。
type Service struct {
	repo             *dao.AgentRepository
	tokens           *dao.RegisterTokenRepository
	clusters         *dao.ClusterRepository
	certRepo         *dao.AgentCertificateRepository
	projectRepo      *dao.ProjectRepository
	projects         *projectsvc.Service
	certs            *CertIssuer
	certErr          error
	offlineThreshold time.Duration
	// tokenTTL per-agent 接入令牌有效期（issue #34）；0 = 不过期（缺省）。
	// NewService 时从 conf 固化，注册/轮换签发令牌时写入过期时间。
	tokenTTL time.Duration
	// tokenCacheTTL 令牌鉴权缓存 TTL（issue #95）；0 = 关闭（缺省，
	// 行为与现状逐字节一致）。NewService 时从 conf 固化。
	tokenCacheTTL time.Duration
	// certGen 证书吊销代际（issue #30）：任何「活跃证书变吊销」动作 +1，
	// CRLVerifier 据此失效 30 秒缓存——blocked/吊销后下一次 TLS 握手即用
	// 新 CRL 拒绝该证书，不等缓存自然过期。
	certGen atomic.Uint64
	// crlHTTP /api/v1/agent-ca/crl HTTP 面的响应缓存（issue #102，见 crl.go）。
	crlHTTP crlResponseCache
}

// bumpCertGeneration 证书吊销代际 +1（见 certGen 注释）。
func (s *Service) bumpCertGeneration() { s.certGen.Add(1) }

// tokenGeneration 当前令牌鉴权代际（tokenAuthCache 条目比对用，见 token_cache.go）。
func (s *Service) tokenGeneration() uint64 { return tokenAuthGeneration.Load() }

// certGeneration 返回当前证书吊销代际（CRLVerifier 缓存比对用）。
func (s *Service) certGeneration() uint64 { return s.certGen.Load() }

// NewService 构造服务；离线阈值与令牌 TTL 来自 conf.GlobalConfig（缺省
// 180 秒 / 不过期）。
func NewService() *Service {
	threshold := OfflineThreshold()
	var tokenTTL time.Duration
	if conf.GlobalConfig != nil && conf.GlobalConfig.Agent.TokenTTLHours > 0 {
		tokenTTL = time.Duration(conf.GlobalConfig.Agent.TokenTTLHours) * time.Hour
	}
	// 令牌鉴权缓存（issue #95）：AGENT_TOKEN_CACHE_TTL_SEC 缺省 0 = 关闭。
	var tokenCacheTTL time.Duration
	if conf.GlobalConfig != nil && conf.GlobalConfig.Agent.TokenCacheTTLSec > 0 {
		tokenCacheTTL = time.Duration(conf.GlobalConfig.Agent.TokenCacheTTLSec) * time.Second
	}
	svc := &Service{
		repo:             dao.NewAgentRepository(),
		tokens:           dao.NewRegisterTokenRepository(),
		clusters:         dao.NewClusterRepository(),
		certRepo:         dao.NewAgentCertificateRepository(),
		projectRepo:      dao.NewProjectRepository(),
		projects:         projectsvc.NewService(),
		offlineThreshold: threshold,
		tokenTTL:         tokenTTL,
		tokenCacheTTL:    tokenCacheTTL,
	}
	if conf.GlobalConfig != nil && conf.GlobalConfig.Agent.MTLSCAFile != "" {
		ttl := time.Duration(conf.GlobalConfig.Agent.MTLSCertTTLHours) * time.Hour
		svc.certs, svc.certErr = NewCertIssuer(conf.GlobalConfig.Agent.MTLSCAFile,
			conf.GlobalConfig.Agent.MTLSCAKeyFile, ttl)
	}
	return svc
}

// RegisterInput 节点注册入参。
type RegisterInput struct {
	AgentUUID   string
	Hostname    string
	IP          string
	MAC         string
	OSName      string
	OSFamily    string
	OSVersionID string
	// OSKernel / ServerSubType 由 agent 注册时上报：内核版本用于资产展示与排查，
	// ServerSubType 决定控制台「物理机 / 虚拟机」统计（physical / virtual / unknown）。
	OSKernel      string
	ServerSubType string
	Arch          string
	AgentVersion  string
}

// View 返回给接口层的节点视图，Online 为服务端推导值。
type View struct {
	Workflows        model.WorkflowCapabilities `json:"workflow_capabilities"`
	ID               uint64                     `json:"id"`
	AgentUUID        string                     `json:"agent_uuid"`
	ProjectID        uint64                     `json:"project_id"`
	ClusterID        uint64                     `json:"cluster_id"`
	AssetID          string                     `json:"asset_id"`
	SN               string                     `json:"sn"`
	Hostname         string                     `json:"hostname"`
	IP               string                     `json:"ip"`
	MAC              string                     `json:"mac"`
	OSName           string                     `json:"os_name"`
	OSFamily         string                     `json:"os_family"`
	OSVersionID      string                     `json:"os_version_id"`
	OSKernel         string                     `json:"os_kernel"`
	Arch             string                     `json:"arch"`
	ServerSubType    string                     `json:"server_sub_type"`
	AgentInstalled   bool                       `json:"agent_installed"`
	Maintainer       string                     `json:"maintainer"`
	MaintainerBak    string                     `json:"maintainer_bak"`
	CPUCount         int                        `json:"cpu_count"`
	MemoryKB         uint64                     `json:"memory_kb"`
	DiskKB           uint64                     `json:"disk_kb"`
	BusinessLevel1   string                     `json:"business_level1"`
	BusinessLevel2   string                     `json:"business_level2"`
	BusinessLevel3   string                     `json:"business_level3"`
	Department       string                     `json:"department"`
	OperationProduct string                     `json:"operation_product"`
	AgentVersion     string                     `json:"agent_version"`
	Status           string                     `json:"status"`
	Online           string                     `json:"online"`
	RegisteredAt     time.Time                  `json:"registered_at"`
	// LastSeenAt 即最近一次心跳时间（freshness 口径）。
	LastSeenAt time.Time `json:"last_seen_at"`
	// TokenRevoked / AuthTokenExpiresAt 是接入令牌状态（issue #34）：
	// token_revoked=true 表示令牌已被吊销（节点须重新注册轮换）；过期时间
	// 仅在配置 AGENT_TOKEN_TTL_HOURS 时非空（NULL = 不过期）。
	TokenRevoked       bool       `json:"token_revoked"`
	AuthTokenExpiresAt *time.Time `json:"auth_token_expires_at,omitempty"`
	// PersistenceStats / Edge 是最近一次心跳上报的运行时观测块原样 JSON
	//（manage-agent#42/#43，字段契约见 HeartbeatBlocks）；从未上报过则为
	// nil（omitempty 省略）。经详情接口透传，供控制台查询丢弃/驱逐/降级与
	// 离线窗口/补发计数。
	PersistenceStats json.RawMessage `json:"persistence_stats,omitempty" openapi:"array"`
	Edge             json.RawMessage `json:"edge,omitempty" openapi:"object"`
	CreatedAt        time.Time       `json:"created_at"`
	UpdatedAt        time.Time       `json:"updated_at"`
}

// RegisterOptions 注册可选项：一次性注册令牌。
type RegisterOptions struct {
	RegisterToken string
}

// RegisterResult 注册结果：节点视图 + 本次签发的接入令牌明文；
// 配置了签发 CA 时还带回客户端证书（CN=agent_id）供后续 mTLS 使用。
type RegisterResult struct {
	Agent         *View
	AgentToken    string
	ClientCertPEM []byte
	ClientKeyPEM  []byte
	CACertPEM     []byte
}

// Register 兼容入口：不带一次性注册令牌。
func (s *Service) Register(ctx context.Context, in RegisterInput) (*View, error) {
	result, err := s.RegisterWithOptions(ctx, in, RegisterOptions{})
	if err != nil {
		return nil, err
	}
	return result.Agent, nil
}

// RegisterWithOptions 注册或幂等更新节点，并签发/轮换 agent 接入令牌。
// 使用一次性注册令牌时，令牌在写库前被原子占用，并绑定到最终 agent。
func (s *Service) RegisterWithOptions(ctx context.Context, in RegisterInput, opts RegisterOptions) (*RegisterResult, error) {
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
	// 注册面 hostname 自报（issue #72 期望 3）：拒绝公式风险首字符，从源头
	// 减少导出侧脏数据（与导出中和共用 csvx.HasFormulaPrefix 判据）。
	if csvx.HasFormulaPrefix(in.Hostname) {
		return nil, apperrors.BadRequest("hostname starts with an invalid character")
	}
	if err := s.enforceAllowlist(ctx, in); err != nil {
		return nil, err
	}

	var tokenRow *model.AgentRegisterToken
	if strings.TrimSpace(opts.RegisterToken) != "" {
		row, err := s.consumeRegisterToken(ctx, opts.RegisterToken)
		if err != nil {
			return nil, err
		}
		tokenRow = row
	}

	agentToken, authHash, authPrefix, err := newOpaqueToken(agentTokenPrefix)
	if err != nil {
		return nil, apperrors.Wrap(apperrors.CodeInternalError, "generate agent token", err)
	}

	// 身份解析（克隆 machine-id 冲突隔离）：agent_uuid 仍是主身份，但克隆虚拟机
	// 会共享同一个 machine-id；若直接用 uuid 覆盖同一行并轮换令牌，多台节点会
	// 互相把对方的 token 打成 401 并反复重注册（生产 17/18/26 实测每分百余次）。
	// 同一 uuid 下按 MAC 区分物理主机：MAC 相同视为同一台机器（重命名/重装正常
	// 更新），MAC 不同则派生稳定 uuid（<uuid>#<hash16>）建立独立节点行，各自持有
	// 独立 agent_id/token，互不干扰。
	identityUUID := in.AgentUUID
	existing, err := s.repo.GetByUUID(ctx, identityUUID)
	if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, wrapDBError(err)
	}
	// 原 uuid 行已被禁用时，即使 MAC 不同的克隆机也不允许另起新行绕过禁用。
	if existing != nil && existing.Status != model.AgentStatusAllowed {
		return nil, apperrors.Forbidden("agent is blocked")
	}
	if existing != nil && !sameRegisteredHost(existing, in) {
		identityUUID = disambiguatedAgentUUID(in.AgentUUID, in.Hostname, in.MAC)
		alt, altErr := s.repo.GetByUUID(ctx, identityUUID)
		if altErr != nil && !errors.Is(altErr, gorm.ErrRecordNotFound) {
			return nil, wrapDBError(altErr)
		}
		if errors.Is(altErr, gorm.ErrRecordNotFound) {
			existing = nil
		} else {
			existing = alt
		}
	}
	now := time.Now().UTC()
	if existing != nil {
		if existing.Status != model.AgentStatusAllowed {
			return nil, apperrors.Forbidden("agent is blocked")
		}
		fields := map[string]any{
			"hostname":          in.Hostname,
			"ip":                in.IP,
			"mac":               in.MAC,
			"os_name":           in.OSName,
			"os_family":         in.OSFamily,
			"os_version_id":     in.OSVersionID,
			"arch":              in.Arch,
			"agent_version":     in.AgentVersion,
			"last_seen_at":      now,
			"agent_installed":   true,
			"auth_token_hash":   authHash,
			"auth_token_prefix": authPrefix,
			// 轮换令牌同时刷新过期时间（issue #34）；TTL 未配置时写 NULL。
			"auth_token_expires_at": s.authTokenExpiry(now),
		}
		applyHardwareFields(fields, in)
		if err := s.repo.UpdateRegistration(ctx, existing.ID, fields); err != nil {
			return nil, wrapDBError(err)
		}
		view, err := s.Get(ctx, existing.ID)
		if err != nil {
			return nil, err
		}
		s.bindRegisterToken(ctx, tokenID(tokenRow), existing.ID)
		return s.finishRegister(ctx, existing.ID, view, agentToken)
	}

	// 同一 MAC 已存在：若它是手工导入、尚未安装 agent 的资产，则认领并补齐身份；
	// 已有真实 agent 的 MAC 仍拒绝，避免一台机器出现两条资产。
	byMAC, err := s.repo.GetByMAC(ctx, in.MAC)
	if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, wrapDBError(err)
	}
	if byMAC != nil && byMAC.AgentUUID != identityUUID {
		if byMAC.AgentInstalled {
			return nil, apperrors.Conflict("mac is already registered to another agent")
		}
		if byMAC.Status != model.AgentStatusAllowed {
			return nil, apperrors.Forbidden("agent is blocked")
		}
		fields := map[string]any{
			"agent_uuid":            identityUUID,
			"hostname":              in.Hostname,
			"ip":                    in.IP,
			"os_name":               in.OSName,
			"os_family":             in.OSFamily,
			"os_version_id":         in.OSVersionID,
			"arch":                  in.Arch,
			"agent_version":         in.AgentVersion,
			"agent_installed":       true,
			"last_seen_at":          now,
			"auth_token_hash":       authHash,
			"auth_token_prefix":     authPrefix,
			"auth_token_expires_at": s.authTokenExpiry(now),
		}
		applyHardwareFields(fields, in)
		if err := s.repo.UpdateRegistration(ctx, byMAC.ID, fields); err != nil {
			return nil, wrapDBError(err)
		}
		view, err := s.Get(ctx, byMAC.ID)
		if err != nil {
			return nil, err
		}
		s.bindRegisterToken(ctx, tokenID(tokenRow), byMAC.ID)
		return s.finishRegister(ctx, byMAC.ID, view, agentToken)
	}

	agent := &model.Agent{
		AgentUUID:          identityUUID,
		Hostname:           in.Hostname,
		IP:                 in.IP,
		MAC:                in.MAC,
		OSName:             in.OSName,
		OSFamily:           in.OSFamily,
		OSVersionID:        in.OSVersionID,
		OSKernel:           in.OSKernel,
		ServerSubType:      in.ServerSubType,
		Arch:               in.Arch,
		AgentVersion:       in.AgentVersion,
		AgentInstalled:     true,
		AuthTokenHash:      authHash,
		AuthTokenPrefix:    authPrefix,
		AuthTokenExpiresAt: s.authTokenExpiry(now),
		Status:             model.AgentStatusAllowed,
		RegisteredAt:       now,
		LastSeenAt:         now,
	}
	if err := s.repo.Create(ctx, agent); err != nil {
		return nil, wrapDBError(err)
	}
	s.bindRegisterToken(ctx, tokenID(tokenRow), agent.ID)
	return s.finishRegister(ctx, agent.ID, s.toView(agent), agentToken)
}

// finishRegister 为已落库的 agent 签发客户端证书（若配置了 CA）。
func (s *Service) finishRegister(ctx context.Context, agentID uint64, view *View, agentToken string) (*RegisterResult, error) {
	// 注册/重注册会轮换接入令牌，立即失效多副本共享的鉴权缓存。
	invalidateAgentAuthCache(ctx, agentID)
	if s.certErr != nil {
		return nil, apperrors.Wrap(apperrors.CodeInternalError, "agent certificate authority is misconfigured", s.certErr)
	}
	result := &RegisterResult{Agent: view, AgentToken: agentToken}
	if s.certs != nil {
		issued, err := s.certs.Issue(agentID)
		if err != nil {
			return nil, apperrors.Wrap(apperrors.CodeInternalError, "issue agent certificate", err)
		}
		result.ClientCertPEM = issued.CertPEM
		result.ClientKeyPEM = issued.KeyPEM
		result.CACertPEM = issued.CAPEM
		_ = s.certRepo.UpsertActive(ctx, &model.AgentCertificate{
			AgentID: agentID, SerialNumber: issued.Serial,
			NotBefore: issued.NotBefore, NotAfter: issued.NotAfter,
			CreatedAt: time.Now().UTC(),
		})
		// 轮换会把上一枚活跃证书置为吊销：代际 +1 让 CRL 立即包含旧序列号。
		s.bumpCertGeneration()
	}
	return result, nil
}

// applyHardwareFields 把 agent 上报的内核版本与设备类型合并进更新字段。
// 只在非空时覆盖：老版本 agent 不上报这两项，若直接用空值覆盖会把
// 控制台手工填写的「设备类型」「内核版本」清空。
// sameRegisteredHost 判断已有 agent 行是否就是本次注册的同一台物理主机。
// MAC 是稳定硬件指纹：MAC 相同视为同一台机器（允许 hostname/IP 变更）；
// 老数据 MAC 为空时退回 hostname 比较。克隆机器共享 agent_uuid 但 MAC 不同，
// 会被判定为不同主机并走派生身份分支。
func sameRegisteredHost(existing *model.Agent, in RegisterInput) bool {
	if existing == nil {
		return false
	}
	if existing.MAC != "" {
		return existing.MAC == in.MAC
	}
	return strings.EqualFold(existing.Hostname, in.Hostname)
}

// disambiguatedAgentUUID 为共享 agent_uuid 的不同物理主机派生稳定身份键：
//   - 确定性：同一 (uuid, hostname, mac) 每次得到相同结果，重注册可命中同一行；
//   - 不超列宽：agent_uuid 列 64 字符，派生格式为 <base47>#<hash16>；
//   - 保留原 uuid 可读性，'#' 后缀也便于排障时识别克隆冲突行。
func disambiguatedAgentUUID(agentUUID, hostname, mac string) string {
	base := agentUUID
	if len(base) > 47 {
		base = base[:47]
	}
	seed := agentUUID + "\x00" + hostname + "\x00" + mac
	return base + "#" + hashToken(seed)[:16]
}

func applyHardwareFields(fields map[string]any, in RegisterInput) {
	if v := strings.TrimSpace(in.OSKernel); v != "" {
		fields["os_kernel"] = v
	}
	if v := strings.TrimSpace(in.ServerSubType); v != "" {
		fields["server_sub_type"] = v
	}
}

func tokenID(row *model.AgentRegisterToken) uint64 {
	if row == nil {
		return 0
	}
	return row.ID
}

// Heartbeat 刷新节点心跳，并落库本次携带的运行时观测块快照（可为 nil）与
// 终端能力开关（terminalEnabled：nil = 本次心跳未上报，保留旧值，issue #96）。
// 每次心跳整体覆盖观测块。与已提交快照不同或明确变更终端开关时立即写库，
// 包括旧版本不再上报某个块的情况。只有重复快照能沿用心跳写入节流窗口。
// PostgreSQL 单机模式下首次必写，直接用 UPDATE RETURNING 返回已确认的数据。
func (s *Service) Heartbeat(ctx context.Context, agentID uint64, agentVersion string,
	blocks *HeartbeatBlocks, terminalEnabled *bool,
) (view *View, err error) {
	// Record receipt before waiting for a database connection.
	now := time.Now().UTC()
	outcome := ingestguard.HeartbeatUnconfirmed
	defer func() {
		var api *apperrors.AppError
		if errors.As(err, &api) && (api.BizCode == apperrors.CodeForbidden || api.BizCode == apperrors.CodeNotFound) {
			outcome = ingestguard.HeartbeatRejected
		}
		ingestguard.RecordHeartbeat(outcome)
	}()
	version := strings.TrimSpace(agentVersion)
	var persistenceJSON, edgeJSON string
	if blocks != nil {
		persistenceJSON = string(blocks.PersistenceStats)
		edgeJSON = string(blocks.Edge)
	}
	persistTTL := s.offlineThreshold / 2
	// Without a local marker there is no valid reason to skip the write.
	// Leave the shared Redis path lazy when snapshots have changed.
	localReturning := s.repo.ReturnsHeartbeat() && redis.GetClient() == nil
	marked := localReturning && heartbeatAlreadyPersisted(ctx, agentID)
	var current *model.Agent
	if !localReturning || marked {
		current, err = s.heartbeatAgent(ctx, agentID)
		if err != nil {
			return nil, err
		}
		if current.LastSeenAt.After(now) {
			outcome = ingestguard.HeartbeatSuperseded
			return s.toView(current), nil
		}
		// A stale row takes precedence over any surviving throttle marker.
		unchanged := matchingHeartbeat(current, persistenceJSON, edgeJSON, terminalEnabled)
		if unchanged && now.Sub(current.LastSeenAt) < persistTTL && (marked || heartbeatAlreadyPersisted(ctx, agentID)) {
			outcome = ingestguard.HeartbeatReused
			return s.heartbeatReply(current, now, version, persistenceJSON, edgeJSON, terminalEnabled), nil
		}
	}
	write, err := s.repo.Touch(ctx, agentID, now, version, persistenceJSON, edgeJSON, terminalEnabled)
	if err != nil {
		return nil, wrapDBError(err)
	}
	if !write.Applied {
		// Re-check membership and return only an observation already in
		// storage. Do not create or extend the throttle marker in this case.
		stored, err := s.heartbeatAgent(ctx, agentID)
		if err != nil {
			return nil, err
		}
		if stored.LastSeenAt.After(now) {
			outcome = ingestguard.HeartbeatSuperseded
			return s.toView(stored), nil
		}
		if s.repo.SameHeartbeatTick(stored.LastSeenAt, now) && (version == "" || stored.AgentVersion == version) &&
			matchingHeartbeat(stored, persistenceJSON, edgeJSON, terminalEnabled) {
			outcome = ingestguard.HeartbeatEquivalent
			return s.toView(stored), nil
		}
		return nil, wrapDBError(errors.New("heartbeat update was not applied"))
	}
	if write.Stored != nil {
		if write.Stored.ID != agentID {
			return nil, wrapDBError(errors.New("invalid stored heartbeat identity"))
		}
		if write.Stored.Status != model.AgentStatusAllowed {
			return nil, apperrors.Forbidden("agent is blocked")
		}
		outcome = ingestguard.HeartbeatWritten
		if current == nil {
			outcome = ingestguard.HeartbeatDirect
		}
		rememberHeartbeat(ctx, agentID, time.Until(now.Add(persistTTL)))
		return s.toView(write.Stored), nil
	}
	if current == nil {
		return nil, wrapDBError(errors.New("missing heartbeat response"))
	}
	outcome = ingestguard.HeartbeatWritten
	rememberHeartbeat(ctx, agentID, time.Until(now.Add(persistTTL)))
	return s.heartbeatReply(current, now, version, persistenceJSON, edgeJSON, terminalEnabled), nil
}

func matchingHeartbeat(row *model.Agent, persistenceJSON, edgeJSON string, terminalEnabled *bool) bool {
	return row.PersistenceStatsJSON == persistenceJSON && row.EdgeStatusJSON == edgeJSON &&
		(terminalEnabled == nil || (row.TerminalEnabled != nil && *row.TerminalEnabled == *terminalEnabled))
}

func (s *Service) heartbeatReply(current *model.Agent, now time.Time, version, persistenceJSON, edgeJSON string, terminalEnabled *bool) *View {
	if version != "" {
		current.AgentVersion = version
	}
	if terminalEnabled != nil {
		current.TerminalEnabled = terminalEnabled
	}
	current.LastSeenAt = now
	current.PersistenceStatsJSON = persistenceJSON
	current.EdgeStatusJSON = edgeJSON
	return s.toView(current)
}

func (s *Service) heartbeatAgent(ctx context.Context, agentID uint64) (*model.Agent, error) {
	current, err := s.repo.GetForHeartbeat(ctx, agentID)
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, apperrors.NotFound("agent not found")
	}
	if err != nil {
		return nil, wrapDBError(err)
	}
	if current.Status != model.AgentStatusAllowed {
		return nil, apperrors.Forbidden("agent is blocked")
	}
	return current, nil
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
	invalidateAgentAuthCache(ctx, agentID)
	if status == model.AgentStatusBlocked {
		_ = s.certRepo.RevokeByAgent(ctx, agentID)
		// 代际 +1：CRLVerifier 失效缓存，blocked 节点下一次 TLS 握手即被拒（issue #30）。
		s.bumpCertGeneration()
	}
	return s.Get(ctx, agentID)
}

// ListFor 按操作者数据范围分页查询：超管看全部，普通用户只看自己项目内的节点。
func (s *Service) ListFor(ctx context.Context, operator *model.User, page, pageSize int,
	status, keyword string,
) ([]*View, int64, int, int, error) {
	return s.ListFilteredFor(ctx, operator, 0, page, pageSize, ListFilter{Status: status, Keyword: keyword})
}

// ListFilteredFor 在统计与分页之前应用筛选。projectID=0 表示操作者的全部可见项目。
func (s *Service) ListFilteredFor(ctx context.Context, operator *model.User, projectID uint64,
	page, pageSize int, filter ListFilter,
) ([]*View, int64, int, int, error) {
	if projectID != 0 {
		if _, err := authsvc.ReadProject(ctx, authsvc.ScopeReadAgents); err != nil {
			return nil, 0, 0, 0, err
		}
		if _, err := s.projects.Get(ctx, operator, projectID); err != nil {
			return nil, 0, 0, 0, err
		}
		return s.listScoped(ctx, []uint64{projectID}, false, page, pageSize, filter)
	}
	all, ids, err := s.scopeFor(ctx, operator)
	if err != nil {
		return nil, 0, page, pageSize, err
	}
	return s.listScoped(ctx, ids, all, page, pageSize, filter)
}

// GetFor 按操作者数据范围查询单个节点。
func (s *Service) GetFor(ctx context.Context, operator *model.User, agentID uint64) (*View, error) {
	agent, err := s.visibleAgent(ctx, operator, agentID)
	if err != nil {
		return nil, err
	}
	return s.readView(ctx, agent), nil
}

// Keep heartbeat payloads, contact information and credential state out of
// the project inventory integration.
func (s *Service) readView(ctx context.Context, row *model.Agent) *View {
	v := s.toView(row)
	if _, restricted := authsvc.BoundProject(ctx); !restricted {
		return v
	}
	return &View{ID: v.ID, AgentUUID: v.AgentUUID, ProjectID: v.ProjectID, ClusterID: v.ClusterID,
		Hostname: v.Hostname, IP: v.IP, OSName: v.OSName, OSFamily: v.OSFamily, OSVersionID: v.OSVersionID, OSKernel: v.OSKernel,
		Arch: v.Arch, ServerSubType: v.ServerSubType, AgentInstalled: v.AgentInstalled, CPUCount: v.CPUCount, MemoryKB: v.MemoryKB, DiskKB: v.DiskKB,
		AgentVersion: v.AgentVersion, Status: v.Status, Online: v.Online, LastSeenAt: v.LastSeenAt, RegisteredAt: v.RegisteredAt}
}

// visibleAgent 加载节点并按操作者数据范围校验可见性：超管全量；普通用户
// 只能看自己项目内已分配的节点（未分配节点仅超管可见）。GetFor 与
// RuntimeStatusFor 共用，保证详情与运行时状态两个读端点的项目可见性规则
// 逐字一致。
func (s *Service) visibleAgent(ctx context.Context, operator *model.User, agentID uint64) (*model.Agent, error) {
	agent, err := s.loadAgent(ctx, agentID)
	if err != nil {
		return nil, err
	}
	all, projectIDs, err := s.scopeFor(ctx, operator)
	if err != nil {
		return nil, err
	}
	if !all && (agent.ProjectID == 0 || !slicex.Contains(projectIDs, agent.ProjectID)) {
		return nil, apperrors.Forbidden("no permission for this agent")
	}
	return agent, nil
}

// UpdateStatusFor 修改节点准入状态：需要节点所属项目的管理员；未分配节点仅超管可操作。
func (s *Service) UpdateStatusFor(ctx context.Context, operator *model.User, agentID uint64,
	status string,
) (*View, error) {
	status = strings.TrimSpace(status)
	if status != model.AgentStatusAllowed && status != model.AgentStatusBlocked {
		return nil, apperrors.BadRequest("status must be allowed or blocked")
	}
	agent, err := s.loadAgent(ctx, agentID)
	if err != nil {
		return nil, err
	}
	if err := s.requireAgentAdmin(ctx, operator, agent); err != nil {
		return nil, err
	}
	if err := s.repo.UpdateStatus(ctx, agentID, status); err != nil {
		return nil, wrapDBError(err)
	}
	invalidateAgentAuthCache(ctx, agentID)
	if status == model.AgentStatusBlocked {
		_ = s.certRepo.RevokeByAgent(ctx, agentID)
		// 代际 +1：CRLVerifier 失效缓存，blocked 节点下一次 TLS 握手即被拒（issue #30）。
		s.bumpCertGeneration()
	}
	return s.Get(ctx, agentID)
}

// Assign 把节点分配到项目/集群。跨项目迁移只允许超级管理员。
func (s *Service) Assign(ctx context.Context, operator *model.User, agentID, projectID, clusterID uint64) (*View, error) {
	agent, err := s.loadAgent(ctx, agentID)
	if err != nil {
		return nil, err
	}
	if operator == nil {
		return nil, apperrors.Unauthorized("login required")
	}
	if projectID == 0 {
		return nil, apperrors.BadRequest("project_id is required")
	}
	if _, err := s.projects.Get(ctx, operator, projectID); err != nil {
		return nil, err
	}
	if !operator.IsSuperAdmin {
		role, err := s.projects.AccessRole(ctx, operator, projectID)
		if err != nil {
			return nil, err
		}
		if role != projectsvc.GlobalRole && role != model.ProjectRoleAdmin {
			return nil, apperrors.Forbidden("project admin required")
		}
		if agent.ProjectID != 0 && agent.ProjectID != projectID {
			return nil, apperrors.Forbidden("super admin required to move an agent across projects")
		}
	}
	if clusterID > 0 {
		cluster, err := s.clusters.GetByID(ctx, clusterID)
		if err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return nil, apperrors.NotFound("cluster not found")
			}
			return nil, wrapDBError(err)
		}
		if cluster.ProjectID != projectID {
			return nil, apperrors.BadRequest("cluster does not belong to the target project")
		}
	}
	if err := s.repo.UpdateFields(ctx, agentID, map[string]any{
		"project_id": projectID,
		"cluster_id": clusterID,
	}); err != nil {
		return nil, wrapDBError(err)
	}
	invalidateAgentAuthCache(ctx, agentID)
	return s.Get(ctx, agentID)
}

// ManualInput 手工导入资产（尚未安装 agent）的入参。
type ManualInput struct {
	ProjectID        uint64
	ClusterID        uint64
	Hostname         string
	IP               string
	MAC              string
	AssetID          string
	SN               string
	OSName           string
	OSFamily         string
	OSVersionID      string
	OSKernel         string
	Arch             string
	ServerSubType    string
	Maintainer       string
	MaintainerBak    string
	CPUCount         int
	MemoryKB         uint64
	DiskKB           uint64
	BusinessLevel1   string
	BusinessLevel2   string
	BusinessLevel3   string
	Department       string
	OperationProduct string
}

// checkFieldLen 按 model.Agent 的列宽校验字符串长度。
// SQLite 不校验列宽（超长照样落库），换 MySQL 后同一份数据会直接 1406 报错，
// 所以在写库前统一拦住，避免"能导入但换库就崩"。
func checkFieldLen(field, value string, max int) error {
	if len([]rune(value)) > max {
		return apperrors.BadRequest(fmt.Sprintf("%s is too long (max %d characters)", field, max))
	}
	return nil
}

func checkPtrLen(field string, value *string, max int) error {
	if value == nil {
		return nil
	}
	return checkFieldLen(field, *value, max)
}

// validateManualInput 校验手工导入字段长度（与 agents 表列宽保持一致）。
func validateManualInput(in ManualInput) error {
	checks := []struct {
		field string
		value string
		max   int
	}{
		{"hostname", in.Hostname, 128},
		{"ip", in.IP, 64},
		{"mac", in.MAC, 64},
		{"asset_id", in.AssetID, 64},
		{"sn", in.SN, 128},
		{"os_name", in.OSName, 128},
		{"os_family", in.OSFamily, 32},
		{"os_version_id", in.OSVersionID, 32},
		{"os_kernel", in.OSKernel, 128},
		{"arch", in.Arch, 32},
		{"server_sub_type", in.ServerSubType, 32},
		{"maintainer", in.Maintainer, 255},
		{"maintainer_bak", in.MaintainerBak, 255},
		{"business_level1", in.BusinessLevel1, 128},
		{"business_level2", in.BusinessLevel2, 128},
		{"business_level3", in.BusinessLevel3, 128},
		{"department", in.Department, 128},
		{"operation_product", in.OperationProduct, 128},
	}
	for _, c := range checks {
		if err := checkFieldLen(c.field, c.value, c.max); err != nil {
			return err
		}
	}
	// 批量导入的 hostname / maintainer 是 CSV 导出列（issue #72 期望 3）：
	// 拒绝公式风险首字符，与导出侧 csvx 中和共用同一判据。
	for _, c := range []struct{ field, value string }{
		{"hostname", in.Hostname},
		{"maintainer", in.Maintainer},
		{"maintainer_bak", in.MaintainerBak},
	} {
		if csvx.HasFormulaPrefix(c.value) {
			return apperrors.BadRequest(c.field + " starts with an invalid character")
		}
	}
	// 格式校验：IP / MAC / 设备类型。
	if err := validateIP(in.IP); err != nil {
		return err
	}
	if err := validateMAC(in.MAC); err != nil {
		return err
	}
	return validateServerSubType(in.ServerSubType)
}

// ValidateIP 校验 IP 字面量（IPv4 / IPv6），空值合法。供资产 IP 映射等其他域复用。
func ValidateIP(ip string) error { return validateIP(ip) }

// validateIP 校验 IP 字面量（IPv4 / IPv6），空值表示不修改。
func validateIP(ip string) error {
	ip = strings.TrimSpace(ip)
	if ip == "" {
		return nil
	}
	if net.ParseIP(ip) == nil {
		return apperrors.BadRequest("ip is not a valid IPv4/IPv6 address")
	}
	return nil
}

// validateMAC 校验 MAC 写法：xx:xx:xx:xx:xx:xx、xx-xx-…、xxxx.xxxx.xxxx 或 12 位十六进制。
// 之前只做 trim+lower，像 "zz:zz" 这种脏值会直接落库，agent 注册时按 MAC 认领就永远匹配不上。
func validateMAC(mac string) error {
	mac = strings.TrimSpace(mac)
	if mac == "" {
		return nil
	}
	clean := strings.NewReplacer(":", "", "-", "", ".", "", " ", "").Replace(strings.ToLower(mac))
	if len(clean) != 12 {
		return apperrors.BadRequest("mac is not a valid MAC address")
	}
	if _, err := strconv.ParseUint(clean, 16, 64); err != nil {
		return apperrors.BadRequest("mac is not a valid MAC address")
	}
	return nil
}

// validateServerSubType 设备类型只允许 physical / virtual / unknown（空表示未知）。
func validateServerSubType(v string) error {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "", "physical", "virtual", "unknown":
		return nil
	default:
		return apperrors.BadRequest("server_sub_type must be physical, virtual or unknown")
	}
}

// validateAssetUpdate 校验资产更新字段长度。
func validateAssetUpdate(in AssetUpdate) error {
	checks := []struct {
		field string
		value *string
		max   int
	}{
		{"hostname", in.Hostname, 128},
		{"ip", in.IP, 64},
		{"mac", in.MAC, 64},
		{"asset_id", in.AssetID, 64},
		{"sn", in.SN, 128},
		{"os_name", in.OSName, 128},
		{"os_family", in.OSFamily, 32},
		{"os_version_id", in.OSVersionID, 32},
		{"os_kernel", in.OSKernel, 128},
		{"arch", in.Arch, 32},
		{"server_sub_type", in.ServerSubType, 32},
		{"maintainer", in.Maintainer, 255},
		{"maintainer_bak", in.MaintainerBak, 255},
		{"business_level1", in.BusinessLevel1, 128},
		{"business_level2", in.BusinessLevel2, 128},
		{"business_level3", in.BusinessLevel3, 128},
		{"department", in.Department, 128},
		{"operation_product", in.OperationProduct, 128},
	}
	for _, c := range checks {
		if err := checkPtrLen(c.field, c.value, c.max); err != nil {
			return err
		}
	}
	// 资产更新同口径（issue #72 期望 3）：hostname / maintainer 公式前缀拒绝。
	for _, c := range []struct {
		field string
		value *string
	}{
		{"hostname", in.Hostname},
		{"maintainer", in.Maintainer},
		{"maintainer_bak", in.MaintainerBak},
	} {
		if c.value != nil && csvx.HasFormulaPrefix(*c.value) {
			return apperrors.BadRequest(c.field + " starts with an invalid character")
		}
	}
	if in.IP != nil {
		if err := validateIP(*in.IP); err != nil {
			return err
		}
	}
	if in.MAC != nil {
		if err := validateMAC(*in.MAC); err != nil {
			return err
		}
	}
	if in.ServerSubType != nil {
		return validateServerSubType(*in.ServerSubType)
	}
	return nil
}

// CreateManual 手工导入一条资产；agent_installed=false，装 agent 后按 MAC 自动认领。
func (s *Service) CreateManual(ctx context.Context, operator *model.User, in ManualInput) (*View, error) {
	if operator == nil {
		return nil, apperrors.Unauthorized("login required")
	}
	if in.ProjectID == 0 {
		return nil, apperrors.BadRequest("project_id is required")
	}
	if strings.TrimSpace(in.Hostname) == "" && strings.TrimSpace(in.IP) == "" {
		return nil, apperrors.BadRequest("hostname or ip is required")
	}
	if err := validateManualInput(in); err != nil {
		return nil, err
	}
	if _, err := s.projects.Get(ctx, operator, in.ProjectID); err != nil {
		return nil, err
	}
	role, err := s.projects.AccessRole(ctx, operator, in.ProjectID)
	if err != nil {
		return nil, err
	}
	if role != projectsvc.GlobalRole && role != model.ProjectRoleAdmin {
		return nil, apperrors.Forbidden("project admin required")
	}
	if in.ClusterID > 0 {
		cluster, err := s.clusters.GetByID(ctx, in.ClusterID)
		if err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return nil, apperrors.NotFound("cluster not found")
			}
			return nil, wrapDBError(err)
		}
		if cluster.ProjectID != in.ProjectID {
			return nil, apperrors.BadRequest("cluster does not belong to the project")
		}
	}
	mac := normalizeMAC(in.MAC)
	if mac != "" {
		if existing, err := s.repo.GetByMAC(ctx, mac); err == nil && existing != nil {
			return nil, apperrors.Conflict("mac is already registered")
		} else if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, wrapDBError(err)
		}
	}
	now := time.Now().UTC()
	agent := &model.Agent{
		AgentUUID:        "manual-" + randomHex(16),
		ProjectID:        in.ProjectID,
		ClusterID:        in.ClusterID,
		AssetID:          strings.TrimSpace(in.AssetID),
		SN:               strings.TrimSpace(in.SN),
		Hostname:         strings.TrimSpace(in.Hostname),
		IP:               strings.TrimSpace(in.IP),
		MAC:              mac,
		OSName:           strings.TrimSpace(in.OSName),
		OSFamily:         strings.TrimSpace(in.OSFamily),
		OSVersionID:      strings.TrimSpace(in.OSVersionID),
		OSKernel:         strings.TrimSpace(in.OSKernel),
		Arch:             strings.TrimSpace(in.Arch),
		ServerSubType:    strings.TrimSpace(in.ServerSubType),
		AgentInstalled:   false,
		Maintainer:       strings.TrimSpace(in.Maintainer),
		MaintainerBak:    strings.TrimSpace(in.MaintainerBak),
		CPUCount:         in.CPUCount,
		MemoryKB:         in.MemoryKB,
		DiskKB:           in.DiskKB,
		BusinessLevel1:   strings.TrimSpace(in.BusinessLevel1),
		BusinessLevel2:   strings.TrimSpace(in.BusinessLevel2),
		BusinessLevel3:   strings.TrimSpace(in.BusinessLevel3),
		Department:       strings.TrimSpace(in.Department),
		OperationProduct: strings.TrimSpace(in.OperationProduct),
		Status:           model.AgentStatusAllowed,
		RegisteredAt:     now,
		LastSeenAt:       now,
	}
	if err := s.repo.Create(ctx, agent); err != nil {
		return nil, wrapDBError(err)
	}
	return s.toView(agent), nil
}

func (s *Service) loadAgent(ctx context.Context, agentID uint64) (*model.Agent, error) {
	agent, err := s.repo.GetByID(ctx, agentID)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, apperrors.NotFound("agent not found")
		}
		return nil, wrapDBError(err)
	}
	return agent, nil
}

func (s *Service) scopeFor(ctx context.Context, operator *model.User) (bool, []uint64, error) {
	if operator == nil {
		return false, nil, apperrors.Unauthorized("login required")
	}
	bound, err := authsvc.ReadProject(ctx, authsvc.ScopeReadAgents)
	if err != nil {
		return false, nil, err
	}
	if bound != 0 {
		if _, err = s.projects.Get(ctx, operator, bound); err != nil {
			return false, nil, err
		}
		return false, []uint64{bound}, nil
	}
	if operator.IsSuperAdmin {
		return true, nil, nil
	}
	ids, err := s.projectRepo.ListProjectIDsForUser(ctx, operator.ID)
	if err != nil {
		return false, nil, wrapDBError(err)
	}
	return false, ids, nil
}

func (s *Service) requireAgentAdmin(ctx context.Context, operator *model.User, agent *model.Agent) error {
	if operator == nil {
		return apperrors.Unauthorized("login required")
	}
	if operator.IsSuperAdmin {
		return nil
	}
	if agent.ProjectID == 0 {
		return apperrors.Forbidden("super admin required for unassigned agents")
	}
	role, err := s.projects.AccessRole(ctx, operator, agent.ProjectID)
	if err != nil {
		return err
	}
	if role != projectsvc.GlobalRole && role != model.ProjectRoleAdmin {
		return apperrors.Forbidden("project admin required")
	}
	return nil
}

func randomHex(n int) string {
	token, err := uidgen.RandomHexE(n)
	if err != nil {
		return strconv.FormatInt(time.Now().UnixNano(), 16)
	}
	return token
}

// ParseID 解析路径中的节点 ID。
func ParseID(raw string) (uint64, error) {
	id, err := strconv.ParseUint(strings.TrimSpace(raw), 10, 64)
	if err != nil || id == 0 {
		return 0, apperrors.BadRequest("agent_id must be a positive integer")
	}
	return id, nil
}

// OnetimeTokenOnly 注册端点是否只接受一次性注册令牌（release 模式缺省开启，
// AGENT_ONETIME_TOKEN_ONLY 显式覆盖）。开启时共享令牌注册路径关闭。
func OnetimeTokenOnly() bool {
	return conf.GlobalConfig != nil && conf.GlobalConfig.Agent.OnetimeTokenOnly
}

// IsConfiguredSharedToken 判断 token 是否等于配置的共享注册令牌。
// 共享令牌模式下 agent 客户端会把它同时放进 X-Register-Token，
// 调用方据此避免把共享令牌误当成一次性注册令牌消费。
func IsConfiguredSharedToken(token string) bool {
	token = strings.TrimSpace(token)
	if token == "" || conf.GlobalConfig == nil {
		return false
	}
	shared := strings.TrimSpace(conf.GlobalConfig.Agent.RegisterToken)
	if shared == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(token), []byte(shared)) == 1
}

func (s *Service) toView(agent *model.Agent) *View {
	return &View{
		ID:                 agent.ID,
		AgentUUID:          agent.AgentUUID,
		ProjectID:          agent.ProjectID,
		ClusterID:          agent.ClusterID,
		AssetID:            agent.AssetID,
		SN:                 agent.SN,
		Hostname:           agent.Hostname,
		IP:                 agent.IP,
		MAC:                agent.MAC,
		OSName:             agent.OSName,
		OSFamily:           agent.OSFamily,
		OSVersionID:        agent.OSVersionID,
		OSKernel:           agent.OSKernel,
		Arch:               agent.Arch,
		ServerSubType:      agent.ServerSubType,
		AgentInstalled:     agent.AgentInstalled,
		Maintainer:         agent.Maintainer,
		MaintainerBak:      agent.MaintainerBak,
		CPUCount:           agent.CPUCount,
		MemoryKB:           agent.MemoryKB,
		DiskKB:             agent.DiskKB,
		BusinessLevel1:     agent.BusinessLevel1,
		BusinessLevel2:     agent.BusinessLevel2,
		BusinessLevel3:     agent.BusinessLevel3,
		Department:         agent.Department,
		OperationProduct:   agent.OperationProduct,
		Workflows:          agent.Workflows(),
		AgentVersion:       agent.AgentVersion,
		Status:             agent.Status,
		Online:             s.onlineOf(agent),
		RegisteredAt:       agent.RegisteredAt,
		LastSeenAt:         agent.LastSeenAt,
		TokenRevoked:       agent.AuthTokenHash == "",
		AuthTokenExpiresAt: agent.AuthTokenExpiresAt,
		PersistenceStats:   rawJSON(agent.PersistenceStatsJSON),
		Edge:               rawJSON(agent.EdgeStatusJSON),
		CreatedAt:          agent.CreatedAt,
		UpdatedAt:          agent.UpdatedAt,
	}
}

// onlineOf 推导在线状态：非 allowed 恒离线；超过离线阈值未心跳判离线。
func (s *Service) onlineOf(agent *model.Agent) string {
	return s.onlineAt(agent, time.Now())
}

func (s *Service) onlineAt(agent *model.Agent, now time.Time) string {
	if agent.Status != model.AgentStatusAllowed || !agent.AgentInstalled {
		return model.AgentOffline
	}
	if now.Sub(agent.LastSeenAt) > s.offlineThreshold {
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

// wrapDBError 语义单源 apperrors.WrapDB（nil 透传——此前缺 nil 判断会包装 nil）。
func wrapDBError(err error) error {
	return apperrors.WrapDB(err)
}

// ParseProjectID 解析项目 ID（语义单源 ids.ParseProject；gen handler 引用面保留）。
func ParseProjectID(raw string) (uint64, error) {
	return ids.ParseProject(raw)
}

// AssetUpdate 是可修改的资产字段（项目/集群走 Assign）。
type AssetUpdate struct {
	Hostname         *string
	IP               *string
	MAC              *string
	AssetID          *string
	SN               *string
	OSName           *string
	OSFamily         *string
	OSVersionID      *string
	OSKernel         *string
	Arch             *string
	ServerSubType    *string
	Maintainer       *string
	MaintainerBak    *string
	CPUCount         *int
	MemoryKB         *uint64
	DiskKB           *uint64
	BusinessLevel1   *string
	BusinessLevel2   *string
	BusinessLevel3   *string
	Department       *string
	OperationProduct *string
}

// UpdateAsset 修改资产信息：需要项目管理员；未分配节点仅超管。
func (s *Service) UpdateAsset(ctx context.Context, operator *model.User, agentID uint64,
	in AssetUpdate,
) (*View, error) {
	agent, err := s.loadAgent(ctx, agentID)
	if err != nil {
		return nil, err
	}
	if err := s.requireAgentAdmin(ctx, operator, agent); err != nil {
		return nil, err
	}
	if err := validateAssetUpdate(in); err != nil {
		return nil, err
	}
	fields := map[string]any{}
	setString := func(key string, value *string) {
		if value != nil {
			fields[key] = strings.TrimSpace(*value)
		}
	}
	setString("hostname", in.Hostname)
	setString("ip", in.IP)
	if in.MAC != nil {
		mac := normalizeMAC(*in.MAC)
		if mac != "" {
			if other, err := s.repo.GetByMAC(ctx, mac); err == nil && other.ID != agentID {
				return nil, apperrors.Conflict("mac is already registered")
			} else if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
				return nil, wrapDBError(err)
			}
		}
		fields["mac"] = mac
	}
	setString("asset_id", in.AssetID)
	setString("sn", in.SN)
	setString("os_name", in.OSName)
	setString("os_family", in.OSFamily)
	setString("os_version_id", in.OSVersionID)
	setString("os_kernel", in.OSKernel)
	setString("arch", in.Arch)
	setString("server_sub_type", in.ServerSubType)
	setString("maintainer", in.Maintainer)
	setString("maintainer_bak", in.MaintainerBak)
	setString("business_level1", in.BusinessLevel1)
	setString("business_level2", in.BusinessLevel2)
	setString("business_level3", in.BusinessLevel3)
	setString("department", in.Department)
	setString("operation_product", in.OperationProduct)
	if in.CPUCount != nil {
		fields["cpu_count"] = *in.CPUCount
	}
	if in.MemoryKB != nil {
		fields["memory_kb"] = *in.MemoryKB
	}
	if in.DiskKB != nil {
		fields["disk_kb"] = *in.DiskKB
	}
	if len(fields) == 0 {
		return s.Get(ctx, agentID)
	}
	if err := s.repo.UpdateFields(ctx, agentID, fields); err != nil {
		return nil, wrapDBError(err)
	}
	return s.Get(ctx, agentID)
}

// DeleteFor 删除节点资产：需要项目管理员；未分配节点仅超管。
func (s *Service) DeleteFor(ctx context.Context, operator *model.User, agentID uint64) error {
	agent, err := s.loadAgent(ctx, agentID)
	if err != nil {
		return err
	}
	if err := s.requireAgentAdmin(ctx, operator, agent); err != nil {
		return err
	}
	if err := s.repo.Delete(ctx, agentID); err != nil {
		return wrapDBError(err)
	}
	invalidateAgentAuthCache(ctx, agentID)
	s.finalizeInFlightWork(ctx, agentID)
	return nil
}

// finalizeInFlightWork 收尾节点被删除时仍在途的运维目标与命令记录。
//
// 这些记录已经等不到领取或回执：不收尾就要等租约到期，控制台会给它们写上
// 「节点可能离线或未开启开关」这种误导原因，任务还永久挂在「等待执行」，
// 点重试只会得到 404（agent not found）。收尾失败不回滚删除——节点已经不在了，
// 残留记录由租约收割兜底。
func (s *Service) finalizeInFlightWork(ctx context.Context, agentID uint64) {
	_ = opssvc.NewService().TerminateAgentTargets(ctx, agentID)
	_ = commandsvc.NewService().TerminateAgentActions(ctx, agentID)
}

// BatchDeleteFor 批量删除节点；任一节点无权限时整体拒绝。
func (s *Service) BatchDeleteFor(ctx context.Context, operator *model.User, agentIDs []uint64) (int, error) {
	if len(agentIDs) == 0 {
		return 0, apperrors.BadRequest("agent_ids is required")
	}
	for _, id := range agentIDs {
		agent, err := s.loadAgent(ctx, id)
		if err != nil {
			return 0, err
		}
		if err := s.requireAgentAdmin(ctx, operator, agent); err != nil {
			return 0, err
		}
	}
	for _, id := range agentIDs {
		if err := s.repo.Delete(ctx, id); err != nil {
			return 0, wrapDBError(err)
		}
		invalidateAgentAuthCache(ctx, id)
		s.finalizeInFlightWork(ctx, id)
	}
	return len(agentIDs), nil
}

// ListFilter 是主机列表的查询条件（项目视角）。
//
// Status 是准入状态（allowed / blocked），OnlineState 是设备在线状态
// （online / offline）；两者互相独立：blocked 的主机在线状态恒为 offline。
type ListFilter struct {
	Status        string
	Keyword       string
	AssetID       string
	ServerSubType string
	OnlineState   string
	ClusterID     uint64
	OSName        string
	OSKernel      string
}

// ListProjectFor 查询指定项目下的节点（项目成员可见）。
func (s *Service) ListProjectFor(ctx context.Context, operator *model.User, projectID uint64,
	page, pageSize int, filter ListFilter,
) ([]*View, int64, int, int, error) {
	if projectID == 0 {
		return nil, 0, 0, 0, apperrors.BadRequest("project_id is required")
	}
	return s.ListFilteredFor(ctx, operator, projectID, page, pageSize, filter)
}

func (s *Service) listScoped(ctx context.Context, ids []uint64, all bool,
	page, pageSize int, filter ListFilter,
) ([]*View, int64, int, int, error) {
	page, pageSize = normalizePaging(page, pageSize)
	filter.Status = strings.TrimSpace(filter.Status)
	if filter.Status != "" && filter.Status != model.AgentStatusAllowed && filter.Status != model.AgentStatusBlocked {
		return nil, 0, page, pageSize, apperrors.BadRequest("status must be allowed or blocked")
	}
	filter.OnlineState = strings.TrimSpace(filter.OnlineState)
	if filter.OnlineState != "" && filter.OnlineState != model.AgentOnline && filter.OnlineState != model.AgentOffline {
		return nil, 0, page, pageSize, apperrors.BadRequest("online_state must be online or offline")
	}
	filter.ServerSubType = strings.TrimSpace(filter.ServerSubType)
	switch filter.ServerSubType {
	case "", "physical", "virtual", "unknown":
	default:
		return nil, 0, page, pageSize, apperrors.BadRequest("server_sub_type must be physical or virtual")
	}
	agents, total, err := s.repo.ListScoped(ctx, page, pageSize, s.toRepoFilter(filter), ids, all)
	if err != nil {
		return nil, 0, page, pageSize, wrapDBError(err)
	}
	views := make([]*View, 0, len(agents))
	for _, item := range agents {
		views = append(views, s.readView(ctx, item))
	}
	return views, total, page, pageSize, nil
}

// toRepoFilter 把服务层查询条件翻译成仓储层条件。
// 在线状态按「已装 agent + 准入 allowed + 心跳在离线窗口内」推导，
// 与 onlineOf / Overview 的口径一致，避免列表与统计卡数字对不上。
func (s *Service) toRepoFilter(filter ListFilter) dao.AgentFilter {
	return dao.AgentFilter{
		Status:        filter.Status,
		Keyword:       strings.TrimSpace(filter.Keyword),
		AssetID:       strings.TrimSpace(filter.AssetID),
		ServerSubType: filter.ServerSubType,
		OnlineState:   filter.OnlineState,
		OnlineCutoff:  time.Now().Add(-s.offlineThreshold),
		ClusterID:     filter.ClusterID,
		OSName:        filter.OSName,
		OSKernel:      filter.OSKernel,
	}
}

// ListProjectAll 返回项目下全部节点（导出用）。
func (s *Service) ListProjectAll(ctx context.Context, operator *model.User, projectID uint64) ([]*View, error) {
	if _, err := s.projects.Get(ctx, operator, projectID); err != nil {
		return nil, err
	}
	agents, err := s.repo.ListByProject(ctx, projectID)
	if err != nil {
		return nil, wrapDBError(err)
	}
	views := make([]*View, 0, len(agents))
	for _, item := range agents {
		views = append(views, s.toView(item))
	}
	return views, nil
}

// IssueCert 为已存在的 agent 重新签发客户端证书（旧 TCP 协议 CertRenew 用）。
func (s *Service) IssueCert(ctx context.Context, agentID uint64) (*IssuedCert, error) {
	if s.certs == nil {
		return nil, apperrors.BadRequest("agent certificate authority is not configured")
	}
	agent, err := s.loadAgent(ctx, agentID)
	if err != nil {
		return nil, err
	}
	if agent.Status != model.AgentStatusAllowed {
		return nil, apperrors.Forbidden("agent is blocked")
	}
	issued, err := s.certs.Issue(agentID)
	if err != nil {
		return nil, apperrors.Wrap(apperrors.CodeInternalError, "issue agent certificate", err)
	}
	_ = s.certRepo.UpsertActive(ctx, &model.AgentCertificate{
		AgentID: agentID, SerialNumber: issued.Serial, NotBefore: issued.NotBefore,
		NotAfter: issued.NotAfter, CreatedAt: time.Now().UTC(),
	})
	// 轮换会把上一枚活跃证书置为吊销：代际 +1 让 CRL 立即包含旧序列号。
	s.bumpCertGeneration()
	return issued, nil
}

// RelayCAReady 返回中继证书签发 CA 是否可用（配置开关通过后再检查）。
func (s *Service) RelayCAReady() error {
	if s.certErr != nil {
		return apperrors.Wrap(apperrors.CodeInternalError, "agent certificate authority is misconfigured", s.certErr)
	}
	if s.certs == nil {
		return apperrors.BadRequest("agent certificate authority is not configured")
	}
	return nil
}

// IssueRelayCertificate 用既有 agent CA 为中继节点签发证书（manage-service#81）。
func (s *Service) IssueRelayCertificate(spec RelayCertSpec) (*IssuedCert, error) {
	if err := s.RelayCAReady(); err != nil {
		return nil, err
	}
	issued, err := s.certs.IssueRelay(spec)
	if err != nil {
		return nil, apperrors.Wrap(apperrors.CodeInternalError, "issue relay certificate", err)
	}
	return issued, nil
}

// BumpCertificateGeneration 使服务端 mTLS 的 CRL 缓存立即失效（中继证书
// 签发/轮换/吊销后调用，下一次握手即用重建后的 CRL）。
func (s *Service) BumpCertificateGeneration() { s.bumpCertGeneration() }

// CACertPEM 返回配置的 agent CA 证书（未配置时为空）。
func (s *Service) CACertPEM() []byte {
	if s.certs == nil {
		return nil
	}
	return s.certs.CAPEM()
}

// CRL 生成当前吊销列表的 PEM；未配置签发 CA 时返回错误。
func (s *Service) CRL(ctx context.Context) ([]byte, error) {
	if s.certs == nil {
		return nil, apperrors.BadRequest("agent certificate authority is not configured")
	}
	rows, err := s.certRepo.ListRevoked(ctx)
	if err != nil {
		return nil, wrapDBError(err)
	}
	entries := make([]x509.RevocationListEntry, 0, len(rows))
	seen := map[string]bool{}
	for _, row := range rows {
		serial := new(big.Int)
		if _, ok := serial.SetString(row.SerialNumber, 16); !ok {
			continue
		}
		revokedAt := time.Now().UTC()
		if row.RevokedAt != nil {
			revokedAt = *row.RevokedAt
		}
		seen[row.SerialNumber] = true
		entries = append(entries, x509.RevocationListEntry{
			SerialNumber: serial, RevocationTime: revokedAt,
		})
	}
	// 中继节点证书与 agent 客户端证书复用同一 CA：吊销记录必须一起进 CRL
	// （manage-service#81），否则 relay 侧 CRL 校验无法感知已吊销节点。
	relayRows, err := dao.NewRelayCertificateRepository().ListRevoked(ctx)
	if err != nil {
		return nil, wrapDBError(err)
	}
	for _, row := range relayRows {
		if seen[row.SerialNumber] {
			continue
		}
		serial := new(big.Int)
		if _, ok := serial.SetString(row.SerialNumber, 16); !ok {
			continue
		}
		revokedAt := time.Now().UTC()
		if row.RevokedAt != nil {
			revokedAt = *row.RevokedAt
		}
		entries = append(entries, x509.RevocationListEntry{
			SerialNumber: serial, RevocationTime: revokedAt,
		})
	}
	return s.certs.SignCRL(entries, time.Now().UTC().Add(24*time.Hour))
}

// CertificateStatus 是节点客户端证书的可查询状态（issue #30）。
type CertificateStatus struct {
	// CAConfigured 报告控制面是否配置了签发 CA（false 时从未签发、无法出 CRL）。
	CAConfigured bool `json:"ca_configured"`
	// Serial 最近一次签发的证书序列号（hex；空 = 从未签发）。
	Serial    string     `json:"serial,omitempty"`
	NotBefore *time.Time `json:"not_before,omitempty"`
	NotAfter  *time.Time `json:"not_after,omitempty"`
	Revoked   bool       `json:"revoked"`
	RevokedAt *time.Time `json:"revoked_at,omitempty"`
	// Active = 未吊销且未过期。过期证书由 TLS 层自然拒绝（Go 校验证书
	// 有效期），不改写状态行——「过期自动失效」即此语义。
	Active bool `json:"active"`
}

// CertificateStatus 查询节点证书状态（issue #30 判据 3「可查」）：项目可见性
// 与详情接口一致（visibleAgent）。
func (s *Service) CertificateStatus(ctx context.Context, operator *model.User, agentID uint64) (*CertificateStatus, error) {
	if _, err := s.visibleAgent(ctx, operator, agentID); err != nil {
		return nil, err
	}
	status := &CertificateStatus{CAConfigured: s.certs != nil}
	row, err := s.certRepo.GetLatestByAgent(ctx, agentID)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return status, nil
		}
		return nil, wrapDBError(err)
	}
	notBefore, notAfter := row.NotBefore, row.NotAfter
	status.Serial = row.SerialNumber
	status.NotBefore = &notBefore
	status.NotAfter = &notAfter
	status.Revoked = row.RevokedAt != nil
	if row.RevokedAt != nil {
		revokedAt := *row.RevokedAt
		status.RevokedAt = &revokedAt
	}
	status.Active = !status.Revoked && time.Now().UTC().Before(row.NotAfter)
	return status, nil
}

// RevokeCertificate 吊销节点客户端证书（issue #30 判据 1，幂等）：把该节点
// 全部未吊销证书写入 CRL 并使 CRLVerifier 缓存代际失效——下一次 TLS 握手
// 即拒绝该证书（blocked 节点的自动吊销走同一代际路径）。无活跃证书时重复
// 调用同样成功；返回吊销后的可查询状态。需要项目管理员（未分配节点仅超管）。
func (s *Service) RevokeCertificate(ctx context.Context, operator *model.User, agentID uint64) (*CertificateStatus, error) {
	agent, err := s.loadAgent(ctx, agentID)
	if err != nil {
		return nil, err
	}
	if err := s.requireAgentAdmin(ctx, operator, agent); err != nil {
		return nil, err
	}
	if s.certs == nil {
		return nil, apperrors.BadRequest("agent certificate authority is not configured")
	}
	if err := s.certRepo.RevokeByAgent(ctx, agentID); err != nil {
		return nil, wrapDBError(err)
	}
	s.bumpCertGeneration()
	return s.CertificateStatus(ctx, operator, agentID)
}

// enforceAllowlist 在存在注册 allowlist 时按 uuid/ip/mac 匹配；无 allowlist 不限制。
func (s *Service) enforceAllowlist(ctx context.Context, in RegisterInput) error {
	patterns, err := dao.NewAllowlistRepository().ListAll(ctx)
	if err != nil || len(patterns) == 0 {
		return nil
	}
	for _, row := range patterns {
		for _, value := range []string{in.AgentUUID, in.IP, in.MAC} {
			if value == "" {
				continue
			}
			if ok, err := path.Match(row.Pattern, value); err == nil && ok {
				return nil
			}
			if row.Pattern == value {
				return nil
			}
		}
	}
	return apperrors.Forbidden("agent is not in the registration allowlist")
}
