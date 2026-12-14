// linkage.go 告警域 → 诊断域的最小端口与真实适配器（issue #10 L1→L2）。
//
// 告警域只依赖 DiagnosisLinker 接口，不感知诊断域内部类型——测试注入
// fake（engine_test.go），生产由 diagnosis.Service 适配实现。异常类别 →
// 白名单模板的缺省映射也在这里集中定义（docs/ALERTS.md 同步维护）。
package alert

import (
	"context"
	"fmt"
	"strings"

	diagnosisapp "github.com/tuxbuddy/manage-service/internal/app/diagnosis"
	taskpkg "github.com/tuxbuddy/manage-service/internal/app/task"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// DiagnosisRequest 自动联动创建请求（告警域 → 诊断域）。
type DiagnosisRequest struct {
	ProjectID uint64
	AgentID   uint64
	// Template 白名单模板名（引擎已做映射与风险预检，诊断域二次把关）。
	Template string
	// DurationSec 采样时长上限（诊断域按模板/全局上限二次封顶）。
	DurationSec int
	// RuleID / RuleName 溯源信息（写进系统操作者身份与摘要）。
	RuleID   uint64
	RuleName string
}

// TaskSnapshot 联动任务的只读状态（完成回写用）。
type TaskSnapshot struct {
	// Status 统一状态投影（task.StateXxx）。
	Status string
	// Finished 是否终态（succeeded/failed/canceled/unknown）。
	Finished bool
	Summary  string
}

// DiagnosisLinker 诊断联动端口。真实实现是 diagnosis.Service 的适配器；
// 高危模板、非白名单模板、节点不可用等都会以 error 返回，由引擎转为
// 抑制原因留痕。
type DiagnosisLinker interface {
	// CreateForAutomation 以系统身份创建一次限时诊断任务。
	CreateForAutomation(ctx context.Context, req DiagnosisRequest) (uint64, error)
	// TaskSnapshot 读取任务当前状态。
	TaskSnapshot(ctx context.Context, taskID uint64) (TaskSnapshot, error)
	// CancelTask 人工 resolve 时取消在途联动任务（卸载闭环在诊断域内）。
	CancelTask(ctx context.Context, taskID uint64, actor, reason string) error
}

// diagnosisLink 真实适配器：诊断域的 CreateSystem / CancelSystem 是控制面
// 自动化专用入口（白名单 + 高危拒绝 + 时长封顶 + 节点校验全部保留）。
type diagnosisLink struct {
	svc   *diagnosisapp.Service
	tasks *dao.DiagnosisRepository
}

func (l diagnosisLink) CreateForAutomation(ctx context.Context, req DiagnosisRequest,
) (uint64, error) {
	actor := fmt.Sprintf("alert:rule-%d", req.RuleID)
	view, err := l.svc.CreateSystem(ctx, req.ProjectID, diagnosisapp.CreateInput{
		AgentID:     req.AgentID,
		Template:    req.Template,
		DurationSec: req.DurationSec,
	}, actor)
	if err != nil {
		return 0, err
	}
	return view.ID, nil
}

func (l diagnosisLink) TaskSnapshot(ctx context.Context, taskID uint64) (TaskSnapshot, error) {
	row, err := l.tasks.GetByID(ctx, taskID)
	if err != nil {
		return TaskSnapshot{}, err
	}
	status := taskpkg.NormalizeState(taskpkg.DomainDiagnosis, row.Status)
	return TaskSnapshot{
		Status:   status,
		Finished: taskpkg.IsTerminal(status),
		Summary:  row.Summary,
	}, nil
}

func (l diagnosisLink) CancelTask(ctx context.Context, taskID uint64, actor, reason string) error {
	return l.svc.CancelSystem(ctx, taskID, actor, reason)
}

// defaultTemplateFor 异常类别 → 白名单诊断模板的缺省映射（规则未显式指定
// Template 时生效）。映射依据：异常面与探针观测面的对应关系：
//
//   - net.*（skb_drop / tcp_retrans）→ net_path（高危：自动联动会被诊断域
//     拒绝，规则创建期即拒绝 auto+高危组合，此类规则只能「仅告警人工诊断」）；
//   - blockio.*（latency 等）→ blockio_slow（慢 IO / 块设备延迟专项）；
//   - disk_health.*（issue #37 坏盘指标族）→ blockio_slow（SMART 劣化 / kmsg
//     IO error / EDAC 的观测面同为块设备路径，专项探针直接覆盖）；
//   - memory.*（oom / direct_reclaim）→ sched_offcpu（直接回收与分配停顿
//     表现为阻塞栈，Off-CPU 分析可见回收路径）；
//   - sched.*（runqlat）→ sched_offcpu（调度延迟即 runnable 但不上 CPU）；
//   - cpu.*（throttling 节流）→ sched_offcpu：被限流的任务 runnable 却上不了
//     CPU，与 Off-CPU 证据同链互补（manage-service#47 判据3）；
//   - 其余未知类别 → sched_offcpu（风险最低的通用探针）。
func defaultTemplateFor(kind string) string {
	switch {
	case strings.HasPrefix(kind, "net."):
		return model.DiagnosisTemplateNetPath
	case strings.HasPrefix(kind, "blockio."), strings.HasPrefix(kind, "disk_health."):
		return model.DiagnosisTemplateBlockIOSlow
	case strings.HasPrefix(kind, "cpu."):
		return model.DiagnosisTemplateSchedOffCPU
	default:
		// memory.* / sched.* 与未知类别统一走 Off-CPU。
		return model.DiagnosisTemplateSchedOffCPU
	}
}

// TemplateMappings 返回缺省映射快照（控制台展示用）。
func TemplateMappings() []map[string]string {
	out := []map[string]string{}
	for _, m := range []struct{ prefix, template string }{
		{"net.*", model.DiagnosisTemplateNetPath},
		{"blockio.*", model.DiagnosisTemplateBlockIOSlow},
		{"disk_health.*", model.DiagnosisTemplateBlockIOSlow},
		{"memory.*", model.DiagnosisTemplateSchedOffCPU},
		{"sched.*", model.DiagnosisTemplateSchedOffCPU},
		{"cpu.*", model.DiagnosisTemplateSchedOffCPU},
		{"*（其余）", model.DiagnosisTemplateSchedOffCPU},
	} {
		out = append(out, map[string]string{"kind_prefix": m.prefix, "template": m.template})
	}
	return out
}
