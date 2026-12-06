// Package ai 实现原生 AI 智能助手：会话、流式对话与仓库分析。
// 上游是任意 OpenAI 兼容的 /v1/chat/completions 服务。
package ai

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"gorm.io/gorm"

	repoapp "github.com/yi-nology/manage-service/internal/app/repository"
	"github.com/yi-nology/manage-service/internal/conf"
	apperrors "github.com/yi-nology/manage-service/internal/pkg/errors"
	"github.com/yi-nology/manage-service/internal/repo/db/dao"
	"github.com/yi-nology/manage-service/internal/repo/db/model"
)

type Service struct {
	repo       *dao.AIRepository
	baseURL    string
	apiKey     string
	model      string
	system     string
	httpClient *http.Client
	timeout    time.Duration
	cancelMu   sync.Mutex
	cancels    map[uint64]context.CancelFunc
}

func NewService() *Service {
	cfg := conf.AIConfig{}
	if conf.GlobalConfig != nil {
		cfg = conf.GlobalConfig.AI
	}
	timeout := time.Duration(cfg.TimeoutSec) * time.Second
	if timeout <= 0 {
		timeout = 120 * time.Second
	}
	return &Service{
		repo: dao.NewAIRepository(), baseURL: strings.TrimRight(cfg.BaseURL, "/"),
		apiKey: cfg.APIKey, model: cfg.Model, system: cfg.SystemPrompt,
		httpClient: &http.Client{}, timeout: timeout, cancels: map[uint64]context.CancelFunc{},
	}
}

func (s *Service) Configured() bool { return s.baseURL != "" }
func (s *Service) Model() string    { return s.model }

type SessionView struct {
	ID        uint64    `json:"id"`
	Title     string    `json:"title"`
	ProjectID uint64    `json:"project_id"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

type MessageView struct {
	ID        uint64    `json:"id"`
	Role      string    `json:"role"`
	Content   string    `json:"content"`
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
	messages := make([]*MessageView, 0, len(rows))
	for _, row := range rows {
		messages = append(messages, &MessageView{ID: row.ID, Role: row.Role, Content: row.Content,
			CreatedAt: row.CreatedAt})
	}
	return toSessionView(session), messages, nil
}

func (s *Service) DeleteSession(ctx context.Context, user *model.User, sessionID uint64) error {
	if _, err := s.loadSession(ctx, user, sessionID); err != nil {
		return err
	}
	if err := s.repo.DeleteSession(ctx, sessionID); err != nil {
		return apperrors.Wrap(apperrors.CodeDBError, "delete session failed", err)
	}
	return nil
}

// StreamChat 把用户消息发给上游并逐块回调；完成后落库助手消息。
func (s *Service) StreamChat(ctx context.Context, user *model.User, sessionID uint64,
	message string, emit func(string) error,
) error {
	if !s.Configured() {
		return apperrors.New(apperrors.CodeServiceUnavailable, "AI is not configured (set AI_BASE_URL)")
	}
	message = strings.TrimSpace(message)
	if message == "" {
		return apperrors.BadRequest("message is required")
	}
	if _, err := s.loadSession(ctx, user, sessionID); err != nil {
		return err
	}
	history, err := s.repo.ListMessages(ctx, sessionID)
	if err != nil {
		return apperrors.Wrap(apperrors.CodeDBError, "load history failed", err)
	}
	userMessage := &model.AIMessage{SessionID: sessionID, Role: "user", Content: message,
		CreatedAt: time.Now().UTC()}
	if err := s.repo.AppendMessage(ctx, userMessage); err != nil {
		return apperrors.Wrap(apperrors.CodeDBError, "save message failed", err)
	}
	payloadMessages := make([]map[string]string, 0, len(history)+2)
	if s.system != "" {
		payloadMessages = append(payloadMessages, map[string]string{"role": "system", "content": s.system})
	}
	for _, item := range history {
		payloadMessages = append(payloadMessages, map[string]string{"role": item.Role, "content": item.Content})
	}
	payloadMessages = append(payloadMessages, map[string]string{"role": "user", "content": message})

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

// AnalyzeRepository 生成仓库诊断分析（非流式）。
func (s *Service) AnalyzeRepository(ctx context.Context, user *model.User, repositoryID uint64) (*SessionView, string, error) {
	if !s.Configured() {
		return nil, "", apperrors.New(apperrors.CodeServiceUnavailable, "AI is not configured (set AI_BASE_URL)")
	}
	repoSvc := repoapp.NewService()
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
	session, err := s.CreateSession(ctx, user, repo.ProjectID, "仓库分析 · "+repo.Name)
	if err != nil {
		return nil, "", err
	}
	_ = s.repo.AppendMessage(ctx, &model.AIMessage{SessionID: session.ID, Role: "user", Content: prompt,
		CreatedAt: time.Now().UTC()})
	answer, err := s.callOnce(ctx, []map[string]string{
		{"role": "system", "content": s.system},
		{"role": "user", "content": prompt},
	})
	if err != nil {
		return session, "", err
	}
	_ = s.repo.AppendMessage(ctx, &model.AIMessage{SessionID: session.ID, Role: "assistant", Content: answer,
		CreatedAt: time.Now().UTC()})
	_ = s.repo.TouchSession(ctx, session.ID)
	return session, answer, nil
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
	resp, err := s.httpClient.Do(req)
	if err != nil {
		cancel()
		return nil, apperrors.Wrap(apperrors.CodeServiceUnavailable, "call AI upstream failed", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		_ = resp.Body.Close()
		cancel()
		return nil, apperrors.New(apperrors.CodeServiceUnavailable,
			fmt.Sprintf("AI upstream HTTP %d: %s", resp.StatusCode, truncate(string(raw), 200)))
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

func truncate(text string, limit int) string {
	if len(text) <= limit {
		return text
	}
	return text[:limit]
}
