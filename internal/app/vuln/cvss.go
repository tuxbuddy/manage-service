package vuln

import (
	"math"
	"strings"
)

// cvss.go — CVSS v3.0/3.1 base score 本地计算（issue #114 D2 决策落地）。
//
// 为什么本地算：OSV 大量公告只有 severity 向量（CVSS_V3）没有
// database_specific.severity 词汇，此前一律落 UNKNOWN。base score 公式是
// FIRST 规范定义的纯函数，本地计算确定且可用规范向量做表驱动测试；
// CVSS 2.0 公式完全不同，不解析（落 UNKNOWN）。
// 严重度分档（FIRST qualitative）：0=None（落 LOW，避免噪音），
// 0.1–3.9 LOW，4.0–6.9 MEDIUM，7.0–8.9 HIGH，9.0–10 CRITICAL。

// cvss3MetricWeights 是 3.0/3.1 共用的 base metric 权重。
var cvss3MetricWeights = map[string]map[string]float64{
	"AV": {"N": 0.85, "A": 0.62, "L": 0.55, "P": 0.2},
	"AC": {"L": 0.77, "H": 0.44},
	"PR": {"N": 0.85, "L": 0.62, "H": 0.27}, // scope changed 时 L/H 用另一组，见 cvss3BaseScore
	"UI": {"N": 0.85, "R": 0.62},
	"C":  {"H": 0.56, "L": 0.22, "N": 0},
	"I":  {"H": 0.56, "L": 0.22, "N": 0},
	"A":  {"H": 0.56, "L": 0.22, "N": 0},
}

// cvss3ScopeChangedPR PR 在 scope changed 下的独立权重（3.1 与 3.0 一致）。
var cvss3ScopeChangedPR = map[string]float64{"N": 0.85, "L": 0.68, "H": 0.5}

// ParseCVSS3Vector 解析 CVSS v3.0/3.1 向量串（"CVSS:3.1/AV:N/..."），返回
// base score 与定性分档；解析失败或关键 metric 缺失返回 ok=false。
// 时间/环境 metric（E/RL/RC/CR/IR/AR）不影响 base score，忽略。
func ParseCVSS3Vector(vector string) (score float64, severity string, ok bool) {
	fields := strings.Split(strings.TrimSpace(vector), "/")
	if len(fields) < 2 {
		return 0, "", false
	}
	metrics := map[string]string{}
	versionOK := false
	for _, field := range fields {
		parts := strings.SplitN(field, ":", 2)
		if len(parts) != 2 {
			continue
		}
		key := strings.ToUpper(strings.TrimSpace(parts[0]))
		value := strings.ToUpper(strings.TrimSpace(parts[1]))
		switch key {
		case "CVSS":
			if value == "3.0" || value == "3.1" {
				versionOK = true
			}
		case "AV", "AC", "PR", "UI", "S", "C", "I", "A":
			metrics[key] = value
		}
	}
	if !versionOK {
		return 0, "", false
	}
	for _, key := range []string{"AV", "AC", "PR", "UI", "S", "C", "I", "A"} {
		value, present := metrics[key]
		if !present {
			return 0, "", false
		}
		if key == "S" {
			if value != "U" && value != "C" {
				return 0, "", false
			}
			continue
		}
		if _, valid := cvss3MetricWeights[key][value]; !valid {
			return 0, "", false
		}
	}
	score = cvss3BaseScore(metrics)
	return score, cvssScoreBucket(score), true
}

// cvss3BaseScore 计算 base score（FIRST CVSS 3.1 规范 §8；3.0 公式相同）。
func cvss3BaseScore(metrics map[string]string) float64 {
	weight := func(key string) float64 { return cvss3MetricWeights[key][metrics[key]] }
	scopeChanged := metrics["S"] == "C"

	// ISS = 1 - (1-C)(1-I)(1-A)
	iss := 1 - (1-weight("C"))*(1-weight("I"))*(1-weight("A"))
	// Impact：未变更 6.42·ISS；变更 7.52·(ISS-0.029) - 3.25·(ISS-0.02)^15
	impact := 0.0
	if scopeChanged {
		impact = 7.52*(iss-0.029) - 3.25*math.Pow(iss-0.02, 15)
	} else {
		impact = 6.42 * iss
	}
	// Exploitability = 8.22·AV·AC·PR·UI（PR 按 scope 取权重）
	pr := weight("PR")
	if scopeChanged {
		pr = cvss3ScopeChangedPR[metrics["PR"]]
	}
	exploitability := 8.22 * weight("AV") * weight("AC") * pr * weight("UI")
	if impact <= 0 {
		return 0
	}
	if scopeChanged {
		return cvssRoundup(math.Min(1.08*(impact+exploitability), 10))
	}
	return cvssRoundup(math.Min(impact+exploitability, 10))
}

// cvssRoundup 规范要求 Roundup（进位到一位小数，不是四舍五入：
// 9.7601666 → 9.8）；epsilon 防 float 表示误差把精确值顶上去
// （9.8 × 10 在浮点里可能是 98.00000000000001）。
func cvssRoundup(value float64) float64 {
	return math.Ceil(value*10-1e-9) / 10
}

// cvssScoreBucket 把 base score 分档；0 分（无影响）落 LOW 避免噪音。
func cvssScoreBucket(score float64) string {
	switch {
	case score >= 9:
		return "CRITICAL"
	case score >= 7:
		return "HIGH"
	case score >= 4:
		return "MEDIUM"
	case score >= 0.1:
		return "LOW"
	}
	return "LOW"
}

// severityFromOSV 在 database_specific.severity 缺失时，从 severity[] 数组
// 的 CVSS_V3 向量本地计算分档（D2 决策）；CVSS 2.0 向量不解析返回空串。
func severityFromOSV(vuln *osvVuln) string {
	for _, entry := range vuln.Severity {
		if !strings.EqualFold(entry.Type, "CVSS_V3") {
			continue
		}
		if _, bucket, ok := ParseCVSS3Vector(entry.Score); ok {
			return bucket
		}
	}
	return ""
}
