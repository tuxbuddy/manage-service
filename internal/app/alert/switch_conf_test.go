package alert

import (
	"os"
	"testing"

	"github.com/tuxbuddy/manage-service/internal/conf"
)

// switchEnvKeys 行为开关对应的 env 键。
var switchEnvKeys = []string{
	"ALERT_METRIC_RULE_SUSTAINED", "ALERT_AUTO_RESOLVE", "ALERT_NOTIFY_ASYNC",
	"ALERT_NOTIFY_AGGREGATE", "ALERT_NOTIFY_RETRY", "ALERT_NOTIFY_WORKERS",
	"ALERT_NOTIFY_RATE_PER_MIN",
}

// withAlertConf 临时替换全局配置并在测试结束恢复。
func withAlertConf(t *testing.T, alert conf.AlertConfig) {
	t.Helper()
	old := conf.GlobalConfig
	t.Cleanup(func() { conf.GlobalConfig = old })
	conf.GlobalConfig = &conf.Config{Alert: alert}
}

// 行为开关取值次序：env 显式设置 > 配置面（本地 YAML alert.*）> 缺省关。
// 回归 manage-service#149：此前这些开关只读 env，本地 YAML 写了无效。
func TestAlertSwitchPrecedence(t *testing.T) {
	for _, k := range switchEnvKeys {
		k := k
		if v, set := os.LookupEnv(k); set {
			t.Cleanup(func() { _ = os.Setenv(k, v) })
		} else {
			t.Cleanup(func() { _ = os.Unsetenv(k) })
		}
		_ = os.Unsetenv(k)
	}

	// 1) 无 env、无配置面：全部缺省关（与旧行为逐字节一致）。
	withAlertConf(t, conf.AlertConfig{})
	svc := NewService()
	if svc.metricSustained || svc.autoResolve || svc.notifyAsync || svc.notifyAggregate || svc.queue != nil {
		t.Fatalf("缺省应全关: sustained=%v autoResolve=%v async=%v aggregate=%v queue=%v",
			svc.metricSustained, svc.autoResolve, svc.notifyAsync, svc.notifyAggregate, svc.queue != nil)
	}
	if opts := resolveNotifyQueueOptions(); opts.Workers != 2 || opts.Attempts != 1 {
		t.Fatalf("缺省队列参数 = %+v, want {2 1}", opts)
	}
	if channelRatePerMinute() != 0 {
		t.Fatalf("缺省限速 = %d, want 0（不限速）", channelRatePerMinute())
	}

	// 2) 配置面打开：开关生效。
	withAlertConf(t, conf.AlertConfig{
		MetricRuleSustained: true, AutoResolve: true, NotifyAsync: true, NotifyAggregate: true,
		NotifyRetryEnabled: true, NotifyWorkers: 6, NotifyRateLimitPerMinute: 30,
	})
	svc = NewService()
	if !svc.metricSustained || !svc.autoResolve || !svc.notifyAsync || !svc.notifyAggregate || svc.queue == nil {
		t.Fatalf("配置面未生效: sustained=%v autoResolve=%v async=%v aggregate=%v queue=%v",
			svc.metricSustained, svc.autoResolve, svc.notifyAsync, svc.notifyAggregate, svc.queue != nil)
	}
	if opts := resolveNotifyQueueOptions(); opts.Workers != 6 || opts.Attempts != 3 {
		t.Fatalf("配置面队列参数 = %+v, want {6 3}", opts)
	}
	if channelRatePerMinute() != 30 {
		t.Fatalf("配置面限速 = %d, want 30", channelRatePerMinute())
	}

	// 3) env 显式设置优先于配置面（含「设了但为空」= 关）。
	t.Setenv("ALERT_NOTIFY_ASYNC", "0")
	t.Setenv("ALERT_NOTIFY_AGGREGATE", "")
	t.Setenv("ALERT_NOTIFY_WORKERS", "3")
	t.Setenv("ALERT_NOTIFY_RATE_PER_MIN", "5")
	t.Setenv("ALERT_NOTIFY_RETRY", "")
	svc = NewService()
	if svc.notifyAsync || svc.notifyAggregate || svc.queue != nil {
		t.Fatalf("env 未覆盖配置面: async=%v aggregate=%v queue=%v",
			svc.notifyAsync, svc.notifyAggregate, svc.queue != nil)
	}
	if !svc.metricSustained || !svc.autoResolve {
		t.Fatal("未设置的 env 键不应影响配置面取值")
	}
	if opts := resolveNotifyQueueOptions(); opts.Workers != 3 || opts.Attempts != 1 {
		t.Fatalf("env 队列参数 = %+v, want {3 1}", opts)
	}
	if channelRatePerMinute() != 5 {
		t.Fatalf("env 限速 = %d, want 5", channelRatePerMinute())
	}

	// 4) env 非法值回落缺省（与此前「仅 env」行为一致）。
	t.Setenv("ALERT_NOTIFY_WORKERS", "abc")
	if opts := resolveNotifyQueueOptions(); opts.Workers != 2 {
		t.Fatalf("非法 env 应回落缺省 2，got %d", opts.Workers)
	}
}
