// manage-service 内置中继入口（manage-service#83）。
//
// 进程内轻量 relay 入口节点（协议兼容 manage-agent relay 插件）：项目级配置
// 保存后热重载（仅重启该项目的入口节点），HTTP 反代 API 通过入口节点 Dial
// 目标节点 service；ACL 规则复用 relay_acl_rules（deny 优先/默认拒绝），
// OPEN 审计直接写 relay_open_events（与节点上报审计同表同查询接口）。
package relay

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"gorm.io/gorm"

	"github.com/oekit/pkg/stringx"
	auditsvc "github.com/tuxbuddy/manage-service/internal/app/audit"
	apperrors "github.com/tuxbuddy/manage-service/internal/pkg/errors"
	"github.com/tuxbuddy/manage-service/internal/relayingress"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// DefaultIngressHopLimit 是 service 内置入口 OPEN 跳数上限。
const DefaultIngressHopLimit = 16

// IngressTLS 是内置入口的 mTLS 配置（复用 relay 手工证书模式；三项同配才启用）。
type IngressTLS struct {
	CAFile         string `json:"ca_file"`
	CertFile       string `json:"cert_file"`
	KeyFile        string `json:"key_file"`
	ServerName     string `json:"server_name"`
	VerifyIdentity bool   `json:"verify_identity"`
	CRLFile        string `json:"crl_file"`
}

// IngressInput 是保存项目级内置入口配置的入参。
type IngressInput struct {
	Enabled bool       `json:"enabled"`
	NodeID  string     `json:"node_id"`
	Listen  string     `json:"listen"`
	Links   []Link     `json:"links"`
	TLS     IngressTLS `json:"tls"`
}

// IngressView 是内置入口配置的对外视图。
type IngressView struct {
	ID        uint64     `json:"id"`
	ProjectID uint64     `json:"project_id"`
	Enabled   bool       `json:"enabled"`
	NodeID    string     `json:"node_id"`
	Listen    string     `json:"listen"`
	Links     []Link     `json:"links"`
	TLS       IngressTLS `json:"tls"`
	UpdatedAt time.Time  `json:"updated_at"`
	CreatedAt time.Time  `json:"created_at"`
}

type ingressLogger interface {
	Info(msg string, args ...any)
	Warn(msg string, args ...any)
}

type nopIngressLogger struct{}

func (nopIngressLogger) Info(string, ...any) {}
func (nopIngressLogger) Warn(string, ...any) {}

type ingressNodeHandle struct {
	node   *relayingress.Node
	nodeID string
	cancel context.CancelFunc
	done   chan struct{}
	row    *model.RelayIngressConfig
}

type ingressState struct {
	mu      sync.Mutex
	ctx     context.Context
	logger  ingressLogger
	handles map[uint64]*ingressNodeHandle
}

func newIngressState() *ingressState {
	return &ingressState{logger: nopIngressLogger{}, handles: make(map[uint64]*ingressNodeHandle)}
}

// IngressEnabled 返回 service 内置中继入口总开关状态。
func (s *Service) IngressEnabled() bool { return s.ingressEnabled }

func (s *Service) requireIngressEnabled() error {
	if !s.ingressEnabled {
		return apperrors.BadRequest("relay ingress is disabled (RELAY_INGRESS_ENABLED=false)")
	}
	return nil
}

func decodeIngressLinks(raw string) []Link {
	links := []Link{}
	if strings.TrimSpace(raw) != "" {
		_ = json.Unmarshal([]byte(raw), &links)
	}
	if links == nil {
		links = []Link{}
	}
	return links
}

func decodeIngressTLS(raw string) IngressTLS {
	var tls IngressTLS
	if strings.TrimSpace(raw) != "" {
		_ = json.Unmarshal([]byte(raw), &tls)
	}
	return tls
}

func ingressView(row *model.RelayIngressConfig) *IngressView {
	if row == nil {
		return nil
	}
	return &IngressView{
		ID: row.ID, ProjectID: row.ProjectID, Enabled: row.Enabled,
		NodeID: row.NodeID, Listen: row.Listen,
		Links: decodeIngressLinks(row.LinksJSON), TLS: decodeIngressTLS(row.TLSJSON),
		CreatedAt: row.CreatedAt, UpdatedAt: row.UpdatedAt,
	}
}

func normalizeIngressInput(in IngressInput) (IngressInput, error) {
	out := IngressInput{
		Enabled: in.Enabled,
		NodeID:  strings.TrimSpace(in.NodeID),
		Listen:  strings.TrimSpace(in.Listen),
		Links:   make([]Link, 0, len(in.Links)),
		TLS: IngressTLS{
			CAFile:         strings.TrimSpace(in.TLS.CAFile),
			CertFile:       strings.TrimSpace(in.TLS.CertFile),
			KeyFile:        strings.TrimSpace(in.TLS.KeyFile),
			ServerName:     strings.TrimSpace(in.TLS.ServerName),
			VerifyIdentity: in.TLS.VerifyIdentity,
			CRLFile:        strings.TrimSpace(in.TLS.CRLFile),
		},
	}
	if out.NodeID == "" {
		if out.Enabled {
			return out, apperrors.BadRequest("relay ingress node_id is required when enabled")
		}
	} else if err := validatePrefix(out.NodeID); err != nil {
		return out, apperrors.BadRequest("node_id: " + err.Error())
	}
	if out.Listen != "" {
		if err := validateHostPort(out.Listen); err != nil {
			return out, apperrors.BadRequest("listen: " + err.Error())
		}
	}
	if len(in.Links) > 16 {
		return out, apperrors.BadRequest("too many links (max 16)")
	}
	for i, link := range in.Links {
		l := Link{PeerID: strings.TrimSpace(link.PeerID), Addr: strings.TrimSpace(link.Addr), Dial: strings.ToLower(strings.TrimSpace(link.Dial))}
		if err := validatePrefix(l.PeerID); err != nil {
			return out, apperrors.BadRequest(fmt.Sprintf("links[%d].peer_id: %v", i, err))
		}
		if l.Dial == "" {
			l.Dial = "self"
		}
		if l.Dial != "self" && l.Dial != "peer" {
			return out, apperrors.BadRequest(fmt.Sprintf("links[%d].dial must be self or peer", i))
		}
		if l.Dial == "self" {
			if err := validateHostPort(l.Addr); err != nil {
				return out, apperrors.BadRequest(fmt.Sprintf("links[%d].addr: %v", i, err))
			}
		}
		out.Links = append(out.Links, l)
	}
	if out.Enabled {
		if out.NodeID == "" {
			return out, apperrors.BadRequest("relay ingress node_id is required when enabled")
		}
		hasDial := false
		for _, l := range out.Links {
			if l.Dial == "self" {
				hasDial = true
				break
			}
		}
		if out.Listen == "" && !hasDial {
			return out, apperrors.BadRequest("enabled relay ingress requires listen or at least one dial=self link")
		}
		if out.Listen == "" {
			for _, l := range out.Links {
				if l.Dial == "peer" {
					return out, apperrors.BadRequest("links with dial=peer require listen")
				}
			}
		}
	}
	tls := out.TLS
	count := 0
	for _, v := range []string{tls.CAFile, tls.CertFile, tls.KeyFile} {
		if v != "" {
			count++
		}
	}
	if count != 0 && count != 3 {
		return out, apperrors.BadRequest("tls: ca_file, cert_file and key_file must all be set (mTLS)")
	}
	if tls.VerifyIdentity && count != 3 {
		return out, apperrors.BadRequest("tls.verify_identity requires tls.ca_file, cert_file and key_file (mTLS)")
	}
	if tls.CRLFile != "" && count != 3 {
		return out, apperrors.BadRequest("tls.crl_file requires tls.ca_file, cert_file and key_file (mTLS)")
	}
	if count == 3 {
		files := map[string]string{"ca_file": tls.CAFile, "cert_file": tls.CertFile, "key_file": tls.KeyFile}
		if tls.CRLFile != "" {
			files["crl_file"] = tls.CRLFile
		}
		for name, path := range files {
			if _, err := os.Stat(path); err != nil {
				return out, apperrors.BadRequest(fmt.Sprintf("tls.%s: %v", name, err))
			}
		}
	}
	return out, nil
}

func ingressRelayConfig(row *model.RelayIngressConfig) relayingress.Config {
	view := ingressView(row)
	links := make([]relayingress.Link, 0, len(view.Links))
	for _, l := range view.Links {
		links = append(links, relayingress.Link{PeerID: l.PeerID, Addr: l.Addr, Dial: l.Dial})
	}
	return relayingress.Config{
		NodeID: view.NodeID, Listen: view.Listen, Links: links,
		TLS: relayingress.TLSConfig{
			CAFile: view.TLS.CAFile, CertFile: view.TLS.CertFile, KeyFile: view.TLS.KeyFile,
			ServerName: view.TLS.ServerName, VerifyIdentity: view.TLS.VerifyIdentity,
			CRLFile: view.TLS.CRLFile,
		},
		HopLimit: DefaultIngressHopLimit, OpenTimeout: 5 * time.Second,
	}
}

func (s *Service) startIngressLocked(ctx context.Context, row *model.RelayIngressConfig, logger ingressLogger) (*ingressNodeHandle, error) {
	if logger == nil {
		logger = nopIngressLogger{}
	}
	if ctx == nil {
		ctx = context.Background()
	}
	ready := make(chan error, 1)
	node, err := relayingress.New(ingressRelayConfig(row), relayingress.Options{Logger: logger, Ready: ready})
	if err != nil {
		return nil, err
	}
	nodeCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	h := &ingressNodeHandle{node: node, nodeID: node.NodeID(), cancel: cancel, done: done, row: row}
	go func() {
		defer close(done)
		if rerr := node.Run(nodeCtx); rerr != nil && nodeCtx.Err() == nil {
			logger.Warn("relay ingress node stopped", "project_id", row.ProjectID, "error", rerr.Error())
		}
		logger.Info("relay ingress node stopped", "project_id", row.ProjectID)
	}()
	var startErr error
	select {
	case startErr = <-ready:
	case <-time.After(5 * time.Second):
		startErr = fmt.Errorf("relay ingress node start timeout")
	case <-ctx.Done():
		startErr = ctx.Err()
	}
	if startErr != nil {
		cancel()
		select {
		case <-done:
		case <-time.After(3 * time.Second):
		}
		return nil, startErr
	}
	s.ingress.handles[row.ProjectID] = h
	logger.Info("relay ingress node started", "project_id", row.ProjectID, "node_id", row.NodeID, "listen", row.Listen)
	return h, nil
}

func stopIngressHandle(h *ingressNodeHandle) {
	if h == nil {
		return
	}
	h.cancel()
	select {
	case <-h.done:
	case <-time.After(3 * time.Second):
	}
}

// RunIngressManager 启动已配置的项目入口节点并阻塞至 ctx 取消；开关关闭时直接返回。
func (s *Service) RunIngressManager(ctx context.Context, logger ingressLogger) {
	if !s.ingressEnabled {
		return
	}
	s.ingress.mu.Lock()
	s.ingress.ctx = ctx
	if logger != nil {
		s.ingress.logger = logger
	}
	if s.ingressCfg != nil {
		rows, err := s.ingressCfg.ListAll(ctx)
		if err != nil {
			s.ingress.logger.Warn("list relay ingress configs failed", "error", err.Error())
		} else {
			for _, row := range rows {
				if row == nil || !row.Enabled {
					continue
				}
				if _, exists := s.ingress.handles[row.ProjectID]; exists {
					continue
				}
				if _, serr := s.startIngressLocked(ctx, row, s.ingress.logger); serr != nil {
					s.ingress.logger.Warn("start relay ingress failed", "project_id", row.ProjectID, "error", serr.Error())
				}
			}
		}
	}
	s.ingress.mu.Unlock()
	<-ctx.Done()
	s.ingress.mu.Lock()
	for id, h := range s.ingress.handles {
		stopIngressHandle(h)
		delete(s.ingress.handles, id)
	}
	s.ingress.mu.Unlock()
}

func (s *Service) reloadIngressProject(projectID uint64, row *model.RelayIngressConfig) error {
	s.ingress.mu.Lock()
	defer s.ingress.mu.Unlock()
	old := s.ingress.handles[projectID]
	if old != nil {
		stopIngressHandle(old)
		delete(s.ingress.handles, projectID)
	}
	if row == nil || !row.Enabled {
		return nil
	}
	_, err := s.startIngressLocked(s.ingress.ctx, row, s.ingress.logger)
	return err
}

// GetIngressConfig 读取项目内置入口配置（未配置时返回空草稿视图）。
func (s *Service) GetIngressConfig(ctx context.Context, operator *model.User, projectID uint64) (*IngressView, error) {
	if err := s.requireIngressEnabled(); err != nil {
		return nil, err
	}
	if _, err := s.projects.Get(ctx, operator, projectID); err != nil {
		return nil, err
	}
	row, err := s.ingressCfg.GetByProject(ctx, projectID)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return &IngressView{ProjectID: projectID, Links: []Link{}, CreatedAt: s.now(), UpdatedAt: s.now()}, nil
		}
		return nil, apperrors.WrapDB(err)
	}
	return ingressView(row), nil
}

// UpdateIngressConfig 保存并热生效项目内置入口配置（仅重启该项目的入口节点）。
func (s *Service) UpdateIngressConfig(ctx context.Context, operator *model.User, projectID uint64, in IngressInput) (*IngressView, error) {
	if err := s.requireIngressEnabled(); err != nil {
		return nil, err
	}
	if err := s.requireProjectAdmin(ctx, operator, projectID); err != nil {
		return nil, err
	}
	norm, err := normalizeIngressInput(in)
	if err != nil {
		return nil, err
	}
	if norm.NodeID != "" {
		if existingNode, nerr := s.nodes.GetByNodeID(ctx, norm.NodeID); nerr == nil && existingNode != nil {
			return nil, apperrors.BadRequest("node_id already used by relay node: " + norm.NodeID)
		}
		if all, lerr := s.ingressCfg.ListAll(ctx); lerr == nil {
			for _, other := range all {
				if other != nil && other.ProjectID != projectID && other.NodeID == norm.NodeID {
					return nil, apperrors.BadRequest("node_id already used by another relay ingress")
				}
			}
		}
	}
	rawLinks, _ := json.Marshal(norm.Links)
	rawTLS, _ := json.Marshal(norm.TLS)
	now := s.now()
	row, err := s.ingressCfg.GetByProject(ctx, projectID)
	var prev *model.RelayIngressConfig
	if err != nil {
		if !errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, apperrors.WrapDB(err)
		}
		row = &model.RelayIngressConfig{ProjectID: projectID, CreatedAt: now}
	} else {
		cp := *row
		prev = &cp
	}
	row.Enabled = norm.Enabled
	row.NodeID = norm.NodeID
	row.Listen = norm.Listen
	row.LinksJSON = string(rawLinks)
	row.TLSJSON = string(rawTLS)
	row.UpdatedAt = now
	if row.ID == 0 {
		if err := s.ingressCfg.Create(ctx, row); err != nil {
			return nil, apperrors.WrapDB(err)
		}
	} else if err := s.ingressCfg.Save(ctx, row); err != nil {
		return nil, apperrors.WrapDB(err)
	}
	view := ingressView(row)
	if rerr := s.reloadIngressProject(projectID, row); rerr != nil {
		// 热生效失败（如监听端口被占用/证书无法解析）时回滚持久化配置并恢复旧入口，
		// 避免返回错误却已替换 DB 状态或把原可用入口停掉。
		if prev != nil {
			if serr := s.ingressCfg.Save(ctx, prev); serr != nil {
				s.ingress.logger.Warn("rollback relay ingress config failed", "project_id", projectID, "error", serr.Error())
			} else if rerr2 := s.reloadIngressProject(projectID, prev); rerr2 != nil {
				s.ingress.logger.Warn("restore previous relay ingress failed", "project_id", projectID, "error", rerr2.Error())
			}
		} else {
			if derr := s.ingressCfg.DeleteByProject(ctx, projectID); derr != nil {
				s.ingress.logger.Warn("rollback relay ingress config failed", "project_id", projectID, "error", derr.Error())
			}
			_ = s.reloadIngressProject(projectID, nil)
		}
		return nil, apperrors.BadRequest("apply relay ingress config: " + rerr.Error())
	}
	s.auditIngressUpdate(ctx, operator, projectID, view)
	return view, nil
}

func (s *Service) auditIngressUpdate(ctx context.Context, operator *model.User, projectID uint64, view *IngressView) {
	if view == nil {
		return
	}
	raw, _ := json.Marshal(map[string]any{
		"human":      fmt.Sprintf("relay ingress %s: %s", map[bool]string{true: "enabled", false: "disabled"}[view.Enabled], view.NodeID),
		"project_id": projectID,
		"enabled":    view.Enabled,
		"node_id":    view.NodeID,
		"listen":     view.Listen,
		"links":      view.Links,
	})
	var uid uint64
	username := "system"
	if operator != nil {
		uid = operator.ID
		username = operator.Username
	}
	s.audit.Record(ctx, auditsvc.Entry{
		UserID: uid, Username: username, Action: model.AuditActionWrite, Method: "PUT",
		Path: "/api/v1/projects/" + fmt.Sprintf("%d", projectID) + "/relay/ingress", ModuleID: "relay",
		ResourceType: "relay_ingress", ResourceID: fmt.Sprintf("%d", projectID),
		Status: 200, Detail: string(raw), SemanticAction: model.SemanticRelayIngressUpdate,
	})
}

// CheckProjectAccess 供入口代理 API 做项目可见性校验。
func (s *Service) CheckProjectAccess(ctx context.Context, operator *model.User, projectID uint64) error {
	_, err := s.projects.Get(ctx, operator, projectID)
	return err
}

func (s *Service) checkIngressACL(ctx context.Context, projectID uint64, origin, target, service string) error {
	rows, err := s.aclRules.ListByProject(ctx, projectID)
	if err != nil {
		return apperrors.WrapDB(err)
	}
	allowed := false
	for _, row := range rows {
		if row == nil || !row.Enabled {
			continue
		}
		if !isPrefix(row.SourcePrefix, origin) || !isPrefix(row.TargetPrefix, target) {
			continue
		}
		services := decodeACLServices(row.ServicesJSON)
		if len(services) > 0 {
			matched := false
			for _, svc := range services {
				if svc == service {
					matched = true
					break
				}
			}
			if !matched {
				continue
			}
		}
		if row.Action == ACLActionDeny {
			return &relayingress.RelayError{
				Code:    relayingress.ErrCodeDenied,
				Message: fmt.Sprintf("relay ACL denied origin %q to %q service %q", origin, target, service),
			}
		}
		allowed = true
	}
	if !allowed {
		return &relayingress.RelayError{
			Code:    relayingress.ErrCodeDenied,
			Message: fmt.Sprintf("relay ACL default deny: origin %q to %q service %q", origin, target, service),
		}
	}
	return nil
}

func truncateAuditField(s string, max int) string {
	out, _ := stringx.TruncBytes(s, max)
	return out
}

func (s *Service) recordIngressAudit(projectID uint64, nodeID, traceID, origin, target, service, result string,
	start time.Time, bytes int64,
) {
	if !s.auditEnabled || s.openEvents == nil {
		return
	}
	duration := time.Since(start).Milliseconds()
	if duration < 0 {
		duration = 0
	}
	now := s.now()
	row := &model.RelayOpenEvent{
		ProjectID: projectID, AgentID: 0,
		NodeID: truncateAuditField(nodeID, 255), TraceID: truncateAuditField(traceID, 64),
		Origin: truncateAuditField(origin, 255), Target: truncateAuditField(target, 255),
		Service: truncateAuditField(service, 128), Result: truncateAuditField(result, 32),
		DurationMs: duration, Bytes: bytes, ObservedAt: start.UTC(), CreatedAt: now,
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_ = s.openEvents.Insert(ctx, []*model.RelayOpenEvent{row})
}

type ingressAuditConn struct {
	net.Conn
	svc       *Service
	projectID uint64
	nodeID    string
	traceID   string
	origin    string
	target    string
	service   string
	start     time.Time
	total     atomic.Int64
	once      sync.Once
}

func (c *ingressAuditConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	if n > 0 {
		c.total.Add(int64(n))
	}
	return n, err
}

func (c *ingressAuditConn) Write(p []byte) (int, error) {
	n, err := c.Conn.Write(p)
	if n > 0 {
		c.total.Add(int64(n))
	}
	return n, err
}

func (c *ingressAuditConn) CloseWrite() error {
	if cw, ok := c.Conn.(interface{ CloseWrite() error }); ok {
		return cw.CloseWrite()
	}
	return c.Conn.Close()
}

func (c *ingressAuditConn) Close() error {
	err := c.Conn.Close()
	c.once.Do(func() {
		c.svc.recordIngressAudit(c.projectID, c.nodeID, c.traceID, c.origin, c.target, c.service,
			relayingress.OpenResultOK, c.start, c.total.Load())
	})
	return err
}

// DialIngress 通过项目内置入口向 target 节点的 service 打开 OPEN 流并包裹审计计数。
func (s *Service) DialIngress(ctx context.Context, projectID uint64, target, service string) (net.Conn, error) {
	if !s.ingressEnabled {
		return nil, &relayingress.RelayError{Code: relayingress.ErrCodeDenied, Message: "relay ingress is disabled"}
	}
	target = strings.TrimSpace(target)
	service = strings.TrimSpace(service)
	if target == "" || service == "" {
		return nil, &relayingress.RelayError{Code: relayingress.ErrCodeBadRequest, Message: "target and service are required"}
	}
	s.ingress.mu.Lock()
	h := s.ingress.handles[projectID]
	s.ingress.mu.Unlock()
	if h == nil {
		return nil, &relayingress.RelayError{Code: relayingress.ErrCodeNoRoute, Message: "relay ingress is not configured or enabled for project"}
	}
	start := time.Now()
	traceID := relayingress.NewTraceID()
	origin := h.nodeID
	recordFailure := func(err error) (net.Conn, error) {
		code := relayingress.CodeOf(err)
		if code == "" {
			code = relayingress.ErrCodeUnreachable
		}
		s.recordIngressAudit(projectID, origin, traceID, origin, target, service, code, start, 0)
		return nil, err
	}
	if s.aclEnabled {
		if err := s.checkIngressACL(ctx, projectID, origin, target, service); err != nil {
			return recordFailure(err)
		}
	}
	conn, err := h.node.DialWithTrace(ctx, target, service, traceID)
	if err != nil {
		return recordFailure(err)
	}
	return &ingressAuditConn{
		Conn: conn, svc: s, projectID: projectID, nodeID: origin,
		traceID: traceID, origin: origin, target: target, service: service, start: start,
	}, nil
}

// io.Closer 占位确保 ingressAuditConn 满足 net.Conn（编译期断言）。
var _ net.Conn = (*ingressAuditConn)(nil)
var _ io.ReadWriteCloser = (*ingressAuditConn)(nil)
