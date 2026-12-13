package integration

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/tuxbuddy/manage-service/internal/conf"
)

// startFakeAIService 起一个最小 ai-service 假上游（issue #4 兼容层测试）：
//   - POST /api/v2/ai/chat：v2 SSE 事件序列（data → text → done），
//     捕获最近一次请求体供断言转发内容；
//   - 其余路径：统一成功信封 {"code":0,"data":{}}（会话转发等端点）。
//
// 返回服务器与「最近请求体」指针。
func startFakeAIService(t *testing.T, answer string) (*httptest.Server, *string) {
	t.Helper()
	var lastBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v2/ai/chat" {
			raw, _ := io.ReadAll(r.Body)
			lastBody = string(raw)
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = fmt.Fprintf(w, "event: data\ndata: {\"session_id\": %q}\n\n", fakeAISessionID)
			_, _ = fmt.Fprintf(w, "event: text\ndata: {\"delta\": %q}\n\n", answer)
			_, _ = fmt.Fprintf(w, "event: done\ndata: {\"finish_reason\": \"stop\", \"session_id\": %q}\n\n",
				fakeAISessionID)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"code":0,"msg":"","data":{}}`)
	}))
	t.Cleanup(srv.Close)
	return srv, &lastBody
}

// fakeAISessionID 假上游签发的 ai-service 会话 id（字符串形态）。
const fakeAISessionID = "aisvc-sess-0001"

// useAIService 把 ai-service 地址注入全局配置并在用例结束后还原。
func useAIService(t *testing.T, baseURL string) {
	t.Helper()
	old := conf.GlobalConfig.AIService
	conf.GlobalConfig.AIService = conf.AIServiceConfig{BaseURL: baseURL, TimeoutSec: 10}
	t.Cleanup(func() { conf.GlobalConfig.AIService = old })
}
