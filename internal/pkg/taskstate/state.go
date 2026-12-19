// Package taskstate 是 Task Domain 的统一状态集与只读投影类型（issue #3）。
//
// 独立成 leaf 包的原因：dao 层的跨域只读查询（task_unified.go）要产出
// TaskItem，而 task 包的查询/对账框架依赖 dao——状态类型放在两边共享的
// 最底层，避免 import cycle。状态映射规则与 Unknown 语义说明见
// docs/TASK_DOMAIN.md。
package taskstate

import "fmt"

// TaskState 是统一状态集（Task Contract：组织级评审 §4.1/§5.2）。
const (
	StatePending   = "pending"
	StateLeased    = "leased" // 已被节点领取（租约期内）
	StateRunning   = "running"
	StateSucceeded = "succeeded"
	StateFailed    = "failed"
	StateCanceled  = "canceled"
	// StateUnknown 控制面超时 ≠ 实际执行失败：节点可能已完成并产生副作用。
	// 终态判定前必须先 Reconcile；对账「已完成」→ 收敛 Succeeded。
	// 验证域的 inconclusive（数据缺失无法判定）也归入 unknown 口径：
	// 非明确成败、需再次取证，语义同「待确认终态」。
	StateUnknown = "unknown"
	// StateInconclusive 验证域特有：数据缺失无法判定（issue #31）。
	// 保留独立值供域内展示，统一状态集内按 StateUnknown 归一。
	StateInconclusive = "inconclusive"
)

// Domain 执行域（diagnosis 为 issue #9 新增；verification 为 issue #31
// 新增的修复效果验证域）。
const (
	DomainCommand      = "command"
	DomainOps          = "ops"
	DomainRepository   = "repository"
	DomainDiagnosis    = "diagnosis"
	DomainVerification = "verification"
)

// NormalizeState 把域内原始状态映射为统一状态。映射是只读投影，不改库：
//   - command/ops：timeout（未领取型超时，无副作用）→ failed；
//     unknown（租约超时型，节点可能已执行）→ unknown；
//   - repository：pending→pending、running→running、success→succeeded、
//     failed→failed、canceled→canceled；租约超时被 requeue 回 pending 的
//     任务按 pending 呈现（对账语义由节点任务队列承担）。
func NormalizeState(domain, raw string) string {
	switch raw {
	case StatePending:
		return StatePending
	case StateLeased:
		return StateLeased
	case StateRunning:
		return StateRunning
	case StateSucceeded, "success", "partial_success", "partial":
		return StateSucceeded
	case StateFailed, "timeout":
		return StateFailed
	case StateCanceled, "cancelled", "cancel_requested":
		return StateCanceled
	case StateUnknown:
		return StateUnknown
	}
	// 域内特有值兜底（如 ops 的 sent=已下发未回执；
	// verification 的 inconclusive=数据缺失无法判定 → 归 unknown 待确认口径）。
	switch raw {
	case "sent":
		return StateLeased
	case StateInconclusive:
		return StateUnknown
	}
	if raw == "" {
		return StateUnknown
	}
	return raw
}

// IsTerminal 判断统一状态是否终态。unknown 是「待对账终态」：可参与
// 清理/看板终态统计，但重试前必须先对账。
func IsTerminal(state string) bool {
	switch state {
	case StateSucceeded, StateFailed, StateCanceled, StateUnknown:
		return true
	}
	return false
}

// NeedsReconcile 判断该状态的任务在重试前是否必须先对账：unknown 表示
// 节点可能已执行并产生副作用（控制面只丢了回执），盲目重放会重复变更。
// 重试路径对 failed 目标也应先对账（可能是回执迟到前的形态）。
func NeedsReconcile(state string) bool {
	return state == StateUnknown || state == StateFailed
}

// TaskItem 是统一查询条目（跨域归一后的只读投影）。
type TaskItem struct {
	Domain    string `json:"domain"`
	TaskID    uint64 `json:"task_id"`
	ParentID  uint64 `json:"parent_id,omitempty"` // command 域的批内父任务（批号见 BatchID）
	BatchID   string `json:"batch_id,omitempty"`
	ProjectID uint64 `json:"project_id"`
	// Kind 是域内动作/类型（upgrade/restart/repository_sync/…）。
	Kind string `json:"kind"`
	// State 是统一状态；RawStatus 保留域内原值（审计不丢失信息）。
	State     string `json:"state"`
	RawStatus string `json:"raw_status"`
	// AttemptID 重试代次（1 起步，重试链递增；0 = 域未实现）。
	AttemptID int `json:"attempt_id,omitempty"`
	// FencingToken 仓库域执行时持有的租约 fencing token（0 = 未走租约）。
	FencingToken uint64 `json:"fencing_token,omitempty"`
	Summary      string `json:"summary,omitempty"`
	OperatorName string `json:"operator_name,omitempty"`
	// AgentID 数字节点主键（旧引用形态；迁移期桥接，见
	// docs/RESOURCE_CONTRACT.md）。
	AgentID uint64 `json:"agent_id,omitempty"`
	// ResourceID 稳定资源标识（agent uuid，issue #6）；当前由已落列的域
	// （diagnosis）直接带出，其余域经数字 id 桥接解析。
	ResourceID string `json:"resource_id,omitempty"`
	NodeID     uint64 `json:"node_id,omitempty"`
	// RepositoryID / RepositoryName / StorageNodeName 仓库域专属投影
	// （manage-frontend#21：工作台/任务总览的操作入口与仓库列链接依赖
	// repository_id；名称由投影层批量解析）。
	RepositoryID    uint64 `json:"repository_id,omitempty"`
	RepositoryName  string `json:"repository_name,omitempty"`
	StorageNodeName string `json:"storage_node_name,omitempty"`
	// Trigger 触发方式（manual / schedule / node；仓库域专属）。
	Trigger string `json:"trigger,omitempty"`
	// Total/Succeeded/Failed 仓库域多节点进度三值。
	Total      int32  `json:"total,omitempty"`
	Succeeded  int32  `json:"succeeded,omitempty"`
	Failed     int32  `json:"failed,omitempty"`
	CreatedAt  string `json:"created_at,omitempty"`
	StartedAt  string `json:"started_at,omitempty"`
	FinishedAt string `json:"finished_at,omitempty"`
}

// String 便于日志/审计输出。
func (t *TaskItem) String() string {
	return fmt.Sprintf("%s/%d state=%s raw=%s", t.Domain, t.TaskID, t.State, t.RawStatus)
}
