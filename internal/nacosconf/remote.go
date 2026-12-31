// Package nacosconf 是 Nacos 配置面（issue #21）的客户端接线：启动期首读 +
// Listen 热更。
//
// 职责切分：
//
//   - internal/conf：schema（yaml tag / 敏感字段 yaml:"-"）、prod dataId 强校验
//     （NacosConfig.validate）、启动期整份应用（conf.ApplyStartup）、运行期
//     热更白名单 applier（conf.ApplyHotReload）——纯函数，可单测；
//   - 本包：SDK 客户端装配（依赖隔离纪律：nacos-sdk-go 只经 registry/nacos
//     嵌套模块进入，本包不直接 import SDK）+ LoadAndMerge / ListenCtx 编排。
//
// 失败口径（对齐 fuxi 行为，issue #21 判据 3）：首读失败、监听注册失败都只
// 返回 error 由调用方 warn——回落本地配置（env + CONFIG_PATH）继续跑，绝不
// 阻断启动。
//
// 降级口径（判据 5）：NacosConfig.ConfigEnabled=false（缺省）时两函数都是
// no-op，进程行为与接入前完全一致（零行为变化）。
package nacosconf

import (
	"context"
	"fmt"

	"github.com/oekit/logx"
	"github.com/oekit/pkg/reflectx"
	nacospkg "github.com/oekit/registry/nacos"

	"github.com/tuxbuddy/manage-service/internal/conf"
)

var logger = logx.Delegating("nacosconf")

// Bootstrap 把配置面接入配置转成 registry/nacos 的连接配置（config client
// 工厂入参）。字段一一对应；空值语义交给下游（Group 空 → DEFAULT_GROUP 回填）。
func Bootstrap(c conf.NacosConfig) nacospkg.Bootstrap {
	return nacospkg.Bootstrap{
		Addr:              c.Addr,
		NamespaceId:       c.Namespace,
		Group:             c.Group,
		DataId:            c.DataId,
		Username:          c.Username,
		Password:          c.Password,
		FirstReadAttempts: c.FirstReadAttempts,
	}
}

// LoadRemote 启动期首读远程 dataId（issue #21 判据 1/3）。
//
// 流程：新建 config client → 把 live 深拷贝成基线 → LoadAndMerge（首读带
// 退避重试，NACOS_FIRST_READ_ATTEMPTS 透传 Bootstrap.FirstReadAttempts）→
// 校验合并结果 → 整份应用回 live（conf.ApplyStartup）。
//
// 启动期应用**全部非敏感字段**（不再局限热更白名单）：此时 DB/Redis/监听器/
// 中间件都还没构造，远程 dataId 就是启动配置的真相源；运行期热更仍走
// WatchRemote 的白名单（conf.ApplyHotReload）。
//
// 返回：
//   - applied：实际生效的字段路径（yaml 键名）；
//   - err：首读/合并/校验失败——此时 live 未被改写，调用方 warn 后继续用本地
//     配置（env + CONFIG_PATH YAML），进程不阻断。
func LoadRemote(ctx context.Context, live *conf.Config) ([]string, error) {
	if live == nil || !live.Nacos.ConfigEnabled {
		return nil, nil // 缺省关闭：零行为变化
	}
	bs := Bootstrap(live.Nacos)
	client, err := nacospkg.NewConfigClient(bs)
	if err != nil {
		return nil, fmt.Errorf("nacos config client: %w", err)
	}
	defer client.CloseClient()

	// 基线 = live 的深拷贝：远程只覆盖「文档里显式给出的非零值」，
	// 未给出的字段保持 env/本地 YAML 的现值（OverlayMerge 语义）。
	baseline := reflectx.DeepCopy(*live)
	if err := nacospkg.LoadAndMerge(ctx, client, bs, &baseline); err != nil {
		return nil, err
	}
	// 与本地 Load 同口径：非 sqlite 驱动缺省 max_open_conns = DefaultSQLMaxOpenConns
	// （本地由 DB_MAX_OPEN_CONNS / YAML 算出；远程把 driver 切成 mysql/postgres
	// 且没写 max_open_conns 时同样补缺省，不因缺省值被判非法）。
	if baseline.Database.Driver != "sqlite" && baseline.Database.MaxOpenConns <= 0 {
		baseline.Database.MaxOpenConns = conf.DefaultSQLMaxOpenConns
	}
	// 合并后的整体必须先过与本地 Load 同口径的校验：远程把 release 模式
	// 必需项改坏时整份拒绝、回落本地配置，绝不半套用。
	if err := conf.Validate(&baseline); err != nil {
		return nil, fmt.Errorf("validate nacos remote config: %w", err)
	}
	applied := conf.ApplyStartup(live, &baseline)
	if len(applied) > 0 {
		logger.Info("nacos config loaded", "dataId", bs.DataId, "applied", applied)
	}
	return applied, nil
}

// WatchRemote 挂 Listen 热更监听（issue #21 判据 3）：dataId 变更推送到达时，
// 把白名单字段原地应用到 live（conf.ApplyHotReload）。
//
// 监听生命周期绑定 ctx：ctx 取消即摘除订阅并关闭 config client。注册失败
// 返回 error（调用方 warn——热更失效但首读值继续生效，不阻断启动）。
//
// 与 LoadRemote 各持一个 config client：首读发生在 bootstrap.Run 早期
// （logger 就绪后、装配前），监听挂在 app 生命周期 ctx 上，两段时序不同；
// config client 是轻量 SDK 句柄，重复连接的开销只在开启配置面时发生。
func WatchRemote(ctx context.Context, live *conf.Config) error {
	if live == nil || !live.Nacos.ConfigEnabled {
		return nil // 缺省关闭：零行为变化
	}
	bs := Bootstrap(live.Nacos)
	client, err := nacospkg.NewConfigClient(bs)
	if err != nil {
		return fmt.Errorf("nacos config client: %w", err)
	}
	baseline := reflectx.DeepCopy(*live)
	if err := nacospkg.ListenCtx(ctx, client, bs, &baseline, hotApply(live)); err != nil {
		client.CloseClient()
		return err
	}
	// 注册成功：client 归本监听所有，随 ctx 收尾（Background ctx 无 Done
	// 时不驻留收尾 goroutine——调用方应传可取消 ctx）。
	if done := ctx.Done(); done != nil {
		go func() {
			<-done
			client.CloseClient()
		}()
	}
	return nil
}

// hotApply 构造 ListenCtx 的回调：把库交付的合并快照（归库所有，不得改写）
// 中的白名单字段搬进 live。抽成函数是为了让热更语义可脱离 SDK 单测。
func hotApply(live *conf.Config) func(*conf.Config) {
	return func(next *conf.Config) {
		applied, ignored := conf.ApplyHotReload(live, next)
		logApply("nacos config reloaded", Bootstrap(live.Nacos), applied, ignored)
	}
}

// logApply 记录热更结果：生效字段逐条 Info；被白名单拒绝的远程变更显式
// Warn（运维在 Nacos 上改了但进程不会变——静默忽略会造成「改了没生效」的
// 排障黑洞）。
func logApply(msg string, bs nacospkg.Bootstrap, applied, ignored []string) {
	if len(applied) == 0 && len(ignored) == 0 {
		return
	}
	if len(applied) > 0 {
		logger.Info(msg, "dataId", bs.DataId, "applied", applied)
	}
	if len(ignored) > 0 {
		logger.Warn("nacos config: 非热更字段变更被忽略（需重启生效）",
			"dataId", bs.DataId, "ignored", ignored)
	}
}
