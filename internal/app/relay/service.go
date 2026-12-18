// Package relay 是中继节点配置的领域服务（r31）：
//
//   - 控制台「中继管理」页面的 CRUD：节点绑定一台 agent，配置层级前缀
//     node_id、监听地址、上游链路、暴露服务白名单、入口转发与限额/TLS；
//   - 下发（Apply）：把节点配置渲染成 relay 插件清单 YAML（顶层 relay: 段），
//     通过既有 plugin_action 的 configure 动作下发到绑定 agent（写回插件
//     清单并重启 agent），节点侧由 manage-agent 的 relay daemon 插件生效；
//   - 默认关：enabled 默认 false，显式开启才在插件清单里 write enable: true。
package relay

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
	"gorm.io/gorm"

	agentapp "github.com/tuxbuddy/manage-service/internal/app/agent"
	auditsvc "github.com/tuxbuddy/manage-service/internal/app/audit"
	opssvc "github.com/tuxbuddy/manage-service/internal/app/ops"
	projectsvc "github.com/tuxbuddy/manage-service/internal/app/project"
	"github.com/tuxbuddy/manage-service/internal/conf"
	apperrors "github.com/tuxbuddy/manage-service/internal/pkg/errors"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// 限额缺省值（与 plugins/relay/config 保持同一口径）。
const (
	DefaultMaxStreams    = 1024
	DefaultHopLimit      = 16
	DefaultOpenTimeoutMs = 5000
	// DefaultTelemetryPushInterval 是运行态指标上报默认周期（与 relay 插件配置同口径）。
	DefaultTelemetryPushInterval = "60s"
	// PluginName 是 manage-agent 侧中继插件的清单名。
	PluginName = "relay"
	// CertSourceManual / CertSourceControlPlane 是中继节点 TLS 证书来源。
	CertSourceManual       = "manual"
	CertSourceControlPlane = "control_plane"
	// DefaultCertTTL 是控制面签发中继节点证书的默认有效期（短有效期，7 天）。
	DefaultCertTTL = 168 * time.Hour
	// ControlPlaneTLSDir 是控制面签发模式下 agent 落盘证书的默认目录
	// （实际以 agent 自身 data_dir 为准，agent 下发时会重写清单 TLS 路径）。
	ControlPlaneTLSDir = "/opt/manage-agent/data/relay/tls"
	// certRenewWindowRatio 证书剩余有效期低于总有效期 1/3 时进入续签窗口。
	certRenewWindowRatio = 3
)

// Telemetry 是运行态指标上报配置（relay.* 指标经插件 SDK 上报，默认关闭）。
type Telemetry struct {
	Enabled      bool   `json:"enabled" yaml:"enabled"`
	PushInterval string `json:"push_interval" yaml:"push_interval"`
}

// Link 是一条到对端节点的隧道链路（dial: self=本节点出站；peer=对端出站）。
// Priority 用于同一父 peer_id 多条链路（main/backup，0 最高，默认 0，需 ha.enabled=true）。
type Link struct {
	PeerID   string `json:"peer_id" yaml:"peer_id"`
	Addr     string `json:"addr" yaml:"addr"`
	Dial     string `json:"dial" yaml:"dial"`
	Priority int    `json:"priority,omitempty" yaml:"priority,omitempty"`
}

// HA 是双上游主备配置（manage-agent#104）：默认关闭；开启后允许同一父 peer_id 多条链路，
// priority 数值越小越优先；failback 默认 false（主恢复后不自动回切）。
type HA struct {
	Enabled  bool `json:"enabled" yaml:"enabled"`
	Failback bool `json:"failback" yaml:"failback"`
}

// Expose 是端点服务白名单项（服务名 → 本地地址 + 来源 ACL）。
type Expose struct {
	Name      string   `json:"name" yaml:"name"`
	Addr      string   `json:"addr" yaml:"addr"`
	AllowFrom []string `json:"allow_from" yaml:"allow_from,omitempty"`
	// E2E 为 true 时该服务要求 A↔D 内层 TLS 加密（需 e2e.enabled=true 且入口一致）。
	E2E bool `json:"e2e,omitempty" yaml:"e2e,omitempty"`
}

// Ingress 是入口本地端口转发项。
type Ingress struct {
	Listen  string `json:"listen" yaml:"listen"`
	Target  string `json:"target" yaml:"target"`
	Service string `json:"service" yaml:"service"`
	// E2E 为 true 时该入口转发使用 A↔D 内层 TLS 加密（需 e2e.enabled=true）。
	E2E bool `json:"e2e,omitempty" yaml:"e2e,omitempty"`
}

// Limits 是节点限额。
type Limits struct {
	MaxStreams    int `json:"max_streams" yaml:"max_streams"`
	HopLimit      int `json:"hop_limit" yaml:"hop_limit"`
	OpenTimeoutMs int `json:"open_timeout_ms" yaml:"open_timeout_ms"`
	// BandwidthMbps 是节点级总带宽上限（Mbps，0=不限，manage-agent#105）。
	BandwidthMbps float64 `json:"bandwidth_mbps" yaml:"bandwidth_mbps,omitempty"`
	// IdleTimeoutMs 是单代理 stream 空闲超时毫秒（0=关闭，manage-agent#105）。
	IdleTimeoutMs int `json:"idle_timeout_ms" yaml:"idle_timeout_ms,omitempty"`
}

// TLS 是逐跳 mTLS 的证书配置（manual 三项同时配置才启用；control_plane
// 由控制面签发并经 agent 落盘后重写路径）。
type TLS struct {
	CertSource     string `json:"cert_source" yaml:"cert_source,omitempty"`
	CAFile         string `json:"ca_file" yaml:"ca_file"`
	CertFile       string `json:"cert_file" yaml:"cert_file"`
	KeyFile        string `json:"key_file" yaml:"key_file"`
	ServerName     string `json:"server_name" yaml:"server_name"`
	VerifyIdentity bool   `json:"verify_identity" yaml:"verify_identity,omitempty"`
	CRLFile        string `json:"crl_file" yaml:"crl_file,omitempty"`
}

// E2ETLS 是 A↔D 内层 TLS 1.3 双向认证证书配置（手工路径；与 relay 插件同口径）。
type E2ETLS struct {
	CAFile     string `json:"ca_file" yaml:"ca_file"`
	CertFile   string `json:"cert_file" yaml:"cert_file"`
	KeyFile    string `json:"key_file" yaml:"key_file"`
	ServerName string `json:"server_name" yaml:"server_name"`
}

// E2E 是端到端内层加密总开关与证书配置（默认关闭；关闭时清单不渲染 e2e 段）。
type E2E struct {
	Enabled bool   `json:"enabled" yaml:"enabled"`
	TLS     E2ETLS `json:"tls" yaml:"tls"`
}

// NodeInput 是创建/更新中继节点的入参。
type NodeInput struct {
	AgentID   uint64    `json:"agent_id"`
	Name      string    `json:"name"`
	NodeID    string    `json:"node_id"`
	Enabled   *bool     `json:"enabled"`
	Listen    string    `json:"listen"`
	Links     []Link    `json:"links"`
	Expose    []Expose  `json:"expose"`
	Ingress   []Ingress `json:"ingress"`
	Limits    Limits    `json:"limits"`
	TLS       TLS       `json:"tls"`
	Telemetry Telemetry `json:"telemetry"`
	E2E       E2E       `json:"e2e"`
	HA        HA        `json:"ha"`
}

// PluginState 是节点上 relay 插件的最近清单快照（来自 instance_plugins）。
type PluginState struct {
	Reported    bool       `json:"reported"`
	Status      string     `json:"status,omitempty"`
	Running     bool       `json:"running"`
	Enabled     bool       `json:"enabled"`
	PID         int        `json:"pid,omitempty"`
	LastMessage string     `json:"last_message,omitempty"`
	CollectedAt *time.Time `json:"collected_at,omitempty"`
}

// View 是中继节点配置的对外视图（含绑定主机信息与插件运行态）。
type View struct {
	ID              uint64      `json:"id"`
	ProjectID       uint64      `json:"project_id"`
	AgentID         uint64      `json:"agent_id"`
	AgentHostname   string      `json:"agent_hostname,omitempty"`
	AgentIP         string      `json:"agent_ip,omitempty"`
	Name            string      `json:"name"`
	NodeID          string      `json:"node_id"`
	Enabled         bool        `json:"enabled"`
	Listen          string      `json:"listen"`
	Links           []Link      `json:"links"`
	Expose          []Expose    `json:"expose"`
	Ingress         []Ingress   `json:"ingress"`
	Limits          Limits      `json:"limits"`
	TLS             TLS         `json:"tls"`
	Telemetry       Telemetry   `json:"telemetry"`
	E2E             E2E         `json:"e2e"`
	HA              HA          `json:"ha"`
	LastApplyTaskID uint64      `json:"last_apply_task_id"`
	LastAppliedAt   *time.Time  `json:"last_applied_at,omitempty"`
	CreatedAt       time.Time   `json:"created_at"`
	UpdatedAt       time.Time   `json:"updated_at"`
	Plugin          PluginState `json:"plugin"`
}

// Service 是中继节点配置领域服务。
type Service struct {
	nodes          *dao.RelayNodeRepository
	agents         *dao.AgentRepository
	inventory      *dao.InventoryRepository
	relayCerts     *dao.RelayCertificateRepository
	aclRules       *dao.RelayACLRuleRepository
	openEvents     *dao.RelayOpenEventRepository
	ingressCfg     *dao.RelayIngressConfigRepository
	ingress        *ingressState
	agent          *agentapp.Service
	projects       *projectsvc.Service
	ops            *opssvc.Service
	audit          *auditsvc.Service
	certEnabled    bool
	certTTL        time.Duration
	aclEnabled     bool
	auditEnabled   bool
	auditRetDays   int
	ingressEnabled bool
	now            func() time.Time
}

// NewService 构造真实依赖集合（经 app/services 单点装载）。
// agentSvc 复用全局 agent CA（证书签发与 CRL 汇总，manage-service#81）。
func NewService(agentSvc *agentapp.Service) *Service {
	certEnabled := false
	certTTL := DefaultCertTTL
	aclEnabled, auditEnabled, ingressEnabled := false, false, false
	auditRetDays := DefaultAuditRetentionDays
	if conf.GlobalConfig != nil {
		certEnabled = conf.GlobalConfig.Relay.CertIssuanceEnabled
		if conf.GlobalConfig.Relay.CertTTLHours > 0 {
			certTTL = time.Duration(conf.GlobalConfig.Relay.CertTTLHours) * time.Hour
		}
		aclEnabled = conf.GlobalConfig.Relay.ACLEnabled
		auditEnabled = conf.GlobalConfig.Relay.AuditEnabled
		ingressEnabled = conf.GlobalConfig.Relay.IngressEnabled
		if conf.GlobalConfig.Relay.AuditRetentionDays > 0 {
			auditRetDays = conf.GlobalConfig.Relay.AuditRetentionDays
		}
	}
	if agentSvc == nil {
		agentSvc = agentapp.NewService()
	}
	return &Service{
		nodes:          dao.NewRelayNodeRepository(),
		agents:         dao.NewAgentRepository(),
		inventory:      dao.NewInventoryRepository(),
		relayCerts:     dao.NewRelayCertificateRepository(),
		aclRules:       dao.NewRelayACLRuleRepository(),
		openEvents:     dao.NewRelayOpenEventRepository(),
		ingressCfg:     dao.NewRelayIngressConfigRepository(),
		ingress:        newIngressState(),
		agent:          agentSvc,
		projects:       projectsvc.NewService(),
		ops:            opssvc.NewService(),
		audit:          auditsvc.NewService(),
		certEnabled:    certEnabled,
		certTTL:        certTTL,
		aclEnabled:     aclEnabled,
		auditEnabled:   auditEnabled,
		auditRetDays:   auditRetDays,
		ingressEnabled: ingressEnabled,
		now:            func() time.Time { return time.Now().UTC() },
	}
}

// ---- 查询 ----

// List 列出项目内全部中继节点（含绑定主机与插件运行态）。
func (s *Service) List(ctx context.Context, operator *model.User, projectID uint64) ([]*View, error) {
	if _, err := s.projects.Get(ctx, operator, projectID); err != nil {
		return nil, err
	}
	rows, err := s.nodes.ListByProject(ctx, projectID)
	if err != nil {
		return nil, apperrors.WrapDB(err)
	}
	if len(rows) == 0 {
		return []*View{}, nil
	}
	ids := make([]uint64, 0, len(rows))
	for _, row := range rows {
		ids = append(ids, row.AgentID)
	}
	agents, err := s.agents.GetByIDs(ctx, ids)
	if err != nil {
		return nil, apperrors.WrapDB(err)
	}
	plugins, err := s.inventory.ListPluginsByAgents(ctx, ids)
	if err != nil {
		return nil, apperrors.WrapDB(err)
	}
	pluginByAgent := map[uint64]*model.InstancePlugin{}
	for _, p := range plugins {
		if p.Name == PluginName {
			pluginByAgent[p.AgentID] = p
		}
	}
	views := make([]*View, 0, len(rows))
	for _, row := range rows {
		view, err := s.toView(row, agents[row.AgentID], pluginByAgent[row.AgentID])
		if err != nil {
			return nil, err
		}
		views = append(views, view)
	}
	return views, nil
}

// Get 返回单个中继节点详情（按所属项目鉴权可见性）。
func (s *Service) Get(ctx context.Context, operator *model.User, nodeID uint64) (*View, error) {
	row, err := s.load(ctx, nodeID)
	if err != nil {
		return nil, err
	}
	if _, err := s.projects.Get(ctx, operator, row.ProjectID); err != nil {
		return nil, err
	}
	return s.buildView(ctx, row)
}

func (s *Service) buildView(ctx context.Context, row *model.RelayNode) (*View, error) {
	agent, _ := s.agents.GetByID(ctx, row.AgentID)
	var plugin *model.InstancePlugin
	rows, err := s.inventory.ListPlugins(ctx, row.AgentID)
	if err == nil {
		for _, item := range rows {
			if item.Name == PluginName {
				plugin = item
				break
			}
		}
	}
	return s.toView(row, agent, plugin)
}

// ---- 写入 ----

// Create 在项目内创建中继节点配置（项目管理员）。
func (s *Service) Create(ctx context.Context, operator *model.User,
	projectID uint64, in NodeInput,
) (*View, error) {
	if err := s.requireProjectAdmin(ctx, operator, projectID); err != nil {
		return nil, err
	}
	agent, err := s.loadAgent(ctx, in.AgentID)
	if err != nil {
		return nil, err
	}
	if agent.ProjectID != projectID {
		return nil, apperrors.BadRequest("agent does not belong to this project")
	}
	norm, err := normalizeInput(in, false, s.certEnabled)
	if err != nil {
		return nil, err
	}
	if err := s.checkConflicts(ctx, 0, agent.ID, norm.NodeID); err != nil {
		return nil, err
	}
	now := s.now()
	row := &model.RelayNode{
		ProjectID: projectID,
		AgentID:   agent.ID,
		Name:      norm.Name,
		NodeID:    norm.NodeID,
		Enabled:   norm.EnabledValue,
		Listen:    norm.Listen,
		CreatedAt: now,
		UpdatedAt: now,
	}
	if err := fillJSONColumns(row, norm); err != nil {
		return nil, err
	}
	if err := s.nodes.Create(ctx, row); err != nil {
		return nil, apperrors.WrapDB(err)
	}
	s.auditNode(ctx, operator, "create", row, 200)
	return s.buildView(ctx, row)
}

// Update 更新中继节点配置并清空最近下发记录（配置已变更，需重新下发）。
func (s *Service) Update(ctx context.Context, operator *model.User,
	nodeID uint64, in NodeInput,
) (*View, error) {
	row, err := s.load(ctx, nodeID)
	if err != nil {
		return nil, err
	}
	if err := s.requireProjectAdmin(ctx, operator, row.ProjectID); err != nil {
		return nil, err
	}
	agent, err := s.loadAgent(ctx, in.AgentID)
	if err != nil {
		return nil, err
	}
	if agent.ProjectID != row.ProjectID {
		return nil, apperrors.BadRequest("agent does not belong to this project")
	}
	norm, err := normalizeInput(in, true, s.certEnabled)
	if err != nil {
		return nil, err
	}
	enabled := row.Enabled
	if norm.Enabled != nil {
		enabled = *norm.Enabled
	}
	if enabled && len(norm.Links) == 0 && len(norm.Ingress) == 0 && len(norm.Expose) == 0 {
		return nil, apperrors.BadRequest("enabled relay node requires at least one of links, ingress or expose")
	}
	if err := s.checkConflicts(ctx, row.ID, agent.ID, norm.NodeID); err != nil {
		return nil, err
	}
	if oldParsed, parseErr := nodeFromModel(row); parseErr == nil {
		oldNodeID := row.NodeID
		switch {
		case oldNodeID != norm.NodeID:
			s.revokeActiveCertificates(ctx, operator, row, "node_id_changed")
		case oldParsed.TLS.CertSource == CertSourceControlPlane && norm.TLS.CertSource != CertSourceControlPlane:
			s.revokeActiveCertificates(ctx, operator, row, "cert_source_changed")
		}
	}
	row.AgentID = agent.ID
	row.Name = norm.Name
	row.NodeID = norm.NodeID
	row.Enabled = enabled
	row.Listen = norm.Listen
	row.LastApplyTaskID = 0
	row.LastAppliedAt = nil
	row.UpdatedAt = s.now()
	if err := fillJSONColumns(row, norm); err != nil {
		return nil, err
	}
	if err := s.nodes.Save(ctx, row); err != nil {
		return nil, apperrors.WrapDB(err)
	}
	s.auditNode(ctx, operator, "update", row, 200)
	return s.buildView(ctx, row)
}

// Delete 删除中继节点配置（不影响节点上已安装的 relay 插件）。
func (s *Service) Delete(ctx context.Context, operator *model.User, nodeID uint64) error {
	row, err := s.load(ctx, nodeID)
	if err != nil {
		return err
	}
	if err := s.requireProjectAdmin(ctx, operator, row.ProjectID); err != nil {
		return err
	}
	s.revokeActiveCertificates(ctx, operator, row, "node_deleted")
	if err := s.nodes.Delete(ctx, row.ID); err != nil {
		return apperrors.WrapDB(err)
	}
	s.auditNode(ctx, operator, "delete", row, 200)
	return nil
}

// Apply 把节点配置渲染成 relay 插件清单并通过 plugin_action configure
// 下发到绑定 agent（写回插件清单 + 重启 agent 生效）。
func (s *Service) Apply(ctx context.Context, operator *model.User, nodeID uint64) (*opssvc.View, error) {
	row, err := s.load(ctx, nodeID)
	if err != nil {
		return nil, err
	}
	if err := s.requireProjectAdmin(ctx, operator, row.ProjectID); err != nil {
		return nil, err
	}
	var cert *model.RelayCertificate
	parsed, parseErr := nodeFromModel(row)
	if parseErr != nil {
		return nil, parseErr
	}
	if parsed.TLS.CertSource == CertSourceControlPlane {
		if err := s.requireCertIssuanceEnabled(); err != nil {
			return nil, err
		}
		cert, _, err = s.ensureCertificateForApply(ctx, operator, row)
		if err != nil {
			return nil, err
		}
	}
	return s.dispatchConfigure(ctx, operator, row, cert)
}

// RenderManifest 把节点配置渲染为 relay 插件清单 YAML（含顶层 relay: 段）。
// 下发与页面预览共用同一份实现，保证「看到的」就是「下发的」。
func (s *Service) RenderManifest(row *model.RelayNode) (string, error) {
	return s.renderManifest(context.Background(), row)
}

func (s *Service) renderManifest(ctx context.Context, row *model.RelayNode) (string, error) {
	parsed, err := nodeFromModel(row)
	if err != nil {
		return "", err
	}
	// 控制面签发模式：清单中的路径为 agent 默认 data_dir 下的落盘路径；
	// agent 收到证书包后会按自身 data_dir 重写为实际绝对路径再合并写回。
	if parsed.TLS.CertSource == CertSourceControlPlane {
		parsed.TLS.CAFile = ControlPlaneTLSDir + "/ca.crt"
		parsed.TLS.CertFile = ControlPlaneTLSDir + "/relay.crt"
		parsed.TLS.KeyFile = ControlPlaneTLSDir + "/relay.key"
		parsed.TLS.CRLFile = ControlPlaneTLSDir + "/crl.pem"
	}
	manifest := manifestDoc{
		Name:             PluginName,
		Enable:           row.Enabled,
		Mode:             "daemon",
		RunOnBoot:        true,
		ShutdownGraceSec: 10,
		Relay: manifestRelay{
			Enabled:   row.Enabled,
			NodeID:    parsed.NodeID,
			Listen:    parsed.Listen,
			Links:     parsed.Links,
			TLS:       parsed.TLS,
			Expose:    parsed.Expose,
			Ingress:   parsed.Ingress,
			Limits:    parsed.Limits,
			Telemetry: parsed.Telemetry,
		},
	}
	// ha 默认关闭时不渲染 ha 段，保持关闭态清单与旧版逐字节一致。
	if parsed.HA.Enabled {
		manifest.Relay.HA = &manifestHA{Enabled: true, Failback: parsed.HA.Failback}
	}
	// e2e 默认关闭时不渲染 e2e 段，保持关闭态清单与旧版逐字节一致。
	if parsed.E2E.Enabled {
		manifest.Relay.E2E = &manifestE2E{Enabled: true, TLS: parsed.E2E.TLS}
	}
	// ACL/审计开关关闭时不渲染对应段，保持与 r32 清单逐字节一致。
	if s.aclEnabled {
		rules, lerr := s.aclRules.ListByProject(ctx, row.ProjectID)
		if lerr != nil {
			return "", apperrors.WrapDB(lerr)
		}
		acl := &manifestACL{Enabled: true, Rules: []manifestACLRule{}}
		for _, rule := range rules {
			if rule == nil || !rule.Enabled {
				continue
			}
			acl.Rules = append(acl.Rules, manifestACLRule{
				SourcePrefix: rule.SourcePrefix, TargetPrefix: rule.TargetPrefix,
				Services: decodeACLServices(rule.ServicesJSON), Action: rule.Action, Enabled: true,
			})
		}
		manifest.Relay.ACL = acl
	}
	if s.auditEnabled {
		manifest.Relay.Audit = &manifestAudit{Enabled: true}
	}
	if manifest.Relay.Links == nil {
		manifest.Relay.Links = []Link{}
	}
	if manifest.Relay.Expose == nil {
		manifest.Relay.Expose = []Expose{}
	}
	if manifest.Relay.Ingress == nil {
		manifest.Relay.Ingress = []Ingress{}
	}
	out, err := yaml.Marshal(&manifest)
	if err != nil {
		return "", apperrors.InternalError("render relay manifest failed")
	}
	return string(out), nil
}

// YAML 是页面预览端点：返回与 Apply 完全一致的清单 YAML。
func (s *Service) YAML(ctx context.Context, operator *model.User, nodeID uint64) (string, error) {
	row, err := s.load(ctx, nodeID)
	if err != nil {
		return "", err
	}
	if _, err := s.projects.Get(ctx, operator, row.ProjectID); err != nil {
		return "", err
	}
	return s.renderManifest(ctx, row)
}

// ---- 内部辅助 ----

func (s *Service) load(ctx context.Context, nodeID uint64) (*model.RelayNode, error) {
	row, err := s.nodes.GetByID(ctx, nodeID)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, apperrors.NotFound("relay node not found")
		}
		return nil, apperrors.WrapDB(err)
	}
	return row, nil
}

func (s *Service) loadAgent(ctx context.Context, agentID uint64) (*model.Agent, error) {
	if agentID == 0 {
		return nil, apperrors.BadRequest("agent_id is required")
	}
	agent, err := s.agents.GetByID(ctx, agentID)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, apperrors.BadRequest("agent not found")
		}
		return nil, apperrors.WrapDB(err)
	}
	return agent, nil
}

func (s *Service) requireProjectAdmin(ctx context.Context, operator *model.User, projectID uint64) error {
	if operator == nil {
		return apperrors.Unauthorized("login required")
	}
	if _, err := s.projects.Get(ctx, operator, projectID); err != nil {
		return err
	}
	role, err := s.projects.AccessRole(ctx, operator, projectID)
	if err != nil {
		return err
	}
	if role != projectsvc.GlobalRole && role != model.ProjectRoleAdmin {
		return apperrors.Forbidden("project admin required")
	}
	return nil
}

func (s *Service) checkConflicts(ctx context.Context, selfID, agentID uint64, nodeID string) error {
	if existing, err := s.nodes.GetByAgentID(ctx, agentID); err == nil && existing.ID != selfID {
		return apperrors.Conflict("agent already has a relay node")
	} else if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		return apperrors.WrapDB(err)
	}
	if existing, err := s.nodes.GetByNodeID(ctx, nodeID); err == nil && existing.ID != selfID {
		return apperrors.Conflict(fmt.Sprintf("node_id %q is already used by %q", nodeID, existing.Name))
	} else if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		return apperrors.WrapDB(err)
	}
	return nil
}

func (s *Service) auditNode(ctx context.Context, operator *model.User, action string,
	row *model.RelayNode, status int,
) {
	detail, _ := json.Marshal(map[string]any{
		"human":         fmt.Sprintf("relay node %s: %s (%s)", action, row.Name, row.NodeID),
		"relay_id":      row.ID,
		"project_id":    row.ProjectID,
		"agent_id":      row.AgentID,
		"name":          row.Name,
		"node_id":       row.NodeID,
		"enabled":       row.Enabled,
		"result_action": action,
	})
	var uid uint64
	username := ""
	if operator != nil {
		uid = operator.ID
		username = operator.Username
	}
	s.audit.Record(ctx, auditsvc.Entry{
		UserID: uid, Username: username,
		Action: model.AuditActionWrite, Method: "POST",
		Path: "/api/v1/relay/nodes/" + action, ModuleID: "relay",
		ResourceType: "relay_node", ResourceID: fmt.Sprintf("%d", row.ID),
		Status: status, Detail: string(detail),
	})
}

// ---- 校验与序列化 ----

// normalizedInput 是补齐缺省后的入参（Enabled 保留指针语义：nil = 未提供）。
type normalizedInput struct {
	AgentID      uint64
	Name         string
	NodeID       string
	Enabled      *bool
	EnabledValue bool
	Listen       string
	Links        []Link
	Expose       []Expose
	Ingress      []Ingress
	Limits       Limits
	TLS          TLS
	Telemetry    Telemetry
	E2E          E2E
	HA           HA
}

func normalizeInput(in NodeInput, isUpdate bool, certIssuanceEnabled bool) (normalizedInput, error) {
	out := normalizedInput{
		AgentID: in.AgentID,
		Name:    strings.TrimSpace(in.Name),
		NodeID:  strings.TrimSpace(in.NodeID),
		Listen:  strings.TrimSpace(in.Listen),
		Enabled: in.Enabled,
	}
	if out.Enabled != nil {
		out.EnabledValue = *out.Enabled
	}
	if out.Name == "" {
		return out, apperrors.BadRequest("name is required")
	}
	if len(out.Name) > 128 {
		return out, apperrors.BadRequest("name is too long (max 128 bytes)")
	}
	if err := validatePrefix(out.NodeID); err != nil {
		return out, apperrors.BadRequest("node_id: " + err.Error())
	}
	if out.Listen != "" {
		if err := validateHostPort(out.Listen); err != nil {
			return out, apperrors.BadRequest("listen: " + err.Error())
		}
	}

	// ha：默认关闭；关闭时 clear failback，保持与旧版等价的零值视图/清单。
	out.HA = HA{Enabled: in.HA.Enabled, Failback: in.HA.Failback}
	if !out.HA.Enabled {
		out.HA.Failback = false
	}

	// links
	type seenPeerInfo struct {
		dial       string
		priorities map[int]bool
	}
	seenPeer := map[string]*seenPeerInfo{}
	for i := range in.Links {
		link := Link{
			PeerID:   strings.TrimSpace(in.Links[i].PeerID),
			Addr:     strings.TrimSpace(in.Links[i].Addr),
			Dial:     strings.ToLower(strings.TrimSpace(in.Links[i].Dial)),
			Priority: in.Links[i].Priority,
		}
		if link.Dial == "" {
			link.Dial = "self"
		}
		if err := validatePrefix(link.PeerID); err != nil {
			return out, apperrors.BadRequest(fmt.Sprintf("links[%d].peer_id: %v", i, err))
		}
		if link.PeerID == out.NodeID {
			return out, apperrors.BadRequest(fmt.Sprintf("links[%d].peer_id must differ from node_id", i))
		}
		if !isPrefix(link.PeerID, out.NodeID) && !isPrefix(out.NodeID, link.PeerID) {
			return out, apperrors.BadRequest(fmt.Sprintf("links[%d].peer_id must be an ancestor or descendant of node_id", i))
		}
		if link.Priority < 0 {
			return out, apperrors.BadRequest(fmt.Sprintf("links[%d].priority must be >= 0", i))
		}
		switch link.Dial {
		case "self":
			if link.Addr == "" {
				return out, apperrors.BadRequest(fmt.Sprintf("links[%d].addr is required when dial=self", i))
			}
			if err := validateHostPort(link.Addr); err != nil {
				return out, apperrors.BadRequest(fmt.Sprintf("links[%d].addr: %v", i, err))
			}
		case "peer":
			if link.Addr != "" {
				if err := validateHostPort(link.Addr); err != nil {
					return out, apperrors.BadRequest(fmt.Sprintf("links[%d].addr: %v", i, err))
				}
			}
		default:
			return out, apperrors.BadRequest(fmt.Sprintf("links[%d].dial must be self or peer", i))
		}
		if prev, ok := seenPeer[link.PeerID]; ok {
			if !out.HA.Enabled {
				return out, apperrors.BadRequest(fmt.Sprintf("links[%d]: duplicate peer_id %q", i, link.PeerID))
			}
			if link.PeerID == out.NodeID || !isPrefix(link.PeerID, out.NodeID) {
				return out, apperrors.BadRequest(fmt.Sprintf("links[%d]: duplicate peer_id %q is only allowed for upstream parent links", i, link.PeerID))
			}
			if prev.dial != "self" || link.Dial != "self" {
				return out, apperrors.BadRequest(fmt.Sprintf("links[%d]: duplicate peer_id %q requires dial=self", i, link.PeerID))
			}
			if prev.priorities[link.Priority] {
				return out, apperrors.BadRequest(fmt.Sprintf("links[%d]: duplicate peer_id %q with same priority %d", i, link.PeerID, link.Priority))
			}
			prev.priorities[link.Priority] = true
			out.Links = append(out.Links, link)
			continue
		}
		seenPeer[link.PeerID] = &seenPeerInfo{dial: link.Dial, priorities: map[int]bool{link.Priority: true}}
		out.Links = append(out.Links, link)
	}

	// expose
	seenService := map[string]bool{}
	for i := range in.Expose {
		item := Expose{
			Name: strings.TrimSpace(in.Expose[i].Name),
			Addr: strings.TrimSpace(in.Expose[i].Addr),
			E2E:  in.Expose[i].E2E,
		}
		if item.Name == "" {
			return out, apperrors.BadRequest(fmt.Sprintf("expose[%d].name is required", i))
		}
		if seenService[item.Name] {
			return out, apperrors.BadRequest(fmt.Sprintf("expose[%d]: duplicate service %q", i, item.Name))
		}
		seenService[item.Name] = true
		if err := validateHostPort(item.Addr); err != nil {
			return out, apperrors.BadRequest(fmt.Sprintf("expose[%d].addr: %v", i, err))
		}
		for j, allowed := range in.Expose[i].AllowFrom {
			allowed = strings.TrimSpace(allowed)
			if err := validatePrefix(allowed); err != nil {
				return out, apperrors.BadRequest(fmt.Sprintf("expose[%d].allow_from[%d]: %v", i, j, err))
			}
			item.AllowFrom = append(item.AllowFrom, allowed)
		}
		out.Expose = append(out.Expose, item)
	}

	// ingress
	seenListen := map[string]bool{}
	for i := range in.Ingress {
		item := Ingress{
			Listen:  strings.TrimSpace(in.Ingress[i].Listen),
			Target:  strings.TrimSpace(in.Ingress[i].Target),
			Service: strings.TrimSpace(in.Ingress[i].Service),
			E2E:     in.Ingress[i].E2E,
		}
		if err := validateHostPort(item.Listen); err != nil {
			return out, apperrors.BadRequest(fmt.Sprintf("ingress[%d].listen: %v", i, err))
		}
		if seenListen[item.Listen] {
			return out, apperrors.BadRequest(fmt.Sprintf("ingress[%d]: duplicate listen %q", i, item.Listen))
		}
		seenListen[item.Listen] = true
		if err := validatePrefix(item.Target); err != nil {
			return out, apperrors.BadRequest(fmt.Sprintf("ingress[%d].target: %v", i, err))
		}
		if item.Service == "" {
			return out, apperrors.BadRequest(fmt.Sprintf("ingress[%d].service is required", i))
		}
		out.Ingress = append(out.Ingress, item)
	}

	// limits（缺省补齐；显式非法值拒绝）
	out.Limits = Limits{
		MaxStreams:    in.Limits.MaxStreams,
		HopLimit:      in.Limits.HopLimit,
		OpenTimeoutMs: in.Limits.OpenTimeoutMs,
		BandwidthMbps: in.Limits.BandwidthMbps,
		IdleTimeoutMs: in.Limits.IdleTimeoutMs,
	}
	if out.Limits.MaxStreams < 0 || out.Limits.HopLimit < 0 || out.Limits.OpenTimeoutMs < 0 ||
		out.Limits.BandwidthMbps < 0 || out.Limits.IdleTimeoutMs < 0 {
		return out, apperrors.BadRequest("limits must be non-negative")
	}
	if out.Limits.MaxStreams == 0 {
		out.Limits.MaxStreams = DefaultMaxStreams
	}
	if out.Limits.HopLimit == 0 {
		out.Limits.HopLimit = DefaultHopLimit
	}
	if out.Limits.OpenTimeoutMs == 0 {
		out.Limits.OpenTimeoutMs = DefaultOpenTimeoutMs
	}
	if out.Limits.HopLimit > 64 {
		return out, apperrors.BadRequest("limits.hop_limit must be <= 64")
	}
	if out.Limits.MaxStreams > 65535 {
		return out, apperrors.BadRequest("limits.max_streams must be <= 65535")
	}

	// tls：支持手工路径（三项全有或全无）或控制面签发（manage-service#81）。
	source := strings.ToLower(strings.TrimSpace(in.TLS.CertSource))
	if source == "" {
		source = CertSourceManual
	}
	if source != CertSourceManual && source != CertSourceControlPlane {
		return out, apperrors.BadRequest("tls.cert_source must be manual or control_plane")
	}
	out.TLS = TLS{
		CertSource:     source,
		CAFile:         strings.TrimSpace(in.TLS.CAFile),
		CertFile:       strings.TrimSpace(in.TLS.CertFile),
		KeyFile:        strings.TrimSpace(in.TLS.KeyFile),
		ServerName:     strings.TrimSpace(in.TLS.ServerName),
		VerifyIdentity: in.TLS.VerifyIdentity,
		CRLFile:        strings.TrimSpace(in.TLS.CRLFile),
	}
	if source == CertSourceControlPlane {
		if !certIssuanceEnabled {
			return out, apperrors.BadRequest("relay certificate issuance is disabled (RELAY_CA_ISSUE_ENABLED=false); use tls.cert_source=manual")
		}
		// 控制面签发模式下证书路径由 agent 落盘后写入清单，不保存手工路径。
		out.TLS.CAFile = ""
		out.TLS.CertFile = ""
		out.TLS.KeyFile = ""
		out.TLS.CRLFile = ""
	} else {
		tlsSet := 0
		for _, v := range []string{out.TLS.CAFile, out.TLS.CertFile, out.TLS.KeyFile} {
			if v != "" {
				tlsSet++
			}
		}
		if tlsSet != 0 && tlsSet != 3 {
			return out, apperrors.BadRequest("tls: ca_file, cert_file and key_file must all be set (mTLS)")
		}
		if out.TLS.VerifyIdentity && tlsSet == 0 {
			return out, apperrors.BadRequest("tls.verify_identity requires tls.ca_file, cert_file and key_file (mTLS)")
		}
	}

	// e2e：默认关闭；开启时内层 TLS 四项必填；条目 e2e=true 必须总开关开启（与插件 Validate 同口径）。
	out.E2E = E2E{
		Enabled: in.E2E.Enabled,
		TLS: E2ETLS{
			CAFile:     strings.TrimSpace(in.E2E.TLS.CAFile),
			CertFile:   strings.TrimSpace(in.E2E.TLS.CertFile),
			KeyFile:    strings.TrimSpace(in.E2E.TLS.KeyFile),
			ServerName: strings.TrimSpace(in.E2E.TLS.ServerName),
		},
	}
	if !out.E2E.Enabled {
		for i, item := range out.Expose {
			if item.E2E {
				return out, apperrors.BadRequest(fmt.Sprintf("expose[%d].e2e requires e2e.enabled=true", i))
			}
		}
		for i, item := range out.Ingress {
			if item.E2E {
				return out, apperrors.BadRequest(fmt.Sprintf("ingress[%d].e2e requires e2e.enabled=true", i))
			}
		}
		out.E2E.TLS = E2ETLS{}
	} else {
		if out.E2E.TLS.CAFile == "" || out.E2E.TLS.CertFile == "" || out.E2E.TLS.KeyFile == "" {
			return out, apperrors.BadRequest("e2e.tls: ca_file, cert_file and key_file must all be set")
		}
		if out.E2E.TLS.ServerName == "" {
			return out, apperrors.BadRequest("e2e.tls.server_name is required")
		}
	}

	// telemetry：默认关闭、周期默认 60s；显式配置周期必须是正时长（与 relay 插件 Validate 同口径）。
	out.Telemetry = Telemetry{
		Enabled:      in.Telemetry.Enabled,
		PushInterval: strings.TrimSpace(in.Telemetry.PushInterval),
	}
	if out.Telemetry.PushInterval == "" {
		out.Telemetry.PushInterval = DefaultTelemetryPushInterval
	}
	if d, err := time.ParseDuration(out.Telemetry.PushInterval); err != nil || d <= 0 {
		return out, apperrors.BadRequest("telemetry.push_interval: must be a positive duration (e.g. 60s)")
	}

	// 启用态必须至少有一种能力（与 relay 插件 Validate 同口径）；禁用态允许草稿。
	if !isUpdate && out.EnabledValue && len(out.Links) == 0 && len(out.Ingress) == 0 && len(out.Expose) == 0 {
		return out, apperrors.BadRequest("enabled relay node requires at least one of links, ingress or expose")
	}
	return out, nil
}

func validatePrefix(prefix string) error {
	if prefix == "" {
		return fmt.Errorf("prefix is required")
	}
	if prefix == "/" {
		return nil
	}
	if !strings.HasPrefix(prefix, "/") {
		return fmt.Errorf("prefix must start with /")
	}
	if strings.HasSuffix(prefix, "/") {
		return fmt.Errorf("prefix must not end with /")
	}
	if strings.Contains(prefix, "//") {
		return fmt.Errorf("prefix must not contain empty segment")
	}
	for _, seg := range strings.Split(prefix[1:], "/") {
		if seg == "" || seg == "." || seg == ".." {
			return fmt.Errorf("invalid segment %q", seg)
		}
		for _, r := range seg {
			allowed := (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') ||
				(r >= '0' && r <= '9') || r == '.' || r == '_' || r == '-'
			if !allowed {
				return fmt.Errorf("invalid character %q in segment %q", r, seg)
			}
		}
	}
	return nil
}

func validateHostPort(addr string) error {
	if addr == "" {
		return fmt.Errorf("address is required")
	}
	_, port, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("invalid host:port %q", addr)
	}
	if port == "" {
		return fmt.Errorf("port is required in %q", addr)
	}
	portNum, err := strconv.Atoi(port)
	if err != nil || portNum < 0 || portNum > 65535 {
		return fmt.Errorf("invalid port %q in %q", port, addr)
	}
	return nil
}

func isPrefix(parent, child string) bool {
	if parent == child {
		return true
	}
	if parent == "/" {
		return len(child) > 0 && child[0] == '/'
	}
	return len(child) > len(parent) && child[:len(parent)] == parent && child[len(parent)] == '/'
}

func fillJSONColumns(row *model.RelayNode, in normalizedInput) error {
	marshal := func(v any) (string, error) {
		raw, err := json.Marshal(v)
		if err != nil {
			return "", apperrors.InternalError("encode relay config failed")
		}
		return string(raw), nil
	}
	links := in.Links
	if links == nil {
		links = []Link{}
	}
	expose := in.Expose
	if expose == nil {
		expose = []Expose{}
	}
	ingress := in.Ingress
	if ingress == nil {
		ingress = []Ingress{}
	}
	var err error
	if row.LinksJSON, err = marshal(links); err != nil {
		return err
	}
	if row.ExposeJSON, err = marshal(expose); err != nil {
		return err
	}
	if row.IngressJSON, err = marshal(ingress); err != nil {
		return err
	}
	if row.LimitsJSON, err = marshal(in.Limits); err != nil {
		return err
	}
	if row.TLSJSON, err = marshal(in.TLS); err != nil {
		return err
	}
	if row.TelemetryJSON, err = marshal(in.Telemetry); err != nil {
		return err
	}
	if row.E2EJSON, err = marshal(in.E2E); err != nil {
		return err
	}
	if row.HAJSON, err = marshal(in.HA); err != nil {
		return err
	}
	return nil
}

// parsedNode 是 JSON 列解码后的节点配置（渲染 YAML / 视图共用）。
type parsedNode struct {
	NodeID    string
	Listen    string
	Links     []Link
	Expose    []Expose
	Ingress   []Ingress
	Limits    Limits
	TLS       TLS
	Telemetry Telemetry
	E2E       E2E
	HA        HA
}

func nodeFromModel(row *model.RelayNode) (parsedNode, error) {
	out := parsedNode{NodeID: row.NodeID, Listen: row.Listen,
		Links: []Link{}, Expose: []Expose{}, Ingress: []Ingress{},
		Limits: Limits{MaxStreams: DefaultMaxStreams, HopLimit: DefaultHopLimit,
			OpenTimeoutMs: DefaultOpenTimeoutMs},
		Telemetry: Telemetry{PushInterval: DefaultTelemetryPushInterval}}
	decode := func(raw string, target any) error {
		if strings.TrimSpace(raw) == "" {
			return nil
		}
		if err := json.Unmarshal([]byte(raw), target); err != nil {
			return apperrors.InternalError("corrupt relay node config data")
		}
		return nil
	}
	if err := decode(row.LinksJSON, &out.Links); err != nil {
		return out, err
	}
	if err := decode(row.ExposeJSON, &out.Expose); err != nil {
		return out, err
	}
	if err := decode(row.IngressJSON, &out.Ingress); err != nil {
		return out, err
	}
	if err := decode(row.LimitsJSON, &out.Limits); err != nil {
		return out, err
	}
	if err := decode(row.TLSJSON, &out.TLS); err != nil {
		return out, err
	}
	if err := decode(row.TelemetryJSON, &out.Telemetry); err != nil {
		return out, err
	}
	if err := decode(row.E2EJSON, &out.E2E); err != nil {
		return out, err
	}
	if err := decode(row.HAJSON, &out.HA); err != nil {
		return out, err
	}
	if strings.TrimSpace(out.Telemetry.PushInterval) == "" {
		out.Telemetry.PushInterval = DefaultTelemetryPushInterval
	}
	if strings.TrimSpace(out.TLS.CertSource) == "" {
		out.TLS.CertSource = CertSourceManual
	}
	if out.Links == nil {
		out.Links = []Link{}
	}
	if out.Expose == nil {
		out.Expose = []Expose{}
	}
	if out.Ingress == nil {
		out.Ingress = []Ingress{}
	}
	if out.Limits.MaxStreams == 0 {
		out.Limits.MaxStreams = DefaultMaxStreams
	}
	if out.Limits.HopLimit == 0 {
		out.Limits.HopLimit = DefaultHopLimit
	}
	if out.Limits.OpenTimeoutMs == 0 {
		out.Limits.OpenTimeoutMs = DefaultOpenTimeoutMs
	}
	return out, nil
}

func (s *Service) toView(row *model.RelayNode, agent *model.Agent, plugin *model.InstancePlugin) (*View, error) {
	parsed, err := nodeFromModel(row)
	if err != nil {
		return nil, err
	}
	view := &View{
		ID: row.ID, ProjectID: row.ProjectID, AgentID: row.AgentID,
		Name: row.Name, NodeID: row.NodeID, Enabled: row.Enabled, Listen: row.Listen,
		Links: parsed.Links, Expose: parsed.Expose, Ingress: parsed.Ingress,
		Limits: parsed.Limits, TLS: parsed.TLS, Telemetry: parsed.Telemetry,
		E2E: parsed.E2E, HA: parsed.HA,
		LastApplyTaskID: row.LastApplyTaskID, LastAppliedAt: row.LastAppliedAt,
		CreatedAt: row.CreatedAt, UpdatedAt: row.UpdatedAt,
	}
	if agent != nil {
		view.AgentHostname = agent.Hostname
		view.AgentIP = agent.IP
	}
	if plugin != nil {
		view.Plugin = PluginState{
			Reported:    true,
			Status:      plugin.Status,
			Running:     plugin.Running,
			Enabled:     plugin.Enabled,
			PID:         plugin.PID,
			LastMessage: plugin.LastMessage,
			CollectedAt: &plugin.CollectedAt,
		}
	}
	return view, nil
}

// manifestDoc / manifestRelay 是下发到 agent 的插件清单结构（与 relay.yaml 同形）。
type manifestDoc struct {
	Name             string        `yaml:"name"`
	Enable           bool          `yaml:"enable"`
	Mode             string        `yaml:"mode"`
	RunOnBoot        bool          `yaml:"run_on_boot"`
	ShutdownGraceSec int           `yaml:"shutdown_grace_sec"`
	Relay            manifestRelay `yaml:"relay"`
}

type manifestRelay struct {
	Enabled   bool           `yaml:"enabled"`
	NodeID    string         `yaml:"node_id"`
	Listen    string         `yaml:"listen,omitempty"`
	Links     []Link         `yaml:"links"`
	TLS       TLS            `yaml:"tls"`
	Expose    []Expose       `yaml:"expose"`
	Ingress   []Ingress      `yaml:"ingress"`
	Limits    Limits         `yaml:"limits"`
	Telemetry Telemetry      `yaml:"telemetry"`
	E2E       *manifestE2E   `yaml:"e2e,omitempty"`
	HA        *manifestHA    `yaml:"ha,omitempty"`
	ACL       *manifestACL   `yaml:"acl,omitempty"`
	Audit     *manifestAudit `yaml:"audit,omitempty"`
}

type manifestHA struct {
	Enabled  bool `yaml:"enabled"`
	Failback bool `yaml:"failback"`
}

type manifestE2E struct {
	Enabled bool   `yaml:"enabled"`
	TLS     E2ETLS `yaml:"tls"`
}

type manifestACL struct {
	Enabled bool              `yaml:"enabled"`
	Rules   []manifestACLRule `yaml:"rules,omitempty"`
}

type manifestACLRule struct {
	SourcePrefix string   `yaml:"source_prefix"`
	TargetPrefix string   `yaml:"target_prefix"`
	Services     []string `yaml:"services,omitempty"`
	Action       string   `yaml:"action"`
	Enabled      bool     `yaml:"enabled"`
}

type manifestAudit struct {
	Enabled bool `yaml:"enabled"`
}
