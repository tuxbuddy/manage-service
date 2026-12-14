// task.go 统一 Task Domain 的状态与投影类型（issue #3）。
//
// 状态集与映射实现位于 internal/pkg/taskstate（dao 层的跨域只读查询也
// 要产出 TaskItem，类型必须在最底层共享）；这里按 Task Contract 语义
// re-export，调用方继续写 task.StateXxx / task.TaskItem。
package task

import "github.com/tuxbuddy/manage-service/internal/pkg/taskstate"

// 统一状态集（Task Contract：组织级评审 §4.1/§5.2）。
const (
	StatePending   = taskstate.StatePending
	StateLeased    = taskstate.StateLeased
	StateRunning   = taskstate.StateRunning
	StateSucceeded = taskstate.StateSucceeded
	StateFailed    = taskstate.StateFailed
	StateCanceled  = taskstate.StateCanceled
	StateUnknown   = taskstate.StateUnknown
)

// Domain 执行域（diagnosis 为 issue #9；verification 为 issue #31 新增）。
const (
	DomainCommand      = taskstate.DomainCommand
	DomainOps          = taskstate.DomainOps
	DomainRepository   = taskstate.DomainRepository
	DomainDiagnosis    = taskstate.DomainDiagnosis
	DomainVerification = taskstate.DomainVerification
)

// NormalizeState 把域内原始状态映射为统一状态（只读投影，不改库）。
func NormalizeState(domain, raw string) string {
	return taskstate.NormalizeState(domain, raw)
}

// IsTerminal 判断统一状态是否终态（unknown 是待对账终态）。
func IsTerminal(state string) bool { return taskstate.IsTerminal(state) }

// NeedsReconcile 判断该状态的任务在重试前是否必须先对账。
func NeedsReconcile(state string) bool { return taskstate.NeedsReconcile(state) }

// TaskItem 是统一查询条目（跨域归一后的只读投影）。
type TaskItem = taskstate.TaskItem
