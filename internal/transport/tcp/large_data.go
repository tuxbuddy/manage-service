package tcp

import (
	"context"
	"crypto/md5"
	"encoding/hex"
	"fmt"
	"net"
	"strings"
	"time"

	"google.golang.org/protobuf/encoding/protowire"

	appservices "github.com/tuxbuddy/manage-service/internal/app/services"
	"github.com/tuxbuddy/manage-service/internal/protocol"
)

// 大数据拉取协议（0x10–0x17）服务端实现。
//
// 旧 agent 在单帧 >64KB 时走该协议：
//
//	agent: DATA_REQ_NEW (0x10)
//	server: DATA_REQ_NEW_RESP (0x11) + DATA_REQUIRE_FRAG (0x12)
//	agent: DATA_UPLOAD_FRAG (0x13)
//	server: DATA_UPLOAD_FRAG_RESP (0x14) + DATA_REQUIRE_FRAG (0x12)  // 非末片
//	server: DATA_UPLOAD_FRAG_RESP (0x14) + DATA_FINISH (0x15)        // 末片
//
// 旧实现把会话状态放在 Redis；manage-service 是单实例/单进程优先，
// 这里使用带 TTL 的内存会话即可。多副本部署时 agent 需要粘在同一实例。
const (
	largeFragmentSize = 32 * 1024
	largeMaxTotalSize = 20 * 1024 * 1024
	largeSessionTTL   = 5 * time.Minute
	largeMaxSessions  = 256
)

const (
	sessionRequireFragment = 1
	sessionRequireNext     = 2
	sessionFinish          = 3
	sessionRestart         = 4
)

type largeSession struct {
	taskID     uint64
	agentID    uint64
	dataID     uint64
	totalSize  uint64
	md5        string
	fragSize   uint32
	fragCount  uint64
	fragments  map[uint64][]byte
	nextFrag   uint64
	lastSeen   time.Time
	finished   bool
	finishedAt time.Time
}

func (b *bridge) cleanupLargeSessions() {
	cutoff := time.Now().Add(-largeSessionTTL)
	b.largeMu.Lock()
	defer b.largeMu.Unlock()
	for id, session := range b.large {
		if session.lastSeen.Before(cutoff) {
			delete(b.large, id)
		}
	}
}

// handleLargeReqNew 处理 DATA_REQ_NEW。
func (b *bridge) handleLargeReqNew(ctx context.Context, conn net.Conn, frame *protocol.Frame, agentID uint64) {
	req, ok := decodeReqNew(frame.Payload)
	if !ok {
		_ = writeFrame(conn, frame.SeqID, protocol.TypeDataRestart,
			encodeRestart(0, 0, "malformed DATA_REQ_NEW"))
		return
	}
	if agentID == 0 {
		agentID = req.agentID
	}
	if agentID == 0 {
		_ = writeFrame(conn, frame.SeqID, protocol.TypeDataRestart,
			encodeRestart(req.taskID, req.dataID, "unauthenticated large-data session"))
		return
	}
	if req.totalSize == 0 || req.totalSize > largeMaxTotalSize {
		_ = writeFrame(conn, frame.SeqID, protocol.TypeDataRestart,
			encodeRestart(req.taskID, req.dataID,
				fmt.Sprintf("total_size %d exceeds max %d", req.totalSize, largeMaxTotalSize)))
		return
	}

	b.largeMu.Lock()
	defer b.largeMu.Unlock()
	if req.taskID != 0 {
		session := b.large[req.taskID]
		if session == nil {
			_ = writeFrame(conn, frame.SeqID, protocol.TypeDataRestart,
				encodeRestart(req.taskID, req.dataID, "session expired"))
			return
		}
		if session.agentID != agentID || session.dataID != req.dataID ||
			session.totalSize != req.totalSize ||
			!strings.EqualFold(session.md5, req.md5) {
			_ = writeFrame(conn, frame.SeqID, protocol.TypeDataRestart,
				encodeRestart(req.taskID, req.dataID, "session metadata mismatch"))
			return
		}
		session.lastSeen = time.Now()
		if session.finished {
			b.writeFinish(conn, frame.SeqID, session, 0, 0, 0)
			return
		}
		b.writeRequire(conn, frame.SeqID, session, sessionRequireFragment, "")
		return
	}

	if len(b.large) >= largeMaxSessions {
		b.evictOldestLocked()
	}
	taskID := b.largeSeq.Add(1)
	fragSize := uint32(largeFragmentSize)
	fragCount := (req.totalSize + uint64(fragSize) - 1) / uint64(fragSize)
	session := &largeSession{
		taskID: taskID, agentID: agentID, dataID: req.dataID, totalSize: req.totalSize,
		md5: req.md5, fragSize: fragSize, fragCount: fragCount,
		fragments: make(map[uint64][]byte), nextFrag: 0, lastSeen: time.Now(),
	}
	b.large[taskID] = session
	b.writeRequire(conn, frame.SeqID, session, sessionRequireFragment, "")
}

func (b *bridge) evictOldestLocked() {
	var oldest uint64
	var oldestTime time.Time
	for id, session := range b.large {
		if oldest == 0 || session.lastSeen.Before(oldestTime) {
			oldest, oldestTime = id, session.lastSeen
		}
	}
	delete(b.large, oldest)
}

// writeRequire 写 0x11/0x14（状态）以及 0x12（下一分片指令）。
func (b *bridge) writeRequire(conn net.Conn, seq uint32, session *largeSession, status int, errMsg string) {
	size := session.fragSize
	remaining := session.totalSize - uint64(session.nextFrag)*uint64(session.fragSize)
	if remaining < uint64(size) {
		size = uint32(remaining)
	}
	offset := uint64(session.nextFrag) * uint64(session.fragSize)
	if status == sessionRequireFragment {
		_ = writeFrame(conn, seq, protocol.TypeDataReqNewResp,
			encodeSessionResp(status, session.taskID, offset, size, session.nextFrag, errMsg))
	} else {
		_ = writeFrame(conn, seq, protocol.TypeDataUploadFragResp,
			encodeSessionResp(status, session.taskID, offset, size, session.nextFrag, errMsg))
	}
	_ = writeFrame(conn, seq, protocol.TypeDataRequireFrag,
		encodeRequireFrag(session.taskID, offset, size, session.nextFrag))
}

// writeFinish 写 0x14（FINISH 状态）与 0x15（完成）两帧。
func (b *bridge) writeFinish(conn net.Conn, seq uint32, session *largeSession,
	offset uint64, size uint32, fragmentID uint64,
) {
	_ = writeFrame(conn, seq, protocol.TypeDataUploadFragResp,
		encodeSessionResp(sessionFinish, session.taskID, offset, size, fragmentID, ""))
	_ = writeFrame(conn, seq, protocol.TypeDataFinish,
		encodeFinish(session.taskID, session.dataID))
}

// handleLargeFrag 处理 DATA_UPLOAD_FRAG。
func (b *bridge) handleLargeFrag(ctx context.Context, conn net.Conn, frame *protocol.Frame, agentID uint64) {
	req, ok := decodeUploadFrag(frame.Payload)
	if !ok {
		_ = writeFrame(conn, frame.SeqID, protocol.TypeDataRestart,
			encodeRestart(0, 0, "malformed DATA_UPLOAD_FRAG"))
		return
	}
	if agentID == 0 {
		agentID = req.agentID
	}

	b.largeMu.Lock()
	session := b.large[req.taskID]
	if session == nil {
		b.largeMu.Unlock()
		_ = writeFrame(conn, frame.SeqID, protocol.TypeDataRestart,
			encodeRestart(req.taskID, 0, "session expired"))
		return
	}
	if session.agentID != agentID {
		b.largeMu.Unlock()
		_ = writeFrame(conn, frame.SeqID, protocol.TypeDataRestart,
			encodeRestart(req.taskID, 0, "session owner mismatch"))
		return
	}
	if session.finished {
		session.lastSeen = time.Now()
		b.writeFinish(conn, frame.SeqID, session, req.offset, req.size, req.fragmentID)
		b.largeMu.Unlock()
		return
	}
	if req.fragmentID >= session.fragCount {
		b.largeMu.Unlock()
		_ = writeFrame(conn, frame.SeqID, protocol.TypeDataRestart,
			encodeRestart(req.taskID, 0, "fragment out of range"))
		return
	}
	isFinal := req.fragmentID == session.fragCount-1
	if !isFinal && req.size != session.fragSize {
		b.largeMu.Unlock()
		_ = writeFrame(conn, frame.SeqID, protocol.TypeDataRestart,
			encodeRestart(req.taskID, 0, "non-final fragment size mismatch"))
		return
	}
	if uint32(len(req.data)) != req.size {
		b.largeMu.Unlock()
		_ = writeFrame(conn, frame.SeqID, protocol.TypeDataRestart,
			encodeRestart(req.taskID, 0, "fragment payload size mismatch"))
		return
	}
	session.fragments[req.fragmentID] = req.data
	session.lastSeen = time.Now()
	next := req.fragmentID + 1
	if next > session.nextFrag {
		session.nextFrag = next
	}
	if !isFinal {
		b.writeRequire(conn, frame.SeqID, session, sessionRequireNext, "")
		b.largeMu.Unlock()
		return
	}

	// 末分片：组装、校验并保留会话一段时间，重复的 FINISH 可以直接重放。
	assembled, err := assembleLarge(session)
	if err != nil {
		delete(b.large, session.taskID)
		b.largeMu.Unlock()
		_ = writeFrame(conn, frame.SeqID, protocol.TypeDataRestart,
			encodeRestart(req.taskID, session.dataID, err.Error()))
		return
	}
	if _, err := appservices.Get().PluginData.Ingest(ctx, agentID, assembled); err != nil {
		delete(b.large, session.taskID)
		b.largeMu.Unlock()
		b.log.Warn("legacy large-data plugin ingest failed",
			"agent_id", agentID, "task_id", req.taskID, "error", err.Error())
		_ = writeFrame(conn, frame.SeqID, protocol.TypeDataRestart,
			encodeRestart(session.taskID, session.dataID, "ingest failed: "+err.Error()))
		return
	}
	session.finished = true
	session.finishedAt = time.Now()
	session.lastSeen = session.finishedAt
	b.writeFinish(conn, frame.SeqID, session, req.offset, req.size, req.fragmentID)
	b.largeMu.Unlock()
}

// handleLargeError 清理 agent 主动放弃的会话。
func (b *bridge) handleLargeError(frame *protocol.Frame) {
	taskID, _, _ := decodeDataError(frame.Payload)
	if taskID == 0 {
		return
	}
	b.largeMu.Lock()
	delete(b.large, taskID)
	b.largeMu.Unlock()
}

func assembleLarge(session *largeSession) ([]byte, error) {
	if uint64(len(session.fragments)) != session.fragCount {
		return nil, fmt.Errorf("fragment count mismatch: have %d want %d",
			len(session.fragments), session.fragCount)
	}
	out := make([]byte, 0, session.totalSize)
	for index := uint64(0); index < session.fragCount; index++ {
		chunk, ok := session.fragments[index]
		if !ok {
			return nil, fmt.Errorf("missing fragment %d", index)
		}
		out = append(out, chunk...)
	}
	if uint64(len(out)) != session.totalSize {
		return nil, fmt.Errorf("assembled size mismatch: got %d want %d", len(out), session.totalSize)
	}
	sum := md5.Sum(out)
	if got := hex.EncodeToString(sum[:]); !strings.EqualFold(got, session.md5) {
		return nil, fmt.Errorf("md5 mismatch: got %s want %s", got, session.md5)
	}
	return out, nil
}

// ---- protowire 编解码 ----

type reqNew struct {
	agentID   uint64
	taskID    uint64
	dataID    uint64
	totalSize uint64
	md5       string
	reqTimes  uint32
}

func decodeReqNew(payload []byte) (reqNew, bool) {
	var out reqNew
	for len(payload) > 0 {
		number, wireType, n := protowire.ConsumeTag(payload)
		if n < 0 {
			return reqNew{}, false
		}
		payload = payload[n:]
		switch {
		case number == 1 && wireType == protowire.BytesType:
			raw, m := protowire.ConsumeBytes(payload)
			if m < 0 {
				return reqNew{}, false
			}
			out.agentID = identityAgentID(raw)
			payload = payload[m:]
		case number == 2 && wireType == protowire.VarintType:
			value, m := protowire.ConsumeVarint(payload)
			if m < 0 {
				return reqNew{}, false
			}
			out.taskID = value
			payload = payload[m:]
		case number == 3 && wireType == protowire.VarintType:
			value, m := protowire.ConsumeVarint(payload)
			if m < 0 {
				return reqNew{}, false
			}
			out.dataID = value
			payload = payload[m:]
		case number == 4 && wireType == protowire.VarintType:
			value, m := protowire.ConsumeVarint(payload)
			if m < 0 {
				return reqNew{}, false
			}
			out.totalSize = value
			payload = payload[m:]
		case number == 5 && wireType == protowire.BytesType:
			raw, m := protowire.ConsumeBytes(payload)
			if m < 0 {
				return reqNew{}, false
			}
			out.md5 = string(raw)
			payload = payload[m:]
		case number == 6 && wireType == protowire.VarintType:
			value, m := protowire.ConsumeVarint(payload)
			if m < 0 {
				return reqNew{}, false
			}
			out.reqTimes = uint32(value)
			payload = payload[m:]
		default:
			m := protowire.ConsumeFieldValue(number, wireType, payload)
			if m < 0 {
				return reqNew{}, false
			}
			payload = payload[m:]
		}
	}
	return out, true
}

type uploadFrag struct {
	agentID    uint64
	taskID     uint64
	offset     uint64
	size       uint32
	fragmentID uint64
	data       []byte
}

func decodeUploadFrag(payload []byte) (uploadFrag, bool) {
	var out uploadFrag
	for len(payload) > 0 {
		number, wireType, n := protowire.ConsumeTag(payload)
		if n < 0 {
			return uploadFrag{}, false
		}
		payload = payload[n:]
		switch {
		case number == 1 && wireType == protowire.BytesType:
			raw, m := protowire.ConsumeBytes(payload)
			if m < 0 {
				return uploadFrag{}, false
			}
			out.agentID = identityAgentID(raw)
			payload = payload[m:]
		case number == 2 && wireType == protowire.VarintType:
			value, m := protowire.ConsumeVarint(payload)
			if m < 0 {
				return uploadFrag{}, false
			}
			out.taskID = value
			payload = payload[m:]
		case number == 3 && wireType == protowire.VarintType:
			value, m := protowire.ConsumeVarint(payload)
			if m < 0 {
				return uploadFrag{}, false
			}
			out.offset = value
			payload = payload[m:]
		case number == 4 && wireType == protowire.VarintType:
			value, m := protowire.ConsumeVarint(payload)
			if m < 0 {
				return uploadFrag{}, false
			}
			out.size = uint32(value)
			payload = payload[m:]
		case number == 5 && wireType == protowire.VarintType:
			value, m := protowire.ConsumeVarint(payload)
			if m < 0 {
				return uploadFrag{}, false
			}
			out.fragmentID = value
			payload = payload[m:]
		case number == 6 && wireType == protowire.BytesType:
			raw, m := protowire.ConsumeBytes(payload)
			if m < 0 {
				return uploadFrag{}, false
			}
			out.data = append([]byte(nil), raw...)
			payload = payload[m:]
		default:
			m := protowire.ConsumeFieldValue(number, wireType, payload)
			if m < 0 {
				return uploadFrag{}, false
			}
			payload = payload[m:]
		}
	}
	return out, out.taskID != 0
}

func decodeDataError(payload []byte) (taskID uint64, code int32, message string) {
	for len(payload) > 0 {
		number, wireType, n := protowire.ConsumeTag(payload)
		if n < 0 {
			return
		}
		payload = payload[n:]
		switch {
		case number == 1 && wireType == protowire.VarintType:
			value, m := protowire.ConsumeVarint(payload)
			if m < 0 {
				return
			}
			taskID = value
			payload = payload[m:]
		case number == 2 && wireType == protowire.VarintType:
			value, m := protowire.ConsumeVarint(payload)
			if m < 0 {
				return
			}
			code = int32(value)
			payload = payload[m:]
		case number == 3 && wireType == protowire.BytesType:
			raw, m := protowire.ConsumeBytes(payload)
			if m < 0 {
				return
			}
			message = string(raw)
			payload = payload[m:]
		default:
			m := protowire.ConsumeFieldValue(number, wireType, payload)
			if m < 0 {
				return
			}
			payload = payload[m:]
		}
	}
	return
}

func identityAgentID(payload []byte) uint64 {
	for len(payload) > 0 {
		number, wireType, n := protowire.ConsumeTag(payload)
		if n < 0 {
			return 0
		}
		payload = payload[n:]
		if number == 1 && wireType == protowire.VarintType {
			value, m := protowire.ConsumeVarint(payload)
			if m < 0 {
				return 0
			}
			return value
		}
		m := protowire.ConsumeFieldValue(number, wireType, payload)
		if m < 0 {
			return 0
		}
		payload = payload[m:]
	}
	return 0
}

func encodeSessionResp(status int, taskID, offset uint64, size uint32, fragmentID uint64, errMsg string) []byte {
	out := protowire.AppendTag(nil, 1, protowire.VarintType)
	out = protowire.AppendVarint(out, uint64(status))
	out = protowire.AppendTag(out, 2, protowire.VarintType)
	out = protowire.AppendVarint(out, taskID)
	if offset > 0 {
		out = protowire.AppendTag(out, 3, protowire.VarintType)
		out = protowire.AppendVarint(out, offset)
	}
	if size > 0 {
		out = protowire.AppendTag(out, 4, protowire.VarintType)
		out = protowire.AppendVarint(out, uint64(size))
	}
	if fragmentID > 0 {
		out = protowire.AppendTag(out, 5, protowire.VarintType)
		out = protowire.AppendVarint(out, fragmentID)
	}
	if errMsg != "" {
		out = protowire.AppendTag(out, 6, protowire.BytesType)
		out = protowire.AppendString(out, errMsg)
	}
	return out
}

func encodeRequireFrag(taskID, offset uint64, size uint32, fragmentID uint64) []byte {
	out := protowire.AppendTag(nil, 1, protowire.VarintType)
	out = protowire.AppendVarint(out, taskID)
	out = protowire.AppendTag(out, 2, protowire.VarintType)
	out = protowire.AppendVarint(out, offset)
	out = protowire.AppendTag(out, 3, protowire.VarintType)
	out = protowire.AppendVarint(out, uint64(size))
	out = protowire.AppendTag(out, 4, protowire.VarintType)
	out = protowire.AppendVarint(out, fragmentID)
	return out
}

func encodeFinish(taskID, dataID uint64) []byte {
	out := protowire.AppendTag(nil, 1, protowire.VarintType)
	out = protowire.AppendVarint(out, taskID)
	if dataID > 0 {
		out = protowire.AppendTag(out, 2, protowire.VarintType)
		out = protowire.AppendVarint(out, dataID)
	}
	return out
}

func encodeRestart(taskID, dataID uint64, reason string) []byte {
	out := protowire.AppendTag(nil, 1, protowire.VarintType)
	out = protowire.AppendVarint(out, taskID)
	if dataID > 0 {
		out = protowire.AppendTag(out, 2, protowire.VarintType)
		out = protowire.AppendVarint(out, dataID)
	}
	if reason != "" {
		out = protowire.AppendTag(out, 3, protowire.BytesType)
		out = protowire.AppendString(out, reason)
	}
	return out
}
