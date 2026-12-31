package conf

import (
	"reflect"
	"strings"

	"github.com/oekit/logx"
)

// 本文件是 Nacos 配置面（issue #21）的热更白名单applier。
//
// 设计口径：远程 dataId 是**整份文档**，远程可以写任何键，但只有白名单
// 字段允许在运行期改写活配置；其余字段（DB/端口/监听地址/TLS/追踪端点/
// 连接参数等）解析后一律忽略并 warn——它们的消费方在启动期把值固化进了
// 连接池/中间件/监听器，运行期改字段值不会（也不该）生效，需要重启。
//
// 白名单入选判据（逐条可验证）：
//  1. 消费方每次使用都从 conf.GlobalConfig 现读（改完下一次调用即生效）；
//  2. 非敏感（敏感字段在 schema 上打 yaml:"-"，远程结构性无法覆盖，
//     对齐平台 check-nacos-configs 门禁判据）；
//  3. 改错的爆炸半径可控（阈值/开关类，不改基础设施拓扑）。
//
// 当前白名单（诚实清单，含生效机制）：
//
//	log.level              —— 副作用钩子：logx.Default().SetLevel 同步全局 logger
//	audit.read_enabled     —— 审计中间件每请求现读（middleware/audit.go）
//	alert.autodiag_enabled —— 评估引擎每轮现读（双门控：规则级 AutoDiagnose 仍需为 true）
//	alert.cooldown_sec / node_concurrency / global_concurrency
//	                       —— 评估引擎每轮现读（engine.go s.cfg()）
//	alert.webhook_url / webhook_timeout_sec —— 通知发送时现读（alert/notify.go）
//	alert.retention_days   —— 评估循环每轮现读（engine.go）
//	diagnosis.*（default_duration_sec / max_duration_sec / max_evidence_bytes /
//	result_ttl_hours / lease_grace_sec / pending_ttl_minutes）
//	                       —— 每个诊断任务构造时现读（diagnosis/service.go s.cfg()）
//
// 明确不在白名单（改动需重启，远程改了只 warn 不生效）：
//   - database.* / redis.* / server.host|port|read_timeout|write_timeout /
//     rpc.* / agent.* 监听与 TLS / tracing.* / clickhouse.* / ai_service.* ——
//     连接与监听拓扑，消费方启动期固化；
//   - alert.eval_interval_sec —— 周期被两处消费：评估引擎 ticker（可热更）与
//     领导门 coord.Supervise 的租约/重试间隔（bootstrap 启动期取值）。只热更
//     一半会造成「节拍变了、租约没变」的半生效状态，故整体要求重启；
//   - auth.jwt_secret / admin_initial_password / auth.oidc.client_secret /
//     agent.register_token / repository.signing_key_passphrase /
//     clickhouse.password / ai_service.token 等敏感字段
//     —— schema 上 yaml:"-"，远程文档里写了也不解析；
//   - nacos.* / nns.*（连接参数）—— yaml:"-"：远程配置不能改「从哪读配置」；
//   - auth.cookie.* / auth.oidc.* / agent.onetime_token_only —— 中间件构造期固化；
//   - auth 登录锁定参数（auth.loginThrottle 构造期固化）、agent 接入限流参数
//     —— 限流状态与参数同生命周期，热更需重建服务；
//   - metric.retention_hours / audit.retention_days / plugindata.retention_hours
//     —— 后台清扫协程启动时取值（传参固化），每轮现读的 alert.retention_days
//     才在白名单内；
//   - command.* 超时上限 / event.* / idempotency.* / coordination.* / verify.*
//     —— worker 构造期固化。

// ApplyHotReload 把 next（远程 dataId 合并后的基线快照）中的白名单字段
// 写回 live（原地改写，live 即 conf.GlobalConfig 指向的活配置）。
//
// 返回：
//   - applied：实际发生变更并已生效的白名单字段路径（yaml 键名，如 "log.level"）；
//   - ignored：next 相对 live 有变更、但不在白名单、被拒绝应用的字段路径
//     （调用方应 warn——运维在 Nacos 上改了这些键但进程不会变）。
//
// 约束：
//   - 不修改 next（ListenCtx 契约：onChange 收到的指针归库所有）；
//   - live 的非白名单字段绝不改写（DB/端口/监听地址等）；
//   - 双方为 nil 时安全 no-op。
//
// 并发口径（诚实说明）：live 由请求路径无锁现读，本函数在热更回调里做
// 字段级原地写——写入均为字宽标量（string/int/bool），无撕裂；理论上与
// 并发读构成 data race，但读方语义是「下一次调用看到新值」的最终一致，
// 与整体替换 GlobalConfig 指针相比还避免了半更新的结构撕裂。
func ApplyHotReload(live, next *Config) (applied, ignored []string) {
	if live == nil || next == nil {
		return nil, nil
	}
	// 先算变更集（live 尚未被改写），再应用白名单，最后求差集。
	changed := diffConfigPaths(live, next)
	applied = applyHotFields(live, next)
	if len(changed) == 0 {
		return applied, nil
	}
	inApplied := make(map[string]struct{}, len(applied))
	for _, p := range applied {
		inApplied[p] = struct{}{}
	}
	for _, p := range changed {
		if _, ok := inApplied[p]; !ok {
			ignored = append(ignored, p)
		}
	}
	return applied, ignored
}

// ApplyStartup 把启动期首读得到的远程合并快照整份写回 live。
//
// 与 ApplyHotReload 的分工：启动期还没有装配任何运行态资源（连接池、监听器、
// 中间件、后台协程都在其后才构造），远程 dataId 里**所有非敏感字段**都可以
// 作为启动配置生效——不再受「热更白名单」限制（白名单是运行期的安全边界：
// 运行期改 DB/端口/TLS 只会半生效，所以运行期仍然只走 ApplyHotReload）。
//
// 敏感字段与连接参数（yaml:"-"）不在远程文档的解码面：next（baseline）是
// live 的深拷贝叠上远程非零值，这些字段原样保留。
//
// 返回发生变化的字段路径（yaml 键名，如 "server.port"），供启动日志留痕。
func ApplyStartup(live, next *Config) []string {
	if live == nil || next == nil {
		return nil
	}
	changed := diffConfigPaths(live, next)
	*live = *next
	return changed
}

// applyHotFields 白名单字段的显式逐条搬运（不用反射写入：白名单是安全
// 边界，必须在 code review 里逐行可见）。只在值确有变化时写入并记录路径。
func applyHotFields(live, next *Config) []string {
	var applied []string
	track := func(path string) { applied = append(applied, path) }

	// log.level：写字段 + 钩子同步全局 logger 级别（LOG_LEVEL 同口径：
	// DEBUG|INFO|WARN|ERROR|OFF，非法值保持现级别）。
	if lvl := strings.TrimSpace(next.Log.Level); lvl != "" && !strings.EqualFold(lvl, live.Log.Level) {
		live.Log.Level = lvl
		track("log.level")
		logx.Default().SetLevel(logx.ParseLogLevelOr(lvl, logx.LevelInfo))
	}

	// audit.read_enabled：读审计开关，审计中间件每请求现读。
	if next.Audit.ReadEnabled != live.Audit.ReadEnabled {
		live.Audit.ReadEnabled = next.Audit.ReadEnabled
		track("audit.read_enabled")
	}

	// alert.*：评估引擎/通知路径每轮现读（eval_interval_sec 不在白名单：
	// 领导门租约/重试间隔启动期固化，见头注释）。
	if next.Alert.AutoDiagEnabled != live.Alert.AutoDiagEnabled {
		live.Alert.AutoDiagEnabled = next.Alert.AutoDiagEnabled
		track("alert.autodiag_enabled")
	}
	if next.Alert.CooldownSec != live.Alert.CooldownSec {
		live.Alert.CooldownSec = next.Alert.CooldownSec
		track("alert.cooldown_sec")
	}
	if next.Alert.NodeConcurrency != live.Alert.NodeConcurrency {
		live.Alert.NodeConcurrency = next.Alert.NodeConcurrency
		track("alert.node_concurrency")
	}
	if next.Alert.GlobalConcurrency != live.Alert.GlobalConcurrency {
		live.Alert.GlobalConcurrency = next.Alert.GlobalConcurrency
		track("alert.global_concurrency")
	}
	if next.Alert.WebhookURL != live.Alert.WebhookURL {
		live.Alert.WebhookURL = next.Alert.WebhookURL
		track("alert.webhook_url")
	}
	if next.Alert.WebhookTimeoutSec != live.Alert.WebhookTimeoutSec {
		live.Alert.WebhookTimeoutSec = next.Alert.WebhookTimeoutSec
		track("alert.webhook_timeout_sec")
	}
	if next.Alert.RetentionDays != live.Alert.RetentionDays {
		live.Alert.RetentionDays = next.Alert.RetentionDays
		track("alert.retention_days")
	}

	// diagnosis.*：每个诊断任务构造时现读（service.go s.cfg()）。
	if next.Diagnosis.DefaultDurationSec != live.Diagnosis.DefaultDurationSec {
		live.Diagnosis.DefaultDurationSec = next.Diagnosis.DefaultDurationSec
		track("diagnosis.default_duration_sec")
	}
	if next.Diagnosis.MaxDurationSec != live.Diagnosis.MaxDurationSec {
		live.Diagnosis.MaxDurationSec = next.Diagnosis.MaxDurationSec
		track("diagnosis.max_duration_sec")
	}
	if next.Diagnosis.MaxEvidenceBytes != live.Diagnosis.MaxEvidenceBytes {
		live.Diagnosis.MaxEvidenceBytes = next.Diagnosis.MaxEvidenceBytes
		track("diagnosis.max_evidence_bytes")
	}
	if next.Diagnosis.ResultTTLHours != live.Diagnosis.ResultTTLHours {
		live.Diagnosis.ResultTTLHours = next.Diagnosis.ResultTTLHours
		track("diagnosis.result_ttl_hours")
	}
	if next.Diagnosis.LeaseGraceSec != live.Diagnosis.LeaseGraceSec {
		live.Diagnosis.LeaseGraceSec = next.Diagnosis.LeaseGraceSec
		track("diagnosis.lease_grace_sec")
	}
	if next.Diagnosis.PendingTTLMinutes != live.Diagnosis.PendingTTLMinutes {
		live.Diagnosis.PendingTTLMinutes = next.Diagnosis.PendingTTLMinutes
		track("diagnosis.pending_ttl_minutes")
	}

	return applied
}

// diffConfigPaths 递归对比两份 Config，返回值有差异的叶子路径（yaml 键名
// 风格，如 "server.port"；无 yaml tag 的字段回落 Go 字段名）。用于把
// 「远程改了但不在白名单」的键挑出来 warn——静默忽略会让运维误以为改
// 生效了。
func diffConfigPaths(a, b *Config) []string {
	var out []string
	diffValue("", reflect.ValueOf(a).Elem(), reflect.ValueOf(b).Elem(), &out)
	return out
}

// diffValue 是 diffConfigPaths 的递归体：struct 逐字段下推，指针处理
// nil/非 nil 与解引用，其余（标量/切片/map）用 DeepEqual 在叶子判定。
func diffValue(prefix string, a, b reflect.Value, out *[]string) {
	if !a.IsValid() || !b.IsValid() || a.Type() != b.Type() {
		return
	}
	switch a.Kind() {
	case reflect.Struct:
		t := a.Type()
		for i := 0; i < a.NumField(); i++ {
			f := t.Field(i)
			if f.PkgPath != "" { // 未导出字段：Config 内没有，防御跳过
				continue
			}
			// yaml:"-" 字段（敏感值 / Nacos 连接参数）结构性不可达远程
			// 文档，不可能来自 Nacos——不进 ignored（进了反而误导排障）。
			if tag := f.Tag.Get("yaml"); tag == "-" {
				continue
			}
			path := yamlFieldName(f)
			if prefix != "" {
				path = prefix + "." + path
			}
			diffValue(path, a.Field(i), b.Field(i), out)
		}
	case reflect.Ptr:
		switch {
		case a.IsNil() && b.IsNil():
			return
		case a.IsNil() != b.IsNil():
			// 一侧为 nil：整棵子树视为变更（如 redis 节从无到有）。
			*out = append(*out, prefix)
		default:
			diffValue(prefix, a.Elem(), b.Elem(), out)
		}
	default:
		if !reflect.DeepEqual(a.Interface(), b.Interface()) {
			*out = append(*out, prefix)
		}
	}
}

// yamlFieldName 取字段的 yaml 键名（去掉 ,omitempty 等选项）；无 tag 时
// 回落字段名——与 yaml.v3 无 tag 时按字段名（大小写不敏感）匹配的口径一致。
func yamlFieldName(f reflect.StructField) string {
	tag := f.Tag.Get("yaml")
	if tag == "" || tag == "-" {
		return f.Name
	}
	if i := strings.IndexByte(tag, ','); i >= 0 {
		tag = tag[:i]
	}
	if tag == "" {
		return f.Name
	}
	return tag
}
