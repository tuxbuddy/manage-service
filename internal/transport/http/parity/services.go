// services.go — parity handler 的服务入口（薄委托到 app/services 单点装载）。
// 生命周期：bootstrap 在数据层就绪后 InitServices；集成测试每用例
// setup() 里 db.Init 之后同样调用（新实例绑定该用例内存库）。
package parity

import (
	appservices "github.com/tuxbuddy/manage-service/internal/app/services"
)

// InitServices 装载领域服务集合（转发 app/services.Init）。
func InitServices() { appservices.Init() }

// S 返回已装载的领域服务集合（handler 使用）。
func S() *appservices.Services { return appservices.Get() }
