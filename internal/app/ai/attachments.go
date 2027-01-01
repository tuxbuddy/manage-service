package ai

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/oekit/authx/uidgen"
	"github.com/oekit/pkg/encoding"
	"github.com/tuxbuddy/manage-service/internal/pkg/blob"
	apperrors "github.com/tuxbuddy/manage-service/internal/pkg/errors"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
	"gorm.io/gorm"
)

// attachments.go — AI 会话附件：上传/下载/删除、过期清扫、聊天注入与 docx/pdf 抽文本。

func (s *Service) ListAttachments(ctx context.Context, user *model.User,
	sessionID uint64,
) ([]*AttachmentView, error) {
	if _, err := s.loadSession(ctx, user, sessionID); err != nil {
		return nil, err
	}
	rows, err := s.repo.ListSessionAttachments(ctx, sessionID)
	if err != nil {
		return nil, apperrors.Wrap(apperrors.CodeDBError, "list attachments failed", err)
	}
	out := make([]*AttachmentView, 0, len(rows))
	for _, row := range rows {
		out = append(out, toAttachmentView(row))
	}
	return out, nil
}

// UploadAttachment 接收会话附件：限制大小、计算 SHA256、落盘并写元数据。
func (s *Service) UploadAttachment(ctx context.Context, user *model.User, sessionID uint64,
	filename, mimeType string, size int64, reader io.Reader,
) (*AttachmentView, error) {
	if _, err := s.loadSession(ctx, user, sessionID); err != nil {
		return nil, err
	}
	filename = sanitizeAttachmentName(filename)
	if filename == "" {
		return nil, apperrors.BadRequest("filename is required")
	}
	if size > s.maxAttachmentSize {
		return nil, apperrors.BadRequest(fmt.Sprintf("attachment exceeds %d bytes", s.maxAttachmentSize))
	}
	dir := filepath.Join(s.attachmentDir, fmt.Sprintf("%d", sessionID))
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return nil, apperrors.Wrap(apperrors.CodeInternalError, "create attachment dir failed", err)
	}
	tmp, err := os.CreateTemp(dir, ".upload-*")
	if err != nil {
		return nil, apperrors.Wrap(apperrors.CodeInternalError, "create attachment file failed", err)
	}
	tmpPath := tmp.Name()
	defer func() { _ = os.Remove(tmpPath) }()

	src := encoding.NewHashingSHA256Reader(io.LimitReader(reader, s.maxAttachmentSize+1))
	written, err := io.Copy(tmp, src)
	closeErr := tmp.Close()
	if err != nil {
		return nil, apperrors.Wrap(apperrors.CodeInternalError, "write attachment failed", err)
	}
	if closeErr != nil {
		return nil, apperrors.Wrap(apperrors.CodeInternalError, "close attachment failed", closeErr)
	}
	if written > s.maxAttachmentSize {
		return nil, apperrors.BadRequest(fmt.Sprintf("attachment exceeds %d bytes", s.maxAttachmentSize))
	}
	token, err := randomHex(8)
	if err != nil {
		return nil, apperrors.Wrap(apperrors.CodeInternalError, "generate attachment id failed", err)
	}
	finalRef := s.space.Ref(fmt.Sprintf("%d/%s-%s", sessionID, token, filename))
	if strings.TrimSpace(mimeType) == "" || mimeType == "application/octet-stream" {
		if detected := detectAttachmentMIME(tmpPath, filename); detected != "" {
			mimeType = detected
		}
	}
	// 落存储：local 是原子改名加写穿复制，s3 是上传后删本地临时文件。
	if err := blob.PutFile(ctx, finalRef, tmpPath); err != nil {
		return nil, apperrors.Wrap(apperrors.CodeInternalError, "store attachment failed", err)
	}
	row := &model.AIAttachment{
		SessionID: sessionID, UserID: user.ID, Filename: filename, MIME: mimeType,
		Size: written, SHA256: src.Sum(), StoragePath: finalRef,
		CreatedAt: time.Now().UTC(),
	}
	if err := s.repo.CreateAttachment(ctx, row); err != nil {
		_ = blob.Delete(context.Background(), finalRef)
		return nil, apperrors.Wrap(apperrors.CodeDBError, "save attachment failed", err)
	}
	// 兜底清理由 bootstrap 的 RunAttachmentSweeper 每小时执行；
	// 此前每次上传再起一个 goroutine 扫库，纯属重复开销。
	return toAttachmentView(row), nil
}

// SweepExpiredAttachments 清理超过 TTL 仍未发送的附件；返回清理数量。
func (s *Service) SweepExpiredAttachments(ctx context.Context) (int, error) {
	cutoff := time.Now().UTC().Add(-s.attachmentTTL)
	rows, err := s.repo.ListExpiredUnbound(ctx, cutoff)
	if err != nil {
		return 0, apperrors.Wrap(apperrors.CodeDBError, "list expired attachments failed", err)
	}
	removed := 0
	for _, row := range rows {
		if _, err := s.repo.DeleteAttachment(ctx, row.ID); err != nil {
			continue
		}
		_ = blob.Delete(ctx, row.StoragePath)
		removed++
	}
	return removed, nil
}

func (s *Service) sweepExpiredAttachments(ctx context.Context) {
	_, _ = s.SweepExpiredAttachments(ctx)
}

// RunAttachmentSweeper 周期性清理未发送附件；由 bootstrap 在后台启动。
func (s *Service) RunAttachmentSweeper(ctx context.Context) {
	ticker := time.NewTicker(time.Hour)
	defer ticker.Stop()
	s.sweepExpiredAttachments(ctx)
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.sweepExpiredAttachments(ctx)
		}
	}
}

// GetAttachment 返回附件元数据并校验会话归属，供下载使用。
func (s *Service) GetAttachment(ctx context.Context, user *model.User,
	attachmentID uint64,
) (*model.AIAttachment, error) {
	row, err := s.repo.GetAttachment(ctx, attachmentID)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, apperrors.NotFound("attachment not found")
		}
		return nil, apperrors.Wrap(apperrors.CodeDBError, "load attachment failed", err)
	}
	if _, err := s.loadSession(ctx, user, row.SessionID); err != nil {
		return nil, err
	}
	return row, nil
}

// DeleteAttachment 删除附件元数据与磁盘文件。
func (s *Service) DeleteAttachment(ctx context.Context, user *model.User, attachmentID uint64) error {
	row, err := s.GetAttachment(ctx, user, attachmentID)
	if err != nil {
		return err
	}
	if _, err := s.repo.DeleteAttachment(ctx, attachmentID); err != nil {
		return apperrors.Wrap(apperrors.CodeDBError, "delete attachment failed", err)
	}
	_ = blob.Delete(ctx, row.StoragePath)
	return nil
}

func (s *Service) attachmentsForChat(ctx context.Context, sessionID uint64,
	attachmentIDs []uint64,
) ([]*model.AIAttachment, error) {
	if len(attachmentIDs) == 0 {
		return nil, nil
	}
	if len(attachmentIDs) > s.maxAttachments {
		return nil, apperrors.BadRequest(fmt.Sprintf("at most %d attachments per message", s.maxAttachments))
	}
	seen := make(map[uint64]bool, len(attachmentIDs))
	out := make([]*model.AIAttachment, 0, len(attachmentIDs))
	for _, id := range attachmentIDs {
		if seen[id] {
			continue
		}
		seen[id] = true
		row, err := s.repo.GetAttachment(ctx, id)
		if err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return nil, apperrors.BadRequest(fmt.Sprintf("attachment %d not found", id))
			}
			return nil, apperrors.Wrap(apperrors.CodeDBError, "load attachment failed", err)
		}
		if row.SessionID != sessionID {
			return nil, apperrors.BadRequest(fmt.Sprintf("attachment %d does not belong to this session", id))
		}
		if row.MessageID != 0 {
			return nil, apperrors.BadRequest(fmt.Sprintf("attachment %d was already sent", id))
		}
		out = append(out, row)
	}
	return out, nil
}

func toAttachmentView(row *model.AIAttachment) *AttachmentView {
	return &AttachmentView{ID: row.ID, SessionID: row.SessionID, MessageID: row.MessageID,
		Filename: row.Filename, MIME: row.MIME, Size: row.Size, SHA256: row.SHA256,
		CreatedAt: row.CreatedAt}
}

func randomHex(bytesCount int) (string, error) {
	return uidgen.RandomHexE(bytesCount)
}

// sanitizeAttachmentName 只保留文件名本体，去掉目录与控制字符，并限制长度。
func sanitizeAttachmentName(raw string) string {
	name := filepath.Base(strings.TrimSpace(raw))
	name = strings.Map(func(r rune) rune {
		if r < 32 || r == 127 {
			return -1
		}
		return r
	}, name)
	name = strings.TrimSpace(name)
	if name == "" || name == "." || name == ".." {
		return ""
	}
	runes := []rune(name)
	if len(runes) > 160 {
		name = string(runes[len(runes)-160:])
	}
	return name
}

func detectAttachmentMIME(path, filename string) string {
	if byExt := mime.TypeByExtension(strings.ToLower(filepath.Ext(filename))); byExt != "" {
		return byExt
	}
	file, err := os.Open(path)
	if err != nil {
		return "application/octet-stream"
	}
	defer func() { _ = file.Close() }()
	head := make([]byte, 512)
	n, _ := io.ReadFull(file, head)
	if n == 0 {
		return "application/octet-stream"
	}
	return http.DetectContentType(head[:n])
}

var textAttachmentExtensions = map[string]bool{
	".txt": true, ".log": true, ".md": true, ".json": true, ".yaml": true, ".yml": true,
	".csv": true, ".tsv": true, ".conf": true, ".cfg": true, ".ini": true, ".sh": true,
	".bash": true, ".zsh": true, ".py": true, ".go": true, ".js": true, ".ts": true,
	".service": true, ".xml": true, ".html": true, ".htm": true, ".sql": true, ".diff": true,
	".patch": true, ".toml": true, ".env": true, ".properties": true,
}

func isTextAttachment(row *model.AIAttachment) bool {
	mimeType := strings.ToLower(row.MIME)
	if strings.HasPrefix(mimeType, "text/") {
		return true
	}
	switch mimeType {
	case "application/json", "application/xml", "application/yaml", "application/x-yaml",
		"application/x-sh", "application/toml":
		return true
	}
	return textAttachmentExtensions[strings.ToLower(filepath.Ext(row.Filename))]
}

// attachmentContext 把附件内容转成注入模型的文本块；二进制或超限时给出说明。
func (s *Service) attachmentContext(row *model.AIAttachment) string {
	header := fmt.Sprintf("\n\n[附件：%s（%s，%d 字节，sha256=%s）]",
		row.Filename, row.MIME, row.Size, truncate(row.SHA256, 16))
	data, note := s.attachmentBytes(row)
	if note != "" {
		return header + "\n" + note
	}
	truncated := int64(len(data)) > s.attachmentText
	if truncated {
		data = truncateUTF8Bytes(data, s.attachmentText)
	}
	lang := strings.TrimPrefix(strings.ToLower(filepath.Ext(row.Filename)), ".")
	out := header + "\n```" + lang + "\n" + string(data) + "\n```"
	if truncated {
		out += fmt.Sprintf("\n（内容超过 %d 字节，已截断）", s.attachmentText)
	}
	return out
}

// attachmentBytes 读取可注入的文本；docx/pdf 做有限解析，其他二进制返回说明。
func (s *Service) attachmentBytes(row *model.AIAttachment) ([]byte, string) {
	switch strings.ToLower(filepath.Ext(row.Filename)) {
	case ".docx":
		raw, err := s.readAttachmentAll(row)
		if err != nil {
			return nil, "（附件读取失败）"
		}
		text, err := extractDocxText(raw, s.attachmentText)
		if err != nil {
			return nil, "（docx 解析失败： " + err.Error() + "）"
		}
		return text, ""
	case ".pdf":
		raw, err := s.readAttachmentAll(row)
		if err != nil {
			return nil, "（附件读取失败）"
		}
		text, err := extractPDFTextFromBytes(raw, s.attachmentText)
		if err != nil {
			return nil, "（PDF 解析失败： " + err.Error() + "）"
		}
		return text, ""
	}
	if !isTextAttachment(row) {
		if strings.HasPrefix(strings.ToLower(row.MIME), "image/") {
			return nil, "（图像附件未解析；请用文字描述图像内容）"
		}
		return nil, "（非文本附件，未解析内容）"
	}
	stream, _, err := blob.Open(context.Background(), row.StoragePath)
	if err != nil {
		return nil, "（附件读取失败）"
	}
	defer func() { _ = stream.Close() }()
	data, err := io.ReadAll(io.LimitReader(stream, s.attachmentText+1))
	if err != nil {
		return nil, "（附件读取失败）"
	}
	if bytes.IndexByte(data, 0) >= 0 {
		return nil, "（二进制内容，未解析）"
	}
	return data, ""
}

// readAttachmentAll 读整个附件内容（docx/pdf 解析需要完整字节；附件上限默认 20 MiB）。
func (s *Service) readAttachmentAll(row *model.AIAttachment) ([]byte, error) {
	stream, _, err := blob.Open(context.Background(), row.StoragePath)
	if err != nil {
		return nil, err
	}
	defer func() { _ = stream.Close() }()
	return io.ReadAll(io.LimitReader(stream, s.maxAttachmentSize+1))
}

// extractDocxText 读取 docx 的 word/document.xml，提取纯文本。
func extractDocxText(data []byte, limit int64) ([]byte, error) {
	archive, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return nil, err
	}
	for _, file := range archive.File {
		if file.Name != "word/document.xml" {
			continue
		}
		reader, err := file.Open()
		if err != nil {
			return nil, err
		}
		defer func() { _ = reader.Close() }()
		decoder := xml.NewDecoder(io.LimitReader(reader, limit*8))
		var builder strings.Builder
		for {
			token, err := decoder.Token()
			if err != nil {
				if errors.Is(err, io.EOF) {
					break
				}
				return nil, err
			}
			switch value := token.(type) {
			case xml.CharData:
				builder.Write(value)
			case xml.EndElement:
				if value.Name.Local == "p" {
					builder.WriteString("\n")
				}
				if int64(builder.Len()) >= limit*8 {
					return []byte(builder.String()), nil
				}
			}
		}
		return []byte(builder.String()), nil
	}
	return nil, errors.New("word/document.xml not found")
}

// truncateUTF8Bytes 按字节上限截断并回退到完整 rune 边界，避免把多字节
// 字符切成非法 UTF-8（注入模型与 JSON 序列化时会出现替换符）。
func truncateUTF8Bytes(data []byte, limit int64) []byte {
	if limit < 0 || int64(len(data)) <= limit {
		return data
	}
	cut := int(limit)
	for cut > 0 && !utf8.RuneStart(data[cut]) {
		cut--
	}
	return data[:cut]
}

// limitedOutput 只保留前 limit 字节，其余继续消费但不占内存。配合
// exec.Cmd.Stdout 使用时，os/exec 的拷贝 goroutine 会持续排空管道——
// 子进程不会因输出超过上限写满管道而阻塞到超时。
type limitedOutput struct {
	buf   bytes.Buffer
	limit int64
}

func (w *limitedOutput) Write(p []byte) (int, error) {
	if remain := w.limit - int64(w.buf.Len()); remain > 0 {
		if int64(len(p)) > remain {
			_, _ = w.buf.Write(p[:remain])
		} else {
			_, _ = w.buf.Write(p)
		}
	}
	return len(p), nil
}

// pdfExtractTimeout 单份 PDF 抽文本预算；超时会终止子进程并返回错误。
const pdfExtractTimeout = 20 * time.Second

// extractPDFText 优先调用系统 pdftotext；没有该工具时返回明确说明。
func extractPDFText(path string, limit int64) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), pdfExtractTimeout)
	defer cancel()
	return extractPDFTextContext(ctx, path, limit)
}

// extractPDFTextFromBytes 把附件字节落临时文件后交给 pdftotext（该工具只接受路径）。
func extractPDFTextFromBytes(data []byte, limit int64) ([]byte, error) {
	tmp, err := os.CreateTemp("", "manage-attachment-*.pdf")
	if err != nil {
		return nil, err
	}
	name := tmp.Name()
	defer func() { _ = os.Remove(name) }()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return nil, err
	}
	if err := tmp.Close(); err != nil {
		return nil, err
	}
	return extractPDFText(name, limit)
}

func extractPDFTextContext(ctx context.Context, path string, limit int64) ([]byte, error) {
	binary, err := exec.LookPath("pdftotext")
	if err != nil {
		return nil, errors.New("pdftotext is not installed")
	}
	command := exec.CommandContext(ctx, binary, "-layout", path, "-")
	out := &limitedOutput{limit: limit + 1}
	command.Stdout = out
	if err := command.Run(); err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, fmt.Errorf("pdftotext: %w", ctxErr)
		}
		return nil, err
	}
	return out.buf.Bytes(), nil
}
