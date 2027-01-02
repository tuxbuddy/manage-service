// Package artifact 实现运维物料的 CAS 存储与分片上传。
package artifact

import (
	"context"
	"crypto/md5"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/oekit/logx"
	"gorm.io/gorm"

	projectsvc "github.com/tuxbuddy/manage-service/internal/app/project"
	"github.com/tuxbuddy/manage-service/internal/conf"
	"github.com/tuxbuddy/manage-service/internal/pkg/blob"
	apperrors "github.com/tuxbuddy/manage-service/internal/pkg/errors"
	"github.com/tuxbuddy/manage-service/internal/pkg/paging"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

const (
	uploadStatusOpen       = model.ArtifactUploadStatusOpen
	uploadStatusCompleting = model.ArtifactUploadStatusCompleting
	uploadStatusCompleted  = model.ArtifactUploadStatusCompleted
)

// 制品归属（issue #53）：
const (
	// artifactSourceOperator 人工上传的运维物料：不自动过期。
	artifactSourceOperator = "operator"
	// artifactSourceAgent 节点侧制品（诊断 profiling 制品 / file_pull 物料）：带过期时刻。
	artifactSourceAgent = "agent"
	// artifactSourceSystem 控制面系统制品（作业中心脚本正文）：不自动过期，
	// 调用方（job 域）已完成项目授权与审批，不走人工上传写权限校验。
	artifactSourceSystem = "system"
)

type Service struct {
	repo        *dao.ArtifactRepository
	root        string
	space       *blob.Space // 制品存储空间：local 落 root 下，s3 落对象存储（key 前缀 artifacts/）
	maxBytes    int64
	chunkBytes  int64
	retention   int
	uploadGrace int
	// projects 物料项目归属的成员资格校验（issue #75）：显式 project_id 的
	// 上传/列表与项目级接口共用同一 deny 口径（projects.Get）。
	projects *projectsvc.Service
	// projectRepo 可见项目集合（列表兜底范围）。
	projectRepo *dao.ProjectRepository
}

func NewService() *Service {
	root, maxBytes, chunkBytes := "./data/artifacts", int64(2<<30), int64(8<<20)
	retention, uploadGrace := 168, 24
	if conf.GlobalConfig != nil {
		if conf.GlobalConfig.Artifact.Root != "" {
			root = conf.GlobalConfig.Artifact.Root
		}
		if conf.GlobalConfig.Artifact.MaxBytes > 0 {
			maxBytes = conf.GlobalConfig.Artifact.MaxBytes
		}
		if conf.GlobalConfig.Artifact.ChunkBytes > 0 {
			chunkBytes = conf.GlobalConfig.Artifact.ChunkBytes
		}
		// 0 = 显式关闭（制品不过期 / 不清理停滞会话），与其它保留期开关同语义。
		if conf.GlobalConfig.Artifact.RetentionHours >= 0 {
			retention = conf.GlobalConfig.Artifact.RetentionHours
		}
		if conf.GlobalConfig.Artifact.UploadGraceHours >= 0 {
			uploadGrace = conf.GlobalConfig.Artifact.UploadGraceHours
		}
	}
	return &Service{
		repo: dao.NewArtifactRepository(), root: root,
		space: blob.NewSpace(root, "artifacts"), maxBytes: maxBytes,
		chunkBytes: chunkBytes, retention: retention, uploadGrace: uploadGrace,
		projects: projectsvc.NewService(), projectRepo: dao.NewProjectRepository(),
	}
}

// Save 保存一个完整文件（multipart / 单请求上传）——人工上传的运维物料，
// 不设过期时刻（运维物料由使用方显式删除，保留期清理器不碰）。
// projectID 归属项目（issue #75）：非 0 时校验操作者成员资格后落行。
func (s *Service) Save(ctx context.Context, operator *model.User, projectID uint64,
	name, filename, contentType string, reader io.Reader, size int64,
) (*model.Artifact, error) {
	return s.save(ctx, operator, projectID, name, filename, contentType, reader, size, artifactSourceOperator)
}

// SaveAgentArtifact 保存节点侧上传的制品（诊断 profiling 制品 / file_pull 物料）：
// 建行即写过期时刻，由保留期清理器回收（issue #53）。projectID 由调用方从
// agent 行取（节点归属项目可信，不再走操作者成员资格校验）。
func (s *Service) SaveAgentArtifact(ctx context.Context, operator *model.User, projectID uint64,
	name, filename, contentType string, reader io.Reader, size int64,
) (*model.Artifact, error) {
	return s.save(ctx, operator, projectID, name, filename, contentType, reader, size, artifactSourceAgent)
}

// SaveSystemArtifact 由控制面为作业脚本等系统制品落库：调用方已完成项目
// 授权（作业域），跳过人工上传的写权限校验；不设过期时刻（脚本内容小且
// 内容寻址去重）。
func (s *Service) SaveSystemArtifact(ctx context.Context, operator *model.User, projectID uint64,
	name, filename, contentType string, reader io.Reader, size int64,
) (*model.Artifact, error) {
	return s.save(ctx, operator, projectID, name, filename, contentType, reader, size, artifactSourceSystem)
}

func (s *Service) save(ctx context.Context, operator *model.User, projectID uint64,
	name, filename, contentType string, reader io.Reader, size int64, source string,
) (*model.Artifact, error) {
	if operator == nil {
		return nil, apperrors.Unauthorized("login required")
	}
	// 写权限校验（issue #79）：人工上传必须落在操作者有写权限的项目里
	//（项目管理员/超管）；无 project_id 的全局库写入仅超管——任意登录
	// 账号不得污染共享物料库。agent 来源（source=agent）的项目由节点行
	// 推导，跳过（合成操作者无成员关系）。
	if source == artifactSourceOperator {
		if err := s.requireUploadWrite(ctx, operator, projectID); err != nil {
			return nil, err
		}
	}
	if size > s.maxBytes {
		return nil, apperrors.BadRequest("artifact is too large")
	}
	if err := os.MkdirAll(filepath.Join(s.root, "tmp"), 0o755); err != nil {
		return nil, apperrors.Wrap(apperrors.CodeInternalError, "create artifact dir failed", err)
	}
	tmp, err := os.CreateTemp(filepath.Join(s.root, "tmp"), "upload-*")
	if err != nil {
		return nil, apperrors.Wrap(apperrors.CodeInternalError, "create temp file failed", err)
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()
	sha := sha256.New()
	md5Hash := md5.New()
	writer := io.MultiWriter(tmp, sha, md5Hash)
	written, err := io.Copy(writer, io.LimitReader(reader, s.maxBytes+1))
	if err != nil {
		_ = tmp.Close()
		return nil, apperrors.Wrap(apperrors.CodeInternalError, "write artifact failed", err)
	}
	if err := tmp.Close(); err != nil {
		return nil, apperrors.Wrap(apperrors.CodeInternalError, "close artifact failed", err)
	}
	if written > s.maxBytes {
		return nil, apperrors.BadRequest("artifact is too large")
	}
	if size > 0 && written != size {
		return nil, apperrors.BadRequest("artifact size mismatch")
	}
	shaHex := hex.EncodeToString(sha.Sum(nil))
	md5Hex := hex.EncodeToString(md5Hash.Sum(nil))
	storageRef := s.casPath(shaHex)
	// 内容寻址去重只限同一可见作用域：跨项目复用行会让上传者拿到另一个
	// 项目的记录（列表不可见、元数据泄露，删除还可能影响对方），因此跨项目
	// 必须新建一行共享同一 CAS 文件（引用计数由 removeCASIfUnreferenced 维护）。
	existing, err := s.repo.FindBySHAInScope(ctx, shaHex, projectID, operator.ID)
	if err != nil {
		return nil, apperrors.Wrap(apperrors.CodeDBError, "lookup artifact by sha256 failed", err)
	}
	if existing != nil {
		_ = os.Remove(tmpPath)
		cleanup = false
		if err := s.reconcileOwnership(ctx, existing, source); err != nil {
			return nil, apperrors.Wrap(apperrors.CodeDBError,
				"reconcile artifact ownership failed", err)
		}
		return existing, nil
	}
	// 落 CAS：local 是原子改名加写穿复制，s3 是上传后删本地临时文件。
	if err := blob.PutFile(ctx, storageRef, tmpPath); err != nil {
		return nil, apperrors.Wrap(apperrors.CodeInternalError, "move artifact failed", err)
	}
	cleanup = false
	now := time.Now().UTC()
	artifact := &model.Artifact{
		Name: strings.TrimSpace(name), Filename: strings.TrimSpace(filename),
		MD5: md5Hex, SHA256: shaHex, Size: written, ContentType: contentType,
		StoragePath: storageRef, CreatedBy: operator.ID, CreatedName: operator.Username,
		CreatedAt: now, Source: source, ProjectID: projectID,
	}
	// 过期时刻（issue #53）：只有节点侧制品带过期时刻（保留期 <= 0 表示不自动
	// 清理，过期时刻留空，清理器跳过）；人工运维物料不自动过期。
	if source == artifactSourceAgent {
		artifact.ExpiresAt = s.expiryFrom(now)
	}
	if artifact.Name == "" {
		artifact.Name = artifact.Filename
	}
	if err := s.repo.Create(ctx, artifact); err != nil {
		return nil, apperrors.Wrap(apperrors.CodeDBError, "save artifact metadata failed", err)
	}
	return artifact, nil
}

func (s *Service) Get(ctx context.Context, id uint64) (*model.Artifact, error) {
	artifact, err := s.repo.GetByID(ctx, id)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, apperrors.NotFound("artifact not found")
		}
		return nil, apperrors.Wrap(apperrors.CodeDBError, "database error", err)
	}
	return artifact, nil
}

// GetFor 读取单个物料并校验数据范围（issue #75/#79）：详情/下载与列表
// 同数据范围，跨部门直连 GET /artifacts/:id 与 /download 一律 404
// （id 自增可遍历，越权不泄露存在性；不存在同形）。
func (s *Service) GetFor(ctx context.Context, operator *model.User, id uint64) (*model.Artifact, error) {
	artifact, err := s.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	if err := s.requireVisible(ctx, operator, artifact); err != nil {
		return nil, err
	}
	return artifact, nil
}

// requireProjectAccess 项目成员资格校验（issue #75）：projectID=0 放行
// （未指定项目）；否则复用项目域 projects.Get——非成员 403 no permission
// for project、项目不存在 404，与 /projects/:id/* 级接口逐字同口径。
func (s *Service) requireProjectAccess(ctx context.Context, operator *model.User, projectID uint64) error {
	if projectID == 0 {
		return nil
	}
	_, err := s.projects.Get(ctx, operator, projectID)
	return err
}

// requireUploadWrite 上传写权限（issue #79 期望 1）：
//   - projectID=0（全局库）：仅超管可写，堵住「任意登录账号向全局物料库
//     写入」；
//   - projectID 非 0：项目管理员或超管（项目权限模型里 member 只读，
//     写入面走 projects.RequireAdmin，与资产导入等写接口同口径）。
//
// 非成员 → 403 no permission for project；非管理员成员 → 403 project
// admin required；缺 project_id 的普通用户 → 403（提示补 project_id）。
func (s *Service) requireUploadWrite(ctx context.Context, operator *model.User, projectID uint64) error {
	if operator == nil {
		return apperrors.Unauthorized("login required")
	}
	if projectID == 0 {
		if operator.IsSuperAdmin {
			return nil
		}
		return apperrors.Forbidden("project_id is required unless super admin")
	}
	return s.projects.RequireAdmin(ctx, operator, projectID)
}

// requireVisible 单物料可见性（issue #75/#79）：
//   - 超管全量；
//   - project_id 非 0：项目成员可见；
//   - project_id = 0（历史行 / 未指定项目）：仅创建者可见。
func (s *Service) requireVisible(ctx context.Context, operator *model.User, artifact *model.Artifact) error {
	if operator == nil {
		return apperrors.Unauthorized("login required")
	}
	if operator.IsSuperAdmin {
		return nil
	}
	if artifact.ProjectID == 0 {
		if artifact.CreatedBy == operator.ID {
			return nil
		}
		return apperrors.NotFound("artifact not found")
	}
	visible, err := s.projectRepo.ListProjectIDsForUser(ctx, operator.ID)
	if err != nil {
		return apperrors.Wrap(apperrors.CodeDBError, "database error", err)
	}
	for _, id := range visible {
		if id == artifact.ProjectID {
			return nil
		}
	}
	// 越权读（详情/下载共用）按 404 处理（issue #79）：id 自增可遍历，
	// 403 会泄露「该 id 存在」——不泄露存在性，与缺货 404 同形。
	return apperrors.NotFound("artifact not found")
}

// List 按操作者数据范围分页列出物料（issue #75 跨部门隔离）：
//   - projectID 非 0：先做项目成员资格校验（非成员 403），再按该项目过滤；
//   - 超管不传：全量；
//   - 普通用户不传：可见项目集合 ∪ 自己上传的未指定项目行（不再是全局）。
func (s *Service) List(ctx context.Context, operator *model.User, projectID uint64,
	page, pageSize int, keyword string,
) ([]*model.Artifact, int64, int, int, error) {
	if operator == nil {
		return nil, 0, 0, 0, apperrors.Unauthorized("login required")
	}
	page, pageSize = paging.Normalize(page, pageSize, 20, 100)
	scope := dao.ArtifactScope{}
	switch {
	case projectID != 0:
		if err := s.requireProjectAccess(ctx, operator, projectID); err != nil {
			return nil, 0, page, pageSize, err
		}
		scope.ProjectID = projectID
	case operator.IsSuperAdmin:
		scope.All = true
	default:
		visible, err := s.projectRepo.ListProjectIDsForUser(ctx, operator.ID)
		if err != nil {
			return nil, 0, page, pageSize, apperrors.Wrap(apperrors.CodeDBError, "database error", err)
		}
		scope.VisibleProjects = visible
		scope.UserID = operator.ID
	}
	rows, total, err := s.repo.List(ctx, page, pageSize, strings.TrimSpace(keyword), scope)
	if err != nil {
		return nil, 0, page, pageSize, apperrors.Wrap(apperrors.CodeDBError, "list artifacts failed", err)
	}
	return rows, total, page, pageSize, nil
}

func (s *Service) Delete(ctx context.Context, id uint64) error {
	artifact, err := s.Get(ctx, id)
	if err != nil {
		return err
	}
	// CAS 文件可能被同 sha 的其它记录共享；只有最后一条元数据删除时才删文件。
	if err := s.repo.Delete(ctx, id); err != nil {
		return apperrors.Wrap(apperrors.CodeDBError, "delete artifact failed", err)
	}
	if err := s.removeCASIfUnreferenced(ctx, artifact); err != nil {
		return apperrors.Wrap(apperrors.CodeInternalError, "remove artifact file failed", err)
	}
	return nil
}

// Open 打开制品内容读取流（本地文件或对象存储由位置串形态决定）。
func (s *Service) Open(ctx context.Context, artifact *model.Artifact) (io.ReadCloser, error) {
	rc, _, err := blob.Open(ctx, artifact.StoragePath)
	return rc, err
}

// ---- 分片上传 ----

// BeginUpload 开启分片上传会话（三件套 init）。projectID 归属项目
// （issue #75/#79）：写权限校验（非成员/非管理员 403、普通用户缺
// project_id 403）并落进行话，chunk/complete 复验，complete 写进产物行。
func (s *Service) BeginUpload(ctx context.Context, operator *model.User, projectID uint64,
	name, filename string, size, chunkSize int64,
) (*model.ArtifactUpload, error) {
	if operator == nil {
		return nil, apperrors.Unauthorized("login required")
	}
	if err := s.requireUploadWrite(ctx, operator, projectID); err != nil {
		return nil, err
	}
	if size <= 0 || size > s.maxBytes {
		return nil, apperrors.BadRequest("invalid artifact size")
	}
	if chunkSize <= 0 {
		chunkSize = s.chunkBytes
	}
	total := int((size + chunkSize - 1) / chunkSize)
	if total <= 0 || total > 100000 {
		return nil, apperrors.BadRequest("invalid chunk count")
	}
	upload := &model.ArtifactUpload{
		Name: strings.TrimSpace(name), Filename: strings.TrimSpace(filename), Size: size,
		ChunkSize: chunkSize, TotalChunks: total, Status: uploadStatusOpen,
		ProjectID: projectID,
		CreatedBy: operator.ID, CreatedName: operator.Username, CreatedAt: time.Now().UTC(),
	}
	if err := s.repo.CreateUpload(ctx, upload); err != nil {
		return nil, apperrors.Wrap(apperrors.CodeDBError, "create upload failed", err)
	}
	return upload, nil
}

// PutChunk 写入一个分片；index 从 0 开始。
func (s *Service) PutChunk(ctx context.Context, operator *model.User, uploadID uint64, index int,
	data []byte,
) (*model.ArtifactUpload, error) {
	upload, err := s.loadUpload(ctx, operator, uploadID)
	if err != nil {
		return nil, err
	}
	// 三件套逐段复验写权限（issue #79）：init 后被移出项目/降权的会话
	// 在 chunk 阶段即被拒绝。
	if err := s.requireUploadWrite(ctx, operator, upload.ProjectID); err != nil {
		return nil, err
	}
	if upload.Status != uploadStatusOpen {
		return nil, apperrors.Conflict("upload is not open")
	}
	if index < 0 || index >= upload.TotalChunks {
		return nil, apperrors.BadRequest("invalid chunk index")
	}
	if int64(len(data)) > upload.ChunkSize {
		return nil, apperrors.BadRequest("chunk exceeds chunk_size")
	}
	ref := s.space.Ref(fmt.Sprintf("uploads/%d/%06d.part", upload.ID, index))
	if err := blob.WriteFile(ctx, ref, data); err != nil {
		return nil, apperrors.Wrap(apperrors.CodeInternalError, "write chunk failed", err)
	}
	if err := s.repo.PutChunk(ctx, &model.ArtifactChunk{
		UploadID: upload.ID, Index: index, Size: int64(len(data)), Path: ref,
	}); err != nil {
		return nil, apperrors.Wrap(apperrors.CodeDBError, "save chunk failed", err)
	}
	// 推进会话的 updated_at：清理器据此判定「长时间没有新分片」的停滞会话
	// （issue #53）。否则大文件分片上传跨过宽限窗口会被误判为孤儿。
	if err := s.repo.UpdateUpload(ctx, upload.ID,
		map[string]any{"updated_at": time.Now().UTC()}); err != nil {
		return nil, apperrors.Wrap(apperrors.CodeDBError, "touch upload failed", err)
	}
	return upload, nil
}

// CompleteUpload 合并分片并落 CAS。
func (s *Service) CompleteUpload(ctx context.Context, operator *model.User, uploadID uint64,
	name string,
) (*model.Artifact, error) {
	upload, err := s.loadUpload(ctx, operator, uploadID)
	if err != nil {
		return nil, err
	}
	// complete 同样复验写权限（issue #79 期望 1：init/chunk/complete 三件套）。
	if err := s.requireUploadWrite(ctx, operator, upload.ProjectID); err != nil {
		return nil, err
	}
	if upload.Status != uploadStatusOpen {
		return nil, apperrors.Conflict("upload is already completed")
	}
	// 原子抢占合并权（open → completing）：并发/多副本同时 complete 只有
	// 一个请求能继续合并，其余 409，避免重复合并与重复落制品行。
	claimed, err := s.repo.ClaimUploadCompletion(ctx, uploadID, time.Now().UTC())
	if err != nil {
		return nil, apperrors.Wrap(apperrors.CodeDBError, "claim upload completion failed", err)
	}
	if !claimed {
		return nil, apperrors.Conflict("upload is already completed")
	}
	done := false
	defer func() {
		if done {
			return
		}
		// 合并/落库失败：退回 open 允许客户端重试；用独立 ctx 避免请求
		// 已取消时退回也失败，把会话永久卡在 completing。
		if _, rerr := s.repo.ReleaseUploadCompletion(context.Background(), uploadID, time.Now().UTC()); rerr != nil {
			logx.Warn("artifact complete: release upload claim failed",
				"upload_id", uploadID, logx.ErrKey, rerr)
		}
	}()
	chunks, err := s.repo.ListChunks(ctx, uploadID)
	if err != nil {
		return nil, apperrors.Wrap(apperrors.CodeDBError, "list chunks failed", err)
	}
	if len(chunks) != upload.TotalChunks {
		return nil, apperrors.BadRequest(fmt.Sprintf("missing chunks: %d/%d", len(chunks), upload.TotalChunks))
	}
	if err := os.MkdirAll(filepath.Join(s.root, "tmp"), 0o755); err != nil {
		return nil, apperrors.Wrap(apperrors.CodeInternalError, "create temp dir failed", err)
	}
	tmp, err := os.CreateTemp(filepath.Join(s.root, "tmp"), "assemble-*")
	if err != nil {
		return nil, apperrors.Wrap(apperrors.CodeInternalError, "create temp file failed", err)
	}
	tmpPath := tmp.Name()
	defer func() {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
	}()
	for _, chunk := range chunks {
		file, _, err := blob.Open(ctx, chunk.Path)
		if err != nil {
			return nil, apperrors.Wrap(apperrors.CodeInternalError, "open chunk failed", err)
		}
		if _, err := io.Copy(tmp, file); err != nil {
			_ = file.Close()
			return nil, apperrors.Wrap(apperrors.CodeInternalError, "append chunk failed", err)
		}
		_ = file.Close()
	}
	if _, err := tmp.Seek(0, io.SeekStart); err != nil {
		return nil, apperrors.Wrap(apperrors.CodeInternalError, "seek artifact failed", err)
	}
	if name == "" {
		name = upload.Name
	}
	artifact, err := s.Save(ctx, operator, upload.ProjectID, name, upload.Filename, "", tmp, upload.Size)
	if err != nil {
		return nil, err
	}
	if _, err := s.repo.MarkUploadCompleted(ctx, uploadID, time.Now().UTC()); err != nil {
		// 制品行已落库；返回错误让客户端重试，重试时 Save 按 sha 作用域
		// 去重返回同一制品，而 defer 已把会话退回 open。
		return nil, apperrors.Wrap(apperrors.CodeDBError, "mark upload completed failed", err)
	}
	done = true
	_ = blob.DeletePrefix(ctx, s.uploadDir(uploadID))
	return artifact, nil
}

func (s *Service) AbortUpload(ctx context.Context, operator *model.User, uploadID uint64) error {
	if _, err := s.loadUpload(ctx, operator, uploadID); err != nil {
		return err
	}
	_ = blob.DeletePrefix(ctx, s.uploadDir(uploadID))
	return s.repo.DeleteUpload(ctx, uploadID)
}

func (s *Service) GetUpload(ctx context.Context, operator *model.User, uploadID uint64) (*model.ArtifactUpload, error) {
	return s.loadUpload(ctx, operator, uploadID)
}

func (s *Service) loadUpload(ctx context.Context, operator *model.User, uploadID uint64) (*model.ArtifactUpload, error) {
	if operator == nil {
		return nil, apperrors.Unauthorized("login required")
	}
	upload, err := s.repo.GetUpload(ctx, uploadID)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, apperrors.NotFound("upload not found")
		}
		return nil, apperrors.Wrap(apperrors.CodeDBError, "database error", err)
	}
	if upload.CreatedBy != 0 && upload.CreatedBy != operator.ID && !operator.IsSuperAdmin {
		return nil, apperrors.Forbidden("no permission for this upload")
	}
	return upload, nil
}

// uploadDir 返回上传会话分片目录的存储位置串（local 是目录路径，s3 是对象前缀）。
func (s *Service) uploadDir(uploadID uint64) string {
	return s.space.Ref(fmt.Sprintf("uploads/%d", uploadID))
}

// casPath 返回 CAS 对象的存储位置串（objects/<sha[:2]>/<sha>）。
func (s *Service) casPath(sha string) string {
	if len(sha) < 2 {
		return s.space.Ref("objects/" + sha)
	}
	return s.space.Ref("objects/" + sha[:2] + "/" + sha)
}

// ---- 保留期与孤儿清理（issue #53）----

// sweepResult 一次清理的计数（供日志与测试断言）。
type sweepResult struct {
	ArtifactsDeleted int
	ArtifactsKept    int
	UploadsDeleted   int
	TempFilesRemoved int
}

func (r sweepResult) changed() bool {
	return r.ArtifactsDeleted > 0 || r.UploadsDeleted > 0 || r.TempFilesRemoved > 0
}

// RunRetention 周期清理过期制品、停滞的上传会话与崩溃残留的临时文件（issue #53）：
//   - 过期制品：删除「行 + CAS 文件」（文件可能被同 sha 的其它行共享，最后一条才删）；
//   - 停滞会话：超过宽限时间没有新分片的上传会话 → 删除临时分片目录 + 会话行；
//   - 临时文件：崩溃残留的 tmp 文件（上传中途进程挂掉，defer 没来得及清）。
//
// 保留期 <= 0 时只清会话与临时文件（制品永不过期）。
func (s *Service) RunRetention(ctx context.Context, logger interface {
	Info(msg string, args ...any)
	Warn(msg string, args ...any)
}) {
	// 启动即清一次：崩溃留下的孤儿分片不必等满一个周期。
	res, err := s.sweepOnce(ctx, time.Now().UTC())
	if err != nil {
		logger.Warn("artifact retention failed", "error", err.Error())
	} else if res.changed() {
		logger.Info("artifact retention cleaned",
			"artifacts", res.ArtifactsDeleted, "artifacts_kept", res.ArtifactsKept,
			"uploads", res.UploadsDeleted, "temp_files", res.TempFilesRemoved)
	}
	ticker := time.NewTicker(time.Hour)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			res, err := s.sweepOnce(ctx, time.Now().UTC())
			if err != nil {
				logger.Warn("artifact retention failed", "error", err.Error())
				continue
			}
			if res.changed() {
				logger.Info("artifact retention cleaned",
					"artifacts", res.ArtifactsDeleted, "artifacts_kept", res.ArtifactsKept,
					"uploads", res.UploadsDeleted, "temp_files", res.TempFilesRemoved)
			}
		}
	}
}

// sweepOnce 执行一轮清理（issue #53）。
func (s *Service) sweepOnce(ctx context.Context, now time.Time) (sweepResult, error) {
	var res sweepResult
	// 1) 过期制品：仍被诊断任务在下载保障窗口内引用的行跳过（不删行也不删文件）。
	expired, err := s.repo.ListExpiredArtifacts(ctx, now)
	if err != nil {
		return res, fmt.Errorf("list expired artifacts: %w", err)
	}
	if len(expired) > 0 {
		ids := make([]uint64, 0, len(expired))
		for _, row := range expired {
			ids = append(ids, row.ID)
		}
		live, err := s.liveDiagnosisRefs(ctx, ids, now)
		if err != nil {
			return res, fmt.Errorf("list diagnosis artifact refs: %w", err)
		}
		deletable := make([]uint64, 0, len(expired))
		kept := map[uint64]bool{}
		for _, row := range expired {
			if live[row.ID] {
				kept[row.ID] = true
				res.ArtifactsKept++
				continue
			}
			deletable = append(deletable, row.ID)
		}
		if len(deletable) > 0 {
			// 先删行，再按引用计数删 CAS 文件（同 sha 仍有其它行时保留文件）。
			if err := s.repo.DeleteArtifactsByIDs(ctx, deletable); err != nil {
				return res, fmt.Errorf("delete expired artifacts: %w", err)
			}
			res.ArtifactsDeleted = len(deletable)
			for _, row := range expired {
				if kept[row.ID] {
					continue
				}
				_ = s.removeCASIfUnreferenced(ctx, row)
			}
		}
	}
	// 2) 停滞的上传会话 + 3) 崩溃残留的临时文件。
	if s.uploadGrace > 0 {
		cutoff := now.Add(-time.Duration(s.uploadGrace) * time.Hour)
		stale, err := s.repo.ListStaleUploads(ctx, cutoff)
		if err != nil {
			return res, fmt.Errorf("list stale uploads: %w", err)
		}
		for _, upload := range stale {
			_ = blob.DeletePrefix(ctx, s.uploadDir(upload.ID))
			if err := s.repo.DeleteUpload(ctx, upload.ID); err != nil {
				return res, fmt.Errorf("delete stale upload %d: %w", upload.ID, err)
			}
			res.UploadsDeleted++
		}
		res.TempFilesRemoved = s.removeStaleTempFiles(cutoff)
	}
	return res, nil
}

// liveDiagnosisRefs 返回仍在下载保障窗口内被诊断任务引用的制品 ID：
// 诊断结果的 TTL 是「用户还能下载」的承诺（DIAGNOSIS_RESULT_TTL_HOURS），
// 制品的保留期是「存储侧物理清理」，两者不同源时以更晚者为准。
func (s *Service) liveDiagnosisRefs(ctx context.Context, ids []uint64,
	now time.Time,
) (map[uint64]bool, error) {
	rows, err := s.repo.ListArtifactDiagnosisRefs(ctx, ids)
	if err != nil {
		return nil, err
	}
	live := map[uint64]bool{}
	for _, task := range rows {
		if task == nil || task.FinishedAt == nil || task.ArtifactTTLHours <= 0 {
			continue
		}
		deadline := task.FinishedAt.Add(time.Duration(task.ArtifactTTLHours) * time.Hour)
		if deadline.After(now) {
			live[task.ArtifactID] = true
		}
	}
	return live, nil
}

// removeCASIfUnreferenced 删除不再被任何行引用的 CAS 文件。
// 查库失败时保守处理（保留文件）：宁可多占磁盘，不可把在用制品删掉。
func (s *Service) removeCASIfUnreferenced(ctx context.Context, row *model.Artifact) error {
	if row == nil || row.StoragePath == "" {
		return nil
	}
	_, err := s.repo.GetBySHA256(ctx, row.SHA256)
	if err == nil {
		return nil // 同 sha 还有其它行在用，保留文件
	}
	if !errors.Is(err, gorm.ErrRecordNotFound) {
		return nil // 查库异常，保守保留
	}
	// 本地路径删除并广播所有副本（peerfs），对象引用直接 DeleteObject。
	return blob.Delete(ctx, row.StoragePath)
}

// removeStaleTempFiles 删除超过宽限时间的临时文件（崩溃残留）。
func (s *Service) removeStaleTempFiles(before time.Time) int {
	dir := filepath.Join(s.root, "tmp")
	entries, err := os.ReadDir(dir)
	if err != nil {
		return 0
	}
	removed := 0
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		info, err := entry.Info()
		if err != nil || !info.ModTime().Before(before) {
			continue
		}
		if err := os.Remove(filepath.Join(dir, entry.Name())); err == nil {
			removed++
		}
	}
	return removed
}

// expiryFrom 计算节点侧制品的过期时刻；保留期 <= 0 表示不自动清理（返回 nil）。
func (s *Service) expiryFrom(now time.Time) *time.Time {
	if s.retention <= 0 {
		return nil
	}
	expires := now.Add(time.Duration(s.retention) * time.Hour)
	return &expires
}

// reconcileOwnership 对齐同 sha 复用行上的归属与过期语义（issue #53）：
//   - 人工上传 → 转为 operator 归属并清空过期时刻（运维物料不自动过期）；
//   - 节点上传 → 仅当该行本身是节点归属时刷新过期时刻（最近一次落地重新起算）；
//     若该 sha 已被人工物料占用，则保留其永久属性，不夺走。
func (s *Service) reconcileOwnership(ctx context.Context, existing *model.Artifact,
	source string,
) error {
	if existing == nil {
		return nil
	}
	switch source {
	case artifactSourceOperator:
		if existing.Source == artifactSourceOperator && existing.ExpiresAt == nil {
			return nil
		}
		if err := s.repo.SetArtifactOwnership(ctx, existing.ID,
			artifactSourceOperator, nil); err != nil {
			return err
		}
		existing.Source = artifactSourceOperator
		existing.ExpiresAt = nil
	case artifactSourceAgent:
		if existing.Source != artifactSourceAgent {
			return nil // 人工物料：不夺走永久属性
		}
		expires := s.expiryFrom(time.Now().UTC())
		if expires == nil {
			return nil
		}
		if existing.ExpiresAt != nil && existing.ExpiresAt.After(*expires) {
			return nil
		}
		if err := s.repo.SetArtifactOwnership(ctx, existing.ID,
			artifactSourceAgent, expires); err != nil {
			return err
		}
		existing.ExpiresAt = expires
	}
	return nil
}
