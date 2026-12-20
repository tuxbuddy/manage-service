package vuln

import "strings"

// rpmvercmp.go — RPM 版本/发布号比较（OCSA 本地匹配用，issue #113）。
//
// 实现与 rpm 官方 rpmvercmp 语义一致：
// 把字符串切成「数字段 / 非数字段」交替序列，逐段比较：
//   - 数字段按整数值比（去前导零，"1.05" 与 "1.5" 数值相等）；
//   - 字母段按 ASCII 比；
//   - 数字段 > 字母段；
//   - 一方段耗尽：剩余方更新（rpm 没有隐式 pre-release，"1.5rc1" > "1.5"），
//     仅剩余以 '~' 开头例外（"1.0~rc1" < "1.0"）。
//
// 只用于 OCSA 公告的 version/release 比较；OSV 侧匹配在服务端做，不走这里。

// rpmvercmp 返回 -1/0/1（a<b / 相等 / a>b）。
func rpmvercmp(a, b string) int {
	if a == b {
		return 0
	}
	segsA := rpmSegments(a)
	segsB := rpmSegments(b)
	for i := 0; i < len(segsA) || i < len(segsB); i++ {
		switch {
		case i >= len(segsA):
			// a 耗尽、b 有剩余：官方语义=剩余方更新，仅 '~' 例外（pre-release）。
			if strings.HasPrefix(segsB[i].text, "~") {
				return 1
			}
			return -1
		case i >= len(segsB):
			if strings.HasPrefix(segsA[i].text, "~") {
				return -1
			}
			return 1
		}
		if cmp := compareRpmSegment(segsA[i], segsB[i]); cmp != 0 {
			return cmp
		}
	}
	return 0
}

type rpmSegment struct {
	text    string
	numeric bool
}

// rpmSegments 切段：连续数字为一段、连续非数字为一段；'.' 作分隔跳过；
// '~' 保留在段首（作为最老标记参与比较）。
func rpmSegments(s string) []rpmSegment {
	var out []rpmSegment
	runes := []rune(s)
	i := 0
	for i < len(runes) {
		start := i
		numeric := isDigit(runes[i])
		for i < len(runes) {
			if runes[i] == '~' && i > start {
				// '~' 只在段首有意义：遇到即结束当前段，让 '~' 开新段。
				break
			}
			if isDigit(runes[i]) != numeric {
				break
			}
			i++
		}
		text := string(runes[start:i])
		if text != "." {
			out = append(out, rpmSegment{text: text, numeric: numeric})
		}
		if i < len(runes) && runes[i] == '.' {
			i++
		}
	}
	return out
}

// compareRpmSegment 单段比较：数字段比整数（等值时长者胜）；字母段比
// ASCII；数字段胜字母段；'~' 段最老。
func compareRpmSegment(a, b rpmSegment) int {
	if a.text == b.text {
		return 0
	}
	// '~' 开头的段（含 "~rc1" 这类）比任何普通段都老。
	aTilde := strings.HasPrefix(a.text, "~")
	bTilde := strings.HasPrefix(b.text, "~")
	if aTilde && !bTilde {
		return -1
	}
	if bTilde && !aTilde {
		return 1
	}
	if a.numeric && b.numeric {
		na := stripLeadingZeros(a.text)
		nb := stripLeadingZeros(b.text)
		if len(na) != len(nb) {
			if len(na) > len(nb) {
				return 1
			}
			return -1
		}
		if na < nb {
			return -1
		}
		if na > nb {
			return 1
		}
		// 数值相等但文本不同（"09" vs "9"）：rpm 官方语义长者胜，已被
		// 上面长度分支覆盖；此处等值处理保证确定性。
		return 0
	}
	if a.numeric != b.numeric {
		// 数字段 > 字母段（rpm 官方规则）。
		if a.numeric {
			return 1
		}
		return -1
	}
	if a.text < b.text {
		return -1
	}
	return 1
}

func isDigit(r rune) bool { return r >= '0' && r <= '9' }

func stripLeadingZeros(s string) string {
	// 官方源码剥前导零但保留一位（"09"→"9"、"009"→"9"）：
	// 数值相等时 1.05 与 1.5 语义相等。
	for len(s) > 1 && strings.HasPrefix(s, "0") {
		s = s[1:]
	}
	return s
}

// advisoryNevra 是 CSAF product_id 里的包标识（name-epoch:version-release.arch）。
type advisoryNevra struct {
	Name    string
	Epoch   string
	Version string
	Release string
	Arch    string
}

// parseAdvisoryNevra 解析 CSAF 的 product_version product_id，形如
// "pcs-0:0.10.18-2.oc8.3.aarch64"。解析失败的行跳过（不猜测）。
func parseAdvisoryNevra(full string) (advisoryNevra, bool) {
	var out advisoryNevra
	rest := strings.TrimSpace(full)
	if rest == "" {
		return out, false
	}
	// 架构 = 末一个点分段（aarch64 / x86_64 / src / noarch）。
	dot := strings.LastIndex(rest, ".")
	if dot <= 0 {
		return out, false
	}
	out.Arch = rest[dot+1:]
	rest = rest[:dot]
	if out.Arch == "" || !strings.Contains(rest, ":") {
		return out, false
	}
	// name-epoch : version-release
	colon := strings.Index(rest, ":")
	left, right := rest[:colon], rest[colon+1:]
	dash := strings.LastIndex(left, "-")
	if dash <= 0 {
		return out, false
	}
	out.Name, out.Epoch = left[:dash], left[dash+1:]
	dash = strings.LastIndex(right, "-")
	if dash <= 0 {
		return out, false
	}
	out.Version, out.Release = right[:dash], right[dash+1:]
	if out.Name == "" || out.Version == "" || out.Release == "" {
		return out, false
	}
	return out, true
}

// fullAdvisoryRef 拼回 CSAF 引用形态（"OC8-8.10:pcs-0:…-…-…arch"）。
func fullAdvisoryRef(productID, nevra string) string {
	return productID + ":" + nevra
}

// splitFullAdvisoryRef 拆 CSAF 引用：首个 ':' 前是产品（OC8-8.10），后是 NEVRA。
func splitFullAdvisoryRef(ref string) (productID, nevra string, ok bool) {
	colon := strings.Index(ref, ":")
	if colon <= 0 || colon == len(ref)-1 {
		return "", "", false
	}
	return ref[:colon], ref[colon+1:], true
}

// advisoryVersionString 把 CSAF 的 epoch/version/release 拼成与清单可比的
// 形态（inventory 的 rpm 包没有 epoch，这里统一丢 epoch 只比 version-release）。
func advisoryVersionString(epoch, version, release string) string {
	return version + "-" + release
}
