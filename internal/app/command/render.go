// Package command 实现命令助手：命令模板、参数渲染、多节点下发与执行记录。
//
// 权限模型沿用项目：项目成员可查看/执行项目命令与平台内置命令；
// 自定义命令仅创建者或项目管理员可修改/删除；内置命令全局只读。
//
// 执行通道是 manage-agent 的 HTTP 拉取：服务端把动作置为 pending，
// agent 拉取时原子租约为 running，执行完成后回传 exit_code/output。
package command

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
)

// 参数类型。
const (
	ParamTypeInput = "input"
	ParamTypeList  = "list"
)

var (
	placeholderPattern = regexp.MustCompile(`\{([A-Za-z_][A-Za-z0-9_]*)\}`)
	paramNamePattern   = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
)

// Param 是命令模板的一个参数定义。
//
// list 类型必须提供 options，下发值必须命中其中之一（适合 ping 次数、日志行数等枚举）。
type Param struct {
	Name     string   `json:"name"`
	Type     string   `json:"type"`
	Required bool     `json:"required"`
	Default  string   `json:"default,omitempty"`
	Describe string   `json:"describe,omitempty"`
	Options  []string `json:"options,omitempty"`
}

// ParseParams 解析数据库中的 params JSON。
func ParseParams(raw string) ([]Param, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" || raw == "null" {
		return nil, nil
	}
	var params []Param
	if err := json.Unmarshal([]byte(raw), &params); err != nil {
		return nil, fmt.Errorf("invalid params: %w", err)
	}
	return params, nil
}

// MarshalParams 序列化参数定义。
func MarshalParams(params []Param) (string, error) {
	if len(params) == 0 {
		return "[]", nil
	}
	raw, err := json.Marshal(params)
	if err != nil {
		return "", err
	}
	return string(raw), nil
}

// ValidateParams 校验参数定义本身。
func ValidateParams(params []Param) error {
	if len(params) > 32 {
		return fmt.Errorf("at most 32 params are allowed")
	}
	seen := make(map[string]bool, len(params))
	for _, param := range params {
		name := strings.TrimSpace(param.Name)
		if !paramNamePattern.MatchString(name) {
			return fmt.Errorf("invalid param name %q (use letters, digits and underscore)", param.Name)
		}
		if seen[name] {
			return fmt.Errorf("duplicate param %q", name)
		}
		seen[name] = true
		switch param.Type {
		case ParamTypeInput:
			if len(param.Options) > 0 {
				return fmt.Errorf("param %q: options only apply to list type", name)
			}
		case ParamTypeList:
			if len(param.Options) == 0 {
				return fmt.Errorf("param %q: list type requires options", name)
			}
			if len(param.Default) > 0 && !containsString(param.Options, param.Default) {
				return fmt.Errorf("param %q: default %q is not in options", name, param.Default)
			}
		default:
			return fmt.Errorf("param %q: type must be input or list", name)
		}
		if len([]rune(param.Describe)) > 200 {
			return fmt.Errorf("param %q: describe is too long", name)
		}
	}
	return nil
}

// ValidateContent 校验模板并确保所有占位符都有定义。
func ValidateContent(content string, params []Param) error {
	content = strings.TrimSpace(content)
	if content == "" {
		return fmt.Errorf("command content is required")
	}
	if len(content) > 64*1024 {
		return fmt.Errorf("command content is too long")
	}
	defined := make(map[string]bool, len(params))
	for _, param := range params {
		defined[param.Name] = true
	}
	for _, match := range placeholderPattern.FindAllStringSubmatch(content, -1) {
		if !defined[match[1]] {
			return fmt.Errorf("placeholder {%s} has no param definition", match[1])
		}
	}
	return nil
}

// Render 用下发值渲染命令模板；字符串按 shell 单引号转义，模板里不要自行加引号。
func Render(content string, params []Param, values map[string]string) (string, error) {
	resolved := make(map[string]string, len(params))
	for _, param := range params {
		value := values[param.Name]
		if strings.TrimSpace(value) == "" {
			value = param.Default
		}
		if param.Type == ParamTypeList && value != "" && !containsString(param.Options, value) {
			return "", fmt.Errorf("param %q must be one of %s", param.Name, strings.Join(param.Options, ", "))
		}
		if param.Required && strings.TrimSpace(value) == "" {
			return "", fmt.Errorf("param %q is required", param.Name)
		}
		if len(value) > 4096 {
			return "", fmt.Errorf("param %q value is too long", param.Name)
		}
		resolved[param.Name] = value
	}
	rendered := placeholderPattern.ReplaceAllStringFunc(content, func(token string) string {
		name := token[1 : len(token)-1]
		return shellQuote(resolved[name])
	})
	if strings.TrimSpace(rendered) == "" {
		return "", fmt.Errorf("rendered command is empty")
	}
	return rendered, nil
}

// shellQuote 用单引号包裹参数值，避免命令注入。
func shellQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", `'\''`) + "'"
}

func containsString(items []string, target string) bool {
	for _, item := range items {
		if item == target {
			return true
		}
	}
	return false
}
