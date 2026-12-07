package dao

import (
	"context"
	"time"

	"gorm.io/gorm"

	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// AIRepository 智能助手会话与消息。
type AIRepository struct {
	db *gorm.DB
}

func NewAIRepository() *AIRepository {
	return &AIRepository{db: db.GetDB()}
}

func (r *AIRepository) CreateSession(ctx context.Context, session *model.AISession) error {
	return r.db.WithContext(ctx).Create(session).Error
}

func (r *AIRepository) GetSession(ctx context.Context, id uint64) (*model.AISession, error) {
	var session model.AISession
	if err := r.db.WithContext(ctx).First(&session, id).Error; err != nil {
		return nil, err
	}
	return &session, nil
}

func (r *AIRepository) ListSessions(ctx context.Context, userID uint64) ([]*model.AISession, error) {
	var rows []*model.AISession
	err := r.db.WithContext(ctx).Where("user_id = ?", userID).Order("updated_at DESC").Limit(100).Find(&rows).Error
	return rows, err
}

func (r *AIRepository) SearchSessions(ctx context.Context, userID uint64, keyword string) ([]*model.AISession, error) {
	var rows []*model.AISession
	like := "%" + keyword + "%"
	err := r.db.WithContext(ctx).Where("user_id = ? AND title LIKE ?", userID, like).
		Order("updated_at DESC").Limit(100).Find(&rows).Error
	return rows, err
}

func (r *AIRepository) DeleteSession(ctx context.Context, id uint64) error {
	return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Where("session_id = ?", id).Delete(&model.AIAttachment{}).Error; err != nil {
			return err
		}
		if err := tx.Where("session_id = ?", id).Delete(&model.AIMessage{}).Error; err != nil {
			return err
		}
		return tx.Delete(&model.AISession{}, id).Error
	})
}

func (r *AIRepository) TouchSession(ctx context.Context, id uint64) error {
	return r.db.WithContext(ctx).Model(&model.AISession{}).Where("id = ?", id).
		Update("updated_at", gorm.Expr("CURRENT_TIMESTAMP")).Error
}

func (r *AIRepository) AppendMessage(ctx context.Context, message *model.AIMessage) error {
	return r.db.WithContext(ctx).Create(message).Error
}

func (r *AIRepository) ListMessages(ctx context.Context, sessionID uint64) ([]*model.AIMessage, error) {
	var rows []*model.AIMessage
	err := r.db.WithContext(ctx).Where("session_id = ?", sessionID).Order("id ASC").Find(&rows).Error
	return rows, err
}

// CreateAttachment 落库附件元数据。
func (r *AIRepository) CreateAttachment(ctx context.Context, row *model.AIAttachment) error {
	return r.db.WithContext(ctx).Create(row).Error
}

// GetAttachment 按 ID 取附件。
func (r *AIRepository) GetAttachment(ctx context.Context, id uint64) (*model.AIAttachment, error) {
	var row model.AIAttachment
	if err := r.db.WithContext(ctx).First(&row, id).Error; err != nil {
		return nil, err
	}
	return &row, nil
}

// ListSessionAttachments 列出会话下全部附件。
func (r *AIRepository) ListSessionAttachments(ctx context.Context,
	sessionID uint64,
) ([]*model.AIAttachment, error) {
	var rows []*model.AIAttachment
	err := r.db.WithContext(ctx).Where("session_id = ?", sessionID).
		Order("id ASC").Find(&rows).Error
	return rows, err
}

// BindAttachments 把一批未绑定的附件挂到消息上；返回实际绑定的数量。
func (r *AIRepository) BindAttachments(ctx context.Context, sessionID, messageID uint64,
	ids []uint64,
) (int64, error) {
	if len(ids) == 0 {
		return 0, nil
	}
	result := r.db.WithContext(ctx).Model(&model.AIAttachment{}).
		Where("session_id = ? AND message_id = 0 AND id IN ?", sessionID, ids).
		Update("message_id", messageID)
	return result.RowsAffected, result.Error
}

// DeleteAttachment 删除附件元数据并返回被删除的行（用于清理磁盘文件）。
func (r *AIRepository) DeleteAttachment(ctx context.Context, id uint64) (*model.AIAttachment, error) {
	row, err := r.GetAttachment(ctx, id)
	if err != nil {
		return nil, err
	}
	if err := r.db.WithContext(ctx).Delete(&model.AIAttachment{}, id).Error; err != nil {
		return nil, err
	}
	return row, nil
}

// ListAttachmentsByMessage 按消息批量取附件，供会话详情渲染。
func (r *AIRepository) ListAttachmentsByMessage(ctx context.Context, sessionID uint64,
	messageIDs []uint64,
) ([]*model.AIAttachment, error) {
	if len(messageIDs) == 0 {
		return nil, nil
	}
	var rows []*model.AIAttachment
	err := r.db.WithContext(ctx).Where("session_id = ? AND message_id IN ?", sessionID, messageIDs).
		Order("id ASC").Find(&rows).Error
	return rows, err
}

// ListExpiredUnbound 返回超过 TTL 仍未发送的附件，用于清理孤儿文件。
func (r *AIRepository) ListExpiredUnbound(ctx context.Context,
	cutoff time.Time,
) ([]*model.AIAttachment, error) {
	var rows []*model.AIAttachment
	err := r.db.WithContext(ctx).Where("message_id = 0 AND created_at < ?", cutoff).
		Limit(5000).Find(&rows).Error
	return rows, err
}

// DeleteSessionAttachments 删除会话附件行并返回原行，用于会话删除时清理文件。
func (r *AIRepository) DeleteSessionAttachments(ctx context.Context,
	sessionID uint64,
) ([]*model.AIAttachment, error) {
	rows, err := r.ListSessionAttachments(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, nil
	}
	if err := r.db.WithContext(ctx).Where("session_id = ?", sessionID).
		Delete(&model.AIAttachment{}).Error; err != nil {
		return nil, err
	}
	return rows, nil
}
