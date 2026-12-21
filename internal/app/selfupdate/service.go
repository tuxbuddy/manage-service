// Package selfupdate 控制面侧自助升级通道（manage-agent#38 M4）：
//
//   - 清单发布：读取发布流水线落盘的预签名清单（静态文件或上游发布存储），
//     做结构校验后原样转发；控制面不重签、不改写任何字节；
//   - 事件入账：agent 把本地 journal 事件补报到控制面（幂等去重），
//     落 agent_selfupdate_events 表并记审计；
//   - 状态查询：控制台看每通道最新版本与 fleet 升级结果。
//
// 契约保真：清单 schema、事件名、字段名逐字对齐 manage-agent
// internal/selfupdate（manifest.go / journal.go / loop.go）；agent 端解析严格，
// 控制面任何字段改名都会让 agent 整体拒绝清单。
package selfupdate

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/oekit/pkg/stringx"
	auditsvc "github.com/tuxbuddy/manage-service/internal/app/audit"
	"github.com/tuxbuddy/manage-service/internal/conf"
	apperrors "github.com/tuxbuddy/manage-service/internal/pkg/errors"
	"github.com/tuxbuddy/manage-service/internal/pkg/paging"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// ManifestSchema 清单 schema（= manage-agent selfupdate.ManifestSchema）。
const ManifestSchema = "agent-release-manifest/v1"

// 上报事件名白名单（= manage-agent selfupdate 的事件常量全集：
// journal.go 11 个 + loop.go 的 manifest_failed / download_failed）。
const (
	EventFetched           = "fetched"
	EventSelected          = "selected"
	EventNoop              = "noop"
	EventDownloading       = "downloading"
	EventVerifyFailed      = "verify_failed"
	EventSignatureRejected = "signature_rejected"
	EventReplaced          = "replaced"
	EventSucceeded         = "succeeded"
	EventRolledBack        = "rolled_back"
	EventBlocked           = "blocked"
	EventDeferred          = "deferred"
	EventManifestFailed    = "manifest_failed"
	EventDownloadFailed    = "download_failed"
)

// knownEvents 事件白名单。
var knownEvents = map[string]bool{
	EventFetched: true, EventSelected: true, EventNoop: true,
	EventDownloading: true, EventVerifyFailed: true, EventSignatureRejected: true,
	EventReplaced: true, EventSucceeded: true, EventRolledBack: true,
	EventBlocked: true, EventDeferred: true, EventManifestFailed: true,
	EventDownloadFailed: true,
}

// Event 是 agent 上报的一条 journal 事件（字段 = manage-agent journal.Event
// 的 JSON 形态；agent 端已生成 id/ts，控制面原样落库）。
type Event struct {
	ID          string    `json:"id"`
	TS          time.Time `json:"ts"`
	Event       string    `json:"event"`
	FromVersion string    `json:"from_version,omitempty"`
	ToVersion   string    `json:"to_version,omitempty"`
	SHA256      string    `json:"sha256,omitempty"`
	KeyID       string    `json:"key_id,omitempty"`
	Channel     string    `json:"channel,omitempty"`
	Detail      string    `json:"detail,omitempty"`
}

// RejectedEvent 单条事件被拒的原因（有效条目照常入账，agent 据此丢弃已接受条目）。
type RejectedEvent struct {
	Index  int    `json:"index"`
	ID     string `json:"id,omitempty"`
	Reason string `json:"reason"`
}

// IngestResult 一次批量上报的结果。
type IngestResult struct {
	Accepted   int             `json:"accepted"`
	Duplicates int             `json:"duplicates"`
	Rejected   []RejectedEvent `json:"rejected,omitempty"`
}

// Service 自助升级控制面服务。
type Service struct {
	repo   *dao.SelfUpdateRepository
	audit  *auditsvc.Service
	client *http.Client

	mu     sync.Mutex
	cached manifestCache
}

type manifestCache struct {
	raw       []byte
	source    string
	fetchedAt time.Time
}

// NewService 构造服务（进程内共享一份；上游回源用短超时 HTTP 客户端）。
func NewService() *Service {
	return &Service{
		repo:   dao.NewSelfUpdateRepository(),
		audit:  auditsvc.NewService(),
		client: &http.Client{Timeout: 15 * time.Second},
	}
}

// ---- 清单发布 ----

// manifestEnvelope 只解析校验所需字段；未知字段忽略（向前兼容流水线扩展）。
type manifestEnvelope struct {
	Schema   string            `json:"schema"`
	Channel  string            `json:"channel"`
	Releases []json.RawMessage `json:"releases"`
}

// Manifest 返回经结构校验的清单字节与来源描述（"path" / "url" / "stale"）。
//
// 未配置 → NotFound；源不可达且无缓存 → 错误；源不可达但有缓存 → 陈旧数据照常
// 服务（可用性优先，来源标 stale）；源返回内容不合法 → 直接报错不落缓存
// （宁可让 agent 收到 manifest_failed，也不转发坏清单）。
func (s *Service) Manifest(ctx context.Context) ([]byte, string, error) {
	cfg := conf.GlobalConfig.AgentRelease
	if cfg.ManifestPath == "" && cfg.ManifestURL == "" {
		return nil, "", apperrors.NotFound("self-update manifest source is not configured")
	}
	ttl := time.Duration(cfg.CacheTTLSec) * time.Second
	if ttl > 0 {
		s.mu.Lock()
		if len(s.cached.raw) > 0 && time.Since(s.cached.fetchedAt) < ttl {
			raw, source := s.cached.raw, s.cached.source
			s.mu.Unlock()
			return raw, source, nil
		}
		s.mu.Unlock()
	}

	raw, source, err := s.loadManifest(ctx, cfg)
	if err != nil {
		// 回源失败：有缓存就用缓存（stale），否则把错误抛给 agent。
		s.mu.Lock()
		stale := len(s.cached.raw) > 0
		cachedRaw, cachedSource := s.cached.raw, s.cached.source
		s.mu.Unlock()
		if stale {
			return cachedRaw, "stale:" + cachedSource, nil
		}
		if apperrors.IsAppError(err) {
			return nil, source, err
		}
		return nil, source, apperrors.InternalError(err.Error())
	}
	if verr := validateManifest(raw); verr != nil {
		return nil, source, apperrors.InternalError("manifest invalid: " + verr.Error())
	}
	s.mu.Lock()
	s.cached.raw, s.cached.source, s.cached.fetchedAt = raw, source, time.Now()
	s.mu.Unlock()
	return raw, source, nil
}

// loadManifest 按配置读清单：静态文件直读，上游 URL 带超时回源。
func (s *Service) loadManifest(ctx context.Context,
	cfg conf.AgentReleaseConfig,
) ([]byte, string, error) {
	if cfg.ManifestPath != "" {
		raw, err := os.ReadFile(cfg.ManifestPath)
		if err != nil {
			return nil, "path", fmt.Errorf("read manifest file: %w", err)
		}
		return raw, "path", nil
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, cfg.ManifestURL, nil)
	if err != nil {
		return nil, "url", fmt.Errorf("build manifest request: %w", err)
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return nil, "url", fmt.Errorf("fetch manifest: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, "url", fmt.Errorf("fetch manifest: upstream status %d", resp.StatusCode)
	}
	// 与 agent 侧 readAllLimited(8MiB) 同上限：清单不该更大，超限即坏源。
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20+1))
	if err != nil {
		return nil, "url", fmt.Errorf("read manifest body: %w", err)
	}
	if len(raw) > 8<<20 {
		return nil, "url", fmt.Errorf("manifest exceeds 8MiB")
	}
	return raw, "url", nil
}

// validateManifest 结构校验：schema / 通道 / 条目必填字段，规则逐条对齐
// manage-agent manifest.go 的 ParseManifest + Release.Validate
// （签名只校验形态（base64），验签在 agent 侧用 keyring 完成——控制面无私钥也无公钥）。
func validateManifest(raw []byte) error {
	var m manifestEnvelope
	if err := json.Unmarshal(raw, &m); err != nil {
		return fmt.Errorf("not valid JSON: %w", err)
	}
	if m.Schema != ManifestSchema {
		return fmt.Errorf("schema %q is not supported (want %q)", m.Schema, ManifestSchema)
	}
	if strings.TrimSpace(m.Channel) == "" {
		return errors.New("channel is required")
	}
	if len(m.Releases) == 0 {
		return errors.New("releases is empty")
	}
	for i, entry := range m.Releases {
		var r manifestRelease
		if err := json.Unmarshal(entry, &r); err != nil {
			return fmt.Errorf("releases[%d]: %w", i, err)
		}
		if err := r.validate(); err != nil {
			return fmt.Errorf("releases[%d] (%s): %w", i, r.Version, err)
		}
	}
	return nil
}

// manifestRelease 清单条目（字段 = manage-agent Release 的 JSON 形态）。
type manifestRelease struct {
	Version         string    `json:"version"`
	OS              string    `json:"os"`
	Arch            string    `json:"arch"`
	URL             string    `json:"url"`
	SHA256          string    `json:"sha256"`
	Size            int64     `json:"size"`
	Signature       string    `json:"signature"`
	KeyID           string    `json:"key_id"`
	ReleasedAt      time.Time `json:"released_at"`
	MinAgentVersion string    `json:"min_agent_version"`
	Notes           string    `json:"notes"`
}

// validate 逐条必填校验（= agent Release.Validate 的拒绝条件）。
func (r manifestRelease) validate() error {
	if strings.TrimSpace(r.Version) == "" {
		return errors.New("version is required")
	}
	if strings.TrimSpace(r.OS) == "" {
		return errors.New("os is required")
	}
	if strings.TrimSpace(r.Arch) == "" {
		return errors.New("arch is required")
	}
	u := strings.TrimSpace(r.URL)
	if u == "" {
		return errors.New("url is required")
	}
	if !strings.HasPrefix(u, "https://") || len(u) <= len("https://") {
		return fmt.Errorf("url must be https with a host, got %q", r.URL)
	}
	sum := strings.ToLower(strings.TrimSpace(r.SHA256))
	if sum == "" {
		return errors.New("sha256 is required")
	}
	if len(sum) != 64 {
		return fmt.Errorf("sha256 must be 64 hex chars, got %d", len(sum))
	}
	if _, err := hex.DecodeString(sum); err != nil {
		return fmt.Errorf("sha256 is not hex: %w", err)
	}
	if strings.TrimSpace(r.Signature) == "" {
		return errors.New("signature is required")
	}
	if _, err := base64.StdEncoding.DecodeString(r.Signature); err != nil {
		return fmt.Errorf("signature is not base64: %w", err)
	}
	if strings.TrimSpace(r.KeyID) == "" {
		return errors.New("key_id is required")
	}
	return nil
}

// ---- 事件入账 ----

// maxDetailBytes 事件 detail 落库上限（agent 侧可能带长错误串/URL）。
const maxDetailBytes = 4096

// Ingest 批量入账（幂等：同 (event_id, agent_id) 重复上报计入 duplicates）。
// 无效条目逐条拒绝并返回原因，不影响同批有效条目。
func (s *Service) Ingest(ctx context.Context, agentID uint64, events []Event) (*IngestResult, error) {
	result := &IngestResult{}
	rows := make([]*model.AgentSelfUpdateEvent, 0, len(events))
	for i, e := range events {
		if reason := validateEvent(e); reason != "" {
			result.Rejected = append(result.Rejected, RejectedEvent{
				Index: i, ID: e.ID, Reason: reason,
			})
			continue
		}
		rows = append(rows, &model.AgentSelfUpdateEvent{
			EventID:    e.ID,
			AgentID:    agentID,
			Event:      e.Event,
			FromVer:    e.FromVersion,
			ToVer:      e.ToVersion,
			SHA256:     strings.ToLower(strings.TrimSpace(e.SHA256)),
			KeyID:      e.KeyID,
			Channel:    e.Channel,
			Detail:     truncate(e.Detail, maxDetailBytes),
			EventTS:    e.TS.UTC(),
			ReceivedAt: time.Now().UTC(),
		})
	}
	inserted, err := s.repo.InsertAll(ctx, rows)
	if err != nil {
		return nil, apperrors.WrapDB(err)
	}
	result.Accepted = int(inserted)
	result.Duplicates = len(rows) - int(inserted)

	// 审计：一批一条（逐条记会放大 1000 节点 × 事件量，审计面只要批次轨迹）。
	byEvent := map[string]int{}
	for _, r := range rows {
		byEvent[r.Event]++
	}
	detail, _ := json.Marshal(map[string]any{
		"human": fmt.Sprintf("agent %d self-update events: accepted=%d duplicates=%d rejected=%d",
			agentID, result.Accepted, result.Duplicates, len(result.Rejected)),
		"accepted": result.Accepted, "duplicates": result.Duplicates,
		"rejected": len(result.Rejected), "by_event": byEvent,
	})
	s.audit.Record(ctx, auditsvc.Entry{
		UserID: 0, Username: "agent:" + strconv.FormatUint(agentID, 10),
		Action: model.AuditActionWrite, Method: "POST",
		Path: "/api/v1/agents/self-update-events", ModuleID: "selfupdate",
		ResourceType: "agent", ResourceID: strconv.FormatUint(agentID, 10),
		Status: 200, Detail: string(detail),
		// issue #33：agent 上报 = 服务身份（不再是 UserID=0 的假人）。
		ActorType: model.ActorTypeService, ActorID: "agent:" + strconv.FormatUint(agentID, 10),
		SemanticAction: model.SemanticAgentSelfUpdate,
	})
	return result, nil
}

// validateEvent 单条事件校验（字段契约 = manage-agent journal.Event）。
func validateEvent(e Event) string {
	if strings.TrimSpace(e.ID) == "" {
		return "id is required"
	}
	if len(e.ID) > 64 {
		return "id too long"
	}
	if e.TS.IsZero() {
		return "ts is required"
	}
	if !knownEvents[e.Event] {
		return "unknown event " + strconv.Quote(e.Event)
	}
	return ""
}

func truncate(s string, max int) string {
	out, _ := stringx.TruncBytes(s, max)
	return out
}

// ---- 状态查询 ----

// PlatformLatest 单平台最新可升级版本。
type PlatformLatest struct {
	OS      string `json:"os"`
	Arch    string `json:"arch"`
	Version string `json:"version"`
}

// ManifestStatus 清单发布面状态（控制台「升级通道」页）。
type ManifestStatus struct {
	Configured   bool             `json:"configured"`
	Source       string           `json:"source,omitempty"`
	Schema       string           `json:"schema,omitempty"`
	Channel      string           `json:"channel,omitempty"`
	GeneratedAt  *time.Time       `json:"generated_at,omitempty"`
	ReleaseCount int              `json:"release_count"`
	Latest       []PlatformLatest `json:"latest,omitempty"`
}

// RecentEvent 最近事件摘要（fleet 视图）。
type RecentEvent struct {
	AgentID     uint64    `json:"agent_id"`
	Event       string    `json:"event"`
	FromVersion string    `json:"from_version,omitempty"`
	ToVersion   string    `json:"to_version,omitempty"`
	Channel     string    `json:"channel,omitempty"`
	TS          time.Time `json:"ts"`
}

// FleetEvents fleet 级事件聚合（控制台状态页）。
type FleetEvents struct {
	Total           int64            `json:"total"`
	ByEvent         map[string]int64 `json:"by_event"`
	AgentsReporting int64            `json:"agents_reporting"`
	Recent          []RecentEvent    `json:"recent"`
}

// Status 控制台状态：清单最新版本（按通道/平台）+ fleet 事件聚合 + 最近事件。
// 清单源异常不阻塞事件状态：manifest_error 记原因，其余照常返回。
func (s *Service) Status(ctx context.Context, recentLimit int) (*ManifestStatus,
	*FleetEvents, error,
) {
	mf := &ManifestStatus{}
	fleet := &FleetEvents{ByEvent: map[string]int64{}}
	cfg := conf.GlobalConfig.AgentRelease
	if cfg.ManifestPath == "" && cfg.ManifestURL == "" {
		if err := s.fillFleet(ctx, fleet, recentLimit); err != nil {
			return nil, nil, err
		}
		return mf, fleet, nil
	}
	mf.Configured = true
	raw, source, err := s.Manifest(ctx)
	if err != nil {
		mf.Source = "error:" + apperrors.MessageOf(err)
	} else {
		var m struct {
			Schema      string            `json:"schema"`
			Channel     string            `json:"channel"`
			GeneratedAt time.Time         `json:"generated_at"`
			Releases    []manifestRelease `json:"releases"`
		}
		if json.Unmarshal(raw, &m) == nil {
			mf.Source = source
			mf.Schema = m.Schema
			mf.Channel = m.Channel
			if !m.GeneratedAt.IsZero() {
				g := m.GeneratedAt.UTC()
				mf.GeneratedAt = &g
			}
			mf.ReleaseCount = len(m.Releases)
			mf.Latest = latestPerPlatform(m.Releases)
		}
	}
	if err := s.fillFleet(ctx, fleet, recentLimit); err != nil {
		return nil, nil, err
	}
	return mf, fleet, nil
}

// fillFleet 装配事件聚合。
func (s *Service) fillFleet(ctx context.Context, fleet *FleetEvents, recentLimit int) error {
	byEvent, agents, recent, err := s.repo.FleetStats(ctx, recentLimit)
	if err != nil {
		return apperrors.WrapDB(err)
	}
	fleet.ByEvent = byEvent
	fleet.AgentsReporting = agents
	for _, n := range byEvent {
		fleet.Total += n
	}
	fleet.Recent = make([]RecentEvent, 0, len(recent))
	for _, r := range recent {
		fleet.Recent = append(fleet.Recent, RecentEvent{
			AgentID: r.AgentID, Event: r.Event, FromVersion: r.FromVer,
			ToVersion: r.ToVer, Channel: r.Channel, TS: r.EventTS,
		})
	}
	return nil
}

// ListByAgent 单节点事件流（控制台）。
func (s *Service) ListByAgent(ctx context.Context, agentID uint64, page, pageSize int,
) ([]*model.AgentSelfUpdateEvent, int64, error) {
	// 与其它列表接口同一归一语义：page 最小 1，pageSize 缺省 20、超过上限
	// 裁剪到 200（此前 >200 直接回落 20，且 HTTP 层回显原始值误导分页器）。
	page, pageSize = paging.Normalize(page, pageSize, 20, 200)
	rows, total, err := s.repo.ListByAgent(ctx, agentID, pageSize, (page-1)*pageSize)
	if err != nil {
		return nil, 0, apperrors.WrapDB(err)
	}
	return rows, total, nil
}

// latestPerPlatform 每 (os, arch) 取最高版本（版本比较语义与 agent 端
// CompareVersions 一致，保证控制台展示的「最新」= agent 会选中的目标）。
func latestPerPlatform(releases []manifestRelease) []PlatformLatest {
	best := map[string]manifestRelease{}
	for _, r := range releases {
		if strings.TrimSpace(r.Version) == "" || strings.TrimSpace(r.OS) == "" ||
			strings.TrimSpace(r.Arch) == "" {
			continue
		}
		key := r.OS + "/" + r.Arch
		cur, ok := best[key]
		if !ok || CompareVersions(r.Version, cur.Version) > 0 {
			best[key] = r
		}
	}
	out := make([]PlatformLatest, 0, len(best))
	for _, r := range best {
		out = append(out, PlatformLatest{OS: r.OS, Arch: r.Arch, Version: r.Version})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].OS != out[j].OS {
			return out[i].OS < out[j].OS
		}
		return out[i].Arch < out[j].Arch
	})
	return out
}

// CompareVersions 比较语义化版本号：a < b 返回 -1，相等 0，a > b 返回 1。
// 语义逐行对齐 manage-agent internal/selfupdate/version.go（可选 v 前缀、
// 缺省补零数字段、预发布低于正式版、构建元数据不参与比较）。
func CompareVersions(a, b string) int {
	pa, pb := parseVersion(a), parseVersion(b)
	n := len(pa.nums)
	if len(pb.nums) > n {
		n = len(pb.nums)
	}
	for i := 0; i < n; i++ {
		x, y := 0, 0
		if i < len(pa.nums) {
			x = pa.nums[i]
		}
		if i < len(pb.nums) {
			y = pb.nums[i]
		}
		if x != y {
			if x < y {
				return -1
			}
			return 1
		}
	}
	switch {
	case len(pa.pre) == 0 && len(pb.pre) == 0:
		return 0
	case len(pa.pre) == 0:
		return 1
	case len(pb.pre) == 0:
		return -1
	}
	for i := 0; i < len(pa.pre) && i < len(pb.pre); i++ {
		if c := comparePrereleaseSegment(pa.pre[i], pb.pre[i]); c != 0 {
			return c
		}
	}
	switch {
	case len(pa.pre) < len(pb.pre):
		return -1
	case len(pa.pre) > len(pb.pre):
		return 1
	}
	return 0
}

type versionParts struct {
	nums []int
	pre  []string
}

func parseVersion(v string) versionParts {
	s := strings.TrimSpace(v)
	if len(s) > 0 && (s[0] == 'v' || s[0] == 'V') {
		s = s[1:]
	}
	if s == "" {
		return versionParts{}
	}
	if i := strings.IndexByte(s, '+'); i >= 0 {
		s = s[:i]
	}
	var pre []string
	if i := strings.IndexByte(s, '-'); i >= 0 {
		pre = strings.Split(s[i+1:], ".")
		s = s[:i]
	}
	fields := strings.Split(s, ".")
	nums := make([]int, 0, len(fields))
	for _, f := range fields {
		if f == "" {
			return versionParts{}
		}
		n, err := strconv.Atoi(f)
		if err != nil || n < 0 {
			return versionParts{}
		}
		nums = append(nums, n)
	}
	return versionParts{nums: nums, pre: pre}
}

func comparePrereleaseSegment(x, y string) int {
	xn, xerr := strconv.Atoi(x)
	yn, yerr := strconv.Atoi(y)
	switch {
	case xerr == nil && yerr == nil:
		switch {
		case xn < yn:
			return -1
		case xn > yn:
			return 1
		}
		return 0
	case xerr == nil:
		return -1
	case yerr == nil:
		return 1
	default:
		return strings.Compare(x, y)
	}
}
