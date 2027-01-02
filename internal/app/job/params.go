package job

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// ParamSpec 脚本参数声明（与 job_script_versions.param_schema_json 对应）。
type ParamSpec struct {
	Name        string   `json:"name"`
	Type        string   `json:"type"` // string | number | bool | enum
	Required    bool     `json:"required"`
	Default     any      `json:"default"`
	Enum        []string `json:"enum,omitempty"`
	Description string   `json:"description"`
}

var paramNameRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// ParseParamSchema 解析并规范化参数声明。空输入返回 nil。
func ParseParamSchema(raw string) ([]ParamSpec, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || trimmed == "null" {
		return nil, nil
	}
	var specs []ParamSpec
	if err := json.Unmarshal([]byte(trimmed), &specs); err != nil {
		return nil, fmt.Errorf("param schema must be a JSON array: %w", err)
	}
	seen := make(map[string]bool, len(specs))
	for i := range specs {
		spec := &specs[i]
		if !paramNameRe.MatchString(spec.Name) {
			return nil, fmt.Errorf("param schema[%d]: name %q must match [A-Za-z_][A-Za-z0-9_]*", i, spec.Name)
		}
		if seen[ParamEnvKey(spec.Name)] || len(spec.Name) > 64 {
			return nil, fmt.Errorf("param schema: duplicate param %q", spec.Name)
		}
		seen[ParamEnvKey(spec.Name)] = true
		spec.Type = strings.ToLower(strings.TrimSpace(spec.Type))
		if spec.Type == "" {
			spec.Type = "string"
		}
		switch spec.Type {
		case "string", "number", "bool", "enum":
		default:
			return nil, fmt.Errorf("param schema[%q]: unsupported type %q", spec.Name, spec.Type)
		}
		if spec.Type == "enum" && len(spec.Enum) == 0 {
			return nil, fmt.Errorf("param schema[%q]: enum requires non-empty enum values", spec.Name)
		}
	}
	return specs, nil
}

// ParamEnvKey 参数名到环境变量名：JB_<UPPER_NAME>。
func ParamEnvKey(name string) string {
	return "JB_" + strings.ToUpper(name)
}

// RenderParams 校验参数并渲染为环境变量键值对。
//
// 安全约定：参数只以环境变量传递，不拼接进 shell 命令行，避免注入。
// 未声明的参数一律拒绝，防止调用方误以为生效。
func RenderParams(specs []ParamSpec, params map[string]any) (map[string]string, error) {
	env := make(map[string]string, len(specs))
	known := make(map[string]bool, len(specs))
	for _, spec := range specs {
		known[spec.Name] = true
		value, ok := params[spec.Name]
		if (!ok || value == nil) && spec.Default != nil {
			value, ok = spec.Default, true
		}
		if !ok || value == nil {
			if spec.Required {
				return nil, fmt.Errorf("param %q is required", spec.Name)
			}
			continue
		}
		str, err := paramToString(spec, value)
		if err != nil {
			return nil, err
		}
		if strings.ContainsRune(str, 0) || len(str) > 4096 {
			return nil, fmt.Errorf("invalid or oversized param %q", spec.Name)
		}
		env[ParamEnvKey(spec.Name)] = str
	}
	for name := range params {
		if !known[name] {
			return nil, fmt.Errorf("unknown param %q", name)
		}
	}
	if raw, err := json.Marshal(env); err != nil || len(raw) > 32<<10 {
		return nil, fmt.Errorf("combined parameter size exceeds 32 KiB")
	}
	return env, nil
}

func paramToString(spec ParamSpec, value any) (string, error) {
	switch spec.Type {
	case "number":
		switch v := value.(type) {
		case float64:
			return strconv.FormatFloat(v, 'f', -1, 64), nil
		case int:
			return strconv.Itoa(v), nil
		case int64:
			return strconv.FormatInt(v, 10), nil
		case json.Number:
			return v.String(), nil
		default:
			return "", fmt.Errorf("param %q must be a number", spec.Name)
		}
	case "bool":
		switch v := value.(type) {
		case bool:
			return strconv.FormatBool(v), nil
		default:
			return "", fmt.Errorf("param %q must be a boolean", spec.Name)
		}
	case "enum":
		str, ok := value.(string)
		if !ok {
			return "", fmt.Errorf("param %q must be a string", spec.Name)
		}
		for _, allowed := range spec.Enum {
			if str == allowed {
				return str, nil
			}
		}
		return "", fmt.Errorf("param %q must be one of %v", spec.Name, spec.Enum)
	default: // string
		str, ok := value.(string)
		if !ok {
			return "", fmt.Errorf("param %q must be a string", spec.Name)
		}
		return str, nil
	}
}

// NormalizeParams 把任意来源的参数对象规范成 map[string]any（空 = 空 map）。
func NormalizeParams(raw json.RawMessage) (map[string]any, error) {
	out := map[string]any{}
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return out, nil
	}
	if err := json.Unmarshal([]byte(trimmed), &out); err != nil {
		return nil, fmt.Errorf("params must be a JSON object: %w", err)
	}
	return out, nil
}
