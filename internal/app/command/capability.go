package command

// capability.go 命令通道的节点能力门禁（issue #62）：
// 老版本 agent（0.1.1 / 0.2.1）不领取 command-tasks，控制台下发后记录恒
// pending 直到「等待超时」——把「必然没人领」的静默超时变成下发前的显式拒绝。

import (
	"regexp"
)

// minCommandTaskAgentVersion 命令任务通道的最低 agent 版本。
//
// 依据（issue #62 实测）：43 环境 0.1.1 / 0.2.1 节点在线但从未领取命令
// （action 恒 pending → 超时），0.2.2-srctags / 0.2.5-srctags 正常领取
// （df -h 秒级 success）。取 0.2.2 为下限。
const minCommandTaskAgentVersion = "0.2.2"

// minCommandVersionParts 是 minCommandTaskAgentVersion 的数字段
// [major, minor, patch]（手写常量避免解析依赖，与上面的字面量同源维护）。
var minCommandVersionParts = [3]int{0, 2, 2}

// versionPartsPattern 取版本串开头的数字段：可选 v 前缀 + 至少 major、
// 可选 minor/patch；`-srctags` 等后缀不参与（构建后缀不是能力差异）。
var versionPartsPattern = regexp.MustCompile(`^[vV]?(\d+)(?:\.(\d+))?(?:\.(\d+))?`)

// parseVersionParts 解析版本串的 X.Y.Z 数字段（缺段补 0）；
// 无数字前缀（空串 / "dev" 等）返回 nil = 无版本信号。
func parseVersionParts(raw string) []int {
	match := versionPartsPattern.FindStringSubmatch(raw)
	if match == nil {
		return nil
	}
	parts := make([]int, 3)
	for i := 1; i <= 3; i++ {
		if match[i] == "" {
			continue
		}
		value := 0
		for _, ch := range match[i] {
			value = value*10 + int(ch-'0')
		}
		parts[i-1] = value
	}
	return parts
}

// agentSupportsCommandTasks 判断节点是否支持命令任务领取（issue #62 判据 1：
// 按版本下限门禁，不产生 pending 记录）。
//
// 只比较数字段——`0.2.2-srctags` 若按语义化预发布比较会低于 `0.2.2` 而被
// 误拒，而它恰是线上正常领取的版本串形态。无版本信号（空 / "dev" 等不可
// 解析串）不拦：控制面没有 agent 自报 capability 字段、只有 agent_version，
// 已知过旧的实测版本（0.1.1 / 0.2.1）均为可解析串，fail-open 不误伤开发
// 构建与手工导入资产（它们的超时另有原因，不属本门禁的可判定范围）。
func agentSupportsCommandTasks(version string) bool {
	parts := parseVersionParts(version)
	if parts == nil {
		return true
	}
	for i := 0; i < 3; i++ {
		if parts[i] != minCommandVersionParts[i] {
			return parts[i] > minCommandVersionParts[i]
		}
	}
	return true
}
