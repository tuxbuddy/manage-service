package vuln

import (
	"strconv"
	"strings"
)

// dpkgvercmp.go — dpkg 版本比较（Debian/Ubuntu 系发行版的补丁安装后版本校验）。
//
// 实现与 dpkg verrevcmp 语义一致：
//   - 版本形如 [epoch:]upstream[-revision]；epoch 数值比较（缺省 0），
//     upstream 与 revision 分别按 verrevcmp 比较；
//   - 非数字段逐字符比较：'~' 排在所有字符之前（甚至早于字符串结束），
//     字母按 ASCII 排在非字母之前（非字母按 c+256 处理）；
//   - 数字段按数值比较（忽略前导零），数字段大于非数字段。
//
// 只用于补丁安装后版本校验，不参与漏洞匹配口径。

// DPKGVersionCmp 返回 -1/0/1（a<b / 相等 / a>b）。
func DPKGVersionCmp(a, b string) int {
	ea, ua, ra := splitDPKG(a)
	eb, ub, rb := splitDPKG(b)
	if ea != eb {
		if ea < eb {
			return -1
		}
		return 1
	}
	if c := dpkgPartCmp(ua, ub); c != 0 {
		return c
	}
	return dpkgPartCmp(ra, rb)
}

func splitDPKG(v string) (epoch int, upstream, revision string) {
	v = strings.TrimSpace(v)
	epoch = 0
	if i := strings.Index(v, ":"); i > 0 {
		if n, err := strconv.Atoi(v[:i]); err == nil && n >= 0 {
			epoch = n
			v = v[i+1:]
		}
	}
	upstream, revision = v, ""
	if i := strings.LastIndex(v, "-"); i > 0 {
		upstream, revision = v[:i], v[i+1:]
	}
	return epoch, upstream, revision
}

func dpkgCharOrder(c byte) int {
	switch {
	case c == '~':
		return -1
	case c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z':
		return int(c)
	default:
		return int(c) + 256
	}
}

func isASCIIDigit(c byte) bool { return c >= '0' && c <= '9' }

func dpkgPartCmp(a, b string) int {
	i, j := 0, 0
	for i < len(a) || j < len(b) {
		for (i < len(a) && !isASCIIDigit(a[i])) || (j < len(b) && !isASCIIDigit(b[j])) {
			ac, bc := 0, 0
			if i < len(a) && !isASCIIDigit(a[i]) {
				ac = dpkgCharOrder(a[i])
			}
			if j < len(b) && !isASCIIDigit(b[j]) {
				bc = dpkgCharOrder(b[j])
			}
			if ac != bc {
				if ac < bc {
					return -1
				}
				return 1
			}
			if i < len(a) && !isASCIIDigit(a[i]) {
				i++
			}
			if j < len(b) && !isASCIIDigit(b[j]) {
				j++
			}
		}
		for i < len(a) && a[i] == '0' {
			i++
		}
		for j < len(b) && b[j] == '0' {
			j++
		}
		firstDiff := 0
		for i < len(a) && isASCIIDigit(a[i]) && j < len(b) && isASCIIDigit(b[j]) {
			if firstDiff == 0 {
				firstDiff = int(a[i]) - int(b[j])
			}
			i++
			j++
		}
		if i < len(a) && isASCIIDigit(a[i]) {
			return 1
		}
		if j < len(b) && isASCIIDigit(b[j]) {
			return -1
		}
		if firstDiff != 0 {
			if firstDiff < 0 {
				return -1
			}
			return 1
		}
	}
	return 0
}
