// Package blob 是 manage-service 文件型数据的统一存取层：本地目录（缺省）
// 与 S3 兼容对象存储（BLOB_DRIVER=s3）。
//
// 数据库里保存的位置串（ref）有两种形态：
//   - 本地路径：绝对路径，例如 /data/artifacts/objects/ab/abcd…（历史数据同形）
//   - 对象引用：s3://<bucket>/<key>，例如 s3://tuxbuddy-manage/artifacts/objects/ab/abcd…
//
// 读、删按 ref 形态自动分派，切到对象存储后老数据（本地路径）仍可读；
// 写由 Space 决定落哪边（Space 构造时绑定本地根目录与对象 key 前缀）。
// peerfs 的跨副本同步只作用于本地路径，对对象引用是空操作。
package blob

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/tuxbuddy/manage-service/internal/pkg/peerfs"
)

const s3Scheme = "s3://"

// ErrNotFound 表示目标对象不存在（本地文件或对象 key 缺失）。
var ErrNotFound = errors.New("blob: object not found")

// Info 是对象元数据。
type Info struct {
	Size    int64
	ModTime time.Time
}

// S3Config 是 S3 兼容对象存储的连接参数。
type S3Config struct {
	Endpoint     string
	Region       string
	Bucket       string
	AccessKey    string
	SecretKey    string
	Prefix       string
	UsePathStyle bool
	// InsecureSkipVerify 跳过 TLS 证书校验（自签 MinIO 等临时环境）。
	InsecureSkipVerify bool
}

// Config 是存储后端配置。
type Config struct {
	// Driver local（缺省）或 s3。
	Driver string
	S3     S3Config
}

// Space 描述一个组件的存储空间：本地根目录（local 后端的落盘位置与临时文件
// 所在目录）与对象 key 前缀（s3 后端下该组件在桶内的目录）。
type Space struct {
	root   string
	prefix string
}

// NewSpace 构造存储空间；localRoot 用于本地后端，keyPrefix 用于对象 key 前缀。
func NewSpace(localRoot, keyPrefix string) *Space {
	return &Space{root: localRoot, prefix: strings.Trim(cleanRel(keyPrefix), "/")}
}

// Root 返回本地根目录（临时文件等仍落本地的场景使用）。
func (s *Space) Root() string { return s.root }

// Ref 把相对路径 rel 转成可落库的存储位置串：
//   - local：filepath.Join(root, rel)
//   - s3：s3://<bucket>/<全局前缀>/<组件前缀>/<rel>
func (s *Space) Ref(rel string) string {
	rel = cleanRel(rel)
	if b := enabledBackend(); b != nil {
		key := joinKey(b.prefix, s.prefix, rel)
		return s3Scheme + b.bucket + "/" + key
	}
	return filepath.Join(s.root, filepath.FromSlash(rel))
}

// cleanRel 规范化相对路径：统一分隔符、去掉前导 / 与 .. 越界（按根内路径收紧）。
func cleanRel(rel string) string {
	rel = strings.ReplaceAll(rel, "\\", "/")
	rel = strings.TrimPrefix(path.Clean("/"+rel), "/")
	if rel == "." {
		return ""
	}
	return rel
}

func joinKey(parts ...string) string {
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		p = strings.Trim(strings.ReplaceAll(p, "\\", "/"), "/")
		if p != "" {
			out = append(out, p)
		}
	}
	return strings.Join(out, "/")
}

// IsObjectRef 判断位置串是否为对象存储引用（s3://…）。
func IsObjectRef(ref string) bool { return strings.HasPrefix(ref, s3Scheme) }

// Configure 装配全局对象存储后端；Driver 为空或 local 时保持本地目录后端。
func Configure(cfg Config) error {
	driver := strings.ToLower(strings.TrimSpace(cfg.Driver))
	switch driver {
	case "", "local":
		globalMu.Lock()
		globalS3 = nil
		globalMu.Unlock()
		return nil
	case "s3":
		b, err := newS3Backend(cfg.S3)
		if err != nil {
			return err
		}
		globalMu.Lock()
		globalS3 = b
		globalMu.Unlock()
		return nil
	default:
		return fmt.Errorf("blob: unsupported driver %q (want local or s3)", cfg.Driver)
	}
}

// Enabled 是否启用了对象存储后端。
func Enabled() bool { return enabledBackend() != nil }

func enabledBackend() *s3Backend {
	globalMu.RLock()
	defer globalMu.RUnlock()
	return globalS3
}

// splitS3Ref 把 s3://bucket/key 拆成 bucket 与 key。
func splitS3Ref(ref string) (bucket, key string, err error) {
	rest := strings.TrimPrefix(ref, s3Scheme)
	bucket, key, ok := strings.Cut(rest, "/")
	if !ok || bucket == "" || key == "" {
		return "", "", fmt.Errorf("blob: invalid object ref %q", ref)
	}
	return bucket, key, nil
}

// PutFile 把本地临时文件搬进存储（newRef 为目标位置串）：
//   - local：同盘原子改名；不足时复制到目标目录临时文件再改名
//   - s3：上传后删除本地临时文件
//
// 成功返回后 localPath 不再存在。
func PutFile(ctx context.Context, ref, localPath string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if IsObjectRef(ref) {
		return putFileS3(ctx, ref, localPath)
	}
	dst := filepath.Clean(ref)
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	if err := os.Rename(localPath, dst); err != nil {
		// 跨设备改名失败（例如临时目录在不同文件系统）：复制到目标目录的
		// 临时文件再原子改名，最后删掉源文件。
		if copyErr := copyIntoPlace(localPath, dst); copyErr != nil {
			return err
		}
		_ = os.Remove(localPath)
	}
	return replicateLocal(ctx, dst)
}

// WriteFile 原子写入一段字节到存储位置。
func WriteFile(ctx context.Context, ref string, data []byte) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if IsObjectRef(ref) {
		return writeFileS3(ctx, ref, data)
	}
	dst := filepath.Clean(ref)
	if err := writeLocalAtomic(dst, func(w io.Writer) error {
		_, err := w.Write(data)
		return err
	}); err != nil {
		return err
	}
	return replicateLocal(ctx, dst)
}

// Open 打开对象读取流，返回流与长度。
func Open(ctx context.Context, ref string) (io.ReadCloser, int64, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if IsObjectRef(ref) {
		return openS3(ctx, ref)
	}
	path := filepath.Clean(ref)
	_ = peerfs.EnsureLocal(ctx, path)
	file, err := os.Open(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, 0, ErrNotFound
		}
		return nil, 0, err
	}
	info, err := file.Stat()
	if err != nil {
		_ = file.Close()
		return nil, 0, err
	}
	return file, info.Size(), nil
}

// OpenRange 打开 [offset, offset+length) 的读取流。
func OpenRange(ctx context.Context, ref string, offset, length int64) (io.ReadCloser, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if offset < 0 || length <= 0 {
		return nil, fmt.Errorf("blob: invalid range offset=%d length=%d", offset, length)
	}
	if IsObjectRef(ref) {
		return openRangeS3(ctx, ref, offset, length)
	}
	path := filepath.Clean(ref)
	_ = peerfs.EnsureLocal(ctx, path)
	file, err := os.Open(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	if _, err := file.Seek(offset, io.SeekStart); err != nil {
		_ = file.Close()
		return nil, err
	}
	return &limitedReadCloser{Reader: io.LimitReader(file, length), Closer: file}, nil
}

// Stat 读取对象元数据；不存在返回 ErrNotFound。
func Stat(ctx context.Context, ref string) (Info, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if IsObjectRef(ref) {
		return statS3(ctx, ref)
	}
	path := filepath.Clean(ref)
	_ = peerfs.EnsureLocal(ctx, path)
	info, err := os.Stat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return Info{}, ErrNotFound
		}
		return Info{}, err
	}
	return Info{Size: info.Size(), ModTime: info.ModTime()}, nil
}

// ReadFile 读取整个对象。
func ReadFile(ctx context.Context, ref string) ([]byte, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if IsObjectRef(ref) {
		return readFileS3(ctx, ref)
	}
	path := filepath.Clean(ref)
	_ = peerfs.EnsureLocal(ctx, path)
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	return data, nil
}

// Delete 删除对象（不存在不视为错误）；本地路径同时向所有副本广播删除。
func Delete(ctx context.Context, ref string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if IsObjectRef(ref) {
		return deleteS3(ctx, ref)
	}
	return peerfs.Remove(ctx, filepath.Clean(ref))
}

// DeletePrefix 删除某个前缀下的全部对象：本地路径是 os.RemoveAll，
// 对象存储按 key 前缀（自动补 /）列举后逐个删除。
func DeletePrefix(ctx context.Context, ref string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if IsObjectRef(ref) {
		return deletePrefixS3(ctx, ref)
	}
	return os.RemoveAll(filepath.Clean(ref))
}

func replicateLocal(ctx context.Context, path string) error {
	if err := peerfs.Replicate(ctx, path); err != nil {
		_ = os.Remove(path)
		return err
	}
	return nil
}

// writeLocalAtomic 写同目录临时文件再改名，避免半截文件被读到。
func writeLocalAtomic(dst string, write func(io.Writer) error) error {
	dir := filepath.Dir(dst)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".blob-*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	if err := write(tmp); err != nil {
		_ = tmp.Close()
		_ = os.Remove(name)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(name)
		return err
	}
	if err := os.Rename(name, dst); err != nil {
		_ = os.Remove(name)
		return err
	}
	return nil
}

// copyIntoPlace 把 src 复制到 dst（经同目录临时文件原子改名）。
func copyIntoPlace(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()
	return writeLocalAtomic(dst, func(w io.Writer) error {
		_, err := io.Copy(w, in)
		return err
	})
}

// limitedReadCloser 组合 LimitReader 与底层文件 Close。
type limitedReadCloser struct {
	io.Reader
	io.Closer
}
