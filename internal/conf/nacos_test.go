package conf

import (
	"strings"
	"testing"
)

// 缺省零值 = 不接入：NACOS_CONFIG_ENABLED 未设置时配置面关闭，校验不拦
// （issue #21 判据 5：零行为变化）。
func TestNacosConfigDisabledByDefault(t *testing.T) {
	path := writeConfig(t, "")
	if err := Init(path); err != nil {
		t.Fatalf("Init 失败: %v", err)
	}
	if GlobalConfig.Nacos.ConfigEnabled {
		t.Fatal("Nacos.ConfigEnabled 缺省应为 false（零行为变化）")
	}
	if err := GlobalConfig.Nacos.validate(); err != nil {
		t.Fatalf("未开启时不应校验: %v", err)
	}
	// 未开启时 dataId 推导照常做（供注册面/排障查看），但不构成接入。
	if GlobalConfig.Nacos.DataId != "manage-service.yaml" {
		t.Fatalf("dataId 缺省应按平台口径推导，got %q", GlobalConfig.Nacos.DataId)
	}
}

// namespace/dataId 按环境推导（issue #21 判据 1：平台口径 <svc>[-prod].yaml）。
func TestNacosDefaultsByEnvironment(t *testing.T) {
	cases := []struct {
		name     string
		mode     string
		wantEnv  string
		wantData string
	}{
		{"debug 环境", "debug", "dev", "manage-service.yaml"},
		{"release 环境", "release", "prod", "manage-service-prod.yaml"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := &NacosConfig{}
			c.applyDefaults("manage-service", tc.mode)
			if c.Env != tc.wantEnv {
				t.Errorf("Env = %q, want %q", c.Env, tc.wantEnv)
			}
			if c.DataId != tc.wantData {
				t.Errorf("DataId = %q, want %q", c.DataId, tc.wantData)
			}
		})
	}
}

// 显式配置一律优先于推导缺省。
func TestNacosExplicitConfigWins(t *testing.T) {
	c := &NacosConfig{Env: "prod", DataId: "custom-prod.yaml"}
	c.applyDefaults("manage-service", "debug")
	if c.Env != "prod" || c.DataId != "custom-prod.yaml" {
		t.Fatalf("显式配置被覆盖: %+v", c)
	}
}

// prod 环境 dataId 必须以 -prod 结尾（issue #21 判据 2，对齐 fuxi
// internal/config/config.go 的 fail-fast）：防止 prod 误拉 dev 配置。
func TestNacosProdDataIdSuffixRequired(t *testing.T) {
	cases := []struct {
		name    string
		c       NacosConfig
		wantErr bool
	}{
		{
			"prod 缺 -prod 后缀",
			NacosConfig{ConfigEnabled: true, Addr: "nacos:8848", Env: "prod", DataId: "manage-service.yaml"},
			true,
		},
		{
			"prod 正确后缀",
			NacosConfig{ConfigEnabled: true, Addr: "nacos:8848", Env: "prod", DataId: "manage-service-prod.yaml"},
			false,
		},
		{
			"dev 环境不要求后缀",
			NacosConfig{ConfigEnabled: true, Addr: "nacos:8848", Env: "dev", DataId: "manage-service.yaml"},
			false,
		},
		{
			"开关关闭不校验",
			NacosConfig{Env: "prod", DataId: "manage-service.yaml"},
			false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.c.validate()
			if tc.wantErr {
				if err == nil {
					t.Fatal("期望 fail-fast，实际通过")
				}
				if !strings.Contains(err.Error(), "-prod") {
					t.Fatalf("错误应点名 -prod 后缀口径，got: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("不应报错: %v", err)
			}
		})
	}
}

// 配置面开启必须给 Addr（fail-fast——避免「以为在拉远程」的静默假活）。
func TestNacosConfigEnabledRequiresAddr(t *testing.T) {
	c := NacosConfig{ConfigEnabled: true, Addr: "", Env: "dev", DataId: "manage-service.yaml"}
	err := c.validate()
	if err == nil || !strings.Contains(err.Error(), "NACOS_CONFIG_ADDR") {
		t.Fatalf("NACOS_CONFIG_ENABLED=true 且无 Addr 应报错点名 NACOS_CONFIG_ADDR，got: %v", err)
	}
}

// Load 端到端：NACOS_CONFIG_ENABLED=true + 无 Addr（NNS_SERVER_ADDR 也没配）
// → 启动失败（fail-fast 走完整加载路径，而非只测 validate 单元）。
func TestLoadFailsFastWhenConfigEnabledWithoutAddr(t *testing.T) {
	t.Setenv("NACOS_CONFIG_ENABLED", "true")
	t.Setenv("NACOS_CONFIG_ADDR", "")
	t.Setenv("NNS_SERVER_ADDR", "")
	path := writeConfig(t, "")
	err := Init(path)
	if err == nil || !strings.Contains(err.Error(), "NACOS_CONFIG_ADDR") {
		t.Fatalf("期望启动失败点名 NACOS_CONFIG_ADDR，got: %v", err)
	}
}

// 连接参数缺省复用 NNS 连接身份（同一 Nacos），NACOS_CONFIG_* 显式覆盖优先。
func TestNacosConnectionFallsBackToNNS(t *testing.T) {
	t.Setenv("NACOS_CONFIG_ENABLED", "true")
	t.Setenv("NACOS_CONFIG_ADDR", "")
	t.Setenv("NACOS_CONFIG_NAMESPACE", "")
	t.Setenv("NNS_SERVER_ADDR", "nacos.internal:8848")
	t.Setenv("NNS_NAMESPACE", "team-a")
	path := writeConfig(t, "")
	if err := Init(path); err != nil {
		t.Fatalf("Init 失败: %v", err)
	}
	cfg := GlobalConfig
	if cfg.Nacos.Addr != "nacos.internal:8848" || cfg.Nacos.Namespace != "team-a" {
		t.Fatalf("连接参数未回落 NNS: addr=%q ns=%q", cfg.Nacos.Addr, cfg.Nacos.Namespace)
	}

	// 显式 NACOS_CONFIG_* 优先
	t.Setenv("NACOS_CONFIG_ADDR", "config-center:8848")
	if err := Init(path); err != nil {
		t.Fatalf("Init 失败: %v", err)
	}
	if GlobalConfig.Nacos.Addr != "config-center:8848" {
		t.Fatalf("显式 NACOS_CONFIG_ADDR 未优先: %q", GlobalConfig.Nacos.Addr)
	}
}
