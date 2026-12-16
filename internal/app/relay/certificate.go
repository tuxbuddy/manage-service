package relay

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"strings"
	"time"

	"gorm.io/gorm"

	"github.com/oekit/logx"

	agentapp "github.com/tuxbuddy/manage-service/internal/app/agent"
	auditsvc "github.com/tuxbuddy/manage-service/internal/app/audit"
	opssvc "github.com/tuxbuddy/manage-service/internal/app/ops"
	apperrors "github.com/tuxbuddy/manage-service/internal/pkg/errors"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

const certRenewCheckInterval = 5 * time.Minute

// CertificateStatus 是中继节点证书状态视图（页面展示签发状态/过期时间/指纹）。
type CertificateStatus struct {
	IssuanceEnabled bool       `json:"issuance_enabled"`
	CAConfigured    bool       `json:"ca_configured"`
	CertSource      string     `json:"cert_source"`
	NodeID          string     `json:"node_id"`
	Serial          string     `json:"serial,omitempty"`
	Fingerprint     string     `json:"fingerprint,omitempty"`
	NotBefore       *time.Time `json:"not_before,omitempty"`
	NotAfter        *time.Time `json:"not_after,omitempty"`
	Revoked         bool       `json:"revoked"`
	RevokedAt       *time.Time `json:"revoked_at,omitempty"`
	Active          bool       `json:"active"`
	RenewalDue      bool       `json:"renewal_due"`
	RenewBefore     *time.Time `json:"renew_before,omitempty"`
}

// CertificateIssueResult 是签发/续签并下发的结果。
type CertificateIssueResult struct {
	Certificate *CertificateStatus `json:"certificate"`
	Task        *opssvc.View       `json:"task"`
	Node        *View              `json:"node"`
}

// CertificateBundle 是仅下发给所属 agent 的证书包（包含私钥，不出现在
// 控制台 API / 运维任务载荷中）。
type CertificateBundle struct {
	Serial      string    `json:"serial"`
	Fingerprint string    `json:"fingerprint"`
	NodeID      string    `json:"node_id"`
	NotBefore   time.Time `json:"not_before"`
	NotAfter    time.Time `json:"not_after"`
	CAPEM       string    `json:"ca_cert_pem"`
	CertPEM     string    `json:"cert_pem"`
	KeyPEM      string    `json:"key_pem"`
	CRLPEM      string    `json:"crl_pem"`
}

// CertIssuanceEnabled 返回控制面中继证书签发开关状态（默认 false）。
func (s *Service) CertIssuanceEnabled() bool { return s.certEnabled }

func (s *Service) requireCertIssuanceEnabled() error {
	if !s.certEnabled {
		return apperrors.BadRequest("relay certificate issuance is disabled (RELAY_CA_ISSUE_ENABLED=false)")
	}
	return nil
}

func (s *Service) renewWindow() time.Duration {
	ttl := s.certTTL
	if ttl <= 0 {
		ttl = DefaultCertTTL
	}
	return ttl / certRenewWindowRatio
}

func (s *Service) renewBefore(cert *model.RelayCertificate) time.Time {
	return cert.NotAfter.Add(-s.renewWindow())
}

// buildCertificateStatus 组装页面/接口用证书状态（不暴露私钥）。
func (s *Service) buildCertificateStatus(row *model.RelayNode, latest *model.RelayCertificate) *CertificateStatus {
	source := CertSourceManual
	if parsed, err := nodeFromModel(row); err == nil && parsed.TLS.CertSource != "" {
		source = parsed.TLS.CertSource
	}
	now := s.now()
	status := &CertificateStatus{
		IssuanceEnabled: s.certEnabled,
		CAConfigured:    s.agent != nil && s.agent.RelayCAReady() == nil,
		CertSource:      source,
		NodeID:          row.NodeID,
	}
	if latest == nil {
		return status
	}
	nb, na := latest.NotBefore, latest.NotAfter
	status.Serial = latest.SerialNumber
	status.Fingerprint = latest.Fingerprint
	status.NotBefore = &nb
	status.NotAfter = &na
	status.Revoked = latest.RevokedAt != nil
	if latest.RevokedAt != nil {
		ra := *latest.RevokedAt
		status.RevokedAt = &ra
	}
	status.Active = !status.Revoked && now.Before(na)
	renewAt := s.renewBefore(latest)
	status.RenewBefore = &renewAt
	status.RenewalDue = status.Active && !now.Before(renewAt)
	return status
}

func (s *Service) latestCertificate(ctx context.Context, relayNodeID uint64) (*model.RelayCertificate, error) {
	cert, err := s.relayCerts.GetLatestByRelayNode(ctx, relayNodeID)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, nil
		}
		return nil, err
	}
	return cert, nil
}

// CertificateStatus 查询节点证书状态（页面展示；需开关开启，项目可见用户可读）。
func (s *Service) CertificateStatus(ctx context.Context, operator *model.User, nodeID uint64) (*CertificateStatus, error) {
	if err := s.requireCertIssuanceEnabled(); err != nil {
		return nil, err
	}
	row, err := s.load(ctx, nodeID)
	if err != nil {
		return nil, err
	}
	if _, err := s.projects.Get(ctx, operator, row.ProjectID); err != nil {
		return nil, err
	}
	latest, err := s.latestCertificate(ctx, row.ID)
	if err != nil {
		return nil, apperrors.WrapDB(err)
	}
	return s.buildCertificateStatus(row, latest), nil
}

// IssueCertificate 页面「一键签发」：强制签发/轮换新证书并立即创建下发任务。
func (s *Service) IssueCertificate(ctx context.Context, operator *model.User, nodeID uint64) (*CertificateIssueResult, error) {
	return s.issueAndDispatch(ctx, operator, nodeID, "issue")
}

// RenewCertificate 手工续签：轮换新证书并立即创建下发任务。
func (s *Service) RenewCertificate(ctx context.Context, operator *model.User, nodeID uint64) (*CertificateIssueResult, error) {
	return s.issueAndDispatch(ctx, operator, nodeID, "renew")
}

func (s *Service) issueAndDispatch(ctx context.Context, operator *model.User, nodeID uint64, action string) (*CertificateIssueResult, error) {
	if err := s.requireCertIssuanceEnabled(); err != nil {
		return nil, err
	}
	row, err := s.load(ctx, nodeID)
	if err != nil {
		return nil, err
	}
	if err := s.requireProjectAdmin(ctx, operator, row.ProjectID); err != nil {
		return nil, err
	}
	if err := s.requireControlPlaneSource(row); err != nil {
		return nil, err
	}
	cert, _, err := s.issueCertificateCore(ctx, operator, row, action)
	if err != nil {
		return nil, err
	}
	task, err := s.dispatchConfigure(ctx, operator, row, cert)
	if err != nil {
		return nil, err
	}
	view, viewErr := s.buildView(ctx, row)
	if viewErr != nil {
		return nil, viewErr
	}
	return &CertificateIssueResult{
		Certificate: s.buildCertificateStatus(row, cert),
		Task:        task,
		Node:        view,
	}, nil
}

func (s *Service) requireControlPlaneSource(row *model.RelayNode) error {
	parsed, err := nodeFromModel(row)
	if err != nil {
		return err
	}
	if parsed.TLS.CertSource != CertSourceControlPlane {
		return apperrors.BadRequest("relay node tls.cert_source is manual; set cert_source=control_plane before issuing certificates")
	}
	return nil
}

// issueCertificateCore 签发一枚新证书并落库（旧活跃证书置吊销），写审计。
func (s *Service) issueCertificateCore(ctx context.Context, operator *model.User, row *model.RelayNode, action string) (*model.RelayCertificate, *model.Agent, error) {
	agent, err := s.agents.GetByID(ctx, row.AgentID)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, nil, apperrors.BadRequest("agent not found")
		}
		return nil, nil, apperrors.WrapDB(err)
	}
	spec, err := s.relayCertSpec(ctx, row, agent)
	if err != nil {
		return nil, nil, err
	}
	issued, err := s.agent.IssueRelayCertificate(spec)
	if err != nil {
		return nil, nil, err
	}
	cert := &model.RelayCertificate{
		RelayNodeID:  row.ID,
		AgentID:      row.AgentID,
		NodeID:       row.NodeID,
		SerialNumber: issued.Serial,
		Fingerprint:  issued.Fingerprint,
		CertPEM:      string(issued.CertPEM),
		KeyPEM:       string(issued.KeyPEM),
		NotBefore:    issued.NotBefore,
		NotAfter:     issued.NotAfter,
		CreatedAt:    s.now(),
	}
	if err := s.relayCerts.UpsertActive(ctx, cert); err != nil {
		return nil, nil, apperrors.WrapDB(err)
	}
	s.agent.BumpCertificateGeneration()
	s.auditCertificate(ctx, operator, action, row, cert, 200, nil)
	return cert, agent, nil
}

// relayCertSpec 收集中继节点证书的身份与可达地址 SAN：
//   - CN=relay:<node_id>、SAN URI=relay://<node_id>（relay 握手身份绑定）；
//   - SAN IP/DNS 覆盖 agent IP/主机名、listen host 以及其他节点指向本节点的
//     link.addr host（供标准 TLS ServerName 校验通过）。
func (s *Service) relayCertSpec(ctx context.Context, row *model.RelayNode, agent *model.Agent) (agentapp.RelayCertSpec, error) {
	parsed, err := nodeFromModel(row)
	if err != nil {
		return agentapp.RelayCertSpec{}, err
	}
	dnsSet := map[string]bool{}
	ipSet := map[string]bool{}
	addHost := func(host string) {
		host = strings.TrimSpace(host)
		if host == "" || host == "0.0.0.0" || host == "::" || host == "[::]" {
			return
		}
		if idx := strings.IndexByte(host, '%'); idx >= 0 {
			host = host[:idx]
		}
		if ip := net.ParseIP(host); ip != nil {
			ipSet[ip.String()] = true
			return
		}
		host = strings.ToLower(strings.Trim(host, "[]"))
		if host != "" {
			dnsSet[host] = true
		}
	}
	if agent != nil {
		addHost(agent.IP)
		addHost(agent.Hostname)
	}
	if parsed.Listen != "" {
		if host, _, splitErr := net.SplitHostPort(parsed.Listen); splitErr == nil {
			addHost(host)
		}
	}
	if siblings, err := s.nodes.ListByProject(ctx, row.ProjectID); err == nil {
		for _, sibling := range siblings {
			if sibling.ID == row.ID {
				continue
			}
			sp, parseErr := nodeFromModel(sibling)
			if parseErr != nil {
				continue
			}
			for _, link := range sp.Links {
				if strings.TrimSpace(link.PeerID) != row.NodeID {
					continue
				}
				if host, _, splitErr := net.SplitHostPort(strings.TrimSpace(link.Addr)); splitErr == nil {
					addHost(host)
				}
			}
		}
	}
	spec := agentapp.RelayCertSpec{
		AgentID:     row.AgentID,
		RelayNodeID: row.ID,
		NodeID:      row.NodeID,
		TTL:         s.certTTL,
	}
	for d := range dnsSet {
		spec.DNSNames = append(spec.DNSNames, d)
	}
	for raw := range ipSet {
		if ip := net.ParseIP(raw); ip != nil {
			spec.IPAddresses = append(spec.IPAddresses, ip)
		}
	}
	return spec, nil
}

// ensureCertificateForApply 在 apply 时复用有效证书，无证书/临近过期/过期时
// 自动签发或续签（到期前自动续签的在线路径）。
func (s *Service) ensureCertificateForApply(ctx context.Context, operator *model.User, row *model.RelayNode) (*model.RelayCertificate, *model.Agent, error) {
	now := s.now()
	active, err := s.relayCerts.GetActiveByRelayNode(ctx, row.ID, now)
	if err == nil && active.NodeID == row.NodeID && now.Before(s.renewBefore(active)) {
		agent, loadErr := s.agents.GetByID(ctx, row.AgentID)
		if loadErr != nil {
			return nil, nil, apperrors.WrapDB(loadErr)
		}
		return active, agent, nil
	}
	if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil, apperrors.WrapDB(err)
	}
	action := "issue"
	if active != nil {
		action = "renew"
	} else if latest, lErr := s.latestCertificate(ctx, row.ID); lErr == nil && latest != nil {
		action = "renew"
	}
	return s.issueCertificateCore(ctx, operator, row, action)
}

// dispatchConfigure 渲染插件清单并创建 plugin_action configure 任务；控制面
// 证书模式在载荷里只放 certificate_id（agent 凭 token 自行拉取证书包，私钥
// 不进入控制台可见的任务载荷）。
func (s *Service) dispatchConfigure(ctx context.Context, operator *model.User, row *model.RelayNode, cert *model.RelayCertificate) (*opssvc.View, error) {
	manifest, err := s.renderManifest(ctx, row)
	if err != nil {
		return nil, err
	}
	payloadMap := map[string]any{
		"plugin": PluginName,
		"action": "configure",
		"config": manifest,
	}
	if cert != nil {
		payloadMap["certificate_id"] = cert.ID
	}
	payload, err := json.Marshal(payloadMap)
	if err != nil {
		return nil, apperrors.InternalError("encode relay plugin payload failed")
	}
	task, err := s.ops.Create(ctx, operator, row.ProjectID, "plugin_action",
		[]uint64{row.AgentID}, payload)
	if err != nil {
		return nil, err
	}
	now := s.now()
	row.LastApplyTaskID = task.ID
	row.LastAppliedAt = &now
	row.UpdatedAt = now
	if err := s.nodes.Save(ctx, row); err != nil {
		return nil, apperrors.WrapDB(err)
	}
	s.auditNode(ctx, operator, "apply", row, 200)
	return task, nil
}

// revokeActiveCertificates 在 node_id 变更/来源切换/删除节点时吊销旧证书。
func (s *Service) revokeActiveCertificates(ctx context.Context, operator *model.User, row *model.RelayNode, reason string) {
	latest, _ := s.latestCertificate(ctx, row.ID)
	rows, err := s.relayCerts.RevokeByRelayNode(ctx, row.ID)
	if err != nil || rows == 0 {
		return
	}
	s.agent.BumpCertificateGeneration()
	extra := map[string]any{"reason": reason, "revoked_rows": rows}
	s.auditCertificate(ctx, operator, "revoke", row, latest, 200, extra)
}

// RevokeCertificate 吊销节点当前证书，并使其立即进入既有 CRL 汇总。
func (s *Service) RevokeCertificate(ctx context.Context, operator *model.User, nodeID uint64) (*CertificateStatus, error) {
	if err := s.requireCertIssuanceEnabled(); err != nil {
		return nil, err
	}
	row, err := s.load(ctx, nodeID)
	if err != nil {
		return nil, err
	}
	if err := s.requireProjectAdmin(ctx, operator, row.ProjectID); err != nil {
		return nil, err
	}
	latest, err := s.latestCertificate(ctx, row.ID)
	if err != nil {
		return nil, apperrors.WrapDB(err)
	}
	rows, err := s.relayCerts.RevokeByRelayNode(ctx, row.ID)
	if err != nil {
		return nil, apperrors.WrapDB(err)
	}
	if rows > 0 {
		s.agent.BumpCertificateGeneration()
	}
	s.auditCertificate(ctx, operator, "revoke", row, latest, 200, map[string]any{
		"reason": "manual_revoke", "revoked_rows": rows,
	})
	after, err := s.latestCertificate(ctx, row.ID)
	if err != nil {
		return nil, apperrors.WrapDB(err)
	}
	return s.buildCertificateStatus(row, after), nil
}

// CertificateBundleForAgent 由所属 agent 凭接入令牌拉取证书包（含私钥/CRL），
// 不存在控制台可见接口里。
func (s *Service) CertificateBundleForAgent(ctx context.Context, agentID, certID uint64) (*CertificateBundle, error) {
	if err := s.requireCertIssuanceEnabled(); err != nil {
		return nil, err
	}
	cert, err := s.relayCerts.GetByID(ctx, certID)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, apperrors.NotFound("relay certificate not found")
		}
		return nil, apperrors.WrapDB(err)
	}
	if cert.AgentID != agentID {
		return nil, apperrors.Forbidden("relay certificate does not belong to this agent")
	}
	if cert.RevokedAt != nil {
		return nil, apperrors.Forbidden("relay certificate has been revoked")
	}
	crlPEM, err := s.agent.CRL(ctx)
	if err != nil {
		return nil, err
	}
	return &CertificateBundle{
		Serial:      cert.SerialNumber,
		Fingerprint: cert.Fingerprint,
		NodeID:      cert.NodeID,
		NotBefore:   cert.NotBefore,
		NotAfter:    cert.NotAfter,
		CAPEM:       string(s.agent.CACertPEM()),
		CertPEM:     cert.CertPEM,
		KeyPEM:      cert.KeyPEM,
		CRLPEM:      string(crlPEM),
	}, nil
}

// RenewDueCertificates 扫描进入续签窗口的活跃证书，自动续签并下发新证书给对应
// agent；返回本轮续签成功的节点数。
func (s *Service) RenewDueCertificates(ctx context.Context) (int, error) {
	if !s.certEnabled {
		return 0, nil
	}
	now := s.now()
	due, err := s.relayCerts.ListRenewDue(ctx, now.Add(s.renewWindow()))
	if err != nil {
		return 0, apperrors.WrapDB(err)
	}
	renewed := 0
	operator := &model.User{ID: 1, Username: "relay-cert-renewer", IsSuperAdmin: true}
	for _, cert := range due {
		row, loadErr := s.nodes.GetByID(ctx, cert.RelayNodeID)
		if loadErr != nil {
			continue
		}
		if !row.Enabled {
			continue
		}
		parsed, parseErr := nodeFromModel(row)
		if parseErr != nil || parsed.TLS.CertSource != CertSourceControlPlane {
			continue
		}
		// 只处理当前活跃且 node_id 仍一致的证书（历史/已吊销记录跳过）。
		active, activeErr := s.relayCerts.GetActiveByRelayNode(ctx, row.ID, now)
		if activeErr != nil || active.ID != cert.ID || active.NodeID != row.NodeID {
			continue
		}
		newCert, _, issueErr := s.issueCertificateCore(ctx, operator, row, "renew")
		if issueErr != nil {
			continue
		}
		if _, dispatchErr := s.dispatchConfigure(ctx, operator, row, newCert); dispatchErr != nil {
			continue
		}
		renewed++
	}
	return renewed, nil
}

// RunCertificateRenewer 是进程内周期续签循环（绑定 ctx 生命周期；开关关闭时
// 直接返回，不建 ticker）。
func (s *Service) RunCertificateRenewer(ctx context.Context, logger logx.Logger) {
	if !s.certEnabled {
		return
	}
	renewOnce := func() {
		count, err := s.RenewDueCertificates(ctx)
		if err != nil {
			logger.Warn("relay certificate renewal scan failed", logx.ErrKey, err)
			return
		}
		if count > 0 {
			logger.Info("relay certificates renewed", "count", count)
		}
	}
	// 启动时先扫一轮，避免重启后等到第一个 ticker 才处理已进入窗口的证书。
	renewOnce()
	ticker := time.NewTicker(certRenewCheckInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			renewOnce()
		}
	}
}

func (s *Service) auditCertificate(ctx context.Context, operator *model.User, action string,
	row *model.RelayNode, cert *model.RelayCertificate, status int, extra map[string]any,
) {
	detail := map[string]any{
		"human":              fmt.Sprintf("relay certificate %s: %s (%s)", action, row.Name, row.NodeID),
		"relay_id":           row.ID,
		"project_id":         row.ProjectID,
		"agent_id":           row.AgentID,
		"name":               row.Name,
		"node_id":            row.NodeID,
		"certificate_action": action,
	}
	if cert != nil {
		detail["relay_certificate_id"] = cert.ID
		detail["serial"] = cert.SerialNumber
		detail["fingerprint"] = cert.Fingerprint
		detail["not_after"] = cert.NotAfter.UTC().Format(time.RFC3339)
	}
	for k, v := range extra {
		detail[k] = v
	}
	raw, _ := json.Marshal(detail)
	var uid uint64
	username := "system"
	if operator != nil {
		uid = operator.ID
		username = operator.Username
	}
	resourceID := fmt.Sprintf("%d", row.ID)
	if cert != nil {
		resourceID = fmt.Sprintf("%d", cert.ID)
	}
	semantic := model.SemanticCertificateIssue
	switch action {
	case "renew":
		semantic = model.SemanticCertificateRenew
	case "revoke":
		semantic = model.SemanticCertificateRevoke
	}
	s.audit.Record(ctx, auditsvc.Entry{
		UserID: uid, Username: username,
		Action: model.AuditActionWrite, Method: "POST",
		Path: "/api/v1/relay/nodes/certificate/" + action, ModuleID: "relay",
		ResourceType: "relay_certificate", ResourceID: resourceID,
		Status: status, Detail: string(raw), SemanticAction: semantic,
	})
}
