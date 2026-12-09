// Package ai 实现原生 AI 智能助手：会话、流式对话与仓库分析。
// 上游是任意 OpenAI 兼容的 /v1/chat/completions 服务。
package ai

import (
	"archive/zip"
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/time/rate"
	"gorm.io/gorm"

	"github.com/oekit/concurrency/breaker"
	"github.com/oekit/concurrency/ratelimit"
	"github.com/oekit/pkg/stringx"
	repoapp "github.com/tuxbuddy/manage-service/internal/app/repository"

	"github.com/tuxbuddy/manage-service/internal/conf"
	apperrors "github.com/tuxbuddy/manage-service/internal/pkg/errors"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

type Service struct {
	repo       *dao.AIRepository
	analyses   *dao.RepositoryAIRepository
	baseURL    string
	apiKey     string
	model      string
	system     string
	httpClient *http.Client
	timeout    time.Duration
	cancelMu   sync.Mutex
	cancels    map[uint64]context.CancelFunc

	// rate 按用户令牌桶限流（保护上游 LLM 预算）；nil = 不限流。
	rate *ratelimit.KeyedLimiter
	// upstream 熔断上游模型调用：连续失败/错误率超阈值后快速拒绝，
	// 冷却期后半开探测，避免上游故障时每个请求都等满 timeout。
	upstream breaker.Breaker

	attachmentDir     string
	maxAttachmentSize int64
	maxAttachments    int
	attachmentText    int64
	attachmentTTL     time.Duration
}

// Default 返回进程级共享实例。取消注册表（cancels map）只有在同一实例上
// 才能跨请求命中——此前 parity 层每请求 NewService()，取消端点永远找不到
// 流式会话注册的 cancel，被"取消"的流会一直跑到超时。构造是纯配置读取，
// 共享单例没有可变状态问题。
func Default() *Service {
	defaultOnce.Do(func() {
		defaultService = NewService()
	})
	return defaultService
}

var (
	defaultOnce    sync.Once
	defaultService *Service
)

func NewService() *Service {
	cfg := conf.AIConfig{}
	if conf.GlobalConfig != nil {
		cfg = conf.GlobalConfig.AI
	}
	timeout := time.Duration(cfg.TimeoutSec) * time.Second
	if timeout <= 0 {
		timeout = 120 * time.Second
	}
	attachmentDir := cfg.AttachmentDir
	if attachmentDir == "" {
		attachmentDir = "./data/ai-attachments"
	}
	maxAttachmentSize := cfg.MaxAttachmentBytes
	if maxAttachmentSize <= 0 {
		maxAttachmentSize = 20 << 20
	}
	maxAttachments := cfg.MaxAttachmentsPerMessage
	if maxAttachments <= 0 {
		maxAttachments = 5
	}
	attachmentText := cfg.AttachmentTextBytes
	if attachmentText <= 0 {
		attachmentText = 64 << 10
	}
	ttlHours := cfg.AttachmentTTLHours
	if ttlHours <= 0 {
		ttlHours = 24
	}
	// 按用户限流缺省 1 QPS / burst 10；显式配置 0 以下不启用。
	var limiter *ratelimit.KeyedLimiter
	if cfg.RateLimitQPS > 0 {
		burst := cfg.RateLimitBurst
		if burst <= 0 {
			burst = 10
		}
		qps := rate.Limit(cfg.RateLimitQPS)
		limiter = ratelimit.NewKeyedLimiter(func() ratelimit.Limiter {
			return ratelimit.NewTokenBucket(qps, burst)
		}, 30*time.Minute)
	}
	return &Service{
		repo: dao.NewAIRepository(), analyses: dao.NewRepositoryAIRepository(),
		baseURL: strings.TrimRight(cfg.BaseURL, "/"),
		apiKey:  cfg.APIKey, model: cfg.Model, system: cfg.SystemPrompt,
		httpClient: &http.Client{}, timeout: timeout, cancels: map[uint64]context.CancelFunc{},
		rate: limiter,
		// 上游 LLM 是典型长尾依赖：冷却期与探测时限分开配——冷却给上游
		// 恢复留窗口（30s），单次探测上界 15s（略小于缺省请求超时）。
		upstream: breaker.NewBreaker("ai-upstream",
			breaker.WithCooldown(30*time.Second),
			breaker.WithProbeTimeout(15*time.Second)),
		attachmentDir: attachmentDir, maxAttachmentSize: maxAttachmentSize,
		maxAttachments: maxAttachments, attachmentText: attachmentText,
		attachmentTTL: time.Duration(ttlHours) * time.Hour,
	}
}

func (s *Service) Configured() bool { return s.baseURL != "" }
func (s *Service) Model() string    { return s.model }

// allowUser 按用户令牌桶限流（保护上游 LLM 预算）；未启用时恒放行。
func (s *Service) allowUser(user *model.User) error {
	if s.rate == nil || user == nil {
		return nil
	}
	if !s.rate.Allow(strconv.FormatUint(user.ID, 10)) {
		return apperrors.New(apperrors.CodeTooManyRequests,
			"AI requests too frequent; slow down a little")
	}
	return nil
}

type SessionView struct {
	ID        uint64    `json:"id"`
	Title     string    `json:"title"`
	ProjectID uint64    `json:"project_id"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

type MessageView struct {
	ID          uint64            `json:"id"`
	Role        string            `json:"role"`
	Content     string            `json:"content"`
	CreatedAt   time.Time         `json:"created_at"`
	Attachments []*AttachmentView `json:"attachments,omitempty"`
}

// AIAnalysisView 是仓库诊断分析历史视图。
type AIAnalysisView struct {
	ID           uint64    `json:"id"`
	RepositoryID uint64    `json:"repository_id"`
	SessionID    uint64    `json:"session_id"`
	Question     string    `json:"question"`
	Answer       string    `json:"answer"`
	Feedback     string    `json:"feedback"`
	Rating       int       `json:"rating"`
	CreatedAt    time.Time `json:"created_at"`
}

// AttachmentView 是会话附件的对外视图（不含落盘路径）。
type AttachmentView struct {
	ID        uint64    `json:"id"`
	SessionID uint64    `json:"session_id"`
	MessageID uint64    `json:"message_id"`
	Filename  string    `json:"filename"`
	MIME      string    `json:"mime"`
	Size      int64     `json:"size"`
	SHA256    string    `json:"sha256"`
	CreatedAt time.Time `json:"created_at"`
}

func (s *Service) CreateSession(ctx context.Context, user *model.User, projectID uint64, title string) (*SessionView, error) {
	title = strings.TrimSpace(title)
	if title == "" {
		title = "新会话"
	}
	session := &model.AISession{UserID: user.ID, ProjectID: projectID, Title: title,
		CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC()}
	if err := s.repo.CreateSession(ctx, session); err != nil {
		return nil, apperrors.Wrap(apperrors.CodeDBError, "create session failed", err)
	}
	return toSessionView(session), nil
}

// SearchSessions 按标题搜索当前用户会话。
func (s *Service) SearchSessions(ctx context.Context, user *model.User, keyword string) ([]*SessionView, error) {
	rows, err := s.repo.SearchSessions(ctx, user.ID, strings.TrimSpace(keyword))
	if err != nil {
		return nil, apperrors.Wrap(apperrors.CodeDBError, "search sessions failed", err)
	}
	out := make([]*SessionView, 0, len(rows))
	for _, row := range rows {
		out = append(out, toSessionView(row))
	}
	return out, nil
}

// Cancel 取消正在进行的流式回答。
func (s *Service) Cancel(user *model.User, sessionID uint64) bool {
	s.cancelMu.Lock()
	cancel := s.cancels[sessionID]
	s.cancelMu.Unlock()
	if cancel == nil {
		return false
	}
	cancel()
	return true
}

// SessionSummary 返回会话轻量摘要。
func (s *Service) SessionSummary(ctx context.Context, user *model.User, sessionID uint64) (map[string]any, error) {
	if err := s.allowUser(user); err != nil {
		return nil, err
	}
	session, messages, err := s.GetSession(ctx, user, sessionID)
	if err != nil {
		return nil, err
	}
	last := ""
	if len(messages) > 0 {
		last = messages[len(messages)-1].Content
	}
	return map[string]any{"session": session, "message_count": len(messages), "last_message": last}, nil
}

func (s *Service) ListSessions(ctx context.Context, user *model.User) ([]*SessionView, error) {
	rows, err := s.repo.ListSessions(ctx, user.ID)
	if err != nil {
		return nil, apperrors.Wrap(apperrors.CodeDBError, "list sessions failed", err)
	}
	out := make([]*SessionView, 0, len(rows))
	for _, row := range rows {
		out = append(out, toSessionView(row))
	}
	return out, nil
}

func (s *Service) GetSession(ctx context.Context, user *model.User, sessionID uint64) (*SessionView, []*MessageView, error) {
	session, err := s.loadSession(ctx, user, sessionID)
	if err != nil {
		return nil, nil, err
	}
	rows, err := s.repo.ListMessages(ctx, sessionID)
	if err != nil {
		return nil, nil, apperrors.Wrap(apperrors.CodeDBError, "list messages failed", err)
	}
	messageIDs := make([]uint64, 0, len(rows))
	for _, row := range rows {
		messageIDs = append(messageIDs, row.ID)
	}
	attachments, err := s.repo.ListAttachmentsByMessage(ctx, sessionID, messageIDs)
	if err != nil {
		return nil, nil, apperrors.Wrap(apperrors.CodeDBError, "list message attachments failed", err)
	}
	byMessage := make(map[uint64][]*AttachmentView, len(messageIDs))
	for _, row := range attachments {
		byMessage[row.MessageID] = append(byMessage[row.MessageID], toAttachmentView(row))
	}
	messages := make([]*MessageView, 0, len(rows))
	for _, row := range rows {
		messages = append(messages, &MessageView{ID: row.ID, Role: row.Role, Content: row.Content,
			CreatedAt: row.CreatedAt, Attachments: byMessage[row.ID]})
	}
	return toSessionView(session), messages, nil
}

func (s *Service) DeleteSession(ctx context.Context, user *model.User, sessionID uint64) error {
	if _, err := s.loadSession(ctx, user, sessionID); err != nil {
		return err
	}
	attachments, err := s.repo.ListSessionAttachments(ctx, sessionID)
	if err != nil {
		return apperrors.Wrap(apperrors.CodeDBError, "list session attachments failed", err)
	}
	if err := s.repo.DeleteSession(ctx, sessionID); err != nil {
		return apperrors.Wrap(apperrors.CodeDBError, "delete session failed", err)
	}
	for _, row := range attachments {
		_ = os.Remove(row.StoragePath)
	}
	_ = os.Remove(filepath.Join(s.attachmentDir, fmt.Sprintf("%d", sessionID)))
	return nil
}

// ListAttachments 列出会话已上传的附件（含尚未发送的）。
func (s *Service) ListAttachments(ctx context.Context, user *model.User,
	sessionID uint64,
) ([]*AttachmentView, error) {
	if _, err := s.loadSession(ctx, user, sessionID); err != nil {
		return nil, err
	}
	rows, err := s.repo.ListSessionAttachments(ctx, sessionID)
	if err != nil {
		return nil, apperrors.Wrap(apperrors.CodeDBError, "list attachments failed", err)
	}
	out := make([]*AttachmentView, 0, len(rows))
	for _, row := range rows {
		out = append(out, toAttachmentView(row))
	}
	return out, nil
}

// UploadAttachment 接收会话附件：限制大小、计算 SHA256、落盘并写元数据。
func (s *Service) UploadAttachment(ctx context.Context, user *model.User, sessionID uint64,
	filename, mimeType string, size int64, reader io.Reader,
) (*AttachmentView, error) {
	if _, err := s.loadSession(ctx, user, sessionID); err != nil {
		return nil, err
	}
	filename = sanitizeAttachmentName(filename)
	if filename == "" {
		return nil, apperrors.BadRequest("filename is required")
	}
	if size > s.maxAttachmentSize {
		return nil, apperrors.BadRequest(fmt.Sprintf("attachment exceeds %d bytes", s.maxAttachmentSize))
	}
	dir := filepath.Join(s.attachmentDir, fmt.Sprintf("%d", sessionID))
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return nil, apperrors.Wrap(apperrors.CodeInternalError, "create attachment dir failed", err)
	}
	tmp, err := os.CreateTemp(dir, ".upload-*")
	if err != nil {
		return nil, apperrors.Wrap(apperrors.CodeInternalError, "create attachment file failed", err)
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)

	hasher := sha256.New()
	written, err := io.Copy(io.MultiWriter(tmp, hasher), io.LimitReader(reader, s.maxAttachmentSize+1))
	closeErr := tmp.Close()
	if err != nil {
		return nil, apperrors.Wrap(apperrors.CodeInternalError, "write attachment failed", err)
	}
	if closeErr != nil {
		return nil, apperrors.Wrap(apperrors.CodeInternalError, "close attachment failed", closeErr)
	}
	if written > s.maxAttachmentSize {
		return nil, apperrors.BadRequest(fmt.Sprintf("attachment exceeds %d bytes", s.maxAttachmentSize))
	}
	token, err := randomHex(8)
	if err != nil {
		return nil, apperrors.Wrap(apperrors.CodeInternalError, "generate attachment id failed", err)
	}
	finalPath := filepath.Join(dir, token+"-"+filename)
	if err := os.Rename(tmpPath, finalPath); err != nil {
		return nil, apperrors.Wrap(apperrors.CodeInternalError, "store attachment failed", err)
	}
	if strings.TrimSpace(mimeType) == "" || mimeType == "application/octet-stream" {
		if detected := detectAttachmentMIME(finalPath, filename); detected != "" {
			mimeType = detected
		}
	}
	row := &model.AIAttachment{
		SessionID: sessionID, UserID: user.ID, Filename: filename, MIME: mimeType,
		Size: written, SHA256: hex.EncodeToString(hasher.Sum(nil)), StoragePath: finalPath,
		CreatedAt: time.Now().UTC(),
	}
	if err := s.repo.CreateAttachment(ctx, row); err != nil {
		_ = os.Remove(finalPath)
		return nil, apperrors.Wrap(apperrors.CodeDBError, "save attachment failed", err)
	}
	// 兜底清理由 bootstrap 的 RunAttachmentSweeper 每小时执行；
	// 此前每次上传再起一个 goroutine 扫库，纯属重复开销。
	return toAttachmentView(row), nil
}

// SweepExpiredAttachments 清理超过 TTL 仍未发送的附件；返回清理数量。
func (s *Service) SweepExpiredAttachments(ctx context.Context) (int, error) {
	cutoff := time.Now().UTC().Add(-s.attachmentTTL)
	rows, err := s.repo.ListExpiredUnbound(ctx, cutoff)
	if err != nil {
		return 0, apperrors.Wrap(apperrors.CodeDBError, "list expired attachments failed", err)
	}
	removed := 0
	for _, row := range rows {
		if _, err := s.repo.DeleteAttachment(ctx, row.ID); err != nil {
			continue
		}
		_ = os.Remove(row.StoragePath)
		removed++
	}
	return removed, nil
}

func (s *Service) sweepExpiredAttachments(ctx context.Context) {
	_, _ = s.SweepExpiredAttachments(ctx)
}

// RunAttachmentSweeper 周期性清理未发送附件；由 bootstrap 在后台启动。
func (s *Service) RunAttachmentSweeper(ctx context.Context) {
	ticker := time.NewTicker(time.Hour)
	defer ticker.Stop()
	s.sweepExpiredAttachments(ctx)
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.sweepExpiredAttachments(ctx)
		}
	}
}

// GetAttachment 返回附件元数据并校验会话归属，供下载使用。
func (s *Service) GetAttachment(ctx context.Context, user *model.User,
	attachmentID uint64,
) (*model.AIAttachment, error) {
	row, err := s.repo.GetAttachment(ctx, attachmentID)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, apperrors.NotFound("attachment not found")
		}
		return nil, apperrors.Wrap(apperrors.CodeDBError, "load attachment failed", err)
	}
	if _, err := s.loadSession(ctx, user, row.SessionID); err != nil {
		return nil, err
	}
	return row, nil
}

// DeleteAttachment 删除附件元数据与磁盘文件。
func (s *Service) DeleteAttachment(ctx context.Context, user *model.User, attachmentID uint64) error {
	row, err := s.GetAttachment(ctx, user, attachmentID)
	if err != nil {
		return err
	}
	if _, err := s.repo.DeleteAttachment(ctx, attachmentID); err != nil {
		return apperrors.Wrap(apperrors.CodeDBError, "delete attachment failed", err)
	}
	_ = os.Remove(row.StoragePath)
	return nil
}

func (s *Service) attachmentsForChat(ctx context.Context, sessionID uint64,
	attachmentIDs []uint64,
) ([]*model.AIAttachment, error) {
	if len(attachmentIDs) == 0 {
		return nil, nil
	}
	if len(attachmentIDs) > s.maxAttachments {
		return nil, apperrors.BadRequest(fmt.Sprintf("at most %d attachments per message", s.maxAttachments))
	}
	seen := make(map[uint64]bool, len(attachmentIDs))
	out := make([]*model.AIAttachment, 0, len(attachmentIDs))
	for _, id := range attachmentIDs {
		if seen[id] {
			continue
		}
		seen[id] = true
		row, err := s.repo.GetAttachment(ctx, id)
		if err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return nil, apperrors.BadRequest(fmt.Sprintf("attachment %d not found", id))
			}
			return nil, apperrors.Wrap(apperrors.CodeDBError, "load attachment failed", err)
		}
		if row.SessionID != sessionID {
			return nil, apperrors.BadRequest(fmt.Sprintf("attachment %d does not belong to this session", id))
		}
		if row.MessageID != 0 {
			return nil, apperrors.BadRequest(fmt.Sprintf("attachment %d was already sent", id))
		}
		out = append(out, row)
	}
	return out, nil
}

// StreamChat 把用户消息发给上游并逐块回调；完成后落库助手消息。
// attachmentIDs 是本次消息携带的会话附件，内容会以文本块注入模型上下文。
func (s *Service) StreamChat(ctx context.Context, user *model.User, sessionID uint64,
	message string, attachmentIDs []uint64, emit func(string) error,
) error {
	if !s.Configured() {
		return apperrors.New(apperrors.CodeServiceUnavailable, "AI is not configured (set AI_BASE_URL)")
	}
	if err := s.allowUser(user); err != nil {
		return err
	}
	message = strings.TrimSpace(message)
	if message == "" {
		return apperrors.BadRequest("message is required")
	}
	if _, err := s.loadSession(ctx, user, sessionID); err != nil {
		return err
	}
	current, err := s.attachmentsForChat(ctx, sessionID, attachmentIDs)
	if err != nil {
		return err
	}
	history, err := s.repo.ListMessages(ctx, sessionID)
	if err != nil {
		return apperrors.Wrap(apperrors.CodeDBError, "load history failed", err)
	}
	historyIDs := make([]uint64, 0, len(history))
	for _, item := range history {
		historyIDs = append(historyIDs, item.ID)
	}
	historyAttachments, err := s.repo.ListAttachmentsByMessage(ctx, sessionID, historyIDs)
	if err != nil {
		return apperrors.Wrap(apperrors.CodeDBError, "load history attachments failed", err)
	}
	attachmentsByMessage := make(map[uint64][]*model.AIAttachment)
	for _, row := range historyAttachments {
		attachmentsByMessage[row.MessageID] = append(attachmentsByMessage[row.MessageID], row)
	}
	userMessage := &model.AIMessage{SessionID: sessionID, Role: "user", Content: message,
		CreatedAt: time.Now().UTC()}
	if err := s.repo.AppendMessage(ctx, userMessage); err != nil {
		return apperrors.Wrap(apperrors.CodeDBError, "save message failed", err)
	}
	if len(current) > 0 {
		ids := make([]uint64, 0, len(current))
		for _, row := range current {
			ids = append(ids, row.ID)
		}
		if _, err := s.repo.BindAttachments(ctx, sessionID, userMessage.ID, ids); err != nil {
			return apperrors.Wrap(apperrors.CodeDBError, "bind attachments failed", err)
		}
	}
	payloadMessages := make([]map[string]string, 0, len(history)+2)
	if s.system != "" {
		payloadMessages = append(payloadMessages, map[string]string{"role": "system", "content": s.system})
	}
	for _, item := range history {
		content := item.Content
		for _, row := range attachmentsByMessage[item.ID] {
			content += s.attachmentContext(row)
		}
		payloadMessages = append(payloadMessages, map[string]string{"role": item.Role, "content": content})
	}
	userContent := message
	for _, row := range current {
		userContent += s.attachmentContext(row)
	}
	payloadMessages = append(payloadMessages, map[string]string{"role": "user", "content": userContent})

	runCtx, cancel := context.WithCancel(ctx)
	s.cancelMu.Lock()
	s.cancels[sessionID] = cancel
	s.cancelMu.Unlock()
	defer func() {
		s.cancelMu.Lock()
		delete(s.cancels, sessionID)
		s.cancelMu.Unlock()
		cancel()
	}()
	assistant, err := s.callStream(runCtx, payloadMessages, emit)
	if err != nil {
		return err
	}
	if strings.TrimSpace(assistant) == "" {
		assistant = "（模型未返回内容）"
	}
	_ = s.repo.AppendMessage(ctx, &model.AIMessage{SessionID: sessionID, Role: "assistant",
		Content: assistant, CreatedAt: time.Now().UTC()})
	_ = s.repo.TouchSession(ctx, sessionID)
	return nil
}

// RepositoryContext 返回仓库诊断上下文（旧 BuildRepositoryAIContext 的等价能力）。
func (s *Service) RepositoryContext(ctx context.Context, user *model.User,
	repositoryID uint64,
) (string, error) {
	_, prompt, err := s.buildRepositoryPrompt(ctx, user, repositoryID)
	return prompt, err
}

func (s *Service) buildRepositoryPrompt(ctx context.Context, user *model.User,
	repositoryID uint64,
) (*repoapp.View, string, error) {
	repoSvc := repoapp.Default()
	repo, err := repoSvc.Get(ctx, user, repositoryID)
	if err != nil {
		return nil, "", err
	}
	pkgs, total, _, _, err := repoSvc.ListPackages(ctx, user, repositoryID, 1, 5, "")
	if err != nil {
		return nil, "", err
	}
	tasks, _, _, _, err := repoSvc.ListTasks(ctx, user, repositoryID, 1, 5)
	if err != nil {
		return nil, "", err
	}
	var b strings.Builder
	fmt.Fprintf(&b, "仓库：%s（%s/%s，镜像路径 %s，状态 %s）\n", repo.Name, repo.PackageFormat, repo.Arch, repo.MirrorPath, repo.Status)
	fmt.Fprintf(&b, "包总数：%d；样例：\n", total)
	for _, pkg := range pkgs {
		fmt.Fprintf(&b, "- %s %s-%s %s\n", pkg.Name, pkg.Version, pkg.Release, pkg.Arch)
	}
	b.WriteString("最近任务：\n")
	for _, task := range tasks {
		fmt.Fprintf(&b, "- %s %s：%s\n", task.Type, task.Status, task.Summary)
	}
	prompt := "请分析这个私有软件仓库的健康状况，指出同步/发布/签名/包完整性风险，并给出下一步排查命令。\n\n" + b.String()
	return repo, prompt, nil
}

// AnalyzeRepository 生成仓库诊断分析（非流式），并持久化分析历史。
func (s *Service) AnalyzeRepository(ctx context.Context, user *model.User,
	repositoryID uint64,
) (*SessionView, string, *AIAnalysisView, error) {
	if !s.Configured() {
		return nil, "", nil, apperrors.New(apperrors.CodeServiceUnavailable, "AI is not configured (set AI_BASE_URL)")
	}
	if err := s.allowUser(user); err != nil {
		return nil, "", nil, err
	}
	repo, prompt, err := s.buildRepositoryPrompt(ctx, user, repositoryID)
	if err != nil {
		return nil, "", nil, err
	}
	session, err := s.CreateSession(ctx, user, repo.ProjectID, "仓库分析 · "+repo.Name)
	if err != nil {
		return nil, "", nil, err
	}
	_ = s.repo.AppendMessage(ctx, &model.AIMessage{SessionID: session.ID, Role: "user", Content: prompt,
		CreatedAt: time.Now().UTC()})
	answer, err := s.callOnce(ctx, []map[string]string{
		{"role": "system", "content": s.system},
		{"role": "user", "content": prompt},
	})
	if err != nil {
		return session, "", nil, err
	}
	_ = s.repo.AppendMessage(ctx, &model.AIMessage{SessionID: session.ID, Role: "assistant", Content: answer,
		CreatedAt: time.Now().UTC()})
	_ = s.repo.TouchSession(ctx, session.ID)
	record := &model.RepositoryAIAnalysis{
		RepositoryID: repositoryID, ProjectID: repo.ProjectID, UserID: user.ID,
		SessionID: session.ID, Question: prompt, Answer: answer, CreatedAt: time.Now().UTC(),
	}
	if err := s.analyses.Create(ctx, record); err != nil {
		return session, answer, nil, nil
	}
	return session, answer, toAIAnalysisView(record), nil
}

func (s *Service) ListRepositoryAnalyses(ctx context.Context, user *model.User,
	repositoryID uint64,
) ([]*AIAnalysisView, error) {
	if _, err := repoapp.Default().Get(ctx, user, repositoryID); err != nil {
		return nil, err
	}
	rows, err := s.analyses.List(ctx, repositoryID)
	if err != nil {
		return nil, apperrors.Wrap(apperrors.CodeDBError, "list repository analyses failed", err)
	}
	out := make([]*AIAnalysisView, 0, len(rows))
	for _, row := range rows {
		out = append(out, toAIAnalysisView(row))
	}
	return out, nil
}

// FeedbackRepositoryAnalysis 记录用户对某次仓库分析的反馈。
func (s *Service) FeedbackRepositoryAnalysis(ctx context.Context, user *model.User,
	analysisID uint64, feedback string, rating int,
) (*AIAnalysisView, error) {
	row, err := s.analyses.Get(ctx, analysisID)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, apperrors.NotFound("analysis not found")
		}
		return nil, apperrors.Wrap(apperrors.CodeDBError, "load analysis failed", err)
	}
	if _, err := repoapp.Default().Get(ctx, user, row.RepositoryID); err != nil {
		return nil, err
	}
	if rating < 0 || rating > 5 {
		return nil, apperrors.BadRequest("rating must be between 0 and 5")
	}
	if err := s.analyses.Feedback(ctx, analysisID, truncate(feedback, 1024), rating); err != nil {
		return nil, apperrors.Wrap(apperrors.CodeDBError, "save feedback failed", err)
	}
	row.Feedback = truncate(feedback, 1024)
	row.Rating = rating
	return toAIAnalysisView(row), nil
}

func toAIAnalysisView(row *model.RepositoryAIAnalysis) *AIAnalysisView {
	return &AIAnalysisView{
		ID: row.ID, RepositoryID: row.RepositoryID, SessionID: row.SessionID,
		Question: row.Question, Answer: row.Answer, Feedback: row.Feedback,
		Rating: row.Rating, CreatedAt: row.CreatedAt,
	}
}

func (s *Service) loadSession(ctx context.Context, user *model.User, sessionID uint64) (*model.AISession, error) {
	if user == nil {
		return nil, apperrors.Unauthorized("login required")
	}
	session, err := s.repo.GetSession(ctx, sessionID)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, apperrors.NotFound("session not found")
		}
		return nil, apperrors.Wrap(apperrors.CodeDBError, "database error", err)
	}
	if session.UserID != user.ID && !user.IsSuperAdmin {
		return nil, apperrors.Forbidden("no permission for this session")
	}
	return session, nil
}

func (s *Service) callStream(ctx context.Context, messages []map[string]string,
	emit func(string) error,
) (string, error) {
	body, err := s.request(ctx, messages, true)
	if err != nil {
		return "", err
	}
	defer body.Close()
	scanner := bufio.NewScanner(body)
	scanner.Buffer(make([]byte, 64<<10), 1<<20)
	var builder strings.Builder
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if data == "" {
			continue
		}
		if data == "[DONE]" {
			break
		}
		chunk, err := parseChunk([]byte(data))
		if err != nil {
			continue
		}
		if chunk != "" {
			builder.WriteString(chunk)
			if emit != nil {
				if err := emit(chunk); err != nil {
					return builder.String(), err
				}
			}
		}
	}
	if err := scanner.Err(); err != nil {
		return builder.String(), apperrors.Wrap(apperrors.CodeInternalError, "read upstream stream failed", err)
	}
	return builder.String(), nil
}

func (s *Service) callOnce(ctx context.Context, messages []map[string]string) (string, error) {
	body, err := s.request(ctx, messages, false)
	if err != nil {
		return "", err
	}
	defer body.Close()
	raw, err := io.ReadAll(io.LimitReader(body, 4<<20))
	if err != nil {
		return "", apperrors.Wrap(apperrors.CodeInternalError, "read upstream response failed", err)
	}
	var payload struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
			Text string `json:"text"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil || len(payload.Choices) == 0 {
		return "", apperrors.New(apperrors.CodeInternalError, "unexpected upstream response")
	}
	if payload.Choices[0].Message.Content != "" {
		return payload.Choices[0].Message.Content, nil
	}
	return payload.Choices[0].Text, nil
}

// request 是 AI 上游调用的唯一入口，包一层熔断：连接失败/5xx 记入熔断窗口，
// 上游故障时快速拒绝（ErrCircuitOpen）而不是每个请求都等满超时；
// 4xx（密钥/模型配置错误）不算上游可用性失败，不推进熔断。
func (s *Service) request(ctx context.Context, messages []map[string]string, stream bool) (io.ReadCloser, error) {
	payload, _ := json.Marshal(map[string]any{
		"model": s.model, "messages": messages, "stream": stream,
	})
	reqCtx, cancel := context.WithTimeout(ctx, s.timeout)
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, s.baseURL+"/v1/chat/completions",
		bytes.NewReader(payload))
	if err != nil {
		cancel()
		return nil, apperrors.Wrap(apperrors.CodeInternalError, "create upstream request failed", err)
	}
	req.Header.Set("Content-Type", "application/json")
	if s.apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+s.apiKey)
	}
	var resp *http.Response
	callErr := s.upstream.DoWithAcceptable(reqCtx, func() error {
		var doErr error
		resp, doErr = s.httpClient.Do(req)
		if doErr != nil {
			return apperrors.Wrap(apperrors.CodeServiceUnavailable, "call AI upstream failed", doErr)
		}
		if resp.StatusCode >= 500 {
			statusCode := resp.StatusCode
			raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
			_ = resp.Body.Close()
			resp = nil
			return apperrors.New(apperrors.CodeServiceUnavailable,
				fmt.Sprintf("AI upstream HTTP %d: %s", statusCode, truncate(string(raw), 200)))
		}
		return nil
	}, func(err error) bool {
		var biz *apperrors.AppError
		if errors.As(err, &biz) {
			return biz.BizCode != apperrors.CodeServiceUnavailable
		}
		return false
	})
	if callErr != nil {
		cancel()
		if errors.Is(callErr, breaker.ErrCircuitOpen) {
			return nil, apperrors.New(apperrors.CodeServiceUnavailable,
				"AI upstream is temporarily unavailable (circuit open); retry shortly")
		}
		return nil, callErr
	}
	if resp == nil || resp.StatusCode < 200 || resp.StatusCode >= 300 {
		status := "unknown"
		if resp != nil {
			raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
			_ = resp.Body.Close()
			status = fmt.Sprintf("HTTP %d: %s", resp.StatusCode, truncate(string(raw), 200))
		}
		cancel()
		return nil, apperrors.New(apperrors.CodeServiceUnavailable, "AI upstream "+status)
	}
	return &cancelReader{ReadCloser: resp.Body, cancel: cancel}, nil
}

type cancelReader struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (r *cancelReader) Close() error {
	err := r.ReadCloser.Close()
	r.cancel()
	return err
}

func parseChunk(raw []byte) (string, error) {
	var payload struct {
		Choices []struct {
			Delta struct {
				Content string `json:"content"`
			} `json:"delta"`
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
			Text string `json:"text"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return "", err
	}
	if len(payload.Choices) == 0 {
		return "", nil
	}
	if payload.Choices[0].Delta.Content != "" {
		return payload.Choices[0].Delta.Content, nil
	}
	if payload.Choices[0].Message.Content != "" {
		return payload.Choices[0].Message.Content, nil
	}
	return payload.Choices[0].Text, nil
}

func toSessionView(session *model.AISession) *SessionView {
	return &SessionView{ID: session.ID, Title: session.Title, ProjectID: session.ProjectID,
		CreatedAt: session.CreatedAt, UpdatedAt: session.UpdatedAt}
}

// truncate 收敛 oekit stringx 单源（字节预算：反馈列宽 / 错误体留痕）。
func truncate(text string, limit int) string {
	out, _ := stringx.TruncBytes(text, limit)
	return out
}

func toAttachmentView(row *model.AIAttachment) *AttachmentView {
	return &AttachmentView{ID: row.ID, SessionID: row.SessionID, MessageID: row.MessageID,
		Filename: row.Filename, MIME: row.MIME, Size: row.Size, SHA256: row.SHA256,
		CreatedAt: row.CreatedAt}
}

func randomHex(bytesCount int) (string, error) {
	buf := make([]byte, bytesCount)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}

// sanitizeAttachmentName 只保留文件名本体，去掉目录与控制字符，并限制长度。
func sanitizeAttachmentName(raw string) string {
	name := filepath.Base(strings.TrimSpace(raw))
	name = strings.Map(func(r rune) rune {
		if r < 32 || r == 127 {
			return -1
		}
		return r
	}, name)
	name = strings.TrimSpace(name)
	if name == "" || name == "." || name == ".." {
		return ""
	}
	runes := []rune(name)
	if len(runes) > 160 {
		name = string(runes[len(runes)-160:])
	}
	return name
}

func detectAttachmentMIME(path, filename string) string {
	if byExt := mime.TypeByExtension(strings.ToLower(filepath.Ext(filename))); byExt != "" {
		return byExt
	}
	file, err := os.Open(path)
	if err != nil {
		return "application/octet-stream"
	}
	defer file.Close()
	head := make([]byte, 512)
	n, _ := io.ReadFull(file, head)
	if n == 0 {
		return "application/octet-stream"
	}
	return http.DetectContentType(head[:n])
}

var textAttachmentExtensions = map[string]bool{
	".txt": true, ".log": true, ".md": true, ".json": true, ".yaml": true, ".yml": true,
	".csv": true, ".tsv": true, ".conf": true, ".cfg": true, ".ini": true, ".sh": true,
	".bash": true, ".zsh": true, ".py": true, ".go": true, ".js": true, ".ts": true,
	".service": true, ".xml": true, ".html": true, ".htm": true, ".sql": true, ".diff": true,
	".patch": true, ".toml": true, ".env": true, ".properties": true,
}

func isTextAttachment(row *model.AIAttachment) bool {
	mimeType := strings.ToLower(row.MIME)
	if strings.HasPrefix(mimeType, "text/") {
		return true
	}
	switch mimeType {
	case "application/json", "application/xml", "application/yaml", "application/x-yaml",
		"application/x-sh", "application/toml":
		return true
	}
	return textAttachmentExtensions[strings.ToLower(filepath.Ext(row.Filename))]
}

// attachmentContext 把附件内容转成注入模型的文本块；二进制或超限时给出说明。
func (s *Service) attachmentContext(row *model.AIAttachment) string {
	header := fmt.Sprintf("\n\n[附件：%s（%s，%d 字节，sha256=%s）]",
		row.Filename, row.MIME, row.Size, truncate(row.SHA256, 16))
	data, note := s.attachmentBytes(row)
	if note != "" {
		return header + "\n" + note
	}
	truncated := int64(len(data)) > s.attachmentText
	if truncated {
		data = data[:s.attachmentText]
	}
	lang := strings.TrimPrefix(strings.ToLower(filepath.Ext(row.Filename)), ".")
	out := header + "\n```" + lang + "\n" + string(data) + "\n```"
	if truncated {
		out += fmt.Sprintf("\n（内容超过 %d 字节，已截断）", s.attachmentText)
	}
	return out
}

// attachmentBytes 读取可注入的文本；docx/pdf 做有限解析，其他二进制返回说明。
func (s *Service) attachmentBytes(row *model.AIAttachment) ([]byte, string) {
	switch strings.ToLower(filepath.Ext(row.Filename)) {
	case ".docx":
		text, err := extractDocxText(row.StoragePath, s.attachmentText)
		if err != nil {
			return nil, "（docx 解析失败： " + err.Error() + "）"
		}
		return text, ""
	case ".pdf":
		text, err := extractPDFText(row.StoragePath, s.attachmentText)
		if err != nil {
			return nil, "（PDF 解析失败： " + err.Error() + "）"
		}
		return text, ""
	}
	if !isTextAttachment(row) {
		if strings.HasPrefix(strings.ToLower(row.MIME), "image/") {
			return nil, "（图像附件未解析；请用文字描述图像内容）"
		}
		return nil, "（非文本附件，未解析内容）"
	}
	file, err := os.Open(row.StoragePath)
	if err != nil {
		return nil, "（附件读取失败）"
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, s.attachmentText+1))
	if err != nil {
		return nil, "（附件读取失败）"
	}
	if bytes.IndexByte(data, 0) >= 0 {
		return nil, "（二进制内容，未解析）"
	}
	return data, ""
}

// extractDocxText 读取 docx 的 word/document.xml，提取纯文本。
func extractDocxText(path string, limit int64) ([]byte, error) {
	archive, err := zip.OpenReader(path)
	if err != nil {
		return nil, err
	}
	defer archive.Close()
	for _, file := range archive.File {
		if file.Name != "word/document.xml" {
			continue
		}
		reader, err := file.Open()
		if err != nil {
			return nil, err
		}
		defer reader.Close()
		decoder := xml.NewDecoder(io.LimitReader(reader, limit*8))
		var builder strings.Builder
		for {
			token, err := decoder.Token()
			if err != nil {
				if errors.Is(err, io.EOF) {
					break
				}
				return nil, err
			}
			switch value := token.(type) {
			case xml.CharData:
				builder.Write(value)
			case xml.EndElement:
				if value.Name.Local == "p" {
					builder.WriteString("\n")
				}
				if int64(builder.Len()) >= limit*8 {
					return []byte(builder.String()), nil
				}
			}
		}
		return []byte(builder.String()), nil
	}
	return nil, errors.New("word/document.xml not found")
}

// extractPDFText 优先调用系统 pdftotext；没有该工具时返回明确说明。
func extractPDFText(path string, limit int64) ([]byte, error) {
	binary, err := exec.LookPath("pdftotext")
	if err != nil {
		return nil, errors.New("pdftotext is not installed")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	command := exec.CommandContext(ctx, binary, "-layout", path, "-")
	stdout, err := command.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := command.Start(); err != nil {
		return nil, err
	}
	data, readErr := io.ReadAll(io.LimitReader(stdout, limit+1))
	_ = command.Wait()
	if readErr != nil {
		return nil, readErr
	}
	return data, nil
}
