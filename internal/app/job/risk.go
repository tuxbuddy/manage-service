package job

import (
	"fmt"
	"regexp"
	"strings"

	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// BuiltinRule 内置危险规则（代码维护，不落库）。
type BuiltinRule struct {
	Name    string
	Kind    string // command | path | regex
	Pattern string
	Level   string
	Action  string // deny | require_approval
}

// builtinDangerRules 与设计文档 5.5 节一致。
// deny 表示直接拒绝，require_approval 表示提升到 L3 并要求一次性审批凭证。
var builtinDangerRules = []BuiltinRule{
	{Name: "rm-rf-root", Kind: model.JobRuleKindCommand, Pattern: `rm\s+-[a-zA-Z]*r[a-zA-Z]*f[a-zA-Z]*\s+(/\s|/\*|--no-preserve-root|/$)`, Level: model.JobRiskL3, Action: model.JobRuleActionDeny},
	{Name: "mkfs", Kind: model.JobRuleKindCommand, Pattern: `\bmkfs(\.\w+)?\b`, Level: model.JobRiskL3, Action: model.JobRuleActionDeny},
	{Name: "dd-to-device", Kind: model.JobRuleKindCommand, Pattern: `\bdd\b[^\n]*\bof=/dev/`, Level: model.JobRiskL3, Action: model.JobRuleActionDeny},
	{Name: "chmod-777-root", Kind: model.JobRuleKindCommand, Pattern: `chmod\s+-R\s+777\s+/`, Level: model.JobRiskL3, Action: model.JobRuleActionDeny},
	{Name: "reboot-shutdown", Kind: model.JobRuleKindCommand, Pattern: `\b(shutdown|reboot|poweroff|halt)\b`, Level: model.JobRiskL3, Action: model.JobRuleActionRequireApproval},
	{Name: "flush-firewall", Kind: model.JobRuleKindCommand, Pattern: `(iptables\s+-F|nft\s+flush\s+ruleset)`, Level: model.JobRiskL3, Action: model.JobRuleActionRequireApproval},
	{Name: "user-admin-change", Kind: model.JobRuleKindCommand, Pattern: `\b(userdel|visudo)\b|\bpasswd\s+root\b`, Level: model.JobRiskL3, Action: model.JobRuleActionRequireApproval},
	{Name: "curl-pipe-shell", Kind: model.JobRuleKindCommand, Pattern: `(curl|wget)[^|\n]*\|\s*(sh|bash)\b`, Level: model.JobRiskL3, Action: model.JobRuleActionRequireApproval},
}

// RiskMatch 一次规则命中。
type RiskMatch struct {
	Rule    string `json:"rule"`
	Level   string `json:"level"`
	Action  string `json:"action"`
	Builtin bool   `json:"builtin"`
}

// RiskAssessment 风险分类结果。
type RiskAssessment struct {
	DeclaredLevel    string      `json:"declared_level"`
	Level            string      `json:"level"`
	RequiresApproval bool        `json:"requires_approval"`
	Blocked          bool        `json:"blocked"`
	Matches          []RiskMatch `json:"matches,omitempty"`
}

// RiskRank 风险等级序数：L0=0 … L3=3，未知值按 3 处理（保守）。
func RiskRank(level string) int {
	switch strings.ToUpper(strings.TrimSpace(level)) {
	case model.JobRiskL0, "":
		return 0
	case model.JobRiskL1:
		return 1
	case model.JobRiskL2:
		return 2
	}
	return 3
}

// NormalizeRiskLevel 把等级归一为 L0–L3，未知值落 L3。
func NormalizeRiskLevel(level string) string {
	switch RiskRank(level) {
	case 0:
		return model.JobRiskL0
	case 1:
		return model.JobRiskL1
	case 2:
		return model.JobRiskL2
	}
	return model.JobRiskL3
}

// ValidateRiskLevel 校验显式声明的风险等级。
func ValidateRiskLevel(level string) error {
	switch strings.ToUpper(strings.TrimSpace(level)) {
	case "", model.JobRiskL0, model.JobRiskL1, model.JobRiskL2, model.JobRiskL3:
		return nil
	}
	return fmt.Errorf("risk_level must be one of L0, L1, L2, L3")
}

// ClassifyRisk 把脚本正文 + 渲染后的参数环境变量 + 项目自定义规则合并判定。
// 判定顺序：声明等级 → 每条规则命中取最高等级 → deny 命中即 Blocked。
func ClassifyRisk(content string, env map[string]string, declared string, custom []*model.JobDangerRule) RiskAssessment {
	declared = NormalizeRiskLevel(declared)
	out := RiskAssessment{DeclaredLevel: declared, Level: declared}
	text := content
	for _, value := range env {
		text += "\n" + value
	}
	bump := func(level string) {
		if RiskRank(level) > RiskRank(out.Level) {
			out.Level = NormalizeRiskLevel(level)
		}
	}
	for _, rule := range builtinDangerRules {
		if !matchRuleText(rule.Pattern, text) {
			continue
		}
		out.Matches = append(out.Matches, RiskMatch{Rule: rule.Name, Level: rule.Level, Action: rule.Action, Builtin: true})
		bump(rule.Level)
		if rule.Action == model.JobRuleActionDeny {
			out.Blocked = true
		}
	}
	for _, rule := range custom {
		if rule == nil || !rule.Enabled {
			continue
		}
		matched := false
		switch rule.Kind {
		case model.JobRuleKindPath:
			matched = strings.Contains(text, rule.Pattern)
		default:
			matched = matchRuleText(rule.Pattern, text)
		}
		if !matched {
			continue
		}
		level := NormalizeRiskLevel(rule.Level)
		out.Matches = append(out.Matches, RiskMatch{Rule: rule.Name, Level: level, Action: rule.Action, Builtin: false})
		bump(level)
		if rule.Action == model.JobRuleActionDeny {
			out.Blocked = true
		}
	}
	if !safeInspection(content) {
		bump(model.JobRiskL2)
	}
	for _, m := range out.Matches {
		if m.Action == model.JobRuleActionRequireApproval {
			bump(model.JobRiskL2)
		}
	}
	out.RequiresApproval = RiskRank(out.Level) >= 2
	return out
}

func matchRuleText(pattern, text string) bool {
	if strings.TrimSpace(pattern) == "" {
		return false
	}
	re, err := regexp.Compile(pattern)
	if err != nil {
		return false
	}
	return re.MatchString(text)
}

// BuiltinDangerRules 返回内置规则副本（供 API 展示）。
func BuiltinDangerRules() []BuiltinRule {
	out := make([]BuiltinRule, len(builtinDangerRules))
	copy(out, builtinDangerRules)
	return out
}

// Treat an unrecognised program as a change. Declared risk and custom rules can
// raise this floor but cannot turn a general interpreter into a read-only tool.
var inspectionLine = regexp.MustCompile(`^(uptime|whoami|hostname|id|uname( -[asmr]+)?|df( -[hkT]+)?|free( -[hmg]+)?|ss( -[lntup]+)?|ps( aux| -ef)?|echo( ([a-zA-Z0-9_./:@=-]+|\$JB_[A-Z_0-9]+))*)$`)

func safeInspection(content string) bool {
	seen := false
	for _, line := range strings.Split(content, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if !inspectionLine.MatchString(line) {
			return false
		}
		seen = true
	}
	return seen
}
func classifyVersion(v *model.JobScriptVersion, env map[string]string, declared string, rules []*model.JobDangerRule) RiskAssessment {
	if RiskRank(v.RiskLevel) > RiskRank(declared) {
		declared = v.RiskLevel
	}
	out := ClassifyRisk(v.Content, env, declared, rules)
	if v.Interpreter != "bash" && v.Interpreter != "sh" && RiskRank(out.Level) < 2 {
		out.Level = model.JobRiskL2
		out.RequiresApproval = true
	}
	return out
}
