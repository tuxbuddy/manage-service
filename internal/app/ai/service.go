// Package ai 是 issue #4（AI 收敛到 ai-service）之后 manage-service 保留的
// AI 边界：
//
//   - 业务工具提供者：仓库 AI 分析的上下文组装与历史/反馈（纯业务数据，
//     LLM 调用转发 ai-service）；业务工具目录见 internal/app/biztools。
//   - 迁移期兼容：/api/v1/ai 旧入口由 parity 层转发 ai-service，本包提供
//     转发方法与本地只读存量（迁移前创建的会话/消息仍可查、可删）；
//   - 会话附件本地兼容存储：存量附件文件不迁移、不删除（读/删/清扫保留），
//     新对话附件走 ai-service /api/v2/ai/attachments。
//
// 自建 LLM 会话/模型调用主链路（stream/once 上游调用、取消注册表、
// 限流、熔断、本地会话写入）已移除；会话 id 由 ai-service 签发（字符串），
// 审计/历史与 ai-service 会话的关联方式见 docs/AI_CONVERGENCE.md。
package ai

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"gorm.io/gorm"

	"github.com/tuxbuddy/manage-service/internal/app/aisvc"
	"github.com/tuxbuddy/manage-service/internal/conf"
	"github.com/tuxbuddy/manage-service/internal/pkg/blob"
	apperrors "github.com/tuxbuddy/manage-service/internal/pkg/errors"
	"github.com/tuxbuddy/manage-service/internal/repo/db/dao"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"

	"github.com/oekit/pkg/stringx"
)

// Service AI 兼容与转发服务（进程级共享实例）。
type Service struct {
	repo     *dao.AIRepository
	analyses *dao.RepositoryAIRepository
	upstream *aisvc.Client

	attachmentDir     string
	space             *blob.Space // 附件存储空间：local 落 attachmentDir，s3 落对象存储（key 前缀 ai-attachments/）
	maxAttachmentSize int64
	maxAttachments    int
	attachmentText    int64
	attachmentTTL     time.Duration
}

// Default 返回进程级共享实例（附件上传/下载在多请求间共享同一配置；
// 构造是纯配置读取，共享单例没有可变状态问题）。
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

// ResetDefaultForTest 重置进程级单例（仅测试：切换 AI_SERVICE_BASE_URL
// 配置后重建实例；与 authsvc.ResetDefaultForTest 同一惯例）。
func ResetDefaultForTest() {
	defaultOnce = sync.Once{}
	defaultService = nil
}

func NewService() *Service {
	cfg := conf.AIConfig{}
	if conf.GlobalConfig != nil {
		cfg = conf.GlobalConfig.AI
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
	return &Service{
		repo:          dao.NewAIRepository(),
		analyses:      dao.NewRepositoryAIRepository(),
		upstream:      aisvc.Default(),
		attachmentDir: attachmentDir, space: blob.NewSpace(attachmentDir, "ai-attachments"),
		maxAttachmentSize: maxAttachmentSize,
		maxAttachments:    maxAttachments, attachmentText: attachmentText,
		attachmentTTL: time.Duration(ttlHours) * time.Hour,
	}
}

// Configured 是否已接入 ai-service（AI_SERVICE_BASE_URL）。
func (s *Service) Configured() bool { return s.upstream.Configured() }

// Model 展示用模型名（透传 AI_SERVICE_MODEL）。
func (s *Service) Model() string { return s.upstream.Model() }

// ---- 视图（兼容旧契约形态）----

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
	ID           uint64 `json:"id"`
	RepositoryID uint64 `json:"repository_id"`
	SessionID    uint64 `json:"session_id"`
	// ExternalSessionID 是 ai-service 侧会话 id（字符串）；迁移前记录为空。
	ExternalSessionID string    `json:"external_session_id,omitempty"`
	Question          string    `json:"question"`
	Answer            string    `json:"answer"`
	Feedback          string    `json:"feedback"`
	Rating            int       `json:"rating"`
	CreatedAt         time.Time `json:"created_at"`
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

// ---- 本地只读存量（迁移前会话；不新增本地会话/消息写入）----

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

// ListSessionsLocal 列出本地只读存量会话（迁移前数据）。
func (s *Service) ListSessionsLocal(ctx context.Context, user *model.User) ([]*SessionView, error) {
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

// SearchSessionsLocal 按标题搜索本地存量会话。
func (s *Service) SearchSessionsLocal(ctx context.Context, user *model.User, keyword string) ([]*SessionView, error) {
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

// GetSessionLocal 取本地存量会话与消息（只读）。
func (s *Service) GetSessionLocal(ctx context.Context, user *model.User, sessionID uint64) (*SessionView, []*MessageView, error) {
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

// DeleteSessionLocal 删除本地存量会话与附件文件（迁移前行为保持：
// 本地会话仍按原语义删除；ai-service 会话由转发路径删除）。
func (s *Service) DeleteSessionLocal(ctx context.Context, user *model.User, sessionID uint64) error {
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
		_ = blob.Delete(ctx, row.StoragePath)
	}
	_ = blob.DeletePrefix(ctx, s.space.Ref(strconv.FormatUint(sessionID, 10)))
	return nil
}

// SummaryLocal 本地存量会话摘要（迁移前行为保持）。
func (s *Service) SummaryLocal(ctx context.Context, user *model.User, sessionID uint64) (map[string]any, error) {
	session, messages, err := s.GetSessionLocal(ctx, user, sessionID)
	if err != nil {
		return nil, err
	}
	last := ""
	if len(messages) > 0 {
		last = messages[len(messages)-1].Content
	}
	return map[string]any{"session": session, "message_count": len(messages), "last_message": last}, nil
}

// ---- ai-service 转发（parity 兼容层调用；信封已由 aisvc 解包）----

func (s *Service) requireUpstream(jwt string) error {
	if !s.upstream.Configured() {
		return apperrors.New(apperrors.CodeServiceUnavailable,
			"ai-service is not configured (set AI_SERVICE_BASE_URL)")
	}
	return nil
}

// ForwardListSessions 转发会话列表（v2 GET /sessions）。
func (s *Service) ForwardListSessions(ctx context.Context, jwt string, limit, offset int,
) (json.RawMessage, error) {
	if err := s.requireUpstream(jwt); err != nil {
		return nil, err
	}
	query := url.Values{}
	query.Set("limit", strconv.Itoa(limit))
	query.Set("offset", strconv.Itoa(offset))
	data, _, err := s.upstream.Get(ctx, jwt, "/api/v2/ai/sessions", query)
	return data, err
}

// ForwardSearchSessions 转发会话搜索（v2 GET /sessions/search）。
func (s *Service) ForwardSearchSessions(ctx context.Context, jwt, keyword string, limit int,
) (json.RawMessage, error) {
	if err := s.requireUpstream(jwt); err != nil {
		return nil, err
	}
	query := url.Values{}
	query.Set("keyword", keyword)
	query.Set("limit", strconv.Itoa(limit))
	data, _, err := s.upstream.Get(ctx, jwt, "/api/v2/ai/sessions/search", query)
	return data, err
}

// ForwardGetSession 转发会话详情（v2 GET /sessions/detail）。
func (s *Service) ForwardGetSession(ctx context.Context, jwt, sessionID string) (json.RawMessage, error) {
	if err := s.requireUpstream(jwt); err != nil {
		return nil, err
	}
	query := url.Values{}
	query.Set("session_id", sessionID)
	data, _, err := s.upstream.Get(ctx, jwt, "/api/v2/ai/sessions/detail", query)
	return data, err
}

// ForwardSessionSummary 转发会话摘要（v2 GET /sessions/summary）。
func (s *Service) ForwardSessionSummary(ctx context.Context, jwt, sessionID string) (json.RawMessage, error) {
	if err := s.requireUpstream(jwt); err != nil {
		return nil, err
	}
	query := url.Values{}
	query.Set("session_id", sessionID)
	data, _, err := s.upstream.Get(ctx, jwt, "/api/v2/ai/sessions/summary", query)
	return data, err
}

// ForwardDeleteSession 转发会话删除（v2 POST /sessions/delete）。
func (s *Service) ForwardDeleteSession(ctx context.Context, jwt, sessionID string) error {
	if err := s.requireUpstream(jwt); err != nil {
		return err
	}
	_, _, err := s.upstream.Post(ctx, jwt, "/api/v2/ai/sessions/delete",
		map[string]string{"session_id": sessionID})
	return err
}

// ForwardCancelChat 转发对话取消（v2 POST /chat/cancel）。
func (s *Service) ForwardCancelChat(ctx context.Context, jwt, sessionID string,
) (json.RawMessage, error) {
	if err := s.requireUpstream(jwt); err != nil {
		return nil, err
	}
	data, _, err := s.upstream.Post(ctx, jwt, "/api/v2/ai/chat/cancel",
		map[string]string{"session_id": sessionID})
	return data, err
}

// ForwardModels 转发模型目录（v2 GET /models）。
func (s *Service) ForwardModels(ctx context.Context, jwt string) (json.RawMessage, error) {
	if err := s.requireUpstream(jwt); err != nil {
		return nil, err
	}
	data, _, err := s.upstream.Get(ctx, jwt, "/api/v2/ai/models", nil)
	return data, err
}

// ForwardSuggestions 转发建议问题（v2 GET /suggested-questions）。
func (s *Service) ForwardSuggestions(ctx context.Context, jwt string) (json.RawMessage, error) {
	if err := s.requireUpstream(jwt); err != nil {
		return nil, err
	}
	data, _, err := s.upstream.Get(ctx, jwt, "/api/v2/ai/suggested-questions", nil)
	return data, err
}

// ChatInput 是旧 /api/v1/ai/chat 的入参（字段与迁移前一致）。
type ChatInput struct {
	SessionID     uint64   `json:"session_id"`
	ProjectID     uint64   `json:"project_id"`
	Title         string   `json:"title"`
	Message       string   `json:"message"`
	AttachmentIDs []uint64 `json:"attachment_ids"`
}

// ProxyChat 旧 chat 入口的转发实现：
//   - 迁移前会话（本地数字 id）：读本地历史与附件文本（只读）拼装上下文，
//     以全新上游会话续聊（无本地写入）；附件随发送标记为已绑定，避免被
//     TTL 清扫误删（用户数据不丢）；
//   - 新会话（session_id=0）：单条用户消息直达 ai-service，会话 id 由
//     上游首个 data 事件返回。
//
// emit 收到的是已翻译为旧契约的 SSE 事件：
//
//	session → {"session_id": "<ai-service 会话 id>"}
//	message（默认事件）→ {"delta": "..."}
//	error   → {"error": "..."}
func (s *Service) ProxyChat(ctx context.Context, jwt string, user *model.User,
	in ChatInput, emit func(event string, payload any) error,
) error {
	if err := s.requireUpstream(jwt); err != nil {
		return err
	}
	message := strings.TrimSpace(in.Message)
	if message == "" {
		return apperrors.BadRequest("message is required")
	}
	messages := make([]map[string]string, 0, 8)
	// 本地历史回放：迁移期旧客户端的多轮上下文不丢（只读）。
	if in.SessionID > 0 {
		if _, history, err := s.GetSessionLocal(ctx, user, in.SessionID); err == nil {
			for _, item := range history {
				messages = append(messages, map[string]string{"role": item.Role, "content": item.Content})
			}
		}
	}
	current, err := s.attachmentsForChat(ctx, in.SessionID, in.AttachmentIDs)
	if err != nil {
		return err
	}
	userContent := message
	for _, row := range current {
		userContent += s.attachmentContext(row)
	}
	messages = append(messages, map[string]string{"role": "user", "content": userContent})

	body := map[string]any{"messages": messages, "stream": true}
	// 事件翻译：v2 SSE → 旧契约（session/message/error）。
	_, err = s.upstream.ChatStream(ctx, jwt, body, func(event string, data []byte) error {
		switch event {
		case "data":
			var prelude struct {
				SessionID string `json:"session_id"`
			}
			if jsonErr := json.Unmarshal(data, &prelude); jsonErr == nil && prelude.SessionID != "" {
				return emit("session", map[string]string{"session_id": prelude.SessionID})
			}
			return nil
		case "text":
			var chunk struct {
				Delta string `json:"delta"`
			}
			if jsonErr := json.Unmarshal(data, &chunk); jsonErr != nil || chunk.Delta == "" {
				return nil
			}
			return emit("", map[string]string{"delta": chunk.Delta})
		case "error":
			var payload struct {
				Message string `json:"message"`
			}
			msg := string(data)
			if jsonErr := json.Unmarshal(data, &payload); jsonErr == nil && payload.Message != "" {
				msg = payload.Message
			}
			return emit("error", map[string]string{"error": msg})
		default:
			return nil // thinking/tool_call/done 等旧契约不感知的事件直接丢弃
		}
	})
	if err != nil {
		return err
	}
	// 已发送附件标记绑定（message_id 用会话 id 哨兵），TTL 清扫不再回收；
	// 本地不再新增消息行，绑定只为保护文件。
	if len(current) > 0 && in.SessionID > 0 {
		ids := make([]uint64, 0, len(current))
		for _, row := range current {
			ids = append(ids, row.ID)
		}
		_, _ = s.repo.BindAttachments(ctx, in.SessionID, in.SessionID, ids)
	}
	return nil
}

func toSessionView(session *model.AISession) *SessionView {
	return &SessionView{ID: session.ID, Title: session.Title, ProjectID: session.ProjectID,
		CreatedAt: session.CreatedAt, UpdatedAt: session.UpdatedAt}
}

// MapRemoteSessions 把 ai-service 会话列表映射为旧契约形态
// （{id, title, project_id, created_at, updated_at}；id 无法数值化时为 0，
// 原始字符串 id 保留在 session_id 字段）。
func MapRemoteSessions(data json.RawMessage) []map[string]any {
	var payload struct {
		Sessions []map[string]any `json:"sessions"`
	}
	_ = json.Unmarshal(data, &payload)
	out := make([]map[string]any, 0, len(payload.Sessions))
	for _, session := range payload.Sessions {
		out = append(out, MapRemoteSession(session))
	}
	return out
}

// MapRemoteSession 单条映射（见 MapRemoteSessions）。
func MapRemoteSession(session map[string]any) map[string]any {
	remoteID, _ := session["session_id"].(string)
	if remoteID == "" {
		remoteID, _ = session["id"].(string)
	}
	id := uint64(0)
	if parsed, err := strconv.ParseUint(remoteID, 10, 64); err == nil {
		id = parsed
	}
	title, _ := session["title"].(string)
	if title == "" {
		title, _ = session["summary"].(string)
	}
	out := map[string]any{
		"id":         id,
		"session_id": remoteID,
		"title":      title,
		"project_id": uint64(0),
	}
	for _, key := range []string{"created_at", "updated_at", "status", "user_id"} {
		if v, ok := session[key]; ok {
			out[key] = v
		}
	}
	return out
}

// truncate 收敛 oekit stringx 单源（字节预算：反馈列宽等）。
func truncate(text string, limit int) string {
	out, _ := stringx.TruncBytes(text, limit)
	return out
}
