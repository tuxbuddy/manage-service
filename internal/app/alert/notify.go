// notify.go 告警通知通道（issue #10）：控制台事件即告警实例本身
// （列表 / 详情 API 始终可见），Webhook 是可配置的补充通道——URL 未配置时
// 仅控制台。通知失败不吞告警：错误写回 NotifyError 供排查，不重试
// （下一轮评估的去重逻辑保证不会因通知失败而漏建告警）。
package alert

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/tuxbuddy/manage-service/internal/conf"
)

// Notifier 通知端口（测试注入 fake / httptest 服务端）。
type Notifier interface {
	// Notify 发送一条告警通知（payload 为 JSON 对象字节）。
	Notify(ctx context.Context, payload []byte) error
}

// webhookNotifier 通用 Webhook 通知器（POST JSON）。未配置
// ALERT_WEBHOOK_URL 时返回 nil，notifyAlert 直接跳过。
func webhookNotifier() Notifier {
	url := ""
	timeout := 10 * time.Second
	if conf.GlobalConfig != nil {
		url = strings.TrimSpace(conf.GlobalConfig.Alert.WebhookURL)
		if sec := conf.GlobalConfig.Alert.WebhookTimeoutSec; sec > 0 {
			timeout = time.Duration(sec) * time.Second
		}
	}
	if url == "" {
		return nil
	}
	return &webhook{url: url, client: &http.Client{Timeout: timeout}}
}

type webhook struct {
	url    string
	client *http.Client
}

func (w *webhook) Notify(ctx context.Context, payload []byte) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, w.url, bytes.NewReader(payload))
	if err != nil {
		return fmt.Errorf("build webhook request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Manage-Event", "alert.fired")
	resp, err := w.client.Do(req)
	if err != nil {
		return fmt.Errorf("webhook post: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return fmt.Errorf("webhook returned status %d", resp.StatusCode)
	}
	return nil
}
