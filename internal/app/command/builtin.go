package command

import (
	"context"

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
var builtinCommands = []builtinCommand{
	{
		Type: "network", Domain: "网络", Title: "Ping 连通性",
		Detail:  "向目标地址发送 4 个 ICMP 包，用于确认基础连通性",
		Content: "ping -c 4 {target}", TimeoutSec: 60,
		Params: []Param{{Name: "target", Type: ParamTypeInput, Required: true, Describe: "目标 IP 或域名"}},
	},
	{
		Type: "file", Domain: "文件", Title: "查看文件尾部",
		Detail:  "输出文件末尾若干行，适合快速查看日志",
		Content: "tail -n {lines} {path}", TimeoutSec: 60,
		Params: []Param{
			{Name: "lines", Type: ParamTypeList, Default: "200", Describe: "输出行数", Options: []string{"100", "200", "500", "1000"}},
			{Name: "path", Type: ParamTypeInput, Required: true, Describe: "文件绝对路径"},
		},
	},
	{
		Type: "system", Domain: "系统", Title: "磁盘使用率",
		Detail:  "按挂载点查看磁盘空间占用",
		Content: "df -h", TimeoutSec: 60,
	},
	{
		Type: "system", Domain: "系统", Title: "系统概览",
		Detail:  "运行时长、内存与磁盘概况",
		Content: "uptime; echo; free -h; echo; df -h", TimeoutSec: 60,
	},
	{
		Type: "system", Domain: "系统", Title: "主机信息",
		Detail:  "主机名、内核版本与发行版信息",
		Content: "hostname; uname -a; head -n 5 /etc/os-release 2>/dev/null || true", TimeoutSec: 60,
	},
	{
		Type: "process", Domain: "进程", Title: "CPU 占用 TOP",
		Detail:  "按 CPU 占用排序查看进程",
		Content: "ps aux --sort=-%cpu | head -n {lines}", TimeoutSec: 60,
		Params: []Param{
			{Name: "lines", Type: ParamTypeList, Default: "10", Describe: "显示条数", Options: []string{"10", "20", "50"}},
		},
	},
	{
		Type: "network", Domain: "网络", Title: "监听端口",
		Detail:  "查看 TCP/UDP 监听端口与对应进程",
		Content: "ss -tunap", TimeoutSec: 60,
	},
	{
		Type: "network", Domain: "网络", Title: "网卡丢包排查",
		Detail:     "查看网卡错误/丢包计数；计数持续增长说明存在丢包",
		Content:    "ethtool -S {eth} 2>/dev/null | grep -Ei 'crc|drop|err|fau|fifo|out|fail|miss|lost|oo' | grep -vw 0 || true",
		TimeoutSec: 60,
		Params: []Param{
			{Name: "eth", Type: ParamTypeInput, Default: "eth0", Required: true, Describe: "网卡名"},
		},
	},
	{
		Type: "audit", Domain: "审计", Title: "监控文件修改",
		Detail: "用 auditd 监控文件/目录的写入与属性变更",
		// 规则已存在时 auditctl 会返回 "Rule exists"（退出码 255）；这里只过滤这一种
		// 幂等情况，其它错误照常输出，最后由 grep 是否命中判定成败。
		Content:    "auditctl -w {path} -p wa -k {key} 2>&1 | grep -vE 'Rule exists|error while processing'; auditctl -l | grep {key}",
		TimeoutSec: 60,
		Params: []Param{
			{Name: "path", Type: ParamTypeInput, Required: true, Describe: "文件或目录绝对路径"},
			{Name: "key", Type: ParamTypeInput, Default: "ocm_file_change", Describe: "审计 key"},
		},
	},
	{
		Type: "audit", Domain: "审计", Title: "监控系统时间修改",
		Detail:     "监控 /etc/localtime 与时钟相关配置的变更",
		Content:    "auditctl -w /etc/localtime -p wa -k ocm_time_change 2>&1 | grep -vE 'Rule exists|error while processing'; auditctl -l | grep ocm_time_change",
		TimeoutSec: 60,
	},
	{
		Type: "audit", Domain: "审计", Title: "查看审计事件",
		// aureport 不支持 --summary 与 -k 同时使用（会报 Unimplemented option），
		// 查询按 key 用 ausearch；没有事件时退回 aureport 的 key 汇总。
		// 注意不能写成 "ausearch | tail || aureport"：管道的退出码取自 tail（恒为 0），
		// ausearch 的 "<no matches>"（退出码 1）到不了 || 分支。这里先取输出再判断。
		// -ts recent 把扫描范围限制在最近 10 分钟，避免大日志下 ausearch 扫全量拖到超时。
		Detail: "按 key 查询最近 10 分钟的 auditd 事件，没有事件时给 key 汇总",
		Content: "out=$(ausearch -k {key} -ts recent -i 2>/dev/null); " +
			"if [ -n \"$out\" ] && [ \"$out\" != \"<no matches>\" ]; then printf '%s\\n' \"$out\" | tail -n 200; " +
			"else echo '最近 10 分钟没有该 key 的审计事件，下面是 key 汇总：'; aureport -k --start recent | tail -n 50; fi",
		TimeoutSec: 60,
		Params: []Param{
			{Name: "key", Type: ParamTypeInput, Default: "ocm_file_change", Describe: "审计 key"},
		},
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
