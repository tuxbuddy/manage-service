// Package tcp 实现旧版 agent 的 TCP 帧协议兼容网关。
//
// 存量 agent 只认识 gateway 的自定义帧协议；本监听器用同一套帧格式
// （旧系统 TCP 帧协议，见 go.mod 依赖）接收注册/心跳/证书续签，
// 并映射到新的 manage-service agent 域。任务下发、文件传输与数据面上报
// 仍建议切到 HTTP 模式；未实现的帧会返回 TypeError，避免 agent 悬挂。
package tcp

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/tuxbuddy/manage-service/internal/protocol"

	"github.com/oekit/concurrency/async"
	"github.com/oekit/logx"

	agentsvc "github.com/tuxbuddy/manage-service/internal/app/agent"
	"github.com/tuxbuddy/manage-service/internal/conf"
	"github.com/tuxbuddy/manage-service/internal/transport/legacymetrics"
)

// Run 启动 TCP 兼容监听器，直到 ctx 取消。
func Run(ctx context.Context, cfg *conf.Config, svc *agentsvc.Service, log logx.Logger) error {
	addr := strings.TrimSpace(cfg.Agent.TCPListenAddr)
	if addr == "" {
		return nil
	}
	var ln net.Listener
	var err error
	if strings.TrimSpace(cfg.Agent.TLSCertFile) != "" && strings.TrimSpace(cfg.Agent.TLSKeyFile) != "" {
		tlsConfig, err := buildTLS(cfg.Agent, svc)
		if err != nil {
			return err
		}
		ln, err = tls.Listen("tcp", addr, tlsConfig)
	} else {
		ln, err = net.Listen("tcp", addr)
	}
	if err != nil {
		return fmt.Errorf("listen %s: %w", addr, err)
	}
	defer ln.Close()
	bridge := newBridge(svc, log)
	async.GoSafeLabeled("tcp-gateway-pusher", func() { bridge.runPusher(ctx) })
	log.Info("legacy TCP agent gateway listening", "addr", addr, "tls", cfg.Agent.TLSCertFile != "")
	async.GoSafeLabeled("tcp-gateway-close-watch", func() {
		<-ctx.Done()
		_ = ln.Close()
	})
	for {
		conn, err := ln.Accept()
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			log.Warn("accept agent connection failed", "error", err)
			continue
		}
		async.GoSafeLabeled("tcp-gateway-conn", func() { serveConn(ctx, conn, bridge) })
	}
}

func buildTLS(cfg conf.AgentConfig, svc *agentsvc.Service) (*tls.Config, error) {
	certificate, err := tls.LoadX509KeyPair(cfg.TLSCertFile, cfg.TLSKeyFile)
	if err != nil {
		return nil, fmt.Errorf("load gateway TLS certificate: %w", err)
	}
	tlsConfig := &tls.Config{Certificates: []tls.Certificate{certificate}, MinVersion: tls.VersionTLS12}
	if cfg.ClientCAFile != "" {
		caPEM, err := os.ReadFile(cfg.ClientCAFile)
		if err != nil {
			return nil, fmt.Errorf("read client CA: %w", err)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(caPEM) {
			return nil, errors.New("client CA file contains no certificate")
		}
		tlsConfig.ClientCAs = pool
		if cfg.TCPRequireCert {
			tlsConfig.ClientAuth = tls.RequireAndVerifyClientCert
		} else {
			tlsConfig.ClientAuth = tls.VerifyClientCertIfGiven
		}
		tlsConfig.VerifyConnection = agentsvc.NewCRLVerifier(svc).VerifyConnection
	}
	return tlsConfig, nil
}

func serveConn(ctx context.Context, conn net.Conn, bridge *bridge) {
	defer conn.Close()
	defer bridge.unbind(conn)
	agentID := certAgentID(conn)
	log := bridge.log
	for {
		select {
		case <-ctx.Done():
			return
		default:
		}
		_ = conn.SetReadDeadline(time.Now().Add(5 * time.Minute))
		frame, err := protocol.Decode(conn)
		if err != nil {
			if !errors.Is(err, os.ErrDeadlineExceeded) {
				log.Debug("agent frame read ended", "agent_id", agentID, "error", err)
				// 协议级坏帧（magic/未知类型/超限/版本）计入旧入口调用量
				// 的 decode_error 形态（下线依据要含坏流量）；纯连接级
				// EOF/超时不计。
				legacymetrics.CountTCPFrame("unknown", legacymetrics.TCPResultDecodeError)
			}
			return
		}
		// 旧入口调用量打点（issue #5）：按帧类型计数，未桥接帧标
		// unsupported，供旧协议下线评估取数。
		result := legacymetrics.TCPResultOK
		switch frame.Type {
		case protocol.TypeRegister:
			agentID = handleRegister(ctx, conn, bridge.svc, frame, log)
			if agentID != 0 {
				bridge.bind(agentID, conn)
			}
		case protocol.TypeHeartbeat:
			handleHeartbeat(ctx, conn, bridge.svc, frame, agentID, log)
			if agentID != 0 {
				bridge.bind(agentID, conn)
			}
		case protocol.TypeCertRenew:
			handleCertRenew(ctx, conn, bridge.svc, frame, agentID, log)
		case protocol.TypeArtifactGetMeta:
			bridge.handleArtifactMeta(ctx, conn, frame)
		case protocol.TypeArtifactChunkReq:
			bridge.handleArtifactChunk(ctx, conn, frame)
		case protocol.TypeCmdAck:
			bridge.handleCmdAck(ctx, agentID, frame)
		case protocol.TypeArtifactPutMeta:
			bridge.handleUploadMeta(ctx, conn, frame)
		case protocol.TypeArtifactChunkPut:
			bridge.handleUploadChunk(ctx, conn, frame)
		case protocol.TypeArtifactPutFinish:
			bridge.handleUploadFinish(ctx, conn, frame)
		case protocol.TypeDataSmall:
			bridge.handleDataSmall(ctx, conn, frame, agentID)
		case protocol.TypeDataReqNew:
			bridge.handleLargeReqNew(ctx, conn, frame, agentID)
		case protocol.TypeDataUploadFrag:
			bridge.handleLargeFrag(ctx, conn, frame, agentID)
		case protocol.TypeDataError:
			bridge.handleLargeError(frame)
		default:
			// 任务/文件/物料帧尚未桥接；明确返回错误，避免 agent 等待。
			result = legacymetrics.TCPResultUnsupported
			_ = writeFrame(conn, frame.SeqID, protocol.TypeError,
				[]byte("frame type not supported by manage-service; switch agent to control_plane HTTP mode"))
		}
		legacymetrics.CountTCPFrame(frame.Type.String(), result)
	}
}

func handleRegister(ctx context.Context, conn net.Conn, svc *agentsvc.Service,
	frame *protocol.Frame, log logx.Logger,
) uint64 {
	uuid, ip, mac, err := decodeRegisterRequest(frame.Payload)
	if err != nil || strings.TrimSpace(uuid) == "" {
		_ = writeFrame(conn, frame.SeqID, protocol.TypeRegisterResp,
			encodeRegisterResponse(false, 0, nil, nil, nil, "decode error"))
		return 0
	}
	result, err := svc.RegisterWithOptions(ctx, agentsvc.RegisterInput{
		AgentUUID: strings.TrimSpace(uuid), Hostname: strings.TrimSpace(uuid),
		IP: strings.TrimSpace(ip), MAC: strings.TrimSpace(mac), AgentVersion: "legacy-tcp",
	}, agentsvc.RegisterOptions{})
	if err != nil {
		_ = writeFrame(conn, frame.SeqID, protocol.TypeRegisterResp,
			encodeRegisterResponse(false, 0, nil, nil, nil, err.Error()))
		log.Warn("legacy agent register rejected", "uuid", uuid, "error", err)
		return 0
	}
	if len(result.ClientCertPEM) == 0 {
		_ = writeFrame(conn, frame.SeqID, protocol.TypeRegisterResp,
			encodeRegisterResponse(false, result.Agent.ID, nil, nil, nil,
				"agent CA is not configured (AGENT_MTLS_CA_FILE)"))
		return result.Agent.ID
	}
	_ = writeFrame(conn, frame.SeqID, protocol.TypeRegisterResp,
		encodeRegisterResponse(true, result.Agent.ID, result.ClientCertPEM, result.ClientKeyPEM,
			result.CACertPEM, ""))
	log.Info("legacy agent registered", "agent_id", result.Agent.ID, "uuid", uuid)
	return result.Agent.ID
}

func handleHeartbeat(ctx context.Context, conn net.Conn, svc *agentsvc.Service,
	frame *protocol.Frame, agentID uint64, log logx.Logger,
) {
	anonymousID, agentVersion := decodeHeartbeatRequest(frame.Payload)
	if agentID == 0 {
		agentID = anonymousID
	}
	if agentID == 0 {
		_ = writeFrame(conn, frame.SeqID, protocol.TypeError, []byte("unauthenticated heartbeat"))
		return
	}
	// system_info 里的 #42/#43 观测块：缺字段/坏 JSON 都容忍（老 agent），
	// 解析结果随心跳整体落库（见 Service.Heartbeat 的块覆盖语义）。
	// 终端能力开关（issue #96，manage-agent#115）同一 blob 解析：缺席保持旧值。
	sysInfo := decodeHeartbeatSystemInfo(frame.Payload)
	blocks := agentsvc.ParseHeartbeatBlocks(sysInfo)
	terminalEnabled := agentsvc.ParseHeartbeatTerminalEnabled(sysInfo)
	if _, err := svc.Heartbeat(ctx, agentID, agentVersion, blocks, terminalEnabled); err != nil {
		_ = writeFrame(conn, frame.SeqID, protocol.TypeError, []byte(err.Error()))
		return
	}
	_ = writeFrame(conn, frame.SeqID, protocol.TypeHeartbeat, encodeHeartbeatResponse(true))
}

func handleCertRenew(ctx context.Context, conn net.Conn, svc *agentsvc.Service,
	frame *protocol.Frame, agentID uint64, log logx.Logger,
) {
	if agentID == 0 {
		_ = writeFrame(conn, frame.SeqID, protocol.TypeCertRenewResp,
			encodeRenewResponse(false, nil, nil, "unauthenticated cert renew"))
		return
	}
	issued, err := svc.IssueCert(ctx, agentID)
	if err != nil {
		_ = writeFrame(conn, frame.SeqID, protocol.TypeCertRenewResp,
			encodeRenewResponse(false, nil, nil, err.Error()))
		return
	}
	_ = writeFrame(conn, frame.SeqID, protocol.TypeCertRenewResp,
		encodeRenewResponse(true, issued.CertPEM, issued.KeyPEM, ""))
}

func writeFrame(conn net.Conn, seq uint32, frameType protocol.FrameType, payload []byte) error {
	return protocol.Encode(conn, &protocol.Frame{
		Type: frameType, Version: protocol.ProtocolVersion, SeqID: seq, Payload: payload,
	})
}

func certAgentID(conn net.Conn) uint64 {
	tlsConn, ok := conn.(*tls.Conn)
	if !ok {
		return 0
	}
	state := tlsConn.ConnectionState()
	if len(state.PeerCertificates) == 0 {
		return 0
	}
	id, err := strconv.ParseUint(strings.TrimSpace(state.PeerCertificates[0].Subject.CommonName), 10, 64)
	if err != nil {
		return 0
	}
	return id
}
