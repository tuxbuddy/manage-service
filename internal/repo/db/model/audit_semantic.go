package model

import "strings"

// 业务语义动作（issue #33 判据 2）：browse/read/write 三档无法区分
// 「下发命令」「吊销证书」这类高危动作，这里给出可枚举的点分动作集。
// 新增动作：追加常量 + semanticSet；高危动作同时登记 highRiskSemanticSet。
const (
	SemanticJobApprove         = "job.approve"
	SemanticJobExecute         = "job.execute"
	SemanticJobRetry           = "job.retry"
	SemanticJobCancel          = "job.cancel"
	SemanticJobReconcile       = "job.reconcile"
	SemanticJobScriptPublish   = "job.script_publish"
	SemanticJobPlaybookPublish = "job.playbook_publish"
	SemanticJobSchedule        = "job.schedule"
	SemanticPatchPlan          = "patch.plan"
	SemanticPatchApprove       = "patch.approve"
	SemanticPatchApply         = "patch.apply"
	SemanticPatchRebootApprove = "patch.reboot_approve"
	SemanticPatchReboot        = "patch.reboot"
	SemanticPatchCancel        = "patch.cancel"
	SemanticPatchReconcile     = "patch.reconcile"
	SemanticRemediationPlan    = "remediation.plan"
	SemanticCommandRun         = "command.run"
	SemanticOpsCreate          = "ops.create"
	SemanticOpsRetry           = "ops.retry"
	SemanticOpsCancel          = "ops.cancel"
	SemanticRepositorySync     = "repository.sync"
	SemanticRepositoryPublish  = "repository.publish"
	SemanticRepositoryRetry    = "repository.retry"
	SemanticRepositoryCancel   = "repository.cancel"
	SemanticDistributionCreate = "distribution.create"
	SemanticCertificateRevoke  = "certificate.revoke"
	SemanticCertificateIssue   = "certificate.issue"
	SemanticCertificateRenew   = "certificate.renew"
	SemanticRelayACLCreate     = "relay.acl.create"
	SemanticRelayACLUpdate     = "relay.acl.update"
	SemanticRelayACLDelete     = "relay.acl.delete"
	SemanticRelayIngressUpdate = "relay.ingress.update"
	SemanticDiagnosisCreate    = "diagnosis.create"
	SemanticDiagnosisCancel    = "diagnosis.cancel"
	SemanticDiagnosisApprove   = "diagnosis.approve"
	SemanticAlertRuleCreate    = "alert.rule.create"
	SemanticAlertRuleDelete    = "alert.rule.delete"
	SemanticAlertDuty          = "alert.duty"
	SemanticAlertAck           = "alert.ack"
	SemanticAlertResolve       = "alert.resolve"
	SemanticAgentRevokeToken   = "agent.revoke_token"
	SemanticAgentSelfUpdate    = "agent.selfupdate.event"
	SemanticUserDelete         = "user.delete"
	SemanticUserRevokeTokens   = "user.revoke_tokens"
	SemanticUserResetPassword  = "user.reset_password"
	SemanticAuthPasswordChange = "auth.password_change"
	// 登录锁定/解锁事件（issue #71 判据 4）：审计页据此发现被针对的账号。
	SemanticAuthLoginLockout   = "auth.login_lockout"
	SemanticAuthLoginUnlock    = "auth.login_unlock"
	SemanticArtifactUpload     = "artifact.upload"
	SemanticVerificationCreate = "verification.create"
	SemanticVerificationCancel = "verification.cancel"
	SemanticVerificationRetry  = "verification.retry"
	// 基线扫描触发（TuxBuddy#35 一期）：扇出 ops plugin_action 让节点执行
	// 安全基线扫描（副作用=节点侧扫描进程，属高危动作面）。
	SemanticBaselineScanTrigger = "baseline.scan_trigger"
	SemanticUnknown             = "unknown"
)

// semanticSet 业务语义动作全集（NormalizeSemanticAction 的白名单）。
var semanticSet = map[string]bool{
	SemanticJobApprove:         true,
	SemanticJobExecute:         true,
	SemanticJobRetry:           true,
	SemanticJobCancel:          true,
	SemanticJobReconcile:       true,
	SemanticJobScriptPublish:   true,
	SemanticJobPlaybookPublish: true,
	SemanticJobSchedule:        true,
	SemanticPatchPlan:          true,
	SemanticPatchApprove:       true,
	SemanticPatchApply:         true,
	SemanticPatchRebootApprove: true,
	SemanticPatchReboot:        true,
	SemanticPatchCancel:        true,
	SemanticPatchReconcile:     true,
	SemanticRemediationPlan:    true,

	SemanticCommandRun:          true,
	SemanticOpsCreate:           true,
	SemanticOpsRetry:            true,
	SemanticOpsCancel:           true,
	SemanticRepositorySync:      true,
	SemanticRepositoryPublish:   true,
	SemanticRepositoryRetry:     true,
	SemanticRepositoryCancel:    true,
	SemanticDistributionCreate:  true,
	SemanticCertificateRevoke:   true,
	SemanticCertificateIssue:    true,
	SemanticCertificateRenew:    true,
	SemanticRelayACLCreate:      true,
	SemanticRelayACLUpdate:      true,
	SemanticRelayACLDelete:      true,
	SemanticRelayIngressUpdate:  true,
	SemanticDiagnosisCreate:     true,
	SemanticDiagnosisCancel:     true,
	SemanticDiagnosisApprove:    true,
	SemanticAlertRuleCreate:     true,
	SemanticAlertRuleDelete:     true,
	SemanticAlertDuty:           true,
	SemanticAlertAck:            true,
	SemanticAlertResolve:        true,
	SemanticAgentRevokeToken:    true,
	SemanticAgentSelfUpdate:     true,
	SemanticUserDelete:          true,
	SemanticUserRevokeTokens:    true,
	SemanticUserResetPassword:   true,
	SemanticAuthPasswordChange:  true,
	SemanticAuthLoginLockout:    true,
	SemanticAuthLoginUnlock:     true,
	SemanticArtifactUpload:      true,
	SemanticVerificationCreate:  true,
	SemanticVerificationCancel:  true,
	SemanticVerificationRetry:   true,
	SemanticBaselineScanTrigger: true,
	SemanticUnknown:             true,
}

// highRiskSemanticSet 高危动作集（判据 2：高危动作可枚举查询）。
// 平台侧按 semantic_action IN (此集合) 即可拉出全部高危操作审计。
var highRiskSemanticSet = map[string]bool{
	SemanticJobApprove:         true,
	SemanticJobExecute:         true,
	SemanticJobRetry:           true,
	SemanticJobCancel:          true,
	SemanticJobReconcile:       true,
	SemanticJobScriptPublish:   true,
	SemanticJobPlaybookPublish: true,
	SemanticJobSchedule:        true,
	SemanticPatchPlan:          true,
	SemanticPatchApprove:       true,
	SemanticPatchApply:         true,
	SemanticPatchRebootApprove: true,
	SemanticPatchReboot:        true,
	SemanticPatchCancel:        true,
	SemanticPatchReconcile:     true,
	SemanticRemediationPlan:    true,

	SemanticCommandRun:         true,
	SemanticRepositoryPublish:  true,
	SemanticRepositorySync:     true,
	SemanticDistributionCreate: true,
	SemanticCertificateRevoke:  true,
	SemanticOpsCreate:          true,
	SemanticDiagnosisCreate:    true,
	SemanticDiagnosisApprove:   true,
	SemanticUserDelete:         true,
	SemanticUserRevokeTokens:   true,
	SemanticAgentRevokeToken:   true,
}

// SemanticActions 返回业务语义动作全集（测试与文档用）。
func SemanticActions() []string {
	out := make([]string, 0, len(semanticSet))
	for action := range semanticSet {
		out = append(out, action)
	}
	return out
}

// HighRiskSemanticActions 返回高危动作集合（查询接口 high_risk=1 的过滤面）。
func HighRiskSemanticActions() []string {
	out := make([]string, 0, len(highRiskSemanticSet))
	for action := range highRiskSemanticSet {
		out = append(out, action)
	}
	return out
}

// IsHighRiskSemanticAction 判断动作是否高危。
func IsHighRiskSemanticAction(action string) bool {
	return highRiskSemanticSet[action]
}

// NormalizeSemanticAction 归一化业务语义动作（判据：unknown 动作归一而非
// 拒绝——审计是留痕通道，丢行比存「unknown」更糟）：
//   - 白名单内动作：小写原样返回；
//   - 形如 domain.verb 的点分扩展动作：原样保留（仍可按前缀枚举查询）；
//   - 其余（空串除外）：归一为 unknown；
//   - 空串：返回空（调用方未提供语义动作，保留空值不伪造）。
func NormalizeSemanticAction(raw string) string {
	raw = strings.ToLower(strings.TrimSpace(raw))
	if raw == "" {
		return ""
	}
	if semanticSet[raw] {
		return raw
	}
	if isDottedAction(raw) {
		return raw
	}
	return SemanticUnknown
}

// isDottedAction 判定点分形态（如 foo.bar / foo.bar_baz），白名单外的
// 扩展动作按此形态放行，保证「按前缀枚举」的查询面不被归一破坏。
func isDottedAction(raw string) bool {
	parts := strings.Split(raw, ".")
	if len(parts) < 2 {
		return false
	}
	for _, part := range parts {
		if part == "" {
			return false
		}
		for i, r := range part {
			switch {
			case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			case r == '_' && i > 0:
			default:
				return false
			}
		}
	}
	return true
}
