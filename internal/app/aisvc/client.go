// Package aisvc 是 ai-service 的最小 HTTP 客户端（issue #4 AI 收敛）。
//
// manage-service 移除自建 LLM 会话/模型调用主链路后，聊天/会话/模型目录
// 一律转发到 ai-service（POST /api/v2/ai/chat SSE + sessions APIs）。鉴权
// 缺省透传控制台用户 JWT（ai-service 与 manage-service 共用同一 HS256
// 密钥签发/校验）；配置 AI_SERVICE_TOKEN 后改用服务级令牌（内部信任面）。
//
// 响应信封为 ai-service 统一格式 {code, msg/message, data}：本包解包 data，
// 非 2xx 时以 AppError 形式带回上游 msg，便于旧适配层原样透出。
package aisvc

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/oekit/pkg/sse"
	"github.com/oekit/pkg/stringx"
	"github.com/tuxbuddy/manage-service/internal/conf"
	apperrors "github.com/tuxbuddy/manage-service/internal/pkg/errors"
)

// Client ai-service HTTP 客户端（进程内共享，无可变状态）。
type Client struct {
	baseURL    string
	token      string
	httpClient *http.Client
	timeout    time.Duration
}

// Default 返回按 conf.GlobalConfig.AIService 构造的共享客户端。
// 全局配置未装载（部分单测）时返回未配置客户端（Configured()=false）。
func Default() *Client {
	var cfg conf.AIServiceConfig
	if conf.GlobalConfig != nil {
		cfg = conf.GlobalConfig.AIService
	}
	timeout := time.Duration(cfg.TimeoutSec) * time.Second
	if timeout <= 0 {
		timeout = 300 * time.Second // SSE 长流：给足多轮工具编排时间
	}
	return &Client{
		baseURL:    strings.TrimRight(cfg.BaseURL, "/"),
		token:      cfg.Token,
		timeout:    timeout,
		httpClient: &http.Client{},
	}
}

// Configured 是否已配置 ai-service 地址。
func (c *Client) Configured() bool { return c != nil && c.baseURL != "" }

// Model 返回展示用模型名（透传配置，不做上游探测）。
func (c *Client) Model() string {
	if conf.GlobalConfig == nil {
		return ""
	}
	return conf.GlobalConfig.AIService.Model
}

// auth 头：服务级令牌优先，否则透传用户 JWT。
func (c *Client) auth(header http.Header, userJWT string) {
	token := c.token
	if token == "" {
		token = userJWT
	}
	if token != "" {
		header.Set("Authorization", "Bearer "+token)
	}
}

// Get 调用 ai-service GET 端点并解包 data 信封。status 用于区分上游 404
// （旧适配层据此回落本地只读存量）。
func (c *Client) Get(ctx context.Context, userJWT, path string, query url.Values,
) (json.RawMessage, int, error) {
	target := c.baseURL + path
	if len(query) > 0 {
		target += "?" + query.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return nil, 0, apperrors.Wrap(apperrors.CodeInternalError, "create ai-service request failed", err)
	}
	c.auth(req.Header, userJWT)
	return c.do(ctx, req)
}

// Post 调用 ai-service POST 端点并解包 data 信封。
func (c *Client) Post(ctx context.Context, userJWT, path string, body any,
) (json.RawMessage, int, error) {
	raw, err := json.Marshal(body)
	if err != nil {
		return nil, 0, apperrors.Wrap(apperrors.CodeInternalError, "encode ai-service request failed", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+path, bytes.NewReader(raw))
	if err != nil {
		return nil, 0, apperrors.Wrap(apperrors.CodeInternalError, "create ai-service request failed", err)
	}
	req.Header.Set("Content-Type", "application/json")
	c.auth(req.Header, userJWT)
	return c.do(ctx, req)
}

func (c *Client) do(ctx context.Context, req *http.Request) (json.RawMessage, int, error) {
	reqCtx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	resp, err := c.httpClient.Do(req.WithContext(reqCtx))
	if err != nil {
		return nil, 0, apperrors.Wrap(apperrors.CodeServiceUnavailable, "call ai-service failed", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nil, resp.StatusCode, apperrors.Wrap(apperrors.CodeInternalError, "read ai-service response failed", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		msg := upstreamMessage(raw)
		return nil, resp.StatusCode, upstreamHTTPError(resp.StatusCode,
			fmt.Sprintf("ai-service HTTP %d: %s", resp.StatusCode, msg))
	}
	// 信封 {code, msg, data}：code==0 且带 data 时拆包；纯数组/对象原样返回。
	var envelope struct {
		Code    *int            `json:"code"`
		Msg     string          `json:"msg"`
		Message string          `json:"message"`
		Data    json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(raw, &envelope); err != nil {
		return json.RawMessage(raw), resp.StatusCode, nil
	}
	if envelope.Code != nil && *envelope.Code != 0 {
		message := envelope.Msg
		if message == "" {
			message = envelope.Message
		}
		return nil, resp.StatusCode, apperrors.New(apperrors.CodeInternalError,
			fmt.Sprintf("ai-service %s", message))
	}
	if envelope.Data != nil {
		return envelope.Data, resp.StatusCode, nil
	}
	return json.RawMessage(raw), resp.StatusCode, nil
}

// upstreamHTTPError 把 ai-service 非 2xx 状态映射为本服务业务码：
// 保留上游 4xx 的语义（参数错/认证/权限/不存在/冲突/限流），仅 5xx 或
// 非 4xx 异常状态归为 ServiceUnavailable，避免把客户端错误吞成 503。
func upstreamHTTPError(status int, message string) *apperrors.AppError {
	code := apperrors.CodeServiceUnavailable
	switch status {
	case http.StatusBadRequest:
		code = apperrors.CodeBadRequest
	case http.StatusUnauthorized:
		code = apperrors.CodeUnauthorized
	case http.StatusForbidden:
		code = apperrors.CodeForbidden
	case http.StatusNotFound:
		code = apperrors.CodeNotFound
	case http.StatusConflict:
		code = apperrors.CodeConflict
	case http.StatusTooManyRequests:
		code = apperrors.CodeTooManyRequests
	default:
		if status >= 400 && status < 500 {
			code = apperrors.CodeBadRequest
		}
	}
	return apperrors.New(code, message)
}

func upstreamMessage(raw []byte) string {
	var probe struct {
		Msg     string `json:"msg"`
		Message string `json:"message"`
		Detail  string `json:"detail"`
	}
	if err := json.Unmarshal(raw, &probe); err == nil {
		if probe.Msg != "" {
			return probe.Msg
		}
		if probe.Message != "" {
			return probe.Message
		}
		if probe.Detail != "" {
			return probe.Detail
		}
	}
	out, _ := stringx.TruncBytes(string(raw), 200)
	return out
}

// ChatStream 调用 POST /api/v2/ai/chat（SSE），逐事件回调：
//   - event 为 SSE 事件名（data/text/thinking/tool_call/error/done/…）；
//   - data 为该事件的 JSON 载荷。
//
// 返回上游会话 id（首个 data 事件的 session_id）。body 由调用方拼装
// （session_id/messages/stream），本包不解释业务字段。
func (c *Client) ChatStream(ctx context.Context, userJWT string, body map[string]any,
	onEvent func(event string, data []byte) error,
) (string, error) {
	if !c.Configured() {
		return "", apperrors.New(apperrors.CodeServiceUnavailable,
			"ai-service is not configured (set AI_SERVICE_BASE_URL)")
	}
	if _, ok := body["stream"]; !ok {
		body["stream"] = true
	}
	raw, err := json.Marshal(body)
	if err != nil {
		return "", apperrors.Wrap(apperrors.CodeInternalError, "encode chat request failed", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/api/v2/ai/chat",
		bytes.NewReader(raw))
	if err != nil {
		return "", apperrors.Wrap(apperrors.CodeInternalError, "create chat request failed", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream")
	c.auth(req.Header, userJWT)
	reqCtx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	resp, err := c.httpClient.Do(req.WithContext(reqCtx))
	if err != nil {
		return "", apperrors.Wrap(apperrors.CodeServiceUnavailable, "call ai-service chat failed", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		payload, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return "", upstreamHTTPError(resp.StatusCode,
			fmt.Sprintf("ai-service chat HTTP %d: %s", resp.StatusCode, upstreamMessage(payload)))
	}
	sessionID := ""
	frames := sse.NewFrameReader(resp.Body)
	for {
		frame, err := frames.ReadFrame()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return sessionID, apperrors.Wrap(apperrors.CodeInternalError, "read ai-service stream failed", err)
		}
		if !frame.HasData {
			continue // 注释帧 / 无 data 帧不派发事件
		}
		data := strings.TrimSpace(frame.Data)
		if data == "" {
			continue
		}
		if data == "[DONE]" {
			break
		}
		if frame.Type == "data" {
			var prelude struct {
				SessionID string `json:"session_id"`
			}
			if err := json.Unmarshal([]byte(data), &prelude); err == nil && prelude.SessionID != "" {
				sessionID = prelude.SessionID
			}
		}
		if onEvent != nil {
			if err := onEvent(frame.Type, []byte(data)); err != nil {
				return sessionID, err
			}
		}
	}
	return sessionID, nil
}

// ChatCollect 消费整条 SSE 流并聚合 text 增量（仓库分析等非流式消费场景）。
func (c *Client) ChatCollect(ctx context.Context, userJWT string, body map[string]any,
) (sessionID, text string, err error) {
	var builder strings.Builder
	sessionID, err = c.ChatStream(ctx, userJWT, body, func(event string, data []byte) error {
		if event != "text" {
			return nil
		}
		var chunk struct {
			Delta string `json:"delta"`
		}
		if err := json.Unmarshal(data, &chunk); err != nil {
			return nil
		}
		builder.WriteString(chunk.Delta)
		return nil
	})
	return sessionID, builder.String(), err
}
