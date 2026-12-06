package repository

import (
	"context"
	"crypto/md5"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/yi-nology/manage-service/internal/repo/db/model"
)

const (
	// defaultMaxPackageBytes 单个包体上限，防止误配上游拉取超大文件。
	defaultMaxPackageBytes int64 = 2 << 30
	defaultDownloadWorkers       = 4
)

// Store 管理仓库镜像的落盘布局：
//
//	<root>/repos/<repository_id>/
//	  packages/<location>        # 上游包体，按仓库内相对路径保存
//	  meta/<type>-<hash>         # 上游原始包元数据（rpm primary 段落 / deb822 段落）
//	  revisions/<revision_key>/  # 一次发布生成的元数据与签名
//	  current -> revisions/<revision_key>
type Store struct {
	root            string
	maxPackageBytes int64
}

func NewStore(root string, maxPackageBytes int64) *Store {
	if maxPackageBytes <= 0 {
		maxPackageBytes = defaultMaxPackageBytes
	}
	return &Store{root: root, maxPackageBytes: maxPackageBytes}
}

// Root 返回镜像根目录。
func (st *Store) Root() string { return st.root }

// RepoRoot 返回单个仓库的落盘根目录。
func (st *Store) RepoRoot(repositoryID uint64) string {
	return filepath.Join(st.root, "repos", strconv.FormatUint(repositoryID, 10))
}

// PackagePath 把上游 location 映射到镜像内的包体路径；拒绝越界路径。
func (st *Store) PackagePath(repositoryID uint64, location string) (string, error) {
	rel, err := cleanRelativePath(location)
	if err != nil {
		return "", err
	}
	return filepath.Join(st.RepoRoot(repositoryID), "packages", filepath.FromSlash(rel)), nil
}

// MetadataPath 保存上游包元数据并返回相对仓库根目录的路径。
// name 由校验和构成，天然按内容去重。
func (st *Store) MetadataPath(repositoryID uint64, name string) (string, error) {
	if name == "" || strings.ContainsAny(name, `/\`) || name == "." || name == ".." {
		return "", fmt.Errorf("invalid metadata name %q", name)
	}
	return filepath.Join(st.RepoRoot(repositoryID), "meta", name), nil
}

// RevisionDir 返回发布版本目录。
func (st *Store) RevisionDir(repositoryID uint64, key string) (string, error) {
	if err := validateRevisionKey(key); err != nil {
		return "", err
	}
	return filepath.Join(st.RepoRoot(repositoryID), "revisions", key), nil
}

// CurrentDir 解析 current 软链并校验仍在仓库目录内。
func (st *Store) CurrentDir(repositoryID uint64) (string, error) {
	repoRoot := st.RepoRoot(repositoryID)
	current := filepath.Join(repoRoot, "current")
	resolved, err := filepath.EvalSymlinks(current)
	if err != nil {
		return "", err
	}
	resolved, err = filepath.Abs(resolved)
	if err != nil {
		return "", err
	}
	// macOS 的 /var 等路径可能是指向 /private/var 的软链；
	// 先把仓库根也解析成真实路径，再做包含判断。
	rootResolved, err := filepath.EvalSymlinks(repoRoot)
	if err != nil {
		rootResolved = repoRoot
	}
	if !withinDir(rootResolved, resolved) {
		return "", fmt.Errorf("current revision escapes repository directory")
	}
	return resolved, nil
}

// ResolveFile 解析发布目录内的相对文件路径；revisionKey 为空或 current 时跟随软链。
func (st *Store) ResolveFile(repositoryID uint64, revisionKey, rel string) (string, error) {
	clean, err := cleanRelativePath(rel)
	if err != nil {
		return "", err
	}
	var base string
	if revisionKey == "" || revisionKey == "current" {
		base, err = st.CurrentDir(repositoryID)
	} else {
		base, err = st.RevisionDir(repositoryID, revisionKey)
	}
	if err != nil {
		return "", err
	}
	target := filepath.Join(base, filepath.FromSlash(clean))
	abs, err := filepath.Abs(target)
	if err != nil {
		return "", err
	}
	if !withinDir(base, abs) {
		return "", fmt.Errorf("path escapes revision directory")
	}
	return abs, nil
}

// ReadRevisionFile 读取发布版本内的文件（签名公钥等）。
func (st *Store) ReadRevisionFile(repositoryID uint64, revisionKey, rel string) ([]byte, error) {
	target, err := st.ResolveFile(repositoryID, revisionKey, rel)
	if err != nil {
		return nil, err
	}
	return os.ReadFile(target)
}

// LinkPayloads 把包体硬链接进发布版本目录，保证 revision 不可变；
// 文件系统不支持硬链接时退化为复制。发布目录本身在清理前不可见。
func (st *Store) LinkPayloads(repositoryID uint64, revisionDir string, pkgs []*model.RepositoryPackage) error {
	repoRoot := st.RepoRoot(repositoryID)
	for _, pkg := range pkgs {
		src, err := st.PackagePath(repositoryID, pkg.Location)
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(repoRoot, src)
		if err != nil || strings.HasPrefix(rel, "..") {
			return fmt.Errorf("payload %s is outside repository root", pkg.Name)
		}
		dst := filepath.Join(revisionDir, rel)
		if _, err := os.Stat(dst); err == nil {
			continue
		}
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return err
		}
		if err := os.Link(src, dst); err == nil {
			continue
		}
		if err := copyFile(src, dst); err != nil {
			return fmt.Errorf("link payload %s: %w", pkg.Name, err)
		}
	}
	return nil
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		_ = os.Remove(dst)
		return err
	}
	return out.Close()
}

// SwitchCurrent 原子切换 current 软链到 revisions/<key>。
func (st *Store) SwitchCurrent(repositoryID uint64, key string) error {
	repoRoot := st.RepoRoot(repositoryID)
	if _, err := os.Stat(filepath.Join(repoRoot, "revisions", key)); err != nil {
		return err
	}
	link := filepath.Join(repoRoot, "current")
	tmp := link + ".next"
	_ = os.Remove(tmp)
	if err := os.Symlink(filepath.Join("revisions", key), tmp); err != nil {
		return err
	}
	return os.Rename(tmp, link)
}

// DownloadResult 描述一次包体落盘结果。
type DownloadResult struct {
	Path   string
	Size   int64
	Reused bool
}

// Download 下载并校验包体；已存在且校验通过时直接复用。
func (st *Store) Download(ctx context.Context, client *http.Client, rawURL, checksumType, checksum string,
	expectedSize int64, dest string,
) (*DownloadResult, error) {
	checksumType = strings.ToLower(strings.TrimSpace(checksumType))
	checksum = strings.ToLower(strings.TrimSpace(checksum))
	if checksumType == "" || checksum == "" {
		return nil, errors.New("upstream package has no checksum; refusing to mirror unverifiable payload")
	}
	if _, err := newChecksumHash(checksumType); err != nil {
		return nil, err
	}

	if info, err := os.Stat(dest); err == nil {
		if info.Mode().IsRegular() && (expectedSize <= 0 || info.Size() == expectedSize) {
			if ok, err := fileMatchesChecksum(dest, checksumType, checksum); err == nil && ok {
				return &DownloadResult{Path: dest, Size: info.Size(), Reused: true}, nil
			}
		}
	}

	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("GET %s: %s", rawURL, resp.Status)
	}

	tmp, err := os.CreateTemp(filepath.Dir(dest), ".download-*")
	if err != nil {
		return nil, err
	}
	tmpName := tmp.Name()
	cleanup := func() {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
	}

	digest, err := newChecksumHash(checksumType)
	if err != nil {
		cleanup()
		return nil, err
	}
	writer := io.MultiWriter(tmp, digest)
	written, err := io.Copy(writer, io.LimitReader(resp.Body, st.maxPackageBytes+1))
	if err != nil {
		cleanup()
		return nil, fmt.Errorf("download %s: %w", rawURL, err)
	}
	if written > st.maxPackageBytes {
		cleanup()
		return nil, fmt.Errorf("download %s exceeds limit %d bytes", rawURL, st.maxPackageBytes)
	}
	if expectedSize > 0 && written != expectedSize {
		cleanup()
		return nil, fmt.Errorf("download %s size mismatch: got %d, want %d", rawURL, written, expectedSize)
	}
	if got := hex.EncodeToString(digest.Sum(nil)); got != checksum {
		cleanup()
		return nil, fmt.Errorf("download %s checksum mismatch: got %s, want %s", rawURL, got, checksum)
	}
	if err := tmp.Close(); err != nil {
		cleanup()
		return nil, err
	}
	if err := os.Rename(tmpName, dest); err != nil {
		cleanup()
		return nil, err
	}
	return &DownloadResult{Path: dest, Size: written}, nil
}

// WriteMetadata 幂等写入上游包元数据文件。
func (st *Store) WriteMetadata(repositoryID uint64, name string, data []byte) (string, error) {
	target, err := st.MetadataPath(repositoryID, name)
	if err != nil {
		return "", err
	}
	if info, err := os.Stat(target); err == nil && info.Size() == int64(len(data)) {
		return target, nil
	}
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		return "", err
	}
	tmp, err := os.CreateTemp(filepath.Dir(target), ".meta-*")
	if err != nil {
		return "", err
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return "", err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return "", err
	}
	if err := os.Rename(tmpName, target); err != nil {
		_ = os.Remove(tmpName)
		return "", err
	}
	return target, nil
}

func newChecksumHash(checksumType string) (hash.Hash, error) {
	switch checksumType {
	case "sha256":
		return sha256.New(), nil
	case "sha512":
		return sha512.New(), nil
	case "sha1":
		return sha1.New(), nil
	case "md5":
		return md5.New(), nil
	default:
		return nil, fmt.Errorf("unsupported checksum type %q", checksumType)
	}
}

func fileMatchesChecksum(file, checksumType, checksum string) (bool, error) {
	f, err := os.Open(file)
	if err != nil {
		return false, err
	}
	defer f.Close()
	digest, err := newChecksumHash(checksumType)
	if err != nil {
		return false, err
	}
	if _, err := io.Copy(digest, f); err != nil {
		return false, err
	}
	return hex.EncodeToString(digest.Sum(nil)) == checksum, nil
}

// cleanRelativePath 规范化 "/" 分隔的相对路径并拒绝越界写法。
func cleanRelativePath(value string) (string, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return "", errors.New("empty path")
	}
	if strings.Contains(value, `\`) || strings.ContainsRune(value, 0) {
		return "", fmt.Errorf("invalid path %q", value)
	}
	if strings.HasPrefix(value, "/") {
		return "", fmt.Errorf("absolute path %q is not allowed", value)
	}
	clean := path.Clean(value)
	if clean == "." || clean == ".." || strings.HasPrefix(clean, "../") {
		return "", fmt.Errorf("path %q escapes the repository root", value)
	}
	return clean, nil
}

func validateRevisionKey(key string) error {
	if key == "" || len(key) > 64 || strings.ContainsAny(key, `/\`) || key == "." || key == ".." {
		return fmt.Errorf("invalid revision key %q", key)
	}
	return nil
}

func withinDir(base, target string) bool {
	base = filepath.Clean(base)
	target = filepath.Clean(target)
	return target == base || strings.HasPrefix(target, base+string(filepath.Separator))
}
