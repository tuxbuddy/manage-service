package ai

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/oekit/concurrency/breaker"
	"github.com/oekit/concurrency/ratelimit"
	"github.com/oekit/pkg/stringx"
	"github.com/tuxbuddy/manage-service/internal/conf"
	apperrors "github.com/tuxbuddy/manage-service/internal/pkg/errors"
	"github.com/tuxbuddy/manage-service/internal/pkg/taskcancel"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
	"golang.org/x/time/rate"
	"gorm.io/gorm"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// service.go — AI 会话核心：会话/消息/流式对话与上游调用（附件、仓库分析拆独立文件）。

type Service struct {
	repo       *dao.AIRepository
	analyses   *dao.RepositoryAIRepository
	baseURL    string
	apiKey     string
	model      string
	system     string
	httpClient *http.Client
	timeout    time.Duration
	// cancels 进行中流式回答的取消注册表（进程内单源 internal/pkg/taskcancel）。
	cancels *taskcancel.Registry[uint64]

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
		httpClient: &http.Client{}, timeout: timeout, cancels: taskcancel.New[uint64](),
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
	return s.cancels.Cancel(sessionID)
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
	s.cancels.Register(sessionID, cancel)
	defer func() {
		s.cancels.Unregister(sessionID)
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
