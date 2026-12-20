// email_test.go 邮件渠道发送流程与超时预算的回归（manage-service#92/#93 同批）：
//   - 手写 SMTP 客户端流程（EHLO/AUTH/MAIL/RCPT/DATA/QUIT）对着假服务器走通；
//   - SMTP 黑洞（accept 后不应答）在预算内返回错误，而不是无限期挂住；
//   - 隐式 TLS 与 STARTTLS 的分支语义保持不变（UseTLS=true 需要服务器 TLS；
//     UseTLS=false 服务器广告 STARTTLS 时升级）。
package alert

import (
	"bufio"
	"context"
	"net"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeSMTPServer 最小 SMTP 会话：记录收到的命令动词，按约定回包。
type fakeSMTPServer struct {
	ln  net.Listener
	mu  sync.Mutex
	cmd []string
}

// record 记录收到的命令动词（互斥保护：服务端 goroutine 写、测试端读快照）。
func (s *fakeSMTPServer) record(verb string) {
	s.mu.Lock()
	s.cmd = append(s.cmd, verb)
	s.mu.Unlock()
}

// commands 返回已收到命令动词的快照，替代原先 close(channel) + range 的写法。
func (s *fakeSMTPServer) commands() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.cmd...)
}

func startFakeSMTP(t *testing.T, advertiseSTARTTLS bool) *fakeSMTPServer {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	srv := &fakeSMTPServer{ln: ln}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
		br := bufio.NewReader(conn)
		_, _ = conn.Write([]byte("220 test ESMTP\r\n"))
		for {
			line, rerr := br.ReadString('\n')
			if rerr != nil {
				return
			}
			verb := strings.TrimSpace(line)
			srv.record(verb)
			switch {
			case strings.HasPrefix(verb, "EHLO"), strings.HasPrefix(verb, "HELO"):
				resp := "250-localhost\r\n250 AUTH PLAIN\r\n"
				if advertiseSTARTTLS {
					resp = "250-localhost\r\n250-STARTTLS\r\n250 AUTH PLAIN\r\n"
				}
				_, _ = conn.Write([]byte(resp))
			case strings.HasPrefix(verb, "STARTTLS"):
				_, _ = conn.Write([]byte("220 go ahead\r\n"))
			case strings.HasPrefix(verb, "AUTH"):
				_, _ = conn.Write([]byte("235 ok\r\n"))
			case strings.HasPrefix(verb, "MAIL FROM"), strings.HasPrefix(verb, "RCPT TO"):
				_, _ = conn.Write([]byte("250 ok\r\n"))
			case strings.HasPrefix(verb, "DATA"):
				_, _ = conn.Write([]byte("354 end with <CRLF>.<CRLF>\r\n"))
				for {
					dataLine, derr := br.ReadString('\n')
					if derr != nil {
						return
					}
					if strings.TrimRight(dataLine, "\r\n") == "." {
						break
					}
				}
				_, _ = conn.Write([]byte("250 accepted\r\n"))
			case strings.HasPrefix(verb, "QUIT"):
				_, _ = conn.Write([]byte("221 bye\r\n"))
				return
			default:
				_, _ = conn.Write([]byte("250 ok\r\n"))
			}
		}
	}()
	return srv
}

func emailTestConfig(host string, port int, useTLS bool) ChannelConfig {
	return ChannelConfig{SMTPHost: host, SMTPPort: port, Username: "alert",
		Password: "pw", From: "alert@example.com", To: []string{"ops@example.com"}, UseTLS: useTLS}
}

// TestSendEmailPlainFlow 明文服务器（不广告 STARTTLS）：完整走通
// EHLO/AUTH/MAIL/RCPT/DATA/QUIT（旧 smtp.SendMail 的认证与投递语义）。
func TestSendEmailPlainFlow(t *testing.T) {
	srv := startFakeSMTP(t, false)
	host, portStr, _ := net.SplitHostPort(srv.ln.Addr().String())
	port, _ := strconv.Atoi(portStr)
	if err := sendEmail(context.Background(), emailTestConfig(host, port, false), testNotice()); err != nil {
		t.Fatalf("plain flow: %v", err)
	}
	seen := map[string]bool{}
	for _, verb := range srv.commands() {
		switch {
		case strings.HasPrefix(verb, "EHLO"):
			seen["EHLO"] = true
		case strings.HasPrefix(verb, "AUTH"):
			seen["AUTH"] = true
		case strings.HasPrefix(verb, "MAIL FROM"):
			seen["MAIL"] = true
		case strings.HasPrefix(verb, "RCPT TO"):
			seen["RCPT"] = true
		case strings.HasPrefix(verb, "DATA"):
			seen["DATA"] = true
		case strings.HasPrefix(verb, "QUIT"):
			seen["QUIT"] = true
		}
	}
	for _, want := range []string{"EHLO", "AUTH", "MAIL", "RCPT", "DATA", "QUIT"} {
		if !seen[want] {
			t.Fatalf("SMTP flow missing %s (saw %v)", want, seen)
		}
	}
}

// TestSendEmailSTARTTLSHonorsAdvertisement 服务器广告 STARTTLS 时客户端必须
// 尝试升级（失败要快——假服务器无法完成真正的 TLS 握手，这里锁定「广告了
// 就升级」的语义，与旧 smtp.SendMail 一致）。
func TestSendEmailSTARTTLSHonorsAdvertisement(t *testing.T) {
	srv := startFakeSMTP(t, true)
	host, portStr, _ := net.SplitHostPort(srv.ln.Addr().String())
	port, _ := strconv.Atoi(portStr)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	err := sendEmail(ctx, emailTestConfig(host, port, false), testNotice())
	if err == nil {
		t.Fatal("fake server cannot complete a real TLS handshake; STARTTLS upgrade must fail")
	}
	sawSTARTTLS := false
	for _, verb := range srv.commands() {
		if strings.HasPrefix(verb, "STARTTLS") {
			sawSTARTTLS = true
		}
	}
	if !sawSTARTTLS {
		t.Fatal("client did not attempt STARTTLS although the server advertised it")
	}
}

// TestSendEmailTimesOutOnBlackHole SMTP 黑洞（accept 后不应答）：必须在预算
// 内返回错误而不是无限期挂住——此前 net/smtp 无超时，可把评估器永久卡死（#92）。
func TestSendEmailTimesOutOnBlackHole(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		conn, aerr := ln.Accept() // 故意不读不写
		if aerr != nil {
			return
		}
		time.Sleep(2 * time.Second)
		_ = conn.Close()
	}()
	host, portStr, _ := net.SplitHostPort(ln.Addr().String())
	port, _ := strconv.Atoi(portStr)
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	start := time.Now()
	err = sendEmail(ctx, emailTestConfig(host, port, false), testNotice())
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("black-hole SMTP must fail, got nil")
	}
	if elapsed > 3*time.Second {
		t.Fatalf("sendEmail hung for %s despite a 300ms ctx budget", elapsed)
	}
}

// TestSendEmailImplicitTLSFailsAgainstPlainServer UseTLS=true 对明文服务器：
// 握手在预算内失败（v0.2.0 起 587+隐式 TLS 的缺省组合在 #97 里另行处理，
// 这里锁定「失败要快、不能挂死」的语义）。
func TestSendEmailImplicitTLSFailsAgainstPlainServer(t *testing.T) {
	srv := startFakeSMTP(t, false)
	host, portStr, _ := net.SplitHostPort(srv.ln.Addr().String())
	port, _ := strconv.Atoi(portStr)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	start := time.Now()
	err := sendEmail(ctx, emailTestConfig(host, port, true), testNotice())
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("implicit TLS against a plain server must fail")
	}
	if elapsed > 4*time.Second {
		t.Fatalf("TLS handshake failure took %s, want fast failure", elapsed)
	}
}
