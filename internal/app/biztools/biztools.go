// Package biztools 是 manage-service 面向 ai-service 的业务工具注册表
// （issue #4 边界 + issue #9 对 AI 暴露）。
//
// 职责边界（组织级评审 §2.1）：manage-service 不做任何推理/编排，只以
// REST 业务工具的形式把「查看节点 / 下发诊断 / 查任务」等能力暴露给
// ai-service；ai-service 的 LLM 编排层按本注册表发现工具、以用户 JWT
// 透传调用（见 its internal/app/tools/manager.go 的 ManagerClient）。
// 本包是「工具目录」的单一事实来源：路径/方法/权限要求随端点演进在
// 此更新，ai-service 侧按目录发现即可，不需要改代码。
package biztools

import (
	"sort"
	"sync"
)

// Param 是工具入参描述（JSON Schema 子集，供工具目录展示）。
type Param struct {
	Name        string `json:"name"`
	Type        string `json:"type"`
	Required    bool   `json:"required"`
	Description string `json:"description"`
}

// Tool 是一个可被 ai-service 调用的业务工具。
type Tool struct {
	// Name 工具名（ai-service 工具目录里的 manage_* 前缀即本注册表）。
	Name string `json:"name"`
	// Description 一句话说明（进 LLM 的工具描述）。
	Description string `json:"description"`
	// Method/Path manage-service REST 端点（鉴权沿用控制台 JWT）。
	Method string `json:"method"`
	Path   string `json:"path"`
	// Permission 调用所需的项目角色（端点内部仍会做完整权限校验）。
	Permission string `json:"permission"`
	// Risk 业务风险标记（ai-service 据此决定是否需要工具确认流）。
	Risk string `json:"risk"`
	// Params 入参描述。
	Params []Param `json:"params,omitempty"`
}

var (
	mu       sync.RWMutex
	registry = map[string]Tool{}
)

// Register 注册一个业务工具（进程内一次；同名注册后者覆盖，测试可重建）。
func Register(tool Tool) {
	mu.Lock()
	defer mu.Unlock()
	registry[tool.Name] = tool
}

// List 返回全部已注册工具（按名称排序，输出稳定）。
func List() []Tool {
	mu.RLock()
	defer mu.RUnlock()
	out := make([]Tool, 0, len(registry))
	for _, tool := range registry {
		out = append(out, tool)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// Get 按名称取工具。
func Get(name string) (Tool, bool) {
	mu.RLock()
	defer mu.RUnlock()
	tool, ok := registry[name]
	return tool, ok
}

// Reset 清空注册表（仅测试使用）。
func Reset() {
	mu.Lock()
	defer mu.Unlock()
	registry = map[string]Tool{}
}

// builtin 内置业务工具：随包初始化注册。诊断工具（issue #9）与统一任务
// 查询（issue #3）先行；后续按 #4 的收敛节奏把节点/仓库/审计查询补进目录。
func init() {
	Register(Tool{
		Name: "manage_list_diagnosis_templates",
		Description: "列出远程内核诊断模板白名单（cpu_profile/sched_offcpu/" +
			"blockio_slow/net_path），含风险级别、所需节点能力与时长约束",
		Method: "GET", Path: "/api/v1/diagnosis-templates",
		Permission: "登录用户（项目可见性内）", Risk: "low",
	})
	Register(Tool{
		Name: "manage_grant_diagnosis_approval",
		Description: "签发一次性审批凭证（高危诊断 net_path 的审批载体）：" +
			"绑定 (action, 目标节点, 执行参数哈希, 10 分钟过期)，创建任务时" +
			"以 approval_token 消费——换参数 / 二次使用会被拒绝。签发与创建" +
			"必须传同一组 template/agent_id/duration_sec/params；高危需超管",
		Method: "POST", Path: "/api/v1/projects/{project_id}/diagnosis-tasks/approvals",
		Permission: "项目管理员或超级管理员（高危需超管）", Risk: "high",
		Params: []Param{
			{Name: "project_id", Type: "integer", Required: true, Description: "项目 ID"},
			{Name: "agent_id", Type: "integer", Required: true, Description: "目标节点 ID"},
			{Name: "template", Type: "string", Required: true, Description: "诊断模板（白名单）"},
			{Name: "duration_sec", Type: "integer", Required: false, Description: "采样时长（缺省 60）——与创建时一致，否则参数哈希不符"},
			{Name: "params", Type: "object", Required: false, Description: "过滤条件：与创建时逐字一致（键序无关），否则参数哈希不符"},
		},
	})
	Register(Tool{
		Name: "manage_create_diagnosis_task",
		Description: "对指定节点创建一次远程内核诊断任务（如 60s On-CPU " +
			"profiling）。审批载体（manage-service#48）：medium/low 模板传 " +
			"approved=true；高危模板（net_path）必须传 approval_token（先经 " +
			"manage_grant_diagnosis_approval 签发，绑定执行参数哈希、至多消费" +
			"一次），布尔位对高危无效。duration_sec 缺省 60，上限随模板/全局配置",
		Method: "POST", Path: "/api/v1/projects/{project_id}/diagnosis-tasks",
		Permission: "项目管理员或超级管理员", Risk: "high",
		Params: []Param{
			{Name: "project_id", Type: "integer", Required: true, Description: "项目 ID"},
			{Name: "agent_id", Type: "integer", Required: true, Description: "目标节点 ID（可用 manage_quick_search_instances 按 IP 解析）"},
			{Name: "template", Type: "string", Required: true, Description: "诊断模板（白名单）"},
			{Name: "duration_sec", Type: "integer", Required: false, Description: "采样时长（缺省 60）"},
			{Name: "params", Type: "object", Required: false, Description: "过滤条件：pid/cgroup/container/iface 及采样频率"},
			{Name: "approved", Type: "boolean", Required: false, Description: "布尔审批位：medium/low 模板必须显式 true（与 approval_token 二选一）"},
			{Name: "approval_token", Type: "string", Required: false, Description: "一次性审批凭证：高危模板必填；携带时取代 approved"},
		},
	})
	Register(Tool{
		Name: "manage_get_diagnosis_task",
		Description: "查询诊断任务实时状态与结构化证据摘要；大体积制品" +
			"（火焰图）按 artifact 引用单独下载",
		Method: "GET", Path: "/api/v1/diagnosis-tasks/{task_id}",
		Permission: "登录用户（项目可见性内）", Risk: "low",
		Params: []Param{
			{Name: "task_id", Type: "integer", Required: true, Description: "诊断任务 ID"},
		},
	})
	Register(Tool{
		Name: "manage_cancel_diagnosis_task",
		Description: "取消诊断任务：控制面置 canceled 后由节点下次拉取收到" +
			"卸载指令，probe_unload 回传确认探针已卸载",
		Method: "POST", Path: "/api/v1/diagnosis-tasks/{task_id}/cancel",
		Permission: "项目管理员或超级管理员", Risk: "medium",
		Params: []Param{
			{Name: "task_id", Type: "integer", Required: true, Description: "诊断任务 ID"},
		},
	})
	Register(Tool{
		Name: "manage_list_tasks",
		Description: "统一任务查询：命令/运维/仓库/诊断四域任务合并列出，" +
			"状态归一（pending/leased/running/succeeded/failed/canceled/unknown）",
		Method: "GET", Path: "/api/v1/tasks",
		Permission: "登录用户（项目可见性内）", Risk: "low",
		Params: []Param{
			{Name: "project_id", Type: "integer", Required: false, Description: "项目 ID"},
			{Name: "domain", Type: "string", Required: false, Description: "command/ops/repository/diagnosis"},
			{Name: "state", Type: "string", Required: false, Description: "统一状态过滤"},
			{Name: "keyword", Type: "string", Required: false, Description: "摘要/模板模糊匹配"},
		},
	})
	Register(Tool{
		Name: "manage_get_instance_asset_context",
		Description: "查询主机已授权的业务归属摘要（部门/环境、关联应用与负责人、最近变更）。" +
			"只读；state 标识匹配状态（linked/unlinked/restricted/stale/unavailable/disabled），" +
			"跨项目与实例不存在统一 404",
		Method: "GET", Path: "/api/v1/projects/{project_id}/instances/{agent_id}/asset-context",
		Permission: "登录用户（项目与实例均可见）", Risk: "low",
		Params: []Param{
			{Name: "project_id", Type: "integer", Required: true, Description: "项目（部门）ID"},
			{Name: "agent_id", Type: "integer", Required: true, Description: "主机 ID（可用 manage_list_instances 查询）"},
		},
	})
}
