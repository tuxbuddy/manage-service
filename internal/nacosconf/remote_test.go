package nacosconf

import (
	"context"
	"testing"
	"time"

	"github.com/tuxbuddy/manage-service/internal/conf"
)

// 缺省关闭（issue #21 判据 5 / 零行为变化）：ConfigEnabled=false 时首读与
// 监听都是 no-op，不建连接、不报错。
func TestRemoteConfigDisabledByDefault(t *testing.T) {
	live := &conf.Config{}
	applied, err := LoadRemote(context.Background(), live)
	if err != nil {
		t.Fatalf("未开启时首读不应报错: %v", err)
	}
	if applied != nil {
		t.Fatalf("未开启时不应有生效字段: %v", applied)
	}
	if err := WatchRemote(context.Background(), live); err != nil {
		t.Fatalf("未开启时挂监听不应报错: %v", err)
	}
}

// Nacos 缺席（本机闭端口）→ 首读失败返回 error 且 live 不被改写：
// 调用方 warn 后回落本地配置（env + CONFIG_PATH），启动不被阻断（判据 3）。
func TestLoadRemoteFallsBackWhenNacosAbsent(t *testing.T) {
	live := &conf.Config{}
	live.Nacos.ConfigEnabled = true
	live.Nacos.Addr = "127.0.0.1:1" // 本机闭端口：连接立即被拒
	live.Nacos.Env = "dev"
	live.Nacos.DataId = "manage-service.yaml"
	live.Nacos.FirstReadAttempts = -1 // 单次读、不退避（测试不等 2s 基数）
	live.Log.Level = "info"
	live.Server.Port = 18080

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	applied, err := LoadRemote(ctx, live)
	if err == nil {
		t.Fatal("Nacos 缺席时期望首读失败（回落本地由调用方负责）")
	}
	if applied != nil {
		t.Fatalf("失败时不应有生效字段: %v", applied)
	}
	if live.Log.Level != "info" || live.Server.Port != 18080 {
		t.Fatalf("首读失败不得改写 live: log=%q port=%d", live.Log.Level, live.Server.Port)
	}
}

// 热更回调（ListenCtx onChange 缝）：只搬白名单字段，next 归库所有不被改写。
func TestHotApplyAppliesWhitelistOnly(t *testing.T) {
	live := &conf.Config{}
	live.Log.Level = "info"
	live.Server.Port = 18080
	live.Alert.CooldownSec = 1800

	next := *live
	next.Log.Level = "debug"
	next.Alert.CooldownSec = 60
	next.Server.Port = 9999 // 非白名单：拒绝
	next.Database.Host = "evil.db"

	hotApply(live)(&next)

	if live.Log.Level != "debug" || live.Alert.CooldownSec != 60 {
		t.Fatalf("白名单字段未生效: log=%q cooldown=%d", live.Log.Level, live.Alert.CooldownSec)
	}
	if live.Server.Port != 18080 || live.Database.Host != "" {
		t.Fatalf("非白名单字段被改写: port=%d db=%q", live.Server.Port, live.Database.Host)
	}
	// next 归库所有：回调不得改写它（ListenCtx 契约）
	if next.Log.Level != "debug" || next.Server.Port != 9999 {
		t.Fatalf("回调改写了 next: %+v", next)
	}
}

// Bootstrap 透传首读重试参数（NACOS_FIRST_READ_ATTEMPTS → registry/nacos
// Bootstrap.FirstReadAttempts）。
func TestBootstrapCarriesFirstReadAttempts(t *testing.T) {
	bs := Bootstrap(conf.NacosConfig{
		Addr: "nacos:8848", DataId: "svc.yaml", FirstReadAttempts: -1,
	})
	if bs.FirstReadAttempts != -1 {
		t.Fatalf("FirstReadAttempts = %d, want -1", bs.FirstReadAttempts)
	}
	if bs.DataId != "svc.yaml" || bs.Addr != "nacos:8848" {
		t.Fatalf("连接参数透传错误: %+v", bs)
	}
}
