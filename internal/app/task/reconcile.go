// reconcile.go 统一 Reconcile 框架（issue #3 建议方案 2）。
//
// 有副作用的任务在重试/重放前必须先对账：查询节点侧实际状态，对账结果
// 为「已完成」直接收敛 Succeeded，禁止盲目重放。节点侧查询按域注入
// （manage-agent#3 的节点结果 Outbox 落地后，ops/command 域可接入真正的
// 节点状态查询；当前默认实现只读控制面库，覆盖「迟到回执已到达」的形态）。
package task

import (
	"context"
	"fmt"

	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
)

// NodeState 是对账查询返回的节点侧事实。
type NodeState struct {
	// State 是节点侧的统一状态（StateSucceeded / StateFailed /
	// StateRunning / StateUnknown）。
	State string
	// Detail 是对账证据摘要（写入任务 message，供审计追溯）。
	Detail string
}

// Reconciler 是单个域的对账器：按域内任务/目标标识查询节点侧真实状态。
type Reconciler interface {
	QueryNodeState(ctx context.Context, ref TaskItem) (NodeState, error)
}

// ReconcilerFunc 便于测试与轻量实现。
type ReconcilerFunc func(ctx context.Context, ref TaskItem) (NodeState, error)

// QueryNodeState 实现 Reconciler。
func (f ReconcilerFunc) QueryNodeState(ctx context.Context, ref TaskItem) (NodeState, error) {
	return f(ctx, ref)
}

// registry 按域装配对账器（services.Init 注入；缺省用 DB 只读对账）。
var registry = map[string]Reconciler{}

// RegisterReconciler 装配域对账器（进程内一次；测试可覆盖后还原）。
func RegisterReconciler(domain string, reconciler Reconciler) {
	registry[domain] = reconciler
}

// dbFallbackReconciler 默认对账器：不接节点侧查询时，返回 Indeterminate
// （StateUnknown + 说明文案）——语义上等价于「对账无法确认，维持 unknown，
// 由人工/运维决定」，绝不臆造「已完成」。
func dbFallbackReconciler() Reconciler {
	return ReconcilerFunc(func(ctx context.Context, ref TaskItem) (NodeState, error) {
		return NodeState{State: StateUnknown,
			Detail: "节点侧状态查询未接入，控制面无迟到回执；维持 unknown"}, nil
	})
}

// Reconcile 对单个任务执行对账，返回节点侧事实。ref.State 应为统一状态
// （NeedsReconcile 为 true 才需要走到这里）。
func Reconcile(ctx context.Context, ref TaskItem) (NodeState, error) {
	reconciler, ok := registry[ref.Domain]
	if !ok || reconciler == nil {
		return dbFallbackReconciler().QueryNodeState(ctx, ref)
	}
	return reconciler.QueryNodeState(ctx, ref)
}

// ConvergeState 把对账结果映射为域内应收敛到的目标状态：
//   - 节点已完成 → StateSucceeded（「控制面超时但节点已执行成功」的收敛出口）；
//   - 节点失败   → StateFailed；
//   - 仍在执行   → StateRunning（解除超时标记，继续等待）；
//   - 无法确认   → StateUnknown（维持，等待下一次对账）。
func ConvergeState(node NodeState) string {
	switch node.State {
	case StateSucceeded:
		return StateSucceeded
	case StateFailed:
		return StateFailed
	case StateRunning, StateLeased:
		return StateRunning
	default:
		return StateUnknown
	}
}

// ReconcileSummary 生成写进任务 message 的对账结论（审计可追溯）。
func ReconcileSummary(ref TaskItem, node NodeState) string {
	return fmt.Sprintf("对账(%s/%d)：节点侧=%s，%s", ref.Domain, ref.TaskID,
		node.State, node.Detail)
}

// ---- 域对账器注册（services.Init 装配；ops 域由 ops.Service 直接实现）----

// dbStateReconciler 通用库侧对账器：以控制面行的当前状态为节点侧事实。
// 适用于「迟到回传会把 unknown 收敛为真实终态」的域（command）：对账时
// 重读一行，能把 Report 已收敛的结果带回统一入口。节点侧 Outbox
// （manage-agent#3）落地后可替换为真实节点查询。
type dbStateReconciler struct {
	lookup func(ctx context.Context, id uint64) (string, error)
}

// QueryNodeState 实现 Reconciler。
func (r dbStateReconciler) QueryNodeState(ctx context.Context, ref TaskItem) (NodeState, error) {
	raw, err := r.lookup(ctx, ref.TaskID)
	if err != nil {
		return NodeState{}, err
	}
	switch NormalizeState(ref.Domain, raw) {
	case StateSucceeded:
		return NodeState{State: StateSucceeded, Detail: "控制面行已收敛为成功（迟到回传）"}, nil
	case StateFailed:
		return NodeState{State: StateFailed, Detail: "控制面行已收敛为失败"}, nil
	case StateRunning, StateLeased:
		return NodeState{State: StateRunning, Detail: "仍在执行"}, nil
	default:
		return NodeState{State: StateUnknown, Detail: "控制面行仍无终态回执"}, nil
	}
}

// CommandReconciler 命令域对账器（读 command_actions 当前状态）。
func CommandReconciler(actions *dao.ActionRepository) Reconciler {
	return dbStateReconciler{lookup: func(ctx context.Context, id uint64) (string, error) {
		action, err := actions.GetByID(ctx, id)
		if err != nil {
			return "", err
		}
		return action.Status, nil
	}}
}

// RepositoryReconciler 仓库域对账器（读 repository_tasks 当前状态；
// 仓库节点任务的租约/重投递语义由 node_tasks 队列承担，fencing token
// 保证旧持有者的迟到提交不会重复生效）。
func RepositoryReconciler(tasks *dao.TaskRepository) Reconciler {
	return dbStateReconciler{lookup: func(ctx context.Context, id uint64) (string, error) {
		row, err := tasks.GetByID(ctx, id)
		if err != nil {
			return "", err
		}
		return row.Status, nil
	}}
}
