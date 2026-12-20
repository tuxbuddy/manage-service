package vuln

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// osv.go — OSV.dev querybatch 客户端与 OS 生态映射（TuxBuddy#32 分期 1）。
//
// 匹配模型：控制面把 (ecosystem, package, version) 三元组批量发给 OSV，
// 由 OSV 服务端做版本区间判定；控制面不落漏洞库、不做本地版本比较，
// 漏洞库永远不下发 agent（relay 多跳场景不感知）。

const (
	defaultOSVAPIURL   = "https://api.osv.dev/v1"
	maxOSVResponseSize = 64 << 20 // 64 MiB：一批 500 查询命中热门包时响应可观
	osvMaxRetries      = 2        // 首次 + 2 次退避重试（429/5xx/网络错误）
)

// osvQuery 是一条批量匹配查询。
type osvQuery struct {
	Package osvPackage `json:"package"`
	Version string     `json:"version,omitempty"`
}

type osvPackage struct {
	Name      string `json:"name"`
	Ecosystem string `json:"ecosystem"`
}

// osvVuln 只取展示与修复计划需要的字段。
type osvVuln struct {
	ID               string           `json:"id"`
	Summary          string           `json:"summary"`
	Aliases          []string         `json:"aliases"`
	Affected         []osvAffected    `json:"affected"`
	Severity         []osvSeverity    `json:"severity"`
	DatabaseSpecific map[string]any   `json:"database_specific"`
	Modified         string           `json:"modified"`
	References       []map[string]any `json:"references"`
}

type osvAffected struct {
	Package osvPackage `json:"package"`
	Ranges  []osvRange `json:"ranges"`
}

type osvRange struct {
	Type   string           `json:"type"`
	Events []map[string]any `json:"events"`
}

type osvSeverity struct {
	Type  string `json:"type"`
	Score string `json:"score"`
}

// osvClient 是 OSV.dev 的最小 HTTP 客户端（querybatch 一个接口）。
type osvClient struct {
	base  string
	http  *http.Client
	nowFn func() time.Time
}

func newOSVClient(base string, timeout time.Duration) *osvClient {
	if base == "" {
		base = defaultOSVAPIURL
	}
	return &osvClient{
		base:  strings.TrimRight(base, "/"),
		http:  &http.Client{Timeout: timeout},
		nowFn: time.Now,
	}
}

// QueryBatch 一次批量查询（调用方负责分批，OSV 上限 1000 条/次）。
// 返回 results 与请求一一对应；无命中为 nil。
func (c *osvClient) QueryBatch(ctx context.Context, queries []osvQuery) ([][]*osvVuln, error) {
	body, err := json.Marshal(map[string]any{"queries": queries})
	if err != nil {
		return nil, fmt.Errorf("marshal queries: %w", err)
	}
	var lastErr error
	for attempt := 0; attempt <= osvMaxRetries; attempt++ {
		if attempt > 0 {
			// 429/5xx 退避：1s / 2s 固定步进（礼貌级，不做抖动）。
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(time.Duration(attempt) * time.Second):
			}
		}
		results, retryable, err := c.postQueryBatch(ctx, body)
		if err == nil {
			return results, nil
		}
		lastErr = err
		if !retryable {
			return nil, err
		}
	}
	return nil, lastErr
}

func (c *osvClient) postQueryBatch(ctx context.Context, body []byte) ([][]*osvVuln, bool, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base+"/querybatch", bytes.NewReader(body))
	if err != nil {
		return nil, false, fmt.Errorf("build request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, true, fmt.Errorf("osv querybatch: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	switch {
	case resp.StatusCode == http.StatusTooManyRequests:
		return nil, true, fmt.Errorf("osv querybatch: rate limited (429)")
	case resp.StatusCode >= 500:
		return nil, true, fmt.Errorf("osv querybatch: upstream error (%d)", resp.StatusCode)
	case resp.StatusCode != http.StatusOK:
		return nil, false, fmt.Errorf("osv querybatch: unexpected status %d", resp.StatusCode)
	}
	payload, err := io.ReadAll(io.LimitReader(resp.Body, maxOSVResponseSize+1))
	if err != nil {
		return nil, true, fmt.Errorf("read osv response: %w", err)
	}
	if len(payload) > maxOSVResponseSize {
		return nil, false, fmt.Errorf("osv response exceeds %d bytes", maxOSVResponseSize)
	}
	var decoded struct {
		Results [][]*osvVuln `json:"results"`
	}
	if err := json.Unmarshal(payload, &decoded); err != nil {
		return nil, false, fmt.Errorf("decode osv response: %w", err)
	}
	return decoded.Results, false, nil
}

// ecosystemFor 把节点的 OS 身份映射到 OSV 生态名；ok=false 表示第一期
// 无该发行版的可用数据源（centos/opencloudos/kylin/rhel 等），调用方把
// 节点记入 skipped 而不是静默漏扫。
//
// 口径说明（issue #112）：
//   - ubuntu/debian 用 os-release 的完整版本号（24.04 / 12）；
//   - rocky/almalinux 取主版本号（OSV 生态按大版本组织，9.3 → Rocky Linux:9）；
//   - centos 不映射：OSV 无 CentOS 生态，借 Rocky 同主版本流属版本漂移
//     决策（TuxBuddy#32 D1），未拍板前显式不扫。
func ecosystemFor(osFamily, osVersionID string) (string, bool) {
	family := strings.ToLower(strings.TrimSpace(osFamily))
	version := strings.TrimSpace(osVersionID)
	if version == "" {
		return "", false
	}
	switch family {
	case "ubuntu":
		return "Ubuntu:" + version, true
	case "debian":
		return "Debian:" + version, true
	case "rocky":
		return "Rocky Linux:" + majorVersion(version), true
	case "almalinux", "alma":
		return "AlmaLinux:" + majorVersion(version), true
	}
	return "", false
}

// majorVersion 取主版本号（"9.3" → "9"；OCSA 产品标识 "8-8.10" → "8"）。
func majorVersion(version string) string {
	if idx := strings.IndexAny(version, "-."); idx > 0 {
		return version[:idx]
	}
	return version
}

// packageVersion 拼出与清单一致的匹配版本。
//
// dpkg：Version-Release 还原完整 debian 版本（"1.2" + "3+deb12u1" →
// "1.2-3+deb12u1"，epoch 在清单入库时已剥除）；rpm：Version-Release
// （epoch 丢弃——OSV rpm 区间的 epoch 表达不一，属已知口径，见 #112）。
func packageVersion(pkgVersion, pkgRelease string) string {
	version := strings.TrimSpace(pkgVersion)
	release := strings.TrimSpace(pkgRelease)
	if release == "" {
		return version
	}
	if version == "" {
		return release
	}
	return version + "-" + release
}

// normalizeSeverity 归一 OSV 的严重度表达为 CRITICAL/HIGH/MEDIUM/LOW/UNKNOWN。
// 优先级：database_specific.severity 词汇 → severity[] 里 CVSS_V3 向量本地
// 算 base score 分档（D2 决策落地，cvss.go）→ UNKNOWN 兜底。
func normalizeSeverity(vuln *osvVuln) string {
	if vuln == nil {
		return "UNKNOWN"
	}
	if raw, ok := vuln.DatabaseSpecific["severity"].(string); ok {
		return severityBucket(raw)
	}
	if bucket := severityFromOSV(vuln); bucket != "" {
		return bucket
	}
	return "UNKNOWN"
}

// severityBucket 把各家severity 词汇归一到五档。
func severityBucket(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "critical":
		return "CRITICAL"
	case "high", "important":
		return "HIGH"
	case "moderate", "medium":
		return "MEDIUM"
	case "low":
		return "LOW"
	}
	return "UNKNOWN"
}

// cveAlias 取 aliases 里首个 CVE-* 别名（展示与修复计划关联用）。
func cveAlias(vuln *osvVuln) string {
	for _, alias := range vuln.Aliases {
		if strings.HasPrefix(alias, "CVE-") {
			return alias
		}
	}
	return ""
}

// fixedVersionFor 从公告的 affected/ranges 里抽修复版本：只认与查询生态
// 精确一致的条目（不同发行版生态的区间不可复用），取该包最后一个 fixed
// 事件（公告按时间序排列，最后一个 = 最新修复）。抽不到返回空串。
func fixedVersionFor(vuln *osvVuln, ecosystem, packageName string) string {
	if vuln == nil {
		return ""
	}
	fixed := ""
	for _, affected := range vuln.Affected {
		if affected.Package.Name != packageName {
			continue
		}
		if affected.Package.Ecosystem != ecosystem {
			continue
		}
		for _, rng := range affected.Ranges {
			for _, event := range rng.Events {
				if value, ok := event["fixed"].(string); ok && value != "" {
					fixed = value
				}
			}
		}
	}
	return fixed
}
