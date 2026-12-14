package command

// hostroot.go 下发前的特权面（host_root）可执行性预检（issue #60 判据 3）：
// 控制台在下发前就能看到「该命令在特权面不可执行」，而不是执行后才拿到
// DENIED_BY_HOST_WHITELIST。预检镜像 manage-agent 特权闸门的两条硬规则
// （internal/httpreport/privileged.go）：
//
//  1. shell 元字符 `; | & ` $ > < ( )` 一律拒绝（提权链形态）；
//  2. 换行一律拒绝（sh 的命令分隔符；内置多行命令在下发前已按行拆成
//     单行 action，自定义多行脚本只在非特权面可执行）。
//
// 白名单成员资格无法在控制面完整预判（command_host_allow 是节点本地
// 配置），因此通过预检只代表「不触碰硬闸」；命中节点白名单仍由 agent
// 在执行时裁决。返回的 note 如实区分这两层语义。

import "strings"

// hostShellMetachars 与 manage-agent privileged.go 的 hostShellMetachars
// 保持同一字符集（两仓需同步修改）。
const hostShellMetachars = ";|&`$><()"

// HostRootCheck 预检一条（可能多行的）命令在特权面的可执行性。
// builtin=true 时多行内容视为已在下发时按行拆分的内置命令，逐行检查；
// builtin=false（自定义命令整串下发）时换行本身即拒绝项。
// 返回 (是否通过, 给控制台的说明)。
func HostRootCheck(commandLine string, builtin bool) (bool, string) {
	segments := []string{commandLine}
	if builtin {
		segments = splitCommandSegments(commandLine)
	}
	for _, segment := range segments {
		if strings.ContainsAny(segment, "\n\r") {
			return false, "命令包含换行：特权面（command_host_root）只接受单行命令；" +
				"多行脚本只能在非特权面执行，或改写为单条 argv 形态"
		}
		for _, ch := range segment {
			if strings.ContainsRune(hostShellMetachars, ch) {
				return false, "命令包含 shell 元字符（" + hostShellMetachars +
					"）：特权面（command_host_root）一律拒绝管道/顺序执行/命令替换/重定向形态；" +
					"请改写为单条 argv 命令，或仅在非特权面节点执行"
			}
		}
	}
	if builtin {
		return true, "内置命令（按行下发）：不含特权面拒绝项；实际放行还取决于节点特权面白名单"
	}
	return true, "不含特权面拒绝项（元字符/换行）；实际放行还取决于节点特权面白名单（command_host_allow）"
}

// splitCommandSegments 把渲染后的命令按行拆成分段（丢弃空行）。
// 至少返回一段（原串），保证 Run 的行为对单行命令不变。
func splitCommandSegments(commandLine string) []string {
	lines := strings.Split(commandLine, "\n")
	segments := make([]string, 0, len(lines))
	for _, line := range lines {
		if trimmed := strings.TrimSpace(line); trimmed != "" {
			segments = append(segments, trimmed)
		}
	}
	if len(segments) == 0 {
		return []string{commandLine}
	}
	return segments
}
