// provider_cmdb.go 外部 CMDB 只读 Provider（Track B MVP，通用 HTTP 契约）：
// 把外部 CMDB（bk-lite / 蓝鲸 / 自建）的 CI 归一化为统一 Resource Contract。
//
// 契约：GET <EXTERNAL_CMDB_URL>（可选 Authorization: Bearer <EXTERNAL_CMDB_TOKEN>）
// 返回 JSON 对象 {"items":[{id,name,ip,status,project_id,kind,attributes}]} 或数组。
// Provider 只读、按需拉取、失败不影响其它 Provider。
// project_id=0 的外部条目视为全局只读资产（所有登录用户可见）；>0 的按
// 调用方项目可见性过滤。
package resource

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"
)

const (
	// CMDBProviderName 外部 CMDB Provider 注册键（/api/v1/resources?source=cmdb）。
	CMDBProviderName = "cmdb"
	// ProviderSourceCMDB 外部 CMDB 资产来源标签。
	ProviderSourceCMDB = "external_cmdb"
	// KindCMDB 外部 CI 默认 kind。
	KindCMDB = "cmdb.ci"
)

// ExternalCMDBItem 外部 CMDB 契约的最小条目。
type ExternalCMDBItem struct {
	ID         string         `json:"id"`
	Kind       string         `json:"kind"`
	Name       string         `json:"name"`
	IP         string         `json:"ip"`
	Status     string         `json:"status"`
	ProjectID  *uint64        `json:"project_id"`
	Attributes map[string]any `json:"attributes"`
}

type externalCMDBResponse struct {
	Items []ExternalCMDBItem `json:"items"`
}

type cmdbProvider struct {
	url    string
	token  string
	client *http.Client
}

// NewCMDBProvider 构造外部 CMDB 只读 Provider。
func NewCMDBProvider(url, token string, timeout time.Duration) Provider {
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	return &cmdbProvider{url: strings.TrimSpace(url), token: strings.TrimSpace(token),
		client: &http.Client{Timeout: timeout}}
}

// NewCMDBProviderFromEnv 从环境变量构造：EXTERNAL_CMDB_URL 为空返回 nil（不注册）。
// 其它变量：EXTERNAL_CMDB_TOKEN（Bearer）、EXTERNAL_CMDB_TIMEOUT_SEC（缺省 5）。
func NewCMDBProviderFromEnv() Provider {
	url := strings.TrimSpace(os.Getenv("EXTERNAL_CMDB_URL"))
	if url == "" {
		return nil
	}
	timeout := 5 * time.Second
	if raw := strings.TrimSpace(os.Getenv("EXTERNAL_CMDB_TIMEOUT_SEC")); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 {
			timeout = time.Duration(n) * time.Second
		}
	}
	return NewCMDBProvider(url, os.Getenv("EXTERNAL_CMDB_TOKEN"), timeout)
}

func (p *cmdbProvider) Name() string   { return CMDBProviderName }
func (p *cmdbProvider) Source() string { return ProviderSourceCMDB }

func (p *cmdbProvider) Kinds() []string { return []string{KindCMDB} }

func (p *cmdbProvider) Capability() Capability {
	return Capability{ReadOnly: true, RiskLevel: RiskLow, ApprovalRequired: BoolPtr(false)}
}

func (p *cmdbProvider) List(ctx context.Context, scope Scope) ([]*Resource, error) {
	if scope.Kind != "" && scope.Kind != KindCMDB {
		return nil, nil
	}
	items, err := p.fetch(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]*Resource, 0, len(items))
	for _, it := range items {
		id := strings.TrimSpace(it.ID)
		if id == "" {
			continue
		}
		if !it.visible(scope) {
			continue
		}
		out = append(out, cmdbItemResource(it))
	}
	return out, nil
}

func (p *cmdbProvider) Get(ctx context.Context, scope Scope, id string) (*Resource, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return nil, nil
	}
	items, err := p.fetch(ctx)
	if err != nil {
		return nil, err
	}
	for _, it := range items {
		if "cmdb-"+strings.TrimSpace(it.ID) != id && strings.TrimSpace(it.ID) != id {
			continue
		}
		if !it.visible(scope) {
			return nil, nil
		}
		return cmdbItemResource(it), nil
	}
	return nil, nil
}

func (p *cmdbProvider) fetch(ctx context.Context) ([]ExternalCMDBItem, error) {
	if p.url == "" {
		return nil, errors.New("external cmdb url is empty")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, p.url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	if p.token != "" {
		req.Header.Set("Authorization", "Bearer "+p.token)
	}
	resp, err := p.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("external cmdb request failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("external cmdb HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nil, err
	}
	trimmed := strings.TrimSpace(string(body))
	if strings.HasPrefix(trimmed, "[") {
		var items []ExternalCMDBItem
		if err := json.Unmarshal([]byte(trimmed), &items); err != nil {
			return nil, err
		}
		return items, nil
	}
	var out externalCMDBResponse
	if err := json.Unmarshal([]byte(trimmed), &out); err != nil {
		return nil, err
	}
	return out.Items, nil
}

// 未标注项目与显式全局资产的含义不同。只有内部全量快照保留未标注条目。
func (it ExternalCMDBItem) visible(scope Scope) bool {
	if it.ProjectID == nil {
		return scope.ProjectIDs == nil
	}
	return *it.ProjectID == 0 || scopeAllows(scope, *it.ProjectID)
}

func cmdbItemResource(it ExternalCMDBItem) *Resource {
	var projectID uint64
	if it.ProjectID != nil {
		projectID = *it.ProjectID
	}
	kind := strings.TrimSpace(it.Kind)
	if kind == "" {
		kind = KindCMDB
	}
	labels := map[string]string{}
	for k, v := range it.Attributes {
		switch x := v.(type) {
		case string:
			labels[k] = x
		case float64:
			labels[k] = strconv.FormatFloat(x, 'f', -1, 64)
		case bool:
			labels[k] = strconv.FormatBool(x)
		default:
			if b, err := json.Marshal(x); err == nil {
				labels[k] = string(b)
			}
		}
	}
	return &Resource{
		Kind: kind, ID: "cmdb-" + strings.TrimSpace(it.ID), Hostname: strings.TrimSpace(it.Name),
		IP: strings.TrimSpace(it.IP), Status: strings.TrimSpace(it.Status), ProjectID: projectID,
		Labels: labels, Source: ProviderSourceCMDB,
	}
}
