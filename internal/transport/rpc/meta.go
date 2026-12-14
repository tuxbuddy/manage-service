package rpc

import (
	"github.com/tuxbuddy/manage-service/internal/conf"
)

// ServiceName 返回服务名（供 RPC 探活回显）。
//
// 取运行期配置（conf.GlobalConfig.App.Name），与 HTTP 面 /metrics 的
// namespace、bootstrap 的 WithServiceName 同源，避免多处写死。
func ServiceName() string {
	if cfg := conf.GlobalConfig; cfg != nil && cfg.App.Name != "" {
		return cfg.App.Name
	}
	return "manage-service"
}

// Version 返回服务版本（供 RPC 探活回显）。
//
// 空版本不伪造：未注入时返回空串（调用方可据此判断该实例未带版本信息）。
func Version() string {
	if cfg := conf.GlobalConfig; cfg != nil {
		return cfg.App.Version
	}
	return ""
}
