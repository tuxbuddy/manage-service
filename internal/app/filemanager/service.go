// Package filemanager 实现主机文件管理（只读）的控制面领域逻辑：
//
//   - 浏览器创建文件请求（list / stat / read / download），按节点所属项目鉴权，
//     并做节点状态 / 在线 / 心跳能力位（file_manager_enabled）门禁；
//   - agent 出站轮询领取请求（领取置 running + 30s 租约，租约过期可重投——只读
//     操作幂等），回传小结果或下载分块（(request_id, seq) 幂等 upsert，末块带
//     total_size + sha256）；浏览器侧轮询请求状态并在 done 后取结果 / 下载内容；
//   - 请求创建落审计（module=file）；后台 RunRetention 负责过期请求置 expired
//     与终态请求/分块保留期清理。
//
// 本期只读：没有任何写操作入口。真正的路径解析、符号链接重落地与拒绝清单在
// manage-agent 侧执行（见 manage-agent/internal/httpreport/file_worker.go），
// 控制面只做轻量参数校验、大小闸与数据授权。
package filemanager

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"strings"
	"sync"
	"time"

	"gorm.io/gorm"

	agentapp "github.com/tuxbuddy/manage-service/internal/app/agent"
	auditsvc "github.com/tuxbuddy/manage-service/internal/app/audit"
	projectsvc "github.com/tuxbuddy/manage-service/internal/app/project"
	"github.com/tuxbuddy/manage-service/internal/conf"
	apperrors "github.com/tuxbuddy/manage-service/internal/pkg/errors"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

const (
	// maxPathBytes 请求路径字节上限（file_requests.path 列宽 1024）。
	maxPathBytes = 1024
	// list 参数缺省/上限条目数。
	listDefaultLimit = 2000
	listMaxLimit     = 2000
	// read 参数缺省/上限字节数。
	readDefaultBytes = 64 << 10
	readMaxBytes     = 256 << 10
	// downloadChunkMaxBytes 单块上限（agent 侧按 256 KiB 分块）。
	downloadChunkMaxBytes = 256 << 10
	// maxDownloadChunks 分块序号上限（512 MiB / 256 KiB）。
	maxDownloadChunks = 2048
	// maxResultBytes 小结果（list/stat/read）JSON 上限。
	maxResultBytes = 1 << 20
	// downloadHardMax 服务端下载大小闸硬上限（512 MiB）。
	downloadHardMax = 512 << 20
	// defaultDownloadMax 下载大小闸缺省值（64 MiB）。
	defaultDownloadMax = 64 << 20
	// defaultPendingTTL / defaultResultRetention 过期与保留缺省值。
	defaultPendingTTL      = 2 * time.Minute
	defaultResultRetention = 30 * time.Minute
	// requestLeaseDuration 领取租约时长：过期未完成可被重投（只读操作幂等）。
	requestLeaseDuration = 30 * time.Second
	// maxActivePerOperatorAgent 同一操作者同一节点未完成请求上限（并发闸）。
	maxActivePerOperatorAgent = 8
	// defaultWorkLimit / maxWorkLimit 单轮下发给 agent 的请求数。
	defaultWorkLimit = 10
	maxWorkLimit     = 50
)

// Service 主机文件管理领域服务。
type Service struct {
	repo            *dao.FileRepository
	agents          *dao.AgentRepository
	projects        *projectsvc.Service
	audit           *auditsvc.Service
	now             func() time.Time
	pendingTTL      time.Duration
	resultRetention time.Duration
	downloadMax     int64
}

func NewService() *Service {
	svc := &Service{
		repo:            dao.NewFileRepository(),
		agents:          dao.NewAgentRepository(),
		projects:        projectsvc.NewService(),
		audit:           auditsvc.NewService(),
		now:             func() time.Time { return time.Now().UTC() },
		pendingTTL:      defaultPendingTTL,
		resultRetention: defaultResultRetention,
		downloadMax:     defaultDownloadMax,
	}
	if conf.GlobalConfig != nil {
		f := conf.GlobalConfig.File
		if f.PendingTTLMin > 0 {
			svc.pendingTTL = time.Duration(f.PendingTTLMin) * time.Minute
		}
		if f.ResultRetentionMin > 0 {
			svc.resultRetention = time.Duration(f.ResultRetentionMin) * time.Minute
		}
		if f.DownloadMaxBytes > 0 {
			svc.downloadMax = f.DownloadMaxBytes
		}
	}
	if svc.downloadMax > downloadHardMax {
		svc.downloadMax = downloadHardMax
	}
	return svc
}

var (
	defaultOnce     sync.Once
	defaultInstance *Service
)

// Default 进程级共享实例（HTTP handler 共用）。
func Default() *Service {
	defaultOnce.Do(func() {
		defaultInstance = NewService()
	})
	return defaultInstance
}

// RequestView 文件请求对外视图。
type RequestView struct {
	ID        uint64    `json:"id"`
	AgentID   uint64    `json:"agent_id"`
	Op        string    `json:"op"`
	Path      string    `json:"path"`
	Status    string    `json:"status"`
	ErrorCode string    `json:"error_code,omitempty"`
	Error     string    `json:"error,omitempty"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

// DownloadView 下载完成后的分块元信息。
type DownloadView struct {
	ChunkCount int    `json:"chunk_count"`
	TotalSize  int64  `json:"total_size"`
	SHA256     string `json:"sha256"`
}

// RequestResult 查询结果：request + （小结果 result 或下载元信息 download）。
type RequestResult struct {
	Request  *RequestView    `json:"request"`
	Result   json.RawMessage `json:"result,omitempty"`
	Download *DownloadView   `json:"download,omitempty"`
}

// CreateInput 浏览器创建文件请求的入参。
type CreateInput struct {
	AgentID uint64          `json:"agent_id"`
	Op      string          `json:"op"`
	Path    string          `json:"path"`
	Args    json.RawMessage `json:"args,omitempty"`
}

type fileListArgs struct {
	Q     string `json:"q,omitempty"`
	Limit int    `json:"limit,omitempty"`
}

type fileReadArgs struct {
	Offset int64 `json:"offset,omitempty"`
	Limit  int64 `json:"limit,omitempty"`
}

func toView(row *model.FileRequest) *RequestView {
	return &RequestView{
		ID: row.ID, AgentID: row.AgentID, Op: row.Op, Path: row.Path,
		Status: row.Status, ErrorCode: row.ErrorCode, Error: row.Error,
		CreatedAt: row.CreatedAt, UpdatedAt: row.UpdatedAt,
	}
}

func isTerminalStatus(status string) bool {
	switch status {
	case model.FileStatusDone, model.FileStatusFailed,
		model.FileStatusDenied, model.FileStatusExpired:
		return true
	}
	return false
}

// validatePath 控制面轻量路径校验：必须绝对路径、不含 NUL / `..` 段、长度受限；
// 规范化交给 path.Clean（完整解析仍在 agent 侧按 file_root 执行）。
func validatePath(raw string) (string, error) {
	if raw == "" || !strings.HasPrefix(raw, "/") {
		return "", apperrors.BadRequest("path must be an absolute path")
	}
	if len(raw) > maxPathBytes {
		return "", apperrors.BadRequest("path is too long")
	}
	if strings.ContainsRune(raw, 0) {
		return "", apperrors.BadRequest("path contains NUL")
	}
	for _, seg := range strings.Split(raw, "/") {
		if seg == ".." {
			return "", apperrors.BadRequest("path must not contain ..")
		}
	}
	return path.Clean(raw), nil
}

// normalizeArgs 按 op 校验并规范化参数，返回落库的 JSON 文本。
func normalizeArgs(op string, raw json.RawMessage) (string, error) {
	trimmed := strings.TrimSpace(string(raw))
	switch op {
	case model.FileOpList:
		var args fileListArgs
		if trimmed != "" && trimmed != "null" {
			if err := json.Unmarshal(raw, &args); err != nil {
				return "", apperrors.BadRequest("invalid list args")
			}
		}
		if args.Limit < 0 {
			return "", apperrors.BadRequest("limit must be positive")
		}
		if args.Limit == 0 || args.Limit > listMaxLimit {
			args.Limit = listMaxLimit
		}
		if len(args.Q) > 256 {
			return "", apperrors.BadRequest("q is too long")
		}
		out, _ := json.Marshal(args)
		return string(out), nil
	case model.FileOpRead:
		var args fileReadArgs
		if trimmed != "" && trimmed != "null" {
			if err := json.Unmarshal(raw, &args); err != nil {
				return "", apperrors.BadRequest("invalid read args")
			}
		}
		if args.Offset < 0 {
			return "", apperrors.BadRequest("offset must be non-negative")
		}
		if args.Limit <= 0 {
			args.Limit = readDefaultBytes
		}
		if args.Limit > readMaxBytes {
			args.Limit = readMaxBytes
		}
		out, _ := json.Marshal(args)
		return string(out), nil
	case model.FileOpStat, model.FileOpDownload:
		return "", nil
	default:
		return "", apperrors.BadRequest("unsupported file op (read-only: list/stat/read/download)")
	}
}

func (s *Service) authorizeProject(ctx context.Context, operator *model.User, projectID uint64) error {
	if projectID == 0 {
		if operator != nil && operator.IsSuperAdmin {
			return nil
		}
		return apperrors.Forbidden("agent is not assigned to a project")
	}
	_, err := s.projects.Get(ctx, operator, projectID)
	return err
}

func (s *Service) checkAgentFileReady(agent *model.Agent) error {
	if agent.Status != model.AgentStatusAllowed {
		return apperrors.Forbidden("agent is blocked; unblock it before browsing files")
	}
	threshold := agentapp.OfflineThreshold()
	if agent.LastSeenAt.IsZero() || s.now().Sub(agent.LastSeenAt) > threshold {
		return apperrors.Conflict("agent is offline; try again after its next heartbeat")
	}
	if !agentSupportsFileManager(agent) {
		return apperrors.BadRequest("agent does not support file manager " +
			"(enable_file_manager is off or agent is too old)")
	}
	return nil
}

// agentSupportsFileManager 节点文件管理能力判定：只认最近一次心跳上报的
// file_manager_enabled=true；未上报（NULL，旧 agent）或 false 一律不支持。
func agentSupportsFileManager(agent *model.Agent) bool {
	return agent.FileManagerEnabled != nil && *agent.FileManagerEnabled
}

func (s *Service) loadRequest(ctx context.Context, id uint64) (*model.FileRequest, error) {
	row, err := s.repo.GetRequest(ctx, id)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, apperrors.NotFound("file request not found")
		}
		return nil, apperrors.Wrap(apperrors.CodeDBError, "load file request failed", err)
	}
	return row, nil
}

func (s *Service) recordAudit(ctx context.Context, operator *model.User, row *model.FileRequest, status int) {
	detail, _ := json.Marshal(map[string]any{
		"human":      fmt.Sprintf("file %s: request=%d agent=%d path=%s", row.Op, row.ID, row.AgentID, row.Path),
		"request_id": row.ID, "agent_id": row.AgentID, "op": row.Op, "path": row.Path,
		"operator_id": row.OperatorID, "result_action": "create",
	})
	s.audit.Record(ctx, auditsvc.Entry{
		UserID: operator.ID, Username: operator.Username,
		Action: model.AuditActionWrite, Method: "POST",
		Path: "/api/v1/files/requests", ModuleID: "file",
		ResourceType: "file_request", ResourceID: fmt.Sprintf("%d", row.ID),
		Status: status, Detail: string(detail),
	})
}

// CreateRequest 创建只读文件请求（鉴权 + 节点门禁 + 并发闸 + 审计）。
func (s *Service) CreateRequest(ctx context.Context, operator *model.User, in CreateInput) (*RequestView, error) {
	if operator == nil {
		return nil, apperrors.Forbidden("login required")
	}
	if in.AgentID == 0 {
		return nil, apperrors.BadRequest("agent_id is required")
	}
	op := strings.TrimSpace(in.Op)
	switch op {
	case model.FileOpList, model.FileOpStat, model.FileOpRead, model.FileOpDownload:
	default:
		return nil, apperrors.BadRequest("unsupported file op (read-only: list/stat/read/download)")
	}
	cleanPath, err := validatePath(in.Path)
	if err != nil {
		return nil, err
	}
	argsJSON, err := normalizeArgs(op, in.Args)
	if err != nil {
		return nil, err
	}
	agent, err := s.agents.GetByID(ctx, in.AgentID)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, apperrors.NotFound("agent not found")
		}
		return nil, apperrors.Wrap(apperrors.CodeDBError, "load agent failed", err)
	}
	if err := s.authorizeProject(ctx, operator, agent.ProjectID); err != nil {
		return nil, err
	}
	if err := s.checkAgentFileReady(agent); err != nil {
		return nil, err
	}
	active, err := s.repo.CountActiveByOperatorAgent(ctx, operator.ID, agent.ID)
	if err != nil {
		return nil, apperrors.Wrap(apperrors.CodeDBError, "count file requests failed", err)
	}
	if active >= maxActivePerOperatorAgent {
		return nil, apperrors.Conflict("too many unfinished file requests on this agent")
	}
	now := s.now()
	name := strings.TrimSpace(operator.DisplayName)
	if name == "" {
		name = operator.Username
	}
	row := &model.FileRequest{
		ProjectID: agent.ProjectID, AgentID: agent.ID,
		OperatorID: operator.ID, OperatorName: name,
		Op: op, Path: cleanPath, ArgsJSON: argsJSON,
		Status: model.FileStatusPending, CreatedAt: now, UpdatedAt: now,
	}
	if err := s.repo.CreateRequest(ctx, row); err != nil {
		return nil, apperrors.Wrap(apperrors.CodeDBError, "create file request failed", err)
	}
	s.recordAudit(ctx, operator, row, 200)
	return toView(row), nil
}

// GetRequest 查询请求状态与结果（按请求所属项目鉴权）。
func (s *Service) GetRequest(ctx context.Context, operator *model.User, requestID uint64) (*RequestResult, error) {
	row, err := s.loadRequest(ctx, requestID)
	if err != nil {
		return nil, err
	}
	if err := s.authorizeProject(ctx, operator, row.ProjectID); err != nil {
		return nil, err
	}
	out := &RequestResult{Request: toView(row)}
	if row.Status == model.FileStatusDone {
		switch row.Op {
		case model.FileOpList, model.FileOpStat, model.FileOpRead:
			if row.ResultJSON != "" {
				out.Result = json.RawMessage(row.ResultJSON)
			}
		case model.FileOpDownload:
			out.Download = &DownloadView{
				ChunkCount: row.ChunkCount, TotalSize: row.TotalSize, SHA256: row.SHA256,
			}
		}
	}
	return out, nil
}

// Content 返回已完成下载请求的元信息与分块（按请求所属项目鉴权）。
func (s *Service) Content(ctx context.Context, operator *model.User, requestID uint64,
) (filename string, chunks []*model.FileChunk, totalSize int64, err error) {
	row, err := s.loadRequest(ctx, requestID)
	if err != nil {
		return "", nil, 0, err
	}
	if err := s.authorizeProject(ctx, operator, row.ProjectID); err != nil {
		return "", nil, 0, err
	}
	if row.Op != model.FileOpDownload {
		return "", nil, 0, apperrors.BadRequest("file request is not a download")
	}
	if row.Status != model.FileStatusDone {
		return "", nil, 0, apperrors.Conflict("file download is not ready")
	}
	chunks, err = s.repo.ListChunks(ctx, row.ID)
	if err != nil {
		return "", nil, 0, apperrors.Wrap(apperrors.CodeDBError, "load file chunks failed", err)
	}
	if row.ChunkCount <= 0 || len(chunks) != row.ChunkCount {
		return "", nil, 0, apperrors.Conflict("file download content is incomplete")
	}
	for i, chunk := range chunks {
		if chunk.Seq != i {
			return "", nil, 0, apperrors.Conflict("file download content is incomplete")
		}
	}
	name := path.Base(row.Path)
	if name == "/" || name == "." || name == "" {
		name = "download"
	}
	return name, chunks, row.TotalSize, nil
}

// ---- agent 面 ----

// AgentWorkItem 下发给 agent 的一条文件请求。
type AgentWorkItem struct {
	ID         uint64          `json:"id"`
	Op         string          `json:"op"`
	Path       string          `json:"path"`
	Args       json.RawMessage `json:"args,omitempty"`
	LeaseUntil time.Time       `json:"lease_until"`
}

// AgentWork agent 单轮拉取结果。
type AgentWork struct {
	Requests []AgentWorkItem `json:"requests"`
}

// AgentWork 领取该节点待处理（或租约已过期）的文件请求。
func (s *Service) AgentWork(ctx context.Context, agentID uint64, limit int) (*AgentWork, error) {
	if limit <= 0 || limit > maxWorkLimit {
		limit = defaultWorkLimit
	}
	rows, err := s.repo.PullPending(ctx, agentID, limit, s.now(), requestLeaseDuration)
	if err != nil {
		return nil, apperrors.Wrap(apperrors.CodeDBError, "pull file requests failed", err)
	}
	out := &AgentWork{Requests: make([]AgentWorkItem, 0, len(rows))}
	for _, row := range rows {
		item := AgentWorkItem{ID: row.ID, Op: row.Op, Path: row.Path}
		if row.ArgsJSON != "" {
			item.Args = json.RawMessage(row.ArgsJSON)
		}
		if row.LeaseUntil != nil {
			item.LeaseUntil = *row.LeaseUntil
		}
		out.Requests = append(out.Requests, item)
	}
	return out, nil
}

// AgentChunk 下载分块回执。
type AgentChunk struct {
	Seq  int    `json:"seq"`
	Data []byte `json:"data"`
	Last bool   `json:"last"`
}

// AgentResult agent 回传的文件结果 / 分块 / 失败原因。
type AgentResult struct {
	RequestID uint64          `json:"request_id"`
	Status    string          `json:"status"` // done | failed | denied
	ErrorCode string          `json:"error_code,omitempty"`
	Error     string          `json:"error,omitempty"`
	Result    json.RawMessage `json:"result,omitempty"`
	Chunk     *AgentChunk     `json:"chunk,omitempty"`
	TotalSize int64           `json:"total_size,omitempty"`
	SHA256    string          `json:"sha256,omitempty"`
}

func truncateString(s string, limit int) string {
	if limit < 0 || len(s) <= limit {
		return s
	}
	cut := limit
	for cut > 0 && !utf8RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

func utf8RuneStart(b byte) bool { return b&0xC0 != 0x80 }

// AgentResult 处理 agent 回执。请求已终态时幂等忽略（重复分块/重复回执不报错）。
func (s *Service) AgentResult(ctx context.Context, agentID uint64, in AgentResult) error {
	if in.RequestID == 0 {
		return apperrors.BadRequest("request_id is required")
	}
	row, err := s.loadRequest(ctx, in.RequestID)
	if err != nil {
		return err
	}
	if row.AgentID != agentID {
		return apperrors.NotFound("file request not found")
	}
	if isTerminalStatus(row.Status) {
		return nil
	}
	now := s.now()
	switch in.Status {
	case "failed", "denied":
		code := truncateString(strings.TrimSpace(in.ErrorCode), 32)
		if code == "" {
			code = "io_error"
		}
		msg := truncateString(strings.TrimSpace(in.Error), 512)
		if err := s.repo.CompleteRequest(ctx, row.ID, in.Status, code, msg, "", now); err != nil {
			return apperrors.Wrap(apperrors.CodeDBError, "complete file request failed", err)
		}
		return nil
	case "done":
	default:
		return apperrors.BadRequest("invalid result status")
	}
	if in.Chunk != nil {
		return s.saveDownloadChunk(ctx, row, in, now)
	}
	if row.Op == model.FileOpDownload {
		return apperrors.BadRequest("download result requires chunk")
	}
	if len(in.Result) == 0 {
		return apperrors.BadRequest("result is required")
	}
	if len(in.Result) > maxResultBytes {
		if err := s.repo.CompleteRequest(ctx, row.ID, model.FileStatusFailed, "too_large",
			"result exceeds size limit", "", now); err != nil {
			return apperrors.Wrap(apperrors.CodeDBError, "complete file request failed", err)
		}
		return nil
	}
	if !json.Valid(in.Result) {
		return apperrors.BadRequest("result must be valid JSON")
	}
	if err := s.repo.CompleteRequest(ctx, row.ID, model.FileStatusDone, "", "", string(in.Result), now); err != nil {
		return apperrors.Wrap(apperrors.CodeDBError, "complete file request failed", err)
	}
	return nil
}

func (s *Service) saveDownloadChunk(ctx context.Context, row *model.FileRequest, in AgentResult, now time.Time) error {
	if row.Op != model.FileOpDownload {
		return apperrors.BadRequest("chunk result is only valid for download requests")
	}
	chunk := in.Chunk
	if chunk.Seq < 0 || chunk.Seq >= maxDownloadChunks {
		return apperrors.BadRequest("chunk seq out of range")
	}
	if len(chunk.Data) > downloadChunkMaxBytes {
		return apperrors.BadRequest("chunk is too large")
	}
	if chunk.Last {
		if in.TotalSize < 0 || in.TotalSize > s.downloadMax {
			// 服务端下载大小闸：与 agent 侧双重校验，超限直接失败。
			if err := s.repo.CompleteRequest(ctx, row.ID, model.FileStatusFailed, "too_large",
				"file exceeds the download size limit", "", now); err != nil {
				return apperrors.Wrap(apperrors.CodeDBError, "complete file request failed", err)
			}
			return nil
		}
		if len(in.SHA256) != 64 {
			return apperrors.BadRequest("sha256 is required on the last chunk")
		}
	}
	if err := s.repo.SaveChunk(ctx, row.ID, chunk.Seq, chunk.Data, chunk.Last,
		in.TotalSize, in.SHA256, now); err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil // 请求已终态/过期：忽略迟到分块
		}
		return apperrors.Wrap(apperrors.CodeDBError, "save file chunk failed", err)
	}
	return nil
}

// Logger 保留期清理循环的最小日志依赖（对齐 terminal.RunRetention 形态）。
type Logger interface {
	Info(msg string, args ...any)
	Warn(msg string, args ...any)
}

// RunRetention 后台清理循环（bootstrap 拉起，随 ctx 退出）：每分钟一轮
// 过期 pending/running → expired，并清理超过保留期的终态请求及其分块。
func (s *Service) RunRetention(ctx context.Context, logger Logger) {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	sweep := func() {
		now := s.now()
		if n, err := s.repo.ExpireStale(ctx, now.Add(-s.pendingTTL), now); err != nil {
			logger.Warn("file request expire failed", "error", err.Error())
		} else if n > 0 {
			logger.Info("file requests expired", "rows", n)
		}
		if n, err := s.repo.PurgeTerminalBefore(ctx, now.Add(-s.resultRetention)); err != nil {
			logger.Warn("file request retention purge failed", "error", err.Error())
		} else if n > 0 {
			logger.Info("file requests purged", "rows", n)
		}
	}
	sweep()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			sweep()
		}
	}
}
