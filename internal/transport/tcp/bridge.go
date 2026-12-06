package tcp

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"google.golang.org/protobuf/encoding/protowire"

	"github.com/oekit/logx"

	"gitee.com/OpenCloudOS/ocmanager/tms/pkg/protocol"
	agentsvc "github.com/yi-nology/manage-service/internal/app/agent"
	artifactsvc "github.com/yi-nology/manage-service/internal/app/artifact"
	opssvc "github.com/yi-nology/manage-service/internal/app/ops"
	"github.com/yi-nology/manage-service/internal/repo/db/dao"
	"github.com/yi-nology/manage-service/internal/repo/db/model"
)

var packageNamePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:+@/-]*$`)

type connState struct {
	conn net.Conn
	mu   sync.Mutex
}

type bridge struct {
	svc   *agentsvc.Service
	ops   *opssvc.Service
	log   logx.Logger
	mu    sync.Mutex
	conns map[uint64]*connState
	seq   atomic.Uint32

	uploadMu sync.Mutex
	uploads  map[string]*agentUpload
}

type agentUpload struct {
	totalSize   int64
	chunkSize   int64
	declaredMD5 string
	taskID      int64
	source      string
	chunks      map[int][]byte
}

func newBridge(svc *agentsvc.Service, log logx.Logger) *bridge {
	return &bridge{svc: svc, ops: opssvc.NewService(), log: log, conns: make(map[uint64]*connState), uploads: make(map[string]*agentUpload)}
}

func (b *bridge) bind(agentID uint64, conn net.Conn) {
	if agentID == 0 {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if existing, ok := b.conns[agentID]; ok && existing.conn == conn {
		return
	}
	b.conns[agentID] = &connState{conn: conn}
}

func (b *bridge) unbind(conn net.Conn) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for agentID, state := range b.conns {
		if state.conn == conn {
			delete(b.conns, agentID)
		}
	}
}

func (b *bridge) send(agentID uint64, frameType protocol.FrameType, payload []byte) error {
	b.mu.Lock()
	state := b.conns[agentID]
	b.mu.Unlock()
	if state == nil {
		return os.ErrNotExist
	}
	state.mu.Lock()
	defer state.mu.Unlock()
	seq := b.seq.Add(1)
	return writeFrame(state.conn, seq, frameType, payload)
}

// runPusher 周期性把新 ops 任务推给已连接的旧 agent；只支持 upgrade/run_artifact。
func (b *bridge) runPusher(ctx context.Context) {
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			b.mu.Lock()
			ids := make([]uint64, 0, len(b.conns))
			for id := range b.conns {
				ids = append(ids, id)
			}
			b.mu.Unlock()
			for _, agentID := range ids {
				tasks, err := b.ops.Pull(ctx, agentID, 3)
				if err != nil {
					continue
				}
				for _, task := range tasks {
					b.pushTask(ctx, agentID, task)
				}
			}
		}
	}
}

type taskEnvelope struct {
	Kind     string `json:"kind"`
	TaskID   string `json:"task_id"`
	Category int32  `json:"category"`
	Payload  any    `json:"payload"`
}

func (b *bridge) pushTask(ctx context.Context, agentID uint64, task *opssvc.AgentTask) {
	targetID := strconv.FormatUint(task.TargetID, 10)
	fail := func(message string) {
		_ = b.ops.Report(ctx, agentID, task.TargetID, model.OpsTargetFailed, message, nil)
	}
	switch task.Action {
	case model.OpsActionUpgrade:
		var payload struct {
			ArtifactID    uint64 `json:"artifact_id"`
			MD5           string `json:"md5"`
			Version       string `json:"version"`
			TargetVersion string `json:"target_version"`
		}
		if err := json.Unmarshal(task.Payload, &payload); err != nil {
			fail("invalid upgrade payload")
			return
		}
		md5, artifactID, err := b.artifactRef(ctx, payload.ArtifactID, payload.MD5)
		if err != nil {
			fail(err.Error())
			return
		}
		version := payload.TargetVersion
		if version == "" {
			version = payload.Version
		}
		envelope := taskEnvelope{Kind: "upgrade", TaskID: targetID, Category: 1,
			Payload: map[string]any{"artifact_id": strconv.FormatUint(artifactID, 10),
				"md5": md5, "target_version": version}}
		body, _ := json.Marshal(envelope)
		if err := b.send(agentID, protocol.TypeTaskPush, body); err != nil {
			fail("push task failed: " + err.Error())
		}
	case model.OpsActionRestart:
		var payload struct {
			Reason string `json:"reason"`
		}
		_ = json.Unmarshal(task.Payload, &payload)
		body := encodeCmdRestart(targetID, payload.Reason)
		if err := b.send(agentID, protocol.TypeCmdRestart, body); err != nil {
			fail("push restart failed: " + err.Error())
		}
	case model.OpsActionPackageInstall:
		var payload struct {
			Packages []string `json:"packages"`
			Action   string   `json:"action"`
		}
		if err := json.Unmarshal(task.Payload, &payload); err != nil || len(payload.Packages) == 0 {
			fail("invalid package_install payload")
			return
		}
		for _, name := range payload.Packages {
			if !packageNamePattern.MatchString(name) {
				fail("invalid package name: " + name)
				return
			}
		}
		verb := "install"
		if strings.EqualFold(payload.Action, "remove") {
			verb = "remove"
		}
		command := fmt.Sprintf(`set -e
if command -v apt-get >/dev/null 2>&1; then DEBIAN_FRONTEND=noninteractive apt-get %s -y -- %s;
elif command -v dnf >/dev/null 2>&1; then dnf %s -y -- %s;
elif command -v yum >/dev/null 2>&1; then yum %s -y -- %s;
else echo "no supported package manager" >&2; exit 1; fi`, verb, strings.Join(payload.Packages, " "),
			verb, strings.Join(payload.Packages, " "), verb, strings.Join(payload.Packages, " "))
		envelope := taskEnvelope{Kind: "exec_cmd", TaskID: targetID, Category: 1,
			Payload: map[string]any{"cmd": command, "timeout_s": 600}}
		body, _ := json.Marshal(envelope)
		if err := b.send(agentID, protocol.TypeTaskPush, body); err != nil {
			fail("push package_install failed: " + err.Error())
		}
	case model.OpsActionConfigPush:
		var payload struct {
			Content     string `json:"content"`
			Config      string `json:"config"`
			ConfigBytes string `json:"config_bytes"`
		}
		if err := json.Unmarshal(task.Payload, &payload); err != nil {
			fail("invalid config_push payload")
			return
		}
		content := payload.ConfigBytes
		if content == "" {
			content = payload.Content
		}
		if content == "" {
			content = payload.Config
		}
		if content == "" {
			fail("legacy TCP config_push only supports inline agent config (payload.content); use HTTP mode for multi-file config")
			return
		}
		body := encodeCmdConfigPush(targetID, []byte(content))
		if err := b.send(agentID, protocol.TypeCmdConfigPush, body); err != nil {
			fail("push config failed: " + err.Error())
		}
	case model.OpsActionConfigFetch:
		body := encodeCmdConfigFetch(targetID)
		if err := b.send(agentID, protocol.TypeCmdConfigFetch, body); err != nil {
			fail("push config fetch failed: " + err.Error())
		}
	case model.OpsActionRunArtifact:
		var payload struct {
			ArtifactID uint64   `json:"artifact_id"`
			MD5        string   `json:"md5"`
			Args       []string `json:"args"`
			TimeoutSec int      `json:"timeout_sec"`
		}
		if err := json.Unmarshal(task.Payload, &payload); err != nil {
			fail("invalid run_artifact payload")
			return
		}
		md5, _, err := b.artifactRef(ctx, payload.ArtifactID, payload.MD5)
		if err != nil {
			fail(err.Error())
			return
		}
		args := base64.StdEncoding.EncodeToString([]byte(strings.Join(payload.Args, " ")))
		envelope := taskEnvelope{Kind: "run_artifact", TaskID: targetID, Category: 1,
			Payload: map[string]any{"artifact_md5": md5, "args_b64": args,
				"timeout_s": payload.TimeoutSec}}
		body, _ := json.Marshal(envelope)
		if err := b.send(agentID, protocol.TypeTaskPush, body); err != nil {
			fail("push task failed: " + err.Error())
		}
	case model.OpsActionFilePull:
		var payload struct {
			LocalPath string `json:"local_path"`
			MaxSize   int64  `json:"max_size"`
			Source    string `json:"source"`
		}
		if err := json.Unmarshal(task.Payload, &payload); err != nil || payload.LocalPath == "" {
			fail("invalid file_pull payload (local_path required)")
			return
		}
		envelope := taskEnvelope{Kind: "file_pull", TaskID: targetID, Category: 1,
			Payload: map[string]any{"local_path": payload.LocalPath, "max_size": payload.MaxSize,
				"source": payload.Source}}
		body, _ := json.Marshal(envelope)
		if err := b.send(agentID, protocol.TypeTaskPush, body); err != nil {
			fail("push file_pull failed: " + err.Error())
		}
	default:
		fail("action " + task.Action + " is not supported by legacy TCP agent; switch to control_plane HTTP mode")
	}
}

func (b *bridge) artifactRef(ctx context.Context, artifactID uint64, md5 string) (string, uint64, error) {
	repo := dao.NewArtifactRepository()
	if artifactID > 0 {
		artifact, err := repo.GetByID(ctx, artifactID)
		if err != nil {
			return "", 0, err
		}
		return artifact.MD5, artifact.ID, nil
	}
	artifact, err := repo.GetByMD5(ctx, strings.TrimSpace(md5))
	if err != nil {
		return "", 0, err
	}
	return artifact.MD5, artifact.ID, nil
}

func (b *bridge) handleArtifactMeta(ctx context.Context, conn net.Conn, frame *protocol.Frame) {
	md5 := fieldString(frame.Payload, 1)
	artifact, err := dao.NewArtifactRepository().GetByMD5(ctx, strings.TrimSpace(md5))
	var out []byte
	if err != nil {
		out = encodeArtifactMeta(false, 0, "", 3, "artifact not found")
	} else {
		out = encodeArtifactMeta(true, artifact.Size, strconv.FormatUint(artifact.ID, 10), 0, "")
	}
	_ = writeFrame(conn, frame.SeqID, protocol.TypeArtifactGetMetaResp, out)
}

func (b *bridge) handleArtifactChunk(ctx context.Context, conn net.Conn, frame *protocol.Frame) {
	artifactID := fieldString(frame.Payload, 1)
	md5 := fieldString(frame.Payload, 2)
	offset := int64(fieldVarint(frame.Payload, 3))
	size := int64(fieldVarint(frame.Payload, 4))
	if size <= 0 || size > 256<<10 {
		size = 64 << 10
	}
	repo := dao.NewArtifactRepository()
	var artifact *model.Artifact
	var err error
	if artifactID != "" {
		id, parseErr := strconv.ParseUint(artifactID, 10, 64)
		if parseErr == nil {
			artifact, err = repo.GetByID(ctx, id)
		}
	} else {
		artifact, err = repo.GetByMD5(ctx, strings.TrimSpace(md5))
	}
	if err != nil || artifact == nil {
		_ = writeFrame(conn, frame.SeqID, protocol.TypeArtifactChunkResp,
			encodeArtifactChunk(nil, offset, 0, false, md5, 3, "artifact not found"))
		return
	}
	file, err := os.Open(artifact.StoragePath)
	if err != nil {
		_ = writeFrame(conn, frame.SeqID, protocol.TypeArtifactChunkResp,
			encodeArtifactChunk(nil, offset, artifact.Size, false, artifact.MD5, 5, err.Error()))
		return
	}
	defer file.Close()
	if _, err := file.Seek(offset, io.SeekStart); err != nil {
		_ = writeFrame(conn, frame.SeqID, protocol.TypeArtifactChunkResp,
			encodeArtifactChunk(nil, offset, artifact.Size, false, artifact.MD5, 5, err.Error()))
		return
	}
	buf := make([]byte, size)
	n, err := io.ReadFull(file, buf)
	if err != nil && err != io.ErrUnexpectedEOF && err != io.EOF {
		_ = writeFrame(conn, frame.SeqID, protocol.TypeArtifactChunkResp,
			encodeArtifactChunk(nil, offset, artifact.Size, false, artifact.MD5, 5, err.Error()))
		return
	}
	buf = buf[:n]
	_ = writeFrame(conn, frame.SeqID, protocol.TypeArtifactChunkResp,
		encodeArtifactChunk(buf, offset, artifact.Size, offset+int64(n) >= artifact.Size, artifact.MD5, 0, ""))
}

func (b *bridge) handleCmdAck(ctx context.Context, agentID uint64, frame *protocol.Frame) {
	taskID := fieldString(frame.Payload, 1)
	if agentID == 0 || taskID == "" {
		return
	}
	targetID, err := strconv.ParseUint(taskID, 10, 64)
	if err != nil {
		return
	}
	success := fieldVarint(frame.Payload, 2) == 1
	message := fieldString(frame.Payload, 4)
	result, _ := firstBytes(frame.Payload, 5)
	status := model.OpsTargetFailed
	if success {
		status = model.OpsTargetSuccess
	}
	resultJSON := json.RawMessage(result)
	if len(result) > 0 && !json.Valid(result) {
		resultJSON, _ = json.Marshal(map[string]string{"content": string(result)})
	}
	_ = b.ops.Report(ctx, agentID, targetID, status, message, resultJSON)
}

func encodeCmdConfigPush(taskID string, config []byte) []byte {
	var out []byte
	out = appendString(out, 1, taskID)
	out = protowire.AppendTag(out, 2, protowire.VarintType)
	out = protowire.AppendVarint(out, 1) // CONFIG_MODE_INLINE
	out = appendBytes(out, 3, config)
	return out
}

func encodeCmdConfigFetch(taskID string) []byte {
	return appendString(nil, 1, taskID)
}

func encodeCmdRestart(taskID, reason string) []byte {
	var out []byte
	out = appendString(out, 1, taskID)
	if reason != "" {
		out = appendString(out, 2, reason)
	}
	return out
}

// 旧 file.proto 的最小 protobuf 编码。
func encodeArtifactMeta(exists bool, size int64, artifactID string, code int, errMsg string) []byte {
	var out []byte
	out = protowire.AppendTag(out, 1, protowire.VarintType)
	if exists {
		out = protowire.AppendVarint(out, 1)
	} else {
		out = protowire.AppendVarint(out, 0)
	}
	out = protowire.AppendTag(out, 2, protowire.VarintType)
	out = protowire.AppendVarint(out, uint64(size))
	if artifactID != "" {
		out = appendString(out, 3, artifactID)
	}
	out = protowire.AppendTag(out, 4, protowire.VarintType)
	out = protowire.AppendVarint(out, uint64(code))
	if errMsg != "" {
		out = appendString(out, 5, errMsg)
	}
	return out
}

func encodeArtifactChunk(data []byte, offset, total int64, last bool, md5 string, code int, errMsg string) []byte {
	var out []byte
	out = appendBytes(out, 1, data)
	out = protowire.AppendTag(out, 2, protowire.VarintType)
	out = protowire.AppendVarint(out, uint64(offset))
	out = protowire.AppendTag(out, 3, protowire.VarintType)
	out = protowire.AppendVarint(out, uint64(total))
	out = protowire.AppendTag(out, 4, protowire.VarintType)
	if last {
		out = protowire.AppendVarint(out, 1)
	} else {
		out = protowire.AppendVarint(out, 0)
	}
	if md5 != "" {
		out = appendString(out, 5, md5)
	}
	out = protowire.AppendTag(out, 6, protowire.VarintType)
	out = protowire.AppendVarint(out, uint64(code))
	if errMsg != "" {
		out = appendString(out, 7, errMsg)
	}
	return out
}

func (b *bridge) handleUploadMeta(_ context.Context, conn net.Conn, frame *protocol.Frame) {
	total := int64(fieldVarint(frame.Payload, 1))
	chunkSize := int64(fieldVarint(frame.Payload, 2))
	declaredMD5 := fieldString(frame.Payload, 3)
	taskID := int64(fieldVarint(frame.Payload, 4))
	source := fieldString(frame.Payload, 5)
	if total <= 0 || total > 2<<30 {
		_ = writeFrame(conn, frame.SeqID, protocol.TypeArtifactPutMetaResp,
			encodeUploadMetaResp("", 4, "invalid total_size"))
		return
	}
	if chunkSize <= 0 {
		chunkSize = 64 << 10
	}
	token := legacyUploadToken()
	b.uploadMu.Lock()
	b.uploads[token] = &agentUpload{totalSize: total, chunkSize: chunkSize,
		declaredMD5: declaredMD5, taskID: taskID, source: source, chunks: map[int][]byte{}}
	b.uploadMu.Unlock()
	_ = writeFrame(conn, frame.SeqID, protocol.TypeArtifactPutMetaResp, encodeUploadMetaResp(token, 0, ""))
}

func (b *bridge) handleUploadChunk(_ context.Context, conn net.Conn, frame *protocol.Frame) {
	token := fieldString(frame.Payload, 1)
	index := int(fieldVarint(frame.Payload, 2))
	data, _ := firstBytes(frame.Payload, 3)
	b.uploadMu.Lock()
	upload := b.uploads[token]
	if upload == nil {
		b.uploadMu.Unlock()
		_ = writeFrame(conn, frame.SeqID, protocol.TypeArtifactChunkPutResp, encodeUploadChunkResp(2, "unknown upload_token"))
		return
	}
	upload.chunks[index] = append([]byte(nil), data...)
	b.uploadMu.Unlock()
	_ = writeFrame(conn, frame.SeqID, protocol.TypeArtifactChunkPutResp, encodeUploadChunkResp(0, ""))
}

func (b *bridge) handleUploadFinish(ctx context.Context, conn net.Conn, frame *protocol.Frame) {
	token := fieldString(frame.Payload, 1)
	b.uploadMu.Lock()
	upload := b.uploads[token]
	delete(b.uploads, token)
	b.uploadMu.Unlock()
	if upload == nil {
		_ = writeFrame(conn, frame.SeqID, protocol.TypeArtifactPutFinishResp,
			encodeUploadFinishResp("", "", 0, 2, "unknown upload_token"))
		return
	}
	var buf bytes.Buffer
	for index := 0; index < len(upload.chunks); index++ {
		chunk, ok := upload.chunks[index]
		if !ok {
			_ = writeFrame(conn, frame.SeqID, protocol.TypeArtifactPutFinishResp,
				encodeUploadFinishResp("", "", 0, 4, "missing chunk"))
			return
		}
		buf.Write(chunk)
	}
	if int64(buf.Len()) != upload.totalSize {
		_ = writeFrame(conn, frame.SeqID, protocol.TypeArtifactPutFinishResp,
			encodeUploadFinishResp("", "", 0, 4, "size mismatch"))
		return
	}
	name := upload.source
	if name == "" {
		name = "agent-file"
	}
	artifact, err := artifactsvc.NewService().Save(ctx, &model.User{Username: "legacy-tcp-agent"},
		name, name, "application/octet-stream", bytes.NewReader(buf.Bytes()), int64(buf.Len()))
	if err != nil {
		_ = writeFrame(conn, frame.SeqID, protocol.TypeArtifactPutFinishResp,
			encodeUploadFinishResp("", "", 0, 5, err.Error()))
		return
	}
	if upload.declaredMD5 != "" && !strings.EqualFold(upload.declaredMD5, artifact.MD5) {
		_ = artifactsvc.NewService().Delete(ctx, artifact.ID)
		_ = writeFrame(conn, frame.SeqID, protocol.TypeArtifactPutFinishResp,
			encodeUploadFinishResp("", artifact.MD5, artifact.Size, 1, "md5 mismatch"))
		return
	}
	_ = writeFrame(conn, frame.SeqID, protocol.TypeArtifactPutFinishResp,
		encodeUploadFinishResp(strconv.FormatUint(artifact.ID, 10), artifact.MD5, artifact.Size, 0, ""))
}

func legacyUploadToken() string {
	buf := make([]byte, 18)
	_, _ = rand.Read(buf)
	return "lup_" + hex.EncodeToString(buf)
}

func encodeUploadMetaResp(token string, code int, errMsg string) []byte {
	var out []byte
	if token != "" {
		out = appendString(out, 1, token)
	}
	out = protowire.AppendTag(out, 2, protowire.VarintType)
	out = protowire.AppendVarint(out, uint64(code))
	if errMsg != "" {
		out = appendString(out, 3, errMsg)
	}
	return out
}

func encodeUploadChunkResp(code int, errMsg string) []byte {
	out := protowire.AppendTag(nil, 1, protowire.VarintType)
	out = protowire.AppendVarint(out, uint64(code))
	if errMsg != "" {
		out = appendString(out, 2, errMsg)
	}
	return out
}

func encodeUploadFinishResp(artifactID, md5 string, size int64, code int, errMsg string) []byte {
	var out []byte
	if artifactID != "" {
		out = appendString(out, 1, artifactID)
	}
	if md5 != "" {
		out = appendString(out, 2, md5)
	}
	out = protowire.AppendTag(out, 3, protowire.VarintType)
	out = protowire.AppendVarint(out, uint64(size))
	out = protowire.AppendTag(out, 4, protowire.VarintType)
	out = protowire.AppendVarint(out, uint64(code))
	if errMsg != "" {
		out = appendString(out, 5, errMsg)
	}
	return out
}
