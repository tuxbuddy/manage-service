// signature.go Webhook HMAC 签名（issue #18 判据 2）：
// X-Tux-Event-Signature: sha256=<hex>，基准为 "<timestamp>.<body>"——
// 时间戳进签名防重放（接收方校验 |now-ts| 在窗口内），body 进签名防篡改。
package event

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"strconv"
	"strings"
	"time"
)

// Webhook 头名（订阅方按此校验）。
const (
	HeaderEventID        = "X-Tux-Event-Id"
	HeaderEventType      = "X-Tux-Event-Type"
	HeaderEventTimestamp = "X-Tux-Event-Timestamp"
	HeaderEventSignature = "X-Tux-Event-Signature"
)

// SignatureWindowSec 接收方建议的重放窗口（秒）：时间戳与本地时间差超过
// 该窗口即拒绝（生产建议 ±300s，与本包 VerifySignature 缺省一致）。
const SignatureWindowSec = 300

// Sign 计算签名头值："sha256=<hex(hmac_sha256(secret, ts + "." + body))>"。
func Sign(secret string, timestamp int64, body []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(strconv.FormatInt(timestamp, 10)))
	mac.Write([]byte("."))
	mac.Write(body)
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

// VerifySignature 校验签名（常量时间比对）并做重放窗口检查：
// 签名不匹配、格式错误、时间戳超窗（|now-ts| > window）任一即 false。
// now 传零值时取 time.Now()（测试可注入固定时点）。
func VerifySignature(secret string, timestamp int64, body []byte, signature string, now time.Time) bool {
	if now.IsZero() {
		now = time.Now()
	}
	delta := now.Unix() - timestamp
	if delta < 0 {
		delta = -delta
	}
	if delta > SignatureWindowSec {
		return false
	}
	want := Sign(secret, timestamp, body)
	got := strings.TrimSpace(signature)
	if len(got) != len(want) {
		return false
	}
	return hmac.Equal([]byte(got), []byte(want))
}
