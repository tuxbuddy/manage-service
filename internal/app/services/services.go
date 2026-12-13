// Package services 应用层服务装载点：进程内一次构造、两套传输（HTTP parity
// 与 legacy TCP 网关）共用同一实例集合。此前 handler/网关各自每请求
// NewService()：实例分裂使服务内状态互相看不见（repository 取消注册表、
// metric ClickHouse 单例等都为此打过补丁）。
package services

import (
	"github.com/tuxbuddy/manage-service/internal/app/agent"
	artifactsvc "github.com/tuxbuddy/manage-service/internal/app/artifact"
	auditsvc "github.com/tuxbuddy/manage-service/internal/app/audit"
	commandsvc "github.com/tuxbuddy/manage-service/internal/app/command"
	instancesvc "github.com/tuxbuddy/manage-service/internal/app/instance"
	metricsvc "github.com/tuxbuddy/manage-service/internal/app/metric"
	opssvc "github.com/tuxbuddy/manage-service/internal/app/ops"
	orgsvc "github.com/tuxbuddy/manage-service/internal/app/org"
	plugindata "github.com/tuxbuddy/manage-service/internal/app/plugindata"
	projectsvc "github.com/tuxbuddy/manage-service/internal/app/project"
	bpftelemetry "github.com/tuxbuddy/manage-service/internal/app/bpftelemetry"
)

// Services 持有两套传输共用的领域服务实例集合。
type Services struct {
	Instance   *instancesvc.Service
	Agent      *agent.Service
	Artifact   *artifactsvc.Service
	Ops        *opssvc.Service
	Metric     *metricsvc.Service
	Org        *orgsvc.Service
	Audit      *auditsvc.Service
	Command    *commandsvc.Service
	Project    *projectsvc.Service
	PluginData *plugindata.Service
	BPF        *bpftelemetry.Service
}

var loaded *Services

// Init 构造并装载领域服务集合（进程内一次；读 conf.GlobalConfig）。
func Init() {
	loaded = &Services{
		Instance:   instancesvc.NewService(),
		Agent:      agent.NewService(),
		Artifact:   artifactsvc.NewService(),
		Ops:        opssvc.NewService(),
		Metric:     metricsvc.NewService(),
		Org:        orgsvc.NewService(),
		Audit:      auditsvc.NewService(),
		Command:    commandsvc.NewService(),
		Project:    projectsvc.NewService(),
		PluginData: plugindata.NewService(),
		BPF:        bpftelemetry.NewService(),
	}
	// bpf 遥测委托（issue #8）：插件数据入口按 data_type 分流后，41/42
	// 条目交给 BPF 服务入库。插件入口（HTTP + 旧 TCP 帧）共用同一委托。
	plugindata.SetTypedHandler(loaded.BPF)
}

// Get 返回已装载集合（未装载 panic 即编程错误——装配序缺失当场暴露）。
func Get() *Services {
	return loaded
}
