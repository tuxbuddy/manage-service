// Package peerfs 提供多副本 per-replica /data 卷之间的文件按需读取与删除传播。
//
// 背景（issue #180）：43 分布式部署后 manage-service 每个副本挂载独立 local-path
// PVC，上传/写入只落在处理请求的副本本地；下载或删除被 Service 负载均衡到另一
// 副本时会找不到文件。启用 STORAGE_PEER_DISCOVERY 后：
//   - EnsureLocal：本地缺失时，经 HMAC 签名的内部端点向其他副本拉取文件并缓存本地；
//   - Remove：删除本地文件并将删除广播给所有副本，避免非属主副本删除后留下孤儿。
//
// 未配置 discovery 时保持原有本地语义（单副本 / 共享 RWX 存储不受影响）。
package peerfs

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	// InternalPath 副本间文件读取/删除端点。
	InternalPath = "/internal/peerfs/file"
	// HeaderTimestamp 签名时间戳（Unix 秒）。
	HeaderTimestamp = "X-Peerfs-Timestamp"
	// HeaderSignature HMAC-SHA256(method\npath\ntimestamp)，hex 编码。
	HeaderSignature = "X-Peerfs-Signature"
	maxClockSkew    = 5 * time.Minute
)

// Config 运行时配置。Secret 为空或 Discovery 为空时保持禁用。
type Config struct {
	Secret    string
	Roots     []string
	Discovery string
	Port      string
}

var (
	mu        sync.RWMutex
	secret    []byte
	roots     []string
	discovery []string
	port      = "18080"
)

var httpClient = &http.Client{
	Transport: &http.Transport{
		Proxy:                 nil,
		DialContext:           (&net.Dialer{Timeout: 2 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		ResponseHeaderTimeout: 10 * time.Second,
		IdleConnTimeout:       60 * time.Second,
		DisableCompression:    true,
	},
}

var lookupHost = net.DefaultResolver.LookupHost

// Configure 应用配置；Roots 之外的路径不会被 peer 端点读取或删除。
func Configure(cfg Config) {
	mu.Lock()
	defer mu.Unlock()
	secret = []byte(cfg.Secret)
	roots = nil
	for _, root := range cfg.Roots {
		root = strings.TrimSpace(root)
		if root == "" {
			continue
		}
		if abs, err := filepath.Abs(root); err == nil {
			root = abs
		}
		roots = append(roots, filepath.Clean(root))
	}
	discovery = nil
	for _, raw := range strings.Split(cfg.Discovery, ",") {
		raw = strings.TrimSpace(raw)
		if raw != "" {
			discovery = append(discovery, raw)
		}
	}
	port = strings.TrimSpace(cfg.Port)
	if port == "" {
		port = "18080"
	}
}

// Reset 恢复禁用状态（测试用）。
func Reset() { Configure(Config{}) }

// Enabled 是否启用跨副本传输。
func Enabled() bool {
	mu.RLock()
	defer mu.RUnlock()
	return len(secret) > 0 && len(discovery) > 0
}

func snapshot() ([]byte, []string, []string, string) {
	mu.RLock()
	defer mu.RUnlock()
	return append([]byte(nil), secret...), append([]string(nil), roots...), append([]string(nil), discovery...), port
}

// AllowedPath 判断归档路径是否位于配置的共享根目录内。
func AllowedPath(path string) bool {
	if path == "" || !filepath.IsAbs(path) {
		return false
	}
	clean := filepath.Clean(path)
	_, r, _, _ := snapshot()
	for _, root := range r {
		if clean == root || strings.HasPrefix(clean, root+string(os.PathSeparator)) {
			return true
		}
	}
	return false
}

// ValidateRequestPath 校验 peer 端点查询参数：必须是配置根目录下的绝对路径。
func ValidateRequestPath(raw string) (string, bool) {
	if raw == "" || !filepath.IsAbs(raw) {
		return "", false
	}
	clean := filepath.Clean(raw)
	if !AllowedPath(clean) {
		return "", false
	}
	return clean, true
}

func signWith(key []byte, method, path, ts string) string {
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(method))
	mac.Write([]byte{'\n'})
	mac.Write([]byte(path))
	mac.Write([]byte{'\n'})
	mac.Write([]byte(ts))
	return hex.EncodeToString(mac.Sum(nil))
}

// Sign 生成请求签名。
func Sign(method, path, ts string) string {
	key, _, _, _ := snapshot()
	return signWith(key, method, path, ts)
}

// Verify 校验时间戳（±5 分钟）与 HMAC 签名。
func Verify(method, path, ts, sig string, now time.Time) bool {
	key, _, _, _ := snapshot()
	if len(key) == 0 || ts == "" || sig == "" {
		return false
	}
	unix, err := strconv.ParseInt(ts, 10, 64)
	if err != nil {
		return false
	}
	delta := now.Sub(time.Unix(unix, 0))
	if delta > maxClockSkew || delta < -maxClockSkew {
		return false
	}
	expected := signWith(key, method, path, ts)
	return hmac.Equal([]byte(strings.ToLower(strings.TrimSpace(sig))), []byte(expected))
}

func cleanAbs(path string) string {
	if abs, err := filepath.Abs(path); err == nil {
		return filepath.Clean(abs)
	}
	return filepath.Clean(path)
}

// endpoints 解析 discovery 配置为 http://ip:port 列表。支持裸主机名（DNS 多个 A
// 记录，如 headless Service）与 host:port；未写端口时使用配置的 Port。
func endpoints(ctx context.Context) []string {
	_, _, disc, p := snapshot()
	var out []string
	seen := map[string]bool{}
	for _, entry := range disc {
		host, portPart := entry, p
		if h, pp, err := net.SplitHostPort(entry); err == nil {
			host, portPart = h, pp
		}
		if portPart == "" {
			portPart = p
		}
		add := func(ip string) {
			ep := net.JoinHostPort(ip, portPart)
			if !seen[ep] {
				seen[ep] = true
				out = append(out, "http://"+ep)
			}
		}
		if ip := net.ParseIP(host); ip != nil {
			add(host)
			continue
		}
		lookupCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		ips, err := lookupHost(lookupCtx, host)
		cancel()
		if err != nil {
			continue
		}
		for _, ip := range ips {
			add(ip)
		}
	}
	return out
}

func signedRequest(ctx context.Context, method, endpoint, path string) (*http.Request, error) {
	u := endpoint + InternalPath + "?path=" + url.QueryEscape(path)
	req, err := http.NewRequestWithContext(ctx, method, u, nil)
	if err != nil {
		return nil, err
	}
	ts := strconv.FormatInt(time.Now().Unix(), 10)
	req.Header.Set(HeaderTimestamp, ts)
	req.Header.Set(HeaderSignature, Sign(method, path, ts))
	return req, nil
}

// EnsureLocal 确保 path 在本地存在；本地缺失时尝试从其他副本拉取并原子落盘。
func EnsureLocal(ctx context.Context, path string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	clean := cleanAbs(path)
	if _, err := os.Stat(clean); err == nil {
		return nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if !Enabled() || !AllowedPath(clean) {
		return os.ErrNotExist
	}
	var errs []error
	for _, ep := range endpoints(ctx) {
		err := fetchFromPeer(ctx, ep, clean)
		if err == nil {
			return nil
		}
		errs = append(errs, fmt.Errorf("%s: %w", ep, err))
	}
	if len(errs) == 0 {
		return os.ErrNotExist
	}
	return fmt.Errorf("peerfs: %s unavailable: %w", clean, errors.Join(errs...))
}

func fetchFromPeer(ctx context.Context, endpoint, path string) error {
	req, err := signedRequest(ctx, http.MethodGet, endpoint, path)
	if err != nil {
		return err
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return os.ErrNotExist
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("peer status %d", resp.StatusCode)
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".peerfs-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	_, copyErr := io.Copy(tmp, resp.Body)
	closeErr := tmp.Close()
	if copyErr != nil || closeErr != nil {
		_ = os.Remove(tmpName)
		if copyErr != nil {
			return copyErr
		}
		return closeErr
	}
	if err := os.Rename(tmpName, path); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	return nil
}

func isSelfEndpoint(endpoint string) bool {
	self := strings.TrimSpace(os.Getenv("POD_IP"))
	if self == "" {
		return false
	}
	host := strings.TrimPrefix(endpoint, "http://")
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	return host == self
}

// Replicate 把已完整落盘的本地文件主动推送给所有可达副本（写穿复制）。
// 弹性缩容会删除高序副本的 Pod（其 local-path PVC 不再挂载），仅按需拉取时
// 若该副本是唯一持有点，文件会随缩容暂时不可用；写入后主动复制到所有副本，
// 保证任一当前副本被移除后文件仍可读。未启用 peerfs 或路径不在 roots 时为空操作。
func Replicate(ctx context.Context, path string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	clean := cleanAbs(path)
	if !Enabled() || !AllowedPath(clean) {
		return nil
	}
	info, err := os.Stat(clean)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return nil
	}
	var errs []error
	for _, ep := range endpoints(ctx) {
		if isSelfEndpoint(ep) {
			continue
		}
		if err := pushToPeer(ctx, ep, clean, info.Size()); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", ep, err))
		}
	}
	return errors.Join(errs...)
}

func pushToPeer(ctx context.Context, endpoint, path string, size int64) error {
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	defer file.Close()
	u := endpoint + InternalPath + "?path=" + url.QueryEscape(path)
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, u, file)
	if err != nil {
		return err
	}
	req.ContentLength = size
	ts := strconv.FormatInt(time.Now().Unix(), 10)
	req.Header.Set(HeaderTimestamp, ts)
	req.Header.Set(HeaderSignature, Sign(http.MethodPut, path, ts))
	resp, err := httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusNoContent {
		return fmt.Errorf("peer status %d", resp.StatusCode)
	}
	return nil
}

// Remove 删除本地文件并把删除广播给所有副本；本地缺失不视为错误（可能并非属主），
// 但任意副本删除失败会返回错误，避免静默留下孤儿文件。
func Remove(ctx context.Context, path string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	clean := cleanAbs(path)
	var errs []error
	if err := os.Remove(clean); err != nil && !errors.Is(err, os.ErrNotExist) {
		errs = append(errs, err)
	}
	if Enabled() && AllowedPath(clean) {
		for _, ep := range endpoints(ctx) {
			if err := deleteFromPeer(ctx, ep, clean); err != nil {
				errs = append(errs, fmt.Errorf("%s: %w", ep, err))
			}
		}
	}
	return errors.Join(errs...)
}

func deleteFromPeer(ctx context.Context, endpoint, path string) error {
	req, err := signedRequest(ctx, http.MethodDelete, endpoint, path)
	if err != nil {
		return err
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK, http.StatusNoContent, http.StatusNotFound:
		return nil
	default:
		return fmt.Errorf("peer status %d", resp.StatusCode)
	}
}
