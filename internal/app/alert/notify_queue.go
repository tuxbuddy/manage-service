// notify_queue.go 告警通知的异步分发（manage-service#92 剩余项）：
//
//   - 异步队列：notifyAlert 只投递有界队列，固定 worker 池发送——单个渠道
//     慢/挂死不再拖住评估循环与「关闭告警」请求；
//   - 失败重试：指数退避 + 抖动，仍失败落 notify_error（ALERT_NOTIFY_RETRY）；
//   - 风暴聚合：同一评估轮内同一规则的多节点命中合并成一条通知
//     （ALERT_NOTIFY_AGGREGATE），避免机群级告警风暴把群机器人打爆；
//   - 队列满：丢弃该次通知并在告警实例上落 notify_error=queue full。
//
// 开关（全部缺省关 = 同步单次语义与旧行为逐字节一致）：
//
//	ALERT_NOTIFY_ASYNC / ALERT_NOTIFY_WORKERS(2,≤8) / ALERT_NOTIFY_RETRY /
//	ALERT_NOTIFY_AGGREGATE。
//
// 以上开关均可经 env 或本地 YAML（alert.notify_async 等）设置，env 优先
// （manage-service#149）。
package alert

import (
	"context"
	"encoding/json"
	"fmt"
	"math/rand"
	"strings"
	"sync"
	"time"

	"github.com/tuxbuddy/manage-service/internal/conf"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"

	"github.com/oekit/concurrency/async"
)

const notifyQueueCapacity = 256

// notifyQueue 有界队列 + 固定 worker 池。
type notifyQueue struct {
	ch        chan notifyJob
	send      func(payload []byte) error
	record    func(rowIDs []uint64, sendErr string, ok bool)
	workers   int
	attempts  int
	startOnce sync.Once
}

// notifyJob 一次通知投递：payload 入队时构造（行快照），rowIDs 是这条通知
// 覆盖的告警实例（聚合通知覆盖多条）。
type notifyJob struct {
	run     func(context.Context)
	rowIDs  []uint64
	payload []byte
}

func newNotifyQueue(send func([]byte) error, record func([]uint64, string, bool),
	workers, attempts int,
) *notifyQueue {
	if workers <= 0 {
		workers = 2
	}
	if workers > 8 {
		workers = 8
	}
	if attempts < 1 {
		attempts = 1
	}
	return &notifyQueue{
		ch:       make(chan notifyJob, notifyQueueCapacity),
		send:     send,
		record:   record,
		workers:  workers,
		attempts: attempts,
	}
}

// start 将 worker 绑定到首次拉起者的生命周期。只有创建者等待这些
// worker 退出，已入库但来不及执行的任务由下一任的持久化扫描接手。
func (q *notifyQueue) start(ctx context.Context) func() {
	wait := func() {}
	q.startOnce.Do(func() {
		var workers sync.WaitGroup
		workers.Add(q.workers)
		wait = workers.Wait
		for i := 0; i < q.workers; i++ {
			worker := i
			async.GoSafeLabeled(fmt.Sprintf("alert-notify-worker-%d", worker), func() {
				defer workers.Done()
				for {
					select {
					case <-ctx.Done():
						return
					case job := <-q.ch:
						if ctx.Err() != nil {
							return
						}
						q.deliver(ctx, job)
					}
				}
			})
		}
	})
	return wait
}

// enqueue 投递通知；队列满 = 丢弃并在实例上留 notify_error（通知失败不吞
// 告警：控制台列表始终可见）。
func (q *notifyQueue) enqueue(job notifyJob) {
	select {
	case q.ch <- job:
	default:
		if job.run == nil {
			q.record(job.rowIDs, "notify queue full", false)
		} // durable work is picked up by the next sweep
	}
}

// deliver 发送 + 有界重试（指数退避 + 抖动），结果写回实例。
func (q *notifyQueue) deliver(ctx context.Context, job notifyJob) {
	if job.run != nil {
		job.run(ctx)
		return
	}
	var lastErr error
	for attempt := 0; attempt < q.attempts; attempt++ {
		if attempt > 0 {
			// 1s、2s、4s…封顶 10s，±20% 抖动；ctx 取消立即放弃。
			delay := time.Duration(1<<(attempt-1)) * time.Second
			if delay > 10*time.Second {
				delay = 10 * time.Second
			}
			delay += time.Duration(rand.Int63n(int64(delay)/5 + 1))
			timer := time.NewTimer(delay)
			select {
			case <-ctx.Done():
				timer.Stop()
				q.record(job.rowIDs, ctx.Err().Error(), false)
				return
			case <-timer.C:
			}
		}
		if err := q.send(job.payload); err == nil {
			q.record(job.rowIDs, "", true)
			return
		} else {
			lastErr = err
		}
	}
	if lastErr != nil {
		q.record(job.rowIDs, lastErr.Error(), false)
	}
}

// StartNotificationWorkers 供 HTTP 服务在进程启动时调用，评估服务则
// 每个领导任期创建独立实例。首次调用者可在取消 ctx 后等待投递结束。
func (s *Service) StartNotificationWorkers(ctx context.Context) func() {
	if s.queue == nil {
		return func() {}
	}
	return s.queue.start(ctx)
}

// 独立构造 Service 的调用者仍可懒启动。已托管的服务不会更换 ctx。
func (s *Service) ensureNotifyQueue() {
	s.StartNotificationWorkers(context.Background())
}

// enqueueNotify 异步投递一条通知；队列满落 notify_error（不吞告警）。
func (s *Service) enqueueNotify(rowIDs []uint64, payload []byte) {
	if s.queue == nil {
		return
	}
	s.ensureNotifyQueue()
	s.queue.enqueue(notifyJob{rowIDs: rowIDs, payload: payload})
}

// queueRecord 通知结果写回实例（队列 worker 调用；成功记 notified_at，
// 失败记 notify_error——控制台列表始终可见）。
func (s *Service) queueRecord(rowIDs []uint64, sendErr string, ok bool) {
	ctx := context.Background()
	now := s.now()
	for _, id := range rowIDs {
		if id == 0 {
			continue
		}
		if ok {
			_ = s.rules.UpdateInstance(ctx, id, map[string]any{
				"notified_at": now, "updated_at": now,
			})
			continue
		}
		_ = s.rules.UpdateInstance(ctx, id, map[string]any{
			"notify_error": truncateReason(sendErr), "updated_at": now,
		})
	}
}

// flushAggregatedAlerts 同一轮同规则的多条新告警合并为一条通知（#92 风暴
// 聚合）：标题带规则名，正文带命中节点数与前 10 个主机名。发送仍走队列
// （异步关闭时同步直发），成功后逐条记 notified_at。
func (s *Service) flushAggregatedAlerts(ctx context.Context, fired []*model.AlertInstance) {
	if len(fired) == 0 {
		return
	}
	if s.notify == nil {
		s.planNotifications(ctx, fired, nil)
		return
	}
	byRule := map[uint64][]*model.AlertInstance{}
	order := []uint64{}
	for _, row := range fired {
		if _, ok := byRule[row.RuleID]; !ok {
			order = append(order, row.RuleID)
		}
		byRule[row.RuleID] = append(byRule[row.RuleID], row)
	}
	for _, ruleID := range order {
		alerts := byRule[ruleID]
		first := alerts[0]
		unit := "台节点"
		if first.TargetLabel != "" {
			unit = "个目标"
		}
		hosts := make([]string, 0, len(alerts))
		for i, row := range alerts {
			if i == 10 {
				hosts = append(hosts, fmt.Sprintf("…等 %d %s", len(alerts), unit))
				break
			}
			hosts = append(hosts, hostIDLabel(row.ResourceID, row.AgentID)+targetDescription(row.TargetLabel, row.TargetValue))
		}
		summary := fmt.Sprintf("规则 %s（%s）在 %d %s命中：%s",
			first.RuleName, first.Kind, len(alerts), unit, strings.Join(hosts, "、"))
		payload, err := json.Marshal(map[string]any{
			"alert_ids": alertIDs(alerts), "rule_id": first.RuleID,
			"rule_name": first.RuleName, "project_id": first.ProjectID,
			"kind": first.Kind, "source": first.Source,
			"severity": first.Severity, "threshold": first.Threshold,
			"state": model.AlertStateFiring, "count": len(alerts),
			"hosts": hosts, "fired_at": first.FiredAt,
			"summary": truncateSummary(summary),
			"title":   fmt.Sprintf("[TuxBuddy告警] %s %s（%d %s）", first.RuleName, stateLabel(model.AlertStateFiring), len(alerts), unit),
			"text":    "[TuxBuddy告警] " + summary,
		})
		if err != nil {
			continue
		}
		ids := alertIDs(alerts)
		if s.notifyAsync && s.queue != nil {
			s.enqueueNotify(ids, payload)
			continue
		}
		if err := s.notify.Notify(ctx, payload); err != nil {
			_ = s.rules.UpdateInstance(ctx, first.ID, map[string]any{
				"notify_error": truncateReason(err.Error()), "updated_at": s.now(),
			})
			continue
		}
		now := s.now()
		for _, id := range ids {
			_ = s.rules.UpdateInstance(ctx, id, map[string]any{
				"notified_at": now, "updated_at": now,
			})
		}
	}
}

func alertIDs(alerts []*model.AlertInstance) []uint64 {
	ids := make([]uint64, 0, len(alerts))
	for _, row := range alerts {
		ids = append(ids, row.ID)
	}
	return ids
}

func hostIDLabel(resourceID string, agentID uint64) string {
	if resourceID != "" {
		return resourceID
	}
	return fmt.Sprintf("agent-%d", agentID)
}

// notifyQueueOptions 异步通知开关解析结果。
type notifyQueueOptions struct {
	Workers  int
	Attempts int
}

func resolveNotifyQueueOptions() notifyQueueOptions {
	opts := notifyQueueOptions{Workers: 2, Attempts: 1}
	opts.Workers = alertSwitchInt("ALERT_NOTIFY_WORKERS", 2,
		func(a conf.AlertConfig) int { return a.NotifyWorkers })
	if alertSwitch("ALERT_NOTIFY_RETRY",
		func(a conf.AlertConfig) bool { return a.NotifyRetryEnabled }) {
		opts.Attempts = 3
	}
	return opts
}
