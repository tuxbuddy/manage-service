// runtime.go 事件面进程级单例：总线 + 投递器 + 巡检器的装配与常驻
// worker 入口（bootstrap startBackgroundWorkers 调用）。
package event

import (
	"context"
	"sync"
	"time"

	"github.com/tuxbuddy/manage-service/internal/conf"
)

// Runtime 事件面运行时。
type Runtime struct {
	bus        *Bus
	dispatcher *Dispatcher
	watcher    *Watcher
}

var (
	defaultOnce sync.Once
	defaultRT   *Runtime
)

// Default 进程级共享实例（总线必须单例：SSE、dispatcher、watcher 同总线）。
func Default() *Runtime {
	defaultOnce.Do(func() {
		bus := NewBus()
		defaultRT = &Runtime{
			bus:        bus,
			dispatcher: NewDispatcher(bus, DispatcherConfig{}),
			watcher:    NewWatcher(bus, WatcherConfig{}),
		}
	})
	return defaultRT
}

// ResetDefaultForTest 重置单例（测试切换 conf/DB 后重建；生产禁用）。
func ResetDefaultForTest() {
	defaultOnce = sync.Once{}
	defaultRT = nil
}

// Bus 取事件总线（SSE 订阅 / 测试直接发布都走它）。
func (rt *Runtime) Bus() *Bus { return rt.bus }

// Dispatcher 取投递器（测试断言投递状态用）。
func (rt *Runtime) Dispatcher() *Dispatcher { return rt.dispatcher }

// Watcher 取巡检器（测试触发单轮巡检用）。
func (rt *Runtime) Watcher() *Watcher { return rt.watcher }

// RunDispatcher 常驻投递 worker（随 ctx 退出）。参数取 conf.EventConfig
// （EVENT_* 环境变量解析结果，零值由运行侧缺省兜底）。
func (rt *Runtime) RunDispatcher(ctx context.Context, cfg conf.EventConfig) {
	rt.dispatcher.Run(ctx, time.Duration(cfg.DispatchIntervalSec)*time.Second)
}

// RunWatchers 常驻巡检 worker（节点在线 + 任务终态，随 ctx 退出）。
// 节点离线阈值与 agent 域同源（conf Agent.OfflineThresholdSec）。
// 配置了自定义间隔时用本地巡检器（不改共享字段，避免与读方竞态）。
func (rt *Runtime) RunWatchers(ctx context.Context, cfg conf.EventConfig, agentThreshold time.Duration) {
	w := rt.watcher
	if cfg.AgentWatchIntervalSec > 0 || cfg.TaskWatchIntervalSec > 0 {
		w = NewWatcher(rt.bus, WatcherConfig{
			AgentThreshold: agentThreshold,
			AgentInterval:  time.Duration(cfg.AgentWatchIntervalSec) * time.Second,
			TaskInterval:   time.Duration(cfg.TaskWatchIntervalSec) * time.Second,
		})
	}
	go w.RunAgentWatch(ctx)
	w.RunTaskWatch(ctx)
}
