package conf

import (
	"fmt"
	"strings"
)

// NacosConfig Nacos 配置面接入配置（issue #21：远程 dataId 加载 + 热更）。
//
// 与 NNSConfig（注册发现面，issue #19/#20 口径）分工：NNS 管「注册自己 +
// 按名发现他人」，本结构管「从配置中心拉配置」。连接参数缺省复用 NNS 的
// ServerAddr/Namespace/Group（Load 里回填），可用 NACOS_CONFIG_* 显式覆盖。
//
// 所有字段缺省零值 = 不接入：NACOS_CONFIG_ENABLED=false（默认）时不首读、
// 不挂 Listen——进程行为与接入前完全一致（零行为变化）。
type NacosConfig struct {
	// ConfigEnabled 配置面开关（NACOS_CONFIG_ENABLED，缺省 false）：开启后
	// 启动期从 dataId 首读远程配置合并进本地配置，并挂 Listen 热更（issue #21）。
	ConfigEnabled bool
	// Addr Nacos 服务端地址 host:port（NACOS_CONFIG_ADDR；缺省复用
	// NNS_SERVER_ADDR）。ConfigEnabled=true 时空值启动 fail-fast。
	Addr string
	// Namespace 配置面命名空间（NACOS_CONFIG_NAMESPACE；缺省复用 NNS_NAMESPACE）。
	Namespace string
	// Group 配置分组（NACOS_CONFIG_GROUP；缺省复用 NNS_GROUP，空值由下游
	// GroupOrDefault 回填 DEFAULT_GROUP）。
	Group string
	// DataId 远程配置 dataId（NACOS_CONFIG_DATA_ID）；缺省按平台口径
	// `<svc>[-prod].yaml`（svc = APP_NAME，prod 见 Env）——issue #21 判据 1。
	DataId string
	// Username / Password Nacos 认证（NACOS_CONFIG_USERNAME / _PASSWORD）。
	// 敏感：本结构整体 yaml:"-"，远程文档无法覆盖连接参数。
	Username string
	Password string
	// Env 运行环境（NACOS_ENV，dev|prod）；缺省按 SERVER_MODE 推导
	// （release → prod）。prod 环境对 DataId 做 `-prod` 后缀强校验（判据 2）。
	Env string
	// FirstReadAttempts 首读重试次数（NACOS_FIRST_READ_ATTEMPTS，透传
	// registry/nacos Bootstrap）：0 = 库缺省 3 次，负数 = 关闭重试（只读一次）。
	FirstReadAttempts int
}

// applyDefaults 按环境推导缺省值（Env → DataId 平台口径）。
// 显式配置的字段一律不覆盖；在 Load 校验前调用。
func (c *NacosConfig) applyDefaults(appName, serverMode string) {
	prod := strings.EqualFold(strings.TrimSpace(serverMode), "release")
	if c.Env == "" {
		if prod {
			c.Env = "prod"
		} else {
			c.Env = "dev"
		}
	}
	// dataId 平台口径：<svc>[-prod].yaml（fuxi 平台 5 服务同口径）。
	if c.DataId == "" && appName != "" {
		if strings.EqualFold(c.Env, "prod") {
			c.DataId = appName + "-prod.yaml"
		} else {
			c.DataId = appName + ".yaml"
		}
	}
}

// validate 接入面校验（issue #21 判据 2，对齐 fuxi internal/config/config.go
// 的 fail-fast 行为）：
//   - ConfigEnabled 开启必须给 Addr（避免「以为在拉远程」的静默假活）；
//   - prod 环境 dataId 必须以 -prod 结尾（去掉 .yaml 扩展名后判尾）——
//     防止 prod 误拉 dev 配置。
func (c *NacosConfig) validate() error {
	if !c.ConfigEnabled {
		return nil
	}
	if strings.TrimSpace(c.Addr) == "" {
		return fmt.Errorf("config: NACOS_CONFIG_ENABLED=true 时必须设置 NACOS_CONFIG_ADDR（或 NNS_SERVER_ADDR）")
	}
	if strings.EqualFold(c.Env, "prod") {
		base := strings.TrimSuffix(strings.TrimSpace(c.DataId), ".yaml")
		if !strings.HasSuffix(base, "-prod") {
			return fmt.Errorf(
				"config: prod 环境 Nacos dataId 必须以 -prod 结尾（平台口径 <svc>[-prod].yaml），got %q",
				c.DataId)
		}
	}
	return nil
}
