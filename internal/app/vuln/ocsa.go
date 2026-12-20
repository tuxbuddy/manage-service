package vuln

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/oekit/logx"

	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// ocsa.go — OpenCloudOS 安全公告（OCSA）接入器（issue #113，TuxBuddy#32 分期 3）。
//
// 数据源：OpenCloudOS 安全中心公开 API（无鉴权，2026-12 核实形态）：
//   1) GET {base}/advisories?page=N&page_size=M → 公告列表（sa_id/severity/
//      synopsis/update_date/product_ids…）
//   2) GET {base}/csaf/{sa_id} → CSAF v2 详情（document.tracking /
//      product_tree / vulnerabilities[].product_status.fixed）
//
// 入库：每条公告按 (产品, 包, 架构, 修复版本) 展开成 vuln_advisories 行，
// 同 sa_id 先删后插（公告修订自动收敛）。匹配阶段纯本地（rpmvercmp），
// 不外呼——受 vuln.ocsa_enabled 门控，关闭时 opencloudos 节点保持显式
// unsupported（与 OSV 源的 skip 语义一致，不静默漏扫）。

const (
	defaultOcsaAPIURL = "https://security.opencloudos.tech/api/v1/vms/public-info"
	maxOcsaPageSize   = 100
	maxOcsaResponse   = 16 << 20 // 16 MiB：单条 CSAF 不大，防御性上限
	maxOcsaAdvisories = 5000     // 全量巡历上限（2026-12 总量 ~数百，防接口异常翻页失控）
)

// ocsaClient 是安全中心 API 的最小 HTTP 客户端。
type ocsaClient struct {
	base string
	http *http.Client
}

func newOcsaClient(base string, timeout time.Duration) *ocsaClient {
	if base == "" {
		base = defaultOcsaAPIURL
	}
	return &ocsaClient{
		base: strings.TrimRight(base, "/"),
		http: &http.Client{Timeout: timeout},
	}
}

func (c *ocsaClient) getJSON(ctx context.Context, path string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.base+path, nil)
	if err != nil {
		return fmt.Errorf("build ocsa request: %w", err)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("ocsa %s: %w", path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("ocsa %s: status %d", path, resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxOcsaResponse+1))
	if err != nil {
		return fmt.Errorf("read ocsa %s: %w", path, err)
	}
	if len(body) > maxOcsaResponse {
		return fmt.Errorf("ocsa %s response exceeds %d bytes", path, maxOcsaResponse)
	}
	if err := json.Unmarshal(body, out); err != nil {
		return fmt.Errorf("decode ocsa %s: %w", path, err)
	}
	return nil
}

// ocsaAdvisoryListItem 是公告列表接口的 data 项。
type ocsaAdvisoryListItem struct {
	SAID          string `json:"sa_id"`
	Severity      string `json:"severity"`
	Synopsis      string `json:"synopsis"`
	PublishDate   string `json:"publish_date"`
	UpdateDate    string `json:"update_date"`
	ProductSeries string `json:"product_series"`
}

// listAdvisories 翻页拉全量公告列表（无增量参数，总量数百级全量巡历）。
func (c *ocsaClient) listAdvisories(ctx context.Context) ([]ocsaAdvisoryListItem, error) {
	var out []ocsaAdvisoryListItem
	for page := 1; page <= maxOcsaAdvisories/maxOcsaPageSize; page++ {
		var decoded struct {
			Code      int                    `json:"code"`
			Data      []ocsaAdvisoryListItem `json:"data"`
			TotalPage int                    `json:"total_page"`
		}
		if err := c.getJSON(ctx, fmt.Sprintf("/advisories?page=%d&page_size=%d", page, maxOcsaPageSize), &decoded); err != nil {
			return nil, err
		}
		out = append(out, decoded.Data...)
		if page >= decoded.TotalPage || len(decoded.Data) == 0 {
			break
		}
	}
	return out, nil
}

// fetchCSAF 拉单条 CSAF 详情（sa_id 形如 "OCSA-2024:1112"，冒号需转义）。
func (c *ocsaClient) fetchCSAF(ctx context.Context, saID string) (*ocsaCSAF, error) {
	var csaf ocsaCSAF
	path := "/csaf/" + strings.ReplaceAll(saID, ":", "%3A")
	if err := c.getJSON(ctx, path, &csaf); err != nil {
		return nil, err
	}
	return &csaf, nil
}

// ---- CSAF v2 解析（只取匹配需要的字段）----

type ocsaCSAF struct {
	Document struct {
		Tracking struct {
			ID                 string `json:"id"`
			CurrentReleaseDate string `json:"current_release_date"`
		} `json:"tracking"`
		AggregateSeverity struct {
			Text string `json:"text"`
		} `json:"aggregate_severity"`
	} `json:"document"`
	ProductTree struct {
		Branches []ocsaBranch `json:"branches"`
	} `json:"product_tree"`
	Vulnerabilities []struct {
		CVE           string `json:"cve"`
		ProductStatus struct {
			Fixed []string `json:"fixed"`
		} `json:"product_status"`
		Scores []struct {
			CVSSV3 struct {
				BaseSeverity string `json:"baseSeverity"`
			} `json:"cvss_v3"`
		} `json:"scores"`
	} `json:"vulnerabilities"`
}

type ocsaBranch struct {
	Category string `json:"category"`
	Name     string `json:"name"`
	Product  *struct {
		ProductID string `json:"product_id"`
	} `json:"product"`
	Branches []ocsaBranch `json:"branches"`
}

// collectProductIDs 展开产品子树（product_name 分支的 product_id，如 OC8-8.10）。
func collectProductIDs(branches []ocsaBranch) []string {
	var out []string
	for i := range branches {
		if branches[i].Category == "product_name" && branches[i].Product != nil && branches[i].Product.ProductID != "" {
			out = append(out, branches[i].Product.ProductID)
			continue
		}
		out = append(out, collectProductIDs(branches[i].Branches)...)
	}
	return out
}

// ocsaParsedAdvisory 是一条 CSAF 解析出的公告 + 匹配行。
type ocsaParsedAdvisory struct {
	SAID        string
	Synopsis    string
	Severity    string
	PublishedAt time.Time
	Rows        []*model.VulnAdvisory
}

// parseCSAF 把 CSAF 详情解析成公告匹配行。
//
// 产品来源：vulnerabilities[].product_status.fixed 引用
// "OC8-8.10:pcs-0:0.10.18-2.oc8.3.aarch64"（首个 ':' 前是产品，后是 NEVRA）；
// 只在 product_tree 里出现、未被 fixed 引用的包不产生行（公告里也可能有
// affected/fixed 之外的分支，我们不关心）。src 架构跳过（源码包不装在主机）。
// 严重度取 vulnerabilities[].scores[].cvss_v3.baseSeverity，缺失回落公告级
// aggregate_severity，再缺失 UNKNOWN。
func parseCSAF(csaf *ocsaCSAF, synopsis string) (*ocsaParsedAdvisory, error) {
	saID := strings.TrimSpace(csaf.Document.Tracking.ID)
	if saID == "" {
		return nil, fmt.Errorf("csaf missing document.tracking.id")
	}
	out := &ocsaParsedAdvisory{
		SAID:     saID,
		Synopsis: synopsis,
		Severity: severityBucket(csaf.Document.AggregateSeverity.Text),
	}
	if published, err := time.Parse(time.RFC3339, csaf.Document.Tracking.CurrentReleaseDate); err == nil {
		out.PublishedAt = published.UTC()
	}
	productIDs := collectProductIDs(csaf.ProductTree.Branches)

	for i := range csaf.Vulnerabilities {
		vuln := &csaf.Vulnerabilities[i]
		if strings.TrimSpace(vuln.CVE) == "" {
			continue
		}
		severity := out.Severity
		for _, score := range vuln.Scores {
			if bucket := severityBucket(score.CVSSV3.BaseSeverity); bucket != "UNKNOWN" {
				severity = bucket
				break
			}
		}
		for _, ref := range vuln.ProductStatus.Fixed {
			productID, nevraRaw, ok := splitFullAdvisoryRef(ref)
			if !ok {
				continue
			}
			// 产品必须出现在 product_tree（引用无法解析时不猜）。
			known := false
			for _, id := range productIDs {
				if id == productID {
					known = true
					break
				}
			}
			if !known {
				continue
			}
			nevra, ok := parseAdvisoryNevra(nevraRaw)
			if !ok || nevra.Arch == "src" {
				continue
			}
			out.Rows = append(out.Rows, &model.VulnAdvisory{
				SAID: saID, CVEID: vuln.CVE, Summary: synopsis, Severity: severity,
				ProductID: productID, PackageName: nevra.Name,
				FixedVersion: nevra.Version, FixedRelease: nevra.Release,
				Arch: nevra.Arch, Epoch: nevra.Epoch,
				PublishedAt: out.PublishedAt,
			})
		}
	}
	// 行内去重（同 CVE 同包同版本多生态分支可能重复引用）。
	seen := map[string]bool{}
	deduped := out.Rows[:0]
	for _, row := range out.Rows {
		key := row.ProductID + "|" + row.PackageName + "|" + row.Arch + "|" + row.FixedVersion + "|" + row.FixedRelease
		if seen[key] {
			continue
		}
		seen[key] = true
		deduped = append(deduped, row)
	}
	out.Rows = deduped
	return out, nil
}

// IngestOCSA 全量刷新本地公告缓存：翻页拉列表 → 逐条拉 CSAF → 解析入库。
// 幂等（同 sa_id 先删后插）；返回入库公告数与匹配行数。
func (s *Service) IngestOCSA(ctx context.Context) (advisories, rows int, err error) {
	if !s.OcsaEnabled() {
		return 0, 0, fmt.Errorf("ocsa ingestion is disabled; set vuln.ocsa_enabled (VULN_OCSA_ENABLED=true) to enable")
	}
	items, err := s.ocsa.listAdvisories(ctx)
	if err != nil {
		return 0, 0, err
	}
	if len(items) > maxOcsaAdvisories {
		items = items[:maxOcsaAdvisories]
	}
	for _, item := range items {
		if item.SAID == "" {
			continue
		}
		csaf, err := s.ocsa.fetchCSAF(ctx, item.SAID)
		if err != nil {
			// 单条失败不中断全量（下一轮入库会重试），记日志继续。
			continue
		}
		parsed, err := parseCSAF(csaf, item.Synopsis)
		if err != nil {
			continue
		}
		ingestedAt := s.nowFn().UTC()
		for _, row := range parsed.Rows {
			row.IngestedAt = ingestedAt
			if row.Severity == "" {
				row.Severity = "UNKNOWN"
			}
		}
		if err := s.vulns.ReplaceAdvisory(ctx, parsed.SAID, parsed.Rows); err != nil {
			return advisories, rows, err
		}
		advisories++
		rows += len(parsed.Rows)
	}
	return advisories, rows, nil
}

// ocsaIngestMinAge 两次全量入库的最小间隔（扫描触发去抖；接口无增量游标，
// 全量巡历控制在小时级成本）。
const ocsaIngestMinAge = time.Hour

// ensureOcsaFresh 若本地公告缓存超过 ocsaIngestMinAge 未刷新则重新入库；
// 空表视为从未入库（首次必刷）。入库失败不阻断扫描（用旧缓存匹配）。
func (s *Service) ensureOcsaFresh(ctx context.Context, logger logx.Logger) {
	last, err := s.vulns.LastAdvisoryIngestedAt(ctx)
	if err != nil {
		return
	}
	if !last.IsZero() && s.nowFn().Sub(last) < ocsaIngestMinAge {
		return
	}
	if _, _, err := s.IngestOCSA(ctx); err != nil {
		logger.Warn("ocsa ingestion failed, matching with stale cache", logx.ErrKey, err)
	}
}

// matchAdvisories 本地匹配：包名相等 + 架构相等（公告 noarch 对任意架构）+
// 主版本一致 + installed < fixed（rpmvercmp）。
func matchAdvisories(advisories []*model.VulnAdvisory, osVersionID string,
	pkgName, pkgVersion, pkgRelease, pkgArch string,
) *model.VulnAdvisory {
	major := majorVersion(strings.TrimSpace(osVersionID))
	installed := packageVersion(pkgVersion, pkgRelease)
	for _, advisory := range advisories {
		if advisory.PackageName != pkgName {
			continue
		}
		if advisory.Arch != pkgArch && advisory.Arch != "noarch" {
			continue
		}
		if majorVersion(strings.TrimPrefix(advisory.ProductID, "OC")) != major {
			continue
		}
		fixed := advisoryVersionString(advisory.Epoch, advisory.FixedVersion, advisory.FixedRelease)
		if rpmvercmp(installed, fixed) < 0 {
			return advisory
		}
	}
	return nil
}
