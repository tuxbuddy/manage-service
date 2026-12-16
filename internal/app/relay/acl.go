// ACL 规则与 OPEN 审计查询（manage-service#82）。
//
// ACL 规则是项目维度的访问控制：source_prefix 匹配 OPEN 的 origin 节点，
// target_prefix 匹配 target 节点，services 为空表示任意服务；deny 规则
// 优先于 allow，开关开启后无匹配规则默认拒绝。开关关闭时清单不渲染
// acl 段，节点保持 r32 行为（逐字节一致）。
package relay

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"gorm.io/gorm"

	auditsvc "github.com/tuxbuddy/manage-service/internal/app/audit"
	"github.com/tuxbuddy/manage-service/internal/conf"
	apperrors "github.com/tuxbuddy/manage-service/internal/pkg/errors"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

const (
	ACLActionAllow = "allow"
	ACLActionDeny  = "deny"
	// DefaultAuditRetentionDays 是 OPEN 审计默认保留天数。
	DefaultAuditRetentionDays = 7
	maxACLServices            = 32
)

var aclServiceNamePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

// ACLRuleInput 是创建/更新 ACL 规则的入参。
type ACLRuleInput struct {
	SourcePrefix string   `json:"source_prefix"`
	TargetPrefix string   `json:"target_prefix"`
	Services     []string `json:"services"`
	Action       string   `json:"action"`
	Enabled      *bool    `json:"enabled"`
}

// ACLRuleView 是 ACL 规则的对外视图。
type ACLRuleView struct {
	ID           uint64    `json:"id"`
	ProjectID    uint64    `json:"project_id"`
	SourcePrefix string    `json:"source_prefix"`
	TargetPrefix string    `json:"target_prefix"`
	Services     []string  `json:"services"`
	Action       string    `json:"action"`
	Enabled      bool      `json:"enabled"`
	CreatedAt    time.Time `json:"created_at"`
	UpdatedAt    time.Time `json:"updated_at"`
}

type normalizedACLRule struct {
	SourcePrefix string
	TargetPrefix string
	Services     []string
	Action       string
	Enabled      bool
}

// ACLEnabled 返回中继 ACL 总开关状态。
func (s *Service) ACLEnabled() bool { return s.aclEnabled }

// AuditEnabled 返回中继 OPEN 审计总开关状态。
func (s *Service) AuditEnabled() bool { return s.auditEnabled }

// AuditRetentionDays 返回 OPEN 审计保留天数（>=1）。
func (s *Service) AuditRetentionDays() int {
	if s.auditRetDays <= 0 {
		return DefaultAuditRetentionDays
	}
	return s.auditRetDays
}

func normalizeACLRuleInput(in ACLRuleInput, currentEnabled bool) (normalizedACLRule, error) {
	out := normalizedACLRule{
		SourcePrefix: strings.TrimSpace(in.SourcePrefix),
		TargetPrefix: strings.TrimSpace(in.TargetPrefix),
		Action:       strings.ToLower(strings.TrimSpace(in.Action)),
		Enabled:      currentEnabled,
	}
	if in.Enabled != nil {
		out.Enabled = *in.Enabled
	}
	if err := validatePrefix(out.SourcePrefix); err != nil {
		return out, apperrors.BadRequest("source_prefix: " + err.Error())
	}
	if err := validatePrefix(out.TargetPrefix); err != nil {
		return out, apperrors.BadRequest("target_prefix: " + err.Error())
	}
	if out.Action != ACLActionAllow && out.Action != ACLActionDeny {
		return out, apperrors.BadRequest("action must be allow or deny")
	}
	seen := map[string]bool{}
	out.Services = make([]string, 0, len(in.Services))
	for _, raw := range in.Services {
		name := strings.TrimSpace(raw)
		if name == "" {
			return out, apperrors.BadRequest("services must not contain empty names")
		}
		if !aclServiceNamePattern.MatchString(name) {
			return out, apperrors.BadRequest("invalid service name: " + name)
		}
		if seen[name] {
			continue
		}
		seen[name] = true
		out.Services = append(out.Services, name)
		if len(out.Services) > maxACLServices {
			return out, apperrors.BadRequest("too many services (max 32)")
		}
	}
	return out, nil
}

func decodeACLServices(raw string) []string {
	services := []string{}
	if strings.TrimSpace(raw) != "" {
		_ = json.Unmarshal([]byte(raw), &services)
	}
	if services == nil {
		services = []string{}
	}
	return services
}

func aclRuleView(row *model.RelayACLRule) *ACLRuleView {
	return &ACLRuleView{
		ID: row.ID, ProjectID: row.ProjectID,
		SourcePrefix: row.SourcePrefix, TargetPrefix: row.TargetPrefix,
		Services: decodeACLServices(row.ServicesJSON), Action: row.Action,
		Enabled: row.Enabled, CreatedAt: row.CreatedAt, UpdatedAt: row.UpdatedAt,
	}
}

// ListACL 列出项目内全部 ACL 规则。
func (s *Service) ListACL(ctx context.Context, operator *model.User, projectID uint64) ([]*ACLRuleView, error) {
	if _, err := s.projects.Get(ctx, operator, projectID); err != nil {
		return nil, err
	}
	rows, err := s.aclRules.ListByProject(ctx, projectID)
	if err != nil {
		return nil, apperrors.WrapDB(err)
	}
	out := make([]*ACLRuleView, 0, len(rows))
	for _, row := range rows {
		out = append(out, aclRuleView(row))
	}
	return out, nil
}

// CreateACL 创建 ACL 规则（enabled 缺省 true）。
func (s *Service) CreateACL(ctx context.Context, operator *model.User, projectID uint64, in ACLRuleInput) (*ACLRuleView, error) {
	if err := s.requireProjectAdmin(ctx, operator, projectID); err != nil {
		return nil, err
	}
	norm, err := normalizeACLRuleInput(in, true)
	if err != nil {
		return nil, err
	}
	rawServices, _ := json.Marshal(norm.Services)
	now := s.now()
	row := &model.RelayACLRule{
		ProjectID: projectID, SourcePrefix: norm.SourcePrefix, TargetPrefix: norm.TargetPrefix,
		ServicesJSON: string(rawServices), Action: norm.Action, Enabled: norm.Enabled,
		CreatedAt: now, UpdatedAt: now,
	}
	if err := s.aclRules.Create(ctx, row); err != nil {
		return nil, apperrors.WrapDB(err)
	}
	view := aclRuleView(row)
	s.auditACLRule(ctx, operator, "create", view)
	return view, nil
}

// UpdateACL 更新 ACL 规则（enabled 缺省保留原值）。
func (s *Service) UpdateACL(ctx context.Context, operator *model.User, ruleID uint64, in ACLRuleInput) (*ACLRuleView, error) {
	row, err := s.aclRules.GetByID(ctx, ruleID)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, apperrors.NotFound("relay ACL rule not found")
		}
		return nil, apperrors.WrapDB(err)
	}
	if err := s.requireProjectAdmin(ctx, operator, row.ProjectID); err != nil {
		return nil, err
	}
	norm, err := normalizeACLRuleInput(in, row.Enabled)
	if err != nil {
		return nil, err
	}
	rawServices, _ := json.Marshal(norm.Services)
	row.SourcePrefix = norm.SourcePrefix
	row.TargetPrefix = norm.TargetPrefix
	row.ServicesJSON = string(rawServices)
	row.Action = norm.Action
	row.Enabled = norm.Enabled
	row.UpdatedAt = s.now()
	if err := s.aclRules.Save(ctx, row); err != nil {
		return nil, apperrors.WrapDB(err)
	}
	view := aclRuleView(row)
	s.auditACLRule(ctx, operator, "update", view)
	return view, nil
}

// DeleteACL 删除 ACL 规则。
func (s *Service) DeleteACL(ctx context.Context, operator *model.User, ruleID uint64) error {
	row, err := s.aclRules.GetByID(ctx, ruleID)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return apperrors.NotFound("relay ACL rule not found")
		}
		return apperrors.WrapDB(err)
	}
	if err := s.requireProjectAdmin(ctx, operator, row.ProjectID); err != nil {
		return err
	}
	if err := s.aclRules.Delete(ctx, row.ID); err != nil {
		return apperrors.WrapDB(err)
	}
	s.auditACLRule(ctx, operator, "delete", aclRuleView(row))
	return nil
}

func (s *Service) auditACLRule(ctx context.Context, operator *model.User, action string, rule *ACLRuleView) {
	if rule == nil {
		return
	}
	raw, _ := json.Marshal(map[string]any{
		"human":         "relay ACL " + action + ": " + rule.SourcePrefix + " -> " + rule.TargetPrefix + " " + rule.Action,
		"rule_id":       rule.ID,
		"project_id":    rule.ProjectID,
		"source_prefix": rule.SourcePrefix,
		"target_prefix": rule.TargetPrefix,
		"services":      rule.Services,
		"action":        rule.Action,
		"enabled":       rule.Enabled,
	})
	semantic := model.SemanticRelayACLCreate
	switch action {
	case "update":
		semantic = model.SemanticRelayACLUpdate
	case "delete":
		semantic = model.SemanticRelayACLDelete
	}
	var uid uint64
	username := "system"
	if operator != nil {
		uid = operator.ID
		username = operator.Username
	}
	s.audit.Record(ctx, auditsvc.Entry{
		UserID: uid, Username: username,
		Action: model.AuditActionWrite, Method: "POST",
		Path: "/api/v1/relay/acl/" + action, ModuleID: "relay",
		ResourceType: "relay_acl_rule", ResourceID: fmt.Sprintf("%d", rule.ID),
		Status: 200, Detail: string(raw), SemanticAction: semantic,
	})
}

// OpenAuditFilter 是 OPEN 审计查询条件（分页 + 可选过滤）。
type OpenAuditFilter struct {
	NodeID   string
	Result   string
	TraceID  string
	Target   string
	Service  string
	From     *time.Time
	To       *time.Time
	Page     int
	PageSize int
}

// ListOpenAudit 分页查询项目内 OPEN 审计事件。
func (s *Service) ListOpenAudit(ctx context.Context, operator *model.User, projectID uint64, f OpenAuditFilter) ([]*model.RelayOpenEvent, int64, error) {
	if _, err := s.projects.Get(ctx, operator, projectID); err != nil {
		return nil, 0, err
	}
	return s.openEvents.List(ctx, dao.RelayOpenEventFilter{
		ProjectID: projectID, NodeID: strings.TrimSpace(f.NodeID),
		Result: strings.ToLower(strings.TrimSpace(f.Result)), TraceID: strings.TrimSpace(f.TraceID),
		Target: strings.TrimSpace(f.Target), Service: strings.TrimSpace(f.Service),
		From: f.From, To: f.To, Page: f.Page, PageSize: f.PageSize,
	})
}

// RunAuditRetention 周期清理过期的 OPEN 审计（开关关闭时不建 goroutine）。
func (s *Service) RunAuditRetention(ctx context.Context, logger interface {
	Info(msg string, args ...any)
	Warn(msg string, args ...any)
}) {
	if !s.auditEnabled {
		return
	}
	days := s.AuditRetentionDays()
	ticker := time.NewTicker(time.Hour)
	defer ticker.Stop()
	cleanup := func() {
		cutoff := s.now().Add(-time.Duration(days) * 24 * time.Hour)
		deleted, err := s.openEvents.DeleteBefore(ctx, cutoff)
		if err != nil {
			logger.Warn("relay open audit retention failed", "error", err.Error())
			return
		}
		if deleted > 0 {
			logger.Info("relay open audit retention cleaned", "deleted", deleted)
		}
	}
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			cleanup()
		}
	}
}

func loadAuditEnabled() bool {
	return conf.GlobalConfig != nil && conf.GlobalConfig.Relay.AuditEnabled
}
