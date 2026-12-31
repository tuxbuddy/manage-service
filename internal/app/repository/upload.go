package repository

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/xml"
	"fmt"

	"github.com/oekit/logx"

	apperrors "github.com/tuxbuddy/manage-service/internal/pkg/errors"
	"github.com/tuxbuddy/manage-service/internal/pkg/peerfs"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// upload.go — 仓库包分片上传：begin/chunk/complete 与元数据落盘。

// ---- 仓库包分片上传 ----

type PackageUploadInput struct {
	Filename  string
	Name      string
	Version   string
	Release   string
	Arch      string
	Size      int64
	ChunkSize int64
}

func (s *Service) BeginPackageUpload(ctx context.Context, operator *model.User, repositoryID uint64,
	in PackageUploadInput,
) (*model.RepositoryUpload, error) {
	repo, err := s.load(ctx, repositoryID)
	if err != nil {
		return nil, err
	}
	if err := s.requireProjectAdmin(ctx, operator, repo.ProjectID); err != nil {
		return nil, err
	}
	if !repo.AllowUpload {
		return nil, apperrors.BadRequest("repository does not allow direct package upload")
	}
	filename := filepath.Base(strings.TrimSpace(in.Filename))
	if filename == "" || filename == "." || filename == ".." {
		return nil, apperrors.BadRequest("filename is required")
	}
	if in.Size <= 0 || in.Size > s.store.maxPackageBytes {
		return nil, apperrors.BadRequest("invalid package size")
	}
	chunkSize := in.ChunkSize
	if chunkSize <= 0 {
		chunkSize = 8 << 20
	}
	total := int((in.Size + chunkSize - 1) / chunkSize)
	if total <= 0 || total > 100000 {
		return nil, apperrors.BadRequest("invalid chunk count")
	}
	upload := &model.RepositoryUpload{
		RepositoryID: repositoryID, Filename: filename, Name: strings.TrimSpace(in.Name),
		Version: in.Version, Release: in.Release, Arch: in.Arch, Size: in.Size,
		ChunkSize: chunkSize, TotalChunks: total, Status: "open",
		CreatedBy: operator.ID, CreatedName: operator.Username, CreatedAt: time.Now().UTC(),
	}
	if err := dao.NewRepositoryUploadRepository().Create(ctx, upload); err != nil {
		return nil, wrapDBError(err)
	}
	return upload, nil
}

func (s *Service) PutPackageChunk(ctx context.Context, operator *model.User, repositoryID, uploadID uint64,
	index int, data []byte,
) (*model.RepositoryUpload, error) {
	upload, err := s.loadPackageUpload(ctx, operator, repositoryID, uploadID)
	if err != nil {
		return nil, err
	}
	if upload.Status != "open" {
		return nil, apperrors.Conflict("upload is not open")
	}
	if index < 0 || index >= upload.TotalChunks {
		return nil, apperrors.BadRequest("invalid chunk index")
	}
	if int64(len(data)) > upload.ChunkSize {
		return nil, apperrors.BadRequest("chunk exceeds chunk_size")
	}
	dir := s.packageUploadDir(repositoryID, uploadID)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, apperrors.Wrap(apperrors.CodeInternalError, "create upload dir failed", err)
	}
	path := filepath.Join(dir, fmt.Sprintf("%06d.part", index))
	if err := os.WriteFile(path, data, 0o644); err != nil {
		return nil, apperrors.Wrap(apperrors.CodeInternalError, "write chunk failed", err)
	}
	if err := dao.NewRepositoryUploadRepository().PutChunk(ctx, &model.RepositoryUploadChunk{
		UploadID: uploadID, Index: index, Size: int64(len(data)), Path: path,
	}); err != nil {
		return nil, wrapDBError(err)
	}
	return upload, nil
}

func (s *Service) GetPackageUpload(ctx context.Context, operator *model.User, repositoryID, uploadID uint64) (*model.RepositoryUpload, error) {
	return s.loadPackageUpload(ctx, operator, repositoryID, uploadID)
}

func (s *Service) AbortPackageUpload(ctx context.Context, operator *model.User, repositoryID, uploadID uint64) error {
	if _, err := s.loadPackageUpload(ctx, operator, repositoryID, uploadID); err != nil {
		return err
	}
	_ = os.RemoveAll(s.packageUploadDir(repositoryID, uploadID))
	return wrapDBError(dao.NewRepositoryUploadRepository().Delete(ctx, uploadID))
}

func (s *Service) CompletePackageUpload(ctx context.Context, operator *model.User, repositoryID, uploadID uint64,
) (*model.RepositoryPackage, error) {
	repo, err := s.load(ctx, repositoryID)
	if err != nil {
		return nil, err
	}
	upload, err := s.loadPackageUpload(ctx, operator, repositoryID, uploadID)
	if err != nil {
		return nil, err
	}
	if upload.Status != "open" {
		return nil, apperrors.Conflict("upload is already completed")
	}
	// 原子抢占合并权（open → completing）：并发/多副本同时 complete 只有
	// 一个请求能继续合并，其余 409，避免重复写包文件/元数据与包行。
	claimed, err := dao.NewRepositoryUploadRepository().ClaimCompletion(ctx, uploadID, time.Now().UTC())
	if err != nil {
		return nil, wrapDBError(err)
	}
	if !claimed {
		return nil, apperrors.Conflict("upload is already completed")
	}
	done := false
	defer func() {
		if done {
			return
		}
		// 合并/落库失败：退回 open 允许客户端重试（独立 ctx 防止请求已取消
		// 时退回也失败，把会话永久卡在 completing）。
		if _, rerr := dao.NewRepositoryUploadRepository().ReleaseCompletion(
			context.Background(), uploadID, time.Now().UTC()); rerr != nil {
			logx.Warn("repository complete: release upload claim failed",
				"upload_id", uploadID, logx.ErrKey, rerr)
		}
	}()
	chunks, err := dao.NewRepositoryUploadRepository().ListChunks(ctx, uploadID)
	if err != nil {
		return nil, wrapDBError(err)
	}
	if len(chunks) != upload.TotalChunks {
		return nil, apperrors.BadRequest(fmt.Sprintf("missing chunks: %d/%d", len(chunks), upload.TotalChunks))
	}
	tmp, err := os.CreateTemp(s.packageUploadDir(repositoryID, uploadID), "assemble-*")
	if err != nil {
		return nil, apperrors.Wrap(apperrors.CodeInternalError, "create temp file failed", err)
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)
	hash := sha256.New()
	var written int64
	for _, chunk := range chunks {
		_ = peerfs.EnsureLocal(ctx, chunk.Path)
		file, err := os.Open(chunk.Path)
		if err != nil {
			_ = tmp.Close()
			return nil, apperrors.Wrap(apperrors.CodeInternalError, "open chunk failed", err)
		}
		n, err := io.Copy(io.MultiWriter(tmp, hash), file)
		_ = file.Close()
		if err != nil {
			_ = tmp.Close()
			return nil, apperrors.Wrap(apperrors.CodeInternalError, "assemble chunk failed", err)
		}
		written += n
	}
	if written != upload.Size {
		_ = tmp.Close()
		return nil, apperrors.BadRequest(fmt.Sprintf("package size mismatch: got %d, want %d", written, upload.Size))
	}
	if err := tmp.Close(); err != nil {
		return nil, apperrors.Wrap(apperrors.CodeInternalError, "close temp file failed", err)
	}
	checksum := hex.EncodeToString(hash.Sum(nil))
	name, version, release, arch := packageCoordinates(repo.PackageFormat, upload)
	if name == "" {
		return nil, apperrors.BadRequest("cannot derive package coordinates from filename; provide name/version/release/arch")
	}
	location := filepath.ToSlash(filepath.Join("uploads", checksum[:12]+"-"+filepath.Base(upload.Filename)))
	target, err := s.store.PackagePath(repositoryID, location)
	if err != nil {
		return nil, apperrors.BadRequest(err.Error())
	}
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		return nil, apperrors.Wrap(apperrors.CodeInternalError, "create package dir failed", err)
	}
	if err := os.Rename(tmpPath, target); err != nil {
		return nil, apperrors.Wrap(apperrors.CodeInternalError, "move package failed", err)
	}
	// The DB key is relative to packages/, but both package indexes are
	// relative to the published revision. Match the layout used by sync.
	metadataPath, err := s.writeUploadMetadata(repo, upload, name, version, release, arch, "packages/"+location,
		upload.Size, checksum)
	if err != nil {
		return nil, err
	}
	pkg := &model.RepositoryPackage{
		RepositoryID: repositoryID, Name: name, Version: version, Release: release, Arch: arch,
		Location: location, ChecksumType: "sha256", Checksum: checksum, Size: upload.Size,
		Summary: "uploaded package", MetadataPath: metadataPath, Origin: "upload",
	}
	if err := s.pkgs.Create(ctx, pkg); err != nil {
		return nil, apperrors.Conflict("package already exists or cannot be saved: " + err.Error())
	}
	if _, err := dao.NewRepositoryUploadRepository().MarkCompleted(ctx, uploadID, time.Now().UTC()); err != nil {
		// 包行已落库；defer 会把会话退回 open，重试时因包已存在返回 409，
		// 不会产生重复包。
		return nil, wrapDBError(err)
	}
	done = true
	_ = os.RemoveAll(s.packageUploadDir(repositoryID, uploadID))
	s.appendTaskLog(ctx, repositoryID, 0, "info", "package uploaded: "+name+"-"+version)
	return pkg, nil
}

func (s *Service) loadPackageUpload(ctx context.Context, operator *model.User, repositoryID, uploadID uint64) (*model.RepositoryUpload, error) {
	repo, err := s.load(ctx, repositoryID)
	if err != nil {
		return nil, err
	}
	if err := s.requireProjectAdmin(ctx, operator, repo.ProjectID); err != nil {
		return nil, err
	}
	upload, err := dao.NewRepositoryUploadRepository().Get(ctx, uploadID)
	if err != nil {
		return nil, apperrors.NotFound("upload not found")
	}
	if upload.RepositoryID != repositoryID {
		return nil, apperrors.NotFound("upload not found")
	}
	return upload, nil
}

func (s *Service) packageUploadDir(repositoryID, uploadID uint64) string {
	return filepath.Join(s.store.RepoRoot(repositoryID), "uploads", strconv.FormatUint(uploadID, 10))
}

func packageCoordinates(format string, upload *model.RepositoryUpload) (name, version, release, arch string) {
	name, version, release, arch = upload.Name, upload.Version, upload.Release, upload.Arch
	filename := filepath.Base(upload.Filename)
	if format == model.PackageFormatDEB {
		base := strings.TrimSuffix(filename, ".deb")
		parts := strings.SplitN(base, "_", 3)
		if name == "" && len(parts) >= 1 {
			name = parts[0]
		}
		if version == "" && len(parts) >= 2 {
			version, release = splitDebVersion(parts[1])
		}
		if arch == "" && len(parts) >= 3 {
			arch = parts[2]
		}
		return
	}
	base := strings.TrimSuffix(filename, ".rpm")
	if arch == "" {
		if idx := strings.LastIndex(base, "."); idx > 0 {
			arch = base[idx+1:]
			base = base[:idx]
		}
	}
	if name == "" {
		parts := strings.Split(base, "-")
		if len(parts) >= 3 {
			name = strings.Join(parts[:len(parts)-2], "-")
			if version == "" {
				version = parts[len(parts)-2]
			}
			if release == "" {
				release = parts[len(parts)-1]
			}
		}
	}
	return
}

func splitDebVersion(value string) (version, release string) {
	if idx := strings.LastIndex(value, "-"); idx > 0 {
		return value[:idx], value[idx+1:]
	}
	return value, ""
}

func (s *Service) writeUploadMetadata(repo *model.Repository, upload *model.RepositoryUpload,
	name, version, release, arch, location string, size int64, checksum string,
) (string, error) {
	var data []byte
	ext := ".xml"
	if repo.PackageFormat == model.PackageFormatDEB {
		ext = ".deb822"
		var b strings.Builder
		fullVersion := version
		if release != "" {
			fullVersion += "-" + release
		}
		fmt.Fprintf(&b, "Package: %s\nVersion: %s\nArchitecture: %s\nFilename: %s\nSize: %d\nSHA256: %s\nDescription: uploaded package\n\n",
			name, fullVersion, arch, location, size, checksum)
		data = []byte(b.String())
	} else {
		var b strings.Builder
		b.WriteString(`<package type="rpm"><name>`)
		_ = xml.EscapeText(&b, []byte(name))
		b.WriteString(`</name><arch>`)
		_ = xml.EscapeText(&b, []byte(arch))
		b.WriteString(`</arch><version epoch="0" ver="`)
		_ = xml.EscapeText(&b, []byte(version))
		b.WriteString(`" rel="`)
		_ = xml.EscapeText(&b, []byte(release))
		b.WriteString(`"/><checksum type="sha256" pkgid="YES">`)
		b.WriteString(checksum)
		b.WriteString(`</checksum><summary>uploaded package</summary><description>uploaded package</description><packager></packager><url></url><time file="0" build="0"/><size package="`)
		b.WriteString(strconv.FormatInt(size, 10))
		b.WriteString(`" installed="0" archive="0"/><location href="`)
		_ = xml.EscapeText(&b, []byte(location))
		b.WriteString(`"/></package>`)
		data = []byte(b.String())
	}
	metaName := "upload-" + checksum[:16] + ext
	path, err := s.store.MetadataPath(repo.ID, metaName)
	if err != nil {
		return "", apperrors.BadRequest(err.Error())
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return "", apperrors.Wrap(apperrors.CodeInternalError, "create metadata dir failed", err)
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		return "", apperrors.Wrap(apperrors.CodeInternalError, "write metadata failed", err)
	}
	return path, nil
}
