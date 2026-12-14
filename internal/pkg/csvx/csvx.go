// Package csvx 提供 CSV 导出的公式注入（CSV Injection）防护，issue #72。
//
// 背景：hostname / maintainer 等字段由 agent 注册或批量导入自报，属于外部
// 可控输入；导出的 CSV 会被运营用 Excel/WPS 打开，以 = + - @ Tab CR 开头的
// 单元格会被当成公式执行（经典 payload：=cmd|' /C calc'!A0、=HYPERLINK、
// DDE @SUM 等）。
//
// 防护口径（OWASP CSV Injection Cheat Sheet）：对危险前缀的单元格前置一个
// 单引号——Excel/WPS 把前导 ' 当作文本标记（不显示），公式不再求值；
// encoding/csv 的引号转义只负责分隔符/换行，与本函数正交，两层都要有。
package csvx

import "strings"

// formulaPrefixes 会被电子表格当作公式/控制首字符的前缀。
const formulaPrefixes = "=+-@\t\r\n"

// HasFormulaPrefix 判断字符串是否以公式风险字符开头（或空白后紧跟公式符）。
// 供导出中和（Safe）与源头校验（agent 注册 / 资产导入）共用同一判据。
func HasFormulaPrefix(s string) bool {
	if s == "" {
		return false
	}
	if isFormulaByte(s[0]) {
		return true
	}
	// 电子表格导入时可能先 trim 再判公式：前置空白 + 公式符同样中和。
	trimmed := strings.TrimLeft(s, " \t\r\n")
	return trimmed != s && len(trimmed) > 0 && isFormulaByte(trimmed[0])
}

func isFormulaByte(b byte) bool {
	return strings.IndexByte(formulaPrefixes, b) >= 0
}

// Safe 中和单个 CSV 单元格：公式风险前缀前置单引号，其余原样返回。
// 空串与纯数字/普通文本不受影响（导出内容不变）。
func Safe(s string) string {
	if HasFormulaPrefix(s) {
		return "'" + s
	}
	return s
}

// Row 对整行单元格做 Safe（含表头的统一入口；数字格式化结果首字符是数字，
// 经 Safe 原样返回）。csv writer.Write 之前包一层即可。
func Row(cells ...string) []string {
	out := make([]string, len(cells))
	for i, c := range cells {
		out[i] = Safe(c)
	}
	return out
}
