package dao

import (
	"context"
	"time"

	"github.com/tuxbuddy/manage-service/internal/repo/db/model"
)

// EventReceipt is intentionally independent of the raw event and receiver.
// Never select the payload, last error, destination URL or signing secret.
type EventReceipt struct {
	ID             uint64     `json:"id"`
	ProjectID      uint64     `json:"project_id"`
	SubscriptionID uint64     `json:"subscription_id"`
	EventType      string     `json:"event_type"`
	Status         string     `json:"status"`
	Attempts       int        `json:"attempts"`
	LastStatus     int        `json:"last_status"`
	UpdatedAt      time.Time  `json:"updated_at"`
	DeliveredAt    *time.Time `json:"delivered_at,omitempty"`
}

type EventReceiptPage struct {
	Items      []EventReceipt `json:"items"`
	NextBefore uint64         `json:"next_before,omitempty"`
}

func (r *EventRepository) ProjectReceipts(ctx context.Context, project, before uint64, status string) (*EventReceiptPage, error) {
	const pageSize = 10
	q := r.db.WithContext(ctx).Model(&model.EventDelivery{}).
		Select("id, project_id, subscription_id, event_type, status, attempts, last_status, updated_at, delivered_at").
		Where("project_id = ?", project)
	if before > 0 {
		q = q.Where("id < ?", before)
	}
	if status != "" {
		q = q.Where("status = ?", status)
	}
	out := &EventReceiptPage{Items: make([]EventReceipt, 0, pageSize+1)}
	if err := q.Order("id DESC").Limit(pageSize + 1).Find(&out.Items).Error; err != nil {
		return nil, err
	}
	if len(out.Items) > pageSize {
		out.Items = out.Items[:pageSize]
		out.NextBefore = out.Items[pageSize-1].ID
	}
	return out, nil
}
