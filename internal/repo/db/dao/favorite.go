package dao

import (
	"context"

	"gorm.io/gorm"

	"github.com/tuxbuddy/manage-service/internal/repo/db"
	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

type FavoriteRepository struct{ db *gorm.DB }

func NewFavoriteRepository() *FavoriteRepository { return &FavoriteRepository{db: db.GetDB()} }

func (r *FavoriteRepository) Upsert(ctx context.Context, favorite *model.UserFavorite) error {
	return r.db.WithContext(ctx).Where("user_id = ? AND page_key = ?", favorite.UserID, favorite.PageKey).
		Assign("value_json", favorite.ValueJSON).FirstOrCreate(favorite).Error
}

func (r *FavoriteRepository) List(ctx context.Context, userID uint64) ([]*model.UserFavorite, error) {
	var rows []*model.UserFavorite
	err := r.db.WithContext(ctx).Where("user_id = ?", userID).Order("page_key ASC").Find(&rows).Error
	return rows, err
}

func (r *FavoriteRepository) Delete(ctx context.Context, userID uint64, pageKey string) error {
	return r.db.WithContext(ctx).Where("user_id = ? AND page_key = ?", userID, pageKey).
		Delete(&model.UserFavorite{}).Error
}

func (r *FavoriteRepository) DeleteAllFor(ctx context.Context, userID uint64) (int64, error) {
	result := r.db.WithContext(ctx).Where("user_id = ?", userID).Delete(&model.UserFavorite{})
	return result.RowsAffected, result.Error
}
