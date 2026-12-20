package command

import (
	"context"
	"strings"

	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// builtinCommand 是启动时补齐的平台内置命令定义。
type builtinCommand struct {
	Type       string
	Domain     string
	Title      string
	Detail     string
	Content    string
	TimeoutSec int
	Params     []Param
}

// builtinCommands 是命令助手的内置命令集：覆盖连通性、文件、系统与进程排障。
//
// 形态约束（issue #60）：内置命令是 host_root 特权面的开箱能力，模板必须
// 与 manage-agent 特权面白名单（internal/httpreport/privileged.go）对齐——
//   - 每一行是一条独立 argv 形态：不含 `; | $() 2>&1` 等 shell 元字符，
//     不含管道/重定向/命令替换；多段输出用多行内容表达，Run 下发时按行
//     拆成多条 action（特权面一条命令只能是单条 argv）；
//   - 参数值由 Render 统一加单引号，agent 侧按去引号后的形态匹配白名单；
//   - 新增/修改内置命令时必须同步更新 agent 侧 defaultHostCommandPatterns，
//     否则该命令在 host_root 节点上会被 DENIED_BY_HOST_WHITELIST 拒绝
//     （回归见 manage-agent privileged_test.go TestCheckHostCommandBuiltinForms）。
var builtinCommands = []builtinCommand{
	{
		Type: "network", Domain: "网络", Title: "Ping 连通性",
		Detail:  "向目标地址发送 4 个 ICMP 包，用于确认基础连通性",
		Content: "ping -c 4 {target}", TimeoutSec: 60,
		Params: []Param{{Name: "target", Type: ParamTypeInput, Required: true, Describe: "目标 IP 或域名"}},
	},
	{
		Type: "file", Domain: "文件", Title: "查看文件尾部",
		Detail:  "输出文件末尾若干行，适合快速查看日志（路径限只读非敏感目录）",
		Content: "tail -n {lines} {path}", TimeoutSec: 60,
		Params: []Param{
			{Name: "lines", Type: ParamTypeList, Default: "200", Describe: "输出行数", Options: []string{"100", "200", "500", "1000"}},
			{Name: "path", Type: ParamTypeInput, Required: true, Default: "/var/log/syslog", Describe: "文件绝对路径（限 /var/log /var/tmp /opt /srv /data 下的只读目录）"},
		},
	},
	{
		Type: "system", Domain: "系统", Title: "磁盘使用率",
		Detail:  "按挂载点查看磁盘空间占用",
		Content: "df -h", TimeoutSec: 60,
	},
	{
		Type: "system", Domain: "系统", Title: "系统概览",
		Detail:  "运行时长、内存与磁盘概况（逐行执行：uptime / free -h / df -h）",
		Content: "uptime\nfree -h\ndf -h", TimeoutSec: 60,
	},
	{
		Type: "system", Domain: "系统", Title: "主机信息",
		Detail:  "主机名、内核版本与发行版信息（逐行执行：hostname / uname -a / head os-release）",
		Content: "hostname\nuname -a\nhead -n 5 /etc/os-release", TimeoutSec: 60,
	},
	{
		Type: "process", Domain: "进程", Title: "CPU 占用 TOP",
		Detail:  "按 CPU 占用排序查看进程（输出按节点上限截断）",
		Content: "ps aux --sort=-%cpu", TimeoutSec: 60,
	},
	{
		Type: "network", Domain: "网络", Title: "监听端口",
		Detail:  "查看 TCP/UDP 监听端口与对应进程",
		Content: "ss -nutlp", TimeoutSec: 60,
	},
	{
		Type: "network", Domain: "网络", Title: "网卡丢包排查",
		Detail:     "查看网卡统计计数（含丢包/错误计数）；计数持续增长说明存在丢包",
		Content:    "ethtool -S {eth}",
		TimeoutSec: 60,
		Params: []Param{
			{Name: "eth", Type: ParamTypeInput, Default: "eth0", Required: true, Describe: "网卡名"},
		},
	},
	{
		Type: "audit", Domain: "审计", Title: "监控文件修改",
		Detail: "用 auditd 监控文件/目录的写入与属性变更（逐行执行：添加规则 / 列出规则）",
		// 规则已存在时 auditctl 会返回 "Rule exists"（退出码 255）——首跑成功，
		// 重复执行会以 failed 呈现该提示；特权面不接受 shell 过滤形态。
		Content:    "auditctl -w {path} -p wa -k {key}\nauditctl -l",
		TimeoutSec: 60,
		Params: []Param{
			{Name: "path", Type: ParamTypeInput, Required: true, Default: "/etc/passwd", Describe: "文件或目录绝对路径"},
			{Name: "key", Type: ParamTypeInput, Default: "ocm_file_change", Describe: "审计 key"},
		},
	},
	{
		Type: "audit", Domain: "审计", Title: "监控系统时间修改",
		Detail:     "监控 /etc/localtime 与时钟相关配置的变更（逐行执行：添加规则 / 列出规则）",
		Content:    "auditctl -w /etc/localtime -p wa -k ocm_time_change\nauditctl -l",
		TimeoutSec: 60,
	},
	{
		Type: "audit", Domain: "审计", Title: "查看审计事件",
		Detail: "按 key 汇总最近 10 分钟的 auditd 事件（aureport key 报表）",
		// 单条 argv：ausearch 在无匹配事件时退出码为 1（会把「没有事件」
		// 呈现成 failed），aureport key 报表无事件时正常退出。
		Content: "aureport -k --start recent", TimeoutSec: 60,
	},
}

// SeedBuiltins 补齐/刷新平台内置命令（project_id = 0，builtin = true）。
func (s *Service) SeedBuiltins(ctx context.Context) (int, error) {
	created := 0
	for _, def := range builtinCommands {
		paramsJSON, err := MarshalParams(def.Params)
		if err != nil {
			return created, err
		}
		existing, err := s.commands.FindByProjectTitle(ctx, 0, def.Title)
		if err != nil {
			if !isNotFound(err) {
				return created, err
			}
			command := &model.Command{
				ProjectID:  0,
				Type:       def.Type,
				Domain:     def.Domain,
				Title:      def.Title,
				Detail:     def.Detail,
				Language:   "shell",
				Content:    def.Content,
				ParamsJSON: paramsJSON,
				TimeoutSec: def.TimeoutSec,
				Builtin:    true,
			}
			if err := s.commands.Create(ctx, command); err != nil {
				// 多副本并发启动：另一副本可能已插入同 (project,title)——
				// 唯一键冲突视为已存在，继续补齐其余条目（issue #110）。
				if isDuplicateKeyErr(err) {
					continue
				}
				return created, err
			}
			created++
			continue
		}
		if !existing.Builtin {
			continue
		}
		// 内置命令随版本演进：内容与参数由代码兜底刷新，用户不可编辑。
		if err := s.commands.Update(ctx, existing.ID, map[string]any{
			"type":        def.Type,
			"domain":      def.Domain,
			"detail":      def.Detail,
			"content":     def.Content,
			"params":      paramsJSON,
			"timeout_sec": def.TimeoutSec,
			"language":    "shell",
		}); err != nil {
			return created, err
		}
	}
	return created, nil
}

// isDuplicateKeyErr 识别 MySQL(1062)/SQLite/Postgres 唯一约束冲突
// （多副本并发种子兜底用，issue #110；与 auth 域同款判定）。
func isDuplicateKeyErr(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "Duplicate entry") ||
		strings.Contains(msg, "UNIQUE constraint failed") ||
		strings.Contains(msg, "duplicate key value")
}
