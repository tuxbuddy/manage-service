// Package agentrelease 实现 agent 自助升级（self-update）通道的控制面发布与上报面：
//
//  1. 版本清单发布/读取（schema agent-release-manifest/v1，条目级签名由 agent 侧校验）；
//  2. 升级制品直链（清单 url 指向这里，完整性由 agent 侧 sha256 + 签名三重校验保证）。
//
// agent 事件上报不在这里：由 internal/app/selfupdate 统一入账（幂等 + 审计 + 状态查询）。
//
// 与内部运维物料（internal/app/artifact）分开：物料是 per-agent 的任务载荷，
// 这里是跨节点共享的发布面，读取走公开只读路由（与 /repo/ 同先例）。
package agentrelease

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/tuxbuddy/manage-service/internal/conf"
	"github.com/tuxbuddy/manage-service/internal/pkg/blob"
	apperrors "github.com/tuxbuddy/manage-service/internal/pkg/errors"
)

// ManifestSchema 是清单 schema 版本，与 manage-agent 侧常量一致。
const ManifestSchema = "agent-release-manifest/v1"

const (
	defaultDir            = "./data/releases"
	defaultMaxArtifact    = int64(512 << 20)
	defaultMaxManifest    = int64(1 << 20)
	maxReleasesPerChannel = 1000
)

var (
	channelPattern  = regexp.MustCompile(`^[a-z][a-z0-9-]{0,15}$`)
	artifactNamePat = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)
)

type Service struct {
	dir         string
	space       *blob.Space // 发布物存储空间：local 落 dir 下，s3 落对象存储（key 前缀 releases/）
	maxArtifact int64
	maxManifest int64
}

// NewService 构造发布面服务（读 conf.GlobalConfig，进程内一次）。
func NewService() *Service {
	dir, maxArtifact, maxManifest := defaultDir, defaultMaxArtifact, defaultMaxManifest
	if conf.GlobalConfig != nil {
		if v := conf.GlobalConfig.Release.Dir; v != "" {
			dir = v
		}
		if v := conf.GlobalConfig.Release.MaxArtifactBytes; v > 0 {
			maxArtifact = v
		}
		if v := conf.GlobalConfig.Release.MaxManifestBytes; v > 0 {
			maxManifest = v
		}
	}
	return &Service{
		dir:         dir,
		space:       blob.NewSpace(dir, "releases"),
		maxArtifact: maxArtifact,
		maxManifest: maxManifest,
	}
}

// releaseEntry 是清单条目（字段与 manage-agent 的 Release 契约一致）。
type releaseEntry struct {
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

type manifestDoc struct {
	Schema      string         `json:"schema"`
	Channel     string         `json:"channel"`
	GeneratedAt time.Time      `json:"generated_at"`
	Releases    []releaseEntry `json:"releases"`
}

// PublishManifest 校验并落盘一份清单（覆盖该 channel 的现有清单）。
//
// 这里只做结构校验 —— 条目签名的验签在 agent 侧（公钥在节点上），
// 控制面没有私钥也没有公钥集合，不假装验签。
func (s *Service) PublishManifest(raw []byte) (string, int, error) {
	if int64(len(raw)) > s.maxManifest {
		return "", 0, apperrors.BadRequest(fmt.Sprintf("manifest exceeds %d bytes", s.maxManifest))
	}
	var doc manifestDoc
	if err := json.Unmarshal(raw, &doc); err != nil {
		return "", 0, apperrors.BadRequest("manifest is not valid JSON: " + err.Error())
	}
	if err := validateManifest(&doc); err != nil {
		return "", 0, err
	}
	// 规范化后落盘：重排键序，保证同一份逻辑清单字节稳定（便于比对与缓存）。
	normalized, err := json.Marshal(&doc)
	if err != nil {
		return "", 0, err
	}
	if err := blob.WriteFile(context.Background(), s.manifestRef(doc.Channel), normalized); err != nil {
		return "", 0, fmt.Errorf("publish manifest: %w", err)
	}
	return doc.Channel, len(doc.Releases), nil
}

// GetManifest 读取某 channel 的已发布清单。
func (s *Service) GetManifest(channel string) ([]byte, error) {
	if channel == "" {
		channel = "stable"
	}
	if !channelPattern.MatchString(channel) {
		return nil, apperrors.BadRequest("invalid channel")
	}
	raw, err := blob.ReadFile(context.Background(), s.manifestRef(channel))
	if err != nil {
		if errors.Is(err, blob.ErrNotFound) {
			return nil, apperrors.NotFound("no manifest published for channel " + channel)
		}
		return nil, err
	}
	return raw, nil
}

func (s *Service) manifestRef(channel string) string {
	return s.space.Ref("manifest-" + channel + ".json")
}

// PutArtifact 保存一个升级制品（按文件名直链投放）。
func (s *Service) PutArtifact(name string, declaredSize int64, r io.Reader) error {
	if !artifactNamePat.MatchString(name) {
		return apperrors.BadRequest("invalid artifact name: only [A-Za-z0-9._-] allowed, no path separators")
	}
	if declaredSize > s.maxArtifact {
		return apperrors.BadRequest(fmt.Sprintf("artifact exceeds %d bytes", s.maxArtifact))
	}
	if err := os.MkdirAll(s.dir, 0o755); err != nil {
		return fmt.Errorf("create release dir: %w", err)
	}
	tmp := filepath.Join(s.dir, "."+name+".tmp")
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o644)
	if err != nil {
		return fmt.Errorf("create artifact file: %w", err)
	}
	// 双保险：除 Content-Length 预检外，边写边计数，超限即中止。
	written, err := io.Copy(f, io.LimitReader(r, s.maxArtifact+1))
	closeErr := f.Close()
	if err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("write artifact: %w", err)
	}
	if closeErr != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("close artifact: %w", closeErr)
	}
	if written > s.maxArtifact {
		_ = os.Remove(tmp)
		return apperrors.BadRequest(fmt.Sprintf("artifact exceeds %d bytes", s.maxArtifact))
	}
	if err := blob.PutFile(context.Background(), s.space.Ref(name), tmp); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("publish artifact: %w", err)
	}
	return nil
}

// ArtifactPath 返回已发布制品的绝对路径（名字白名单 + 存在性校验）。
//
// 流式发送交给传输层的 ServeFile：handler 自己持有 *os.File 会在
// handler 返回后被 defer 关掉，而响应体是之后才消费的 —— 那会把连接打断。
func (s *Service) ArtifactPath(name string) (string, error) {
	if !artifactNamePat.MatchString(name) {
		return "", apperrors.BadRequest("invalid artifact name")
	}
	ref := s.space.Ref(name)
	if _, err := blob.Stat(context.Background(), ref); err != nil {
		if errors.Is(err, blob.ErrNotFound) {
			return "", apperrors.NotFound("artifact not found: " + name)
		}
		return "", err
	}
	return ref, nil
}

// validateManifest 做结构校验（与 agent 侧 Release.Validate 同口径）。
func validateManifest(doc *manifestDoc) error {
	if doc.Schema != ManifestSchema {
		return apperrors.BadRequest("manifest schema must be " + ManifestSchema)
	}
	if !channelPattern.MatchString(doc.Channel) {
		return apperrors.BadRequest("invalid channel: " + doc.Channel)
	}
	if len(doc.Releases) == 0 {
		return apperrors.BadRequest("manifest must contain at least one release")
	}
	if len(doc.Releases) > maxReleasesPerChannel {
		return apperrors.BadRequest(fmt.Sprintf("at most %d releases per manifest", maxReleasesPerChannel))
	}
	for i, r := range doc.Releases {
		prefix := fmt.Sprintf("releases[%d]: ", i)
		if strings.TrimSpace(r.Version) == "" || len(r.Version) > 64 {
			return apperrors.BadRequest(prefix + "version is required (<=64 chars)")
		}
		if strings.TrimSpace(r.OS) == "" || strings.TrimSpace(r.Arch) == "" {
			return apperrors.BadRequest(prefix + "os and arch are required")
		}
		if err := validateURL(r.URL); err != nil {
			return apperrors.BadRequest(prefix + err.Error())
		}
		sum := strings.ToLower(strings.TrimSpace(r.SHA256))
		if len(sum) != 64 {
			return apperrors.BadRequest(prefix + "sha256 must be 64 hex chars")
		}
		if _, err := hex.DecodeString(sum); err != nil {
			return apperrors.BadRequest(prefix + "sha256 is not hex")
		}
		if strings.TrimSpace(r.Signature) == "" {
			return apperrors.BadRequest(prefix + "signature is required")
		}
		if _, err := base64.StdEncoding.DecodeString(r.Signature); err != nil {
			return apperrors.BadRequest(prefix + "signature is not base64")
		}
		if strings.TrimSpace(r.KeyID) == "" || len(r.KeyID) > 64 {
			return apperrors.BadRequest(prefix + "key_id is required (<=64 chars)")
		}
		if r.Size < 0 {
			return apperrors.BadRequest(prefix + "size must be >= 0")
		}
	}
	return nil
}

// validateURL 只放行 http(s) 绝对地址。
//
// 放行 http 是有意的：完整性由 agent 侧「sha256 必填 + 条目级 ed25519 签名」
// 保证，传输层不是信任锚（现网控制面就是 http，见 manage/docs/agent-fleet-upgrade.md）。
func validateURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("url is invalid: %w", err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return fmt.Errorf("url scheme must be http(s), got %q", u.Scheme)
	}
	if u.Host == "" {
		return fmt.Errorf("url host is required")
	}
	return nil
}
