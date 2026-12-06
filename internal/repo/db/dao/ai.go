package dao

import (
	"context"

	"gorm.io/gorm"

	"github.com/yi-nology/manage-service/internal/repo/db"
	"github.com/yi-nology/manage-service/internal/repo/db/model"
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
