package taskmysql

import (
	"context"
	"errors"
	"fmt"
	"time"

	"gorm.io/gorm/clause"

	inboxapp "cityflow/app/task/application/inbox"
	"cityflow/app/task/domain/inbox"
	platformmysql "cityflow/internal/platform/mysql"
)

const inboxTable = "task_notifications"

// InboxStore persists Task's in-app inbox. It lives in the task schema on
// purpose: a message is a projection of a task event, not a separate domain.
type InboxStore struct{ Store *Store }

func NewInbox(db *platformmysql.DB) InboxStore { return InboxStore{Store: New(db)} }

var _ inboxapp.Store = (*InboxStore)(nil)

type inboxRecord struct {
	ID         string     `gorm:"column:id;primaryKey"`
	UserID     string     `gorm:"column:user_id"`
	Kind       string     `gorm:"column:kind"`
	Title      string     `gorm:"column:title"`
	Body       string     `gorm:"column:body"`
	TaskID     *string    `gorm:"column:task_id"`
	EventID    string     `gorm:"column:event_id"`
	OccurredAt time.Time  `gorm:"column:occurred_at"`
	ReadAt     *time.Time `gorm:"column:read_at"`
	CreatedAt  time.Time  `gorm:"column:created_at"`
}

func (inboxRecord) TableName() string { return inboxTable }

// List reads one keyset page ordered by (occurred_at, id) descending. The
// adapter fetches limit rows; the service asks for limit+1 to know whether a
// next page exists.
func (s *InboxStore) List(ctx context.Context, userID string, unreadOnly bool, before time.Time, beforeID string, limit int) ([]*inbox.Notification, error) {
	var records []inboxRecord
	query := s.Store.db.ORM.WithContext(ctx).Model(&inboxRecord{}).Where("user_id = ?", userID)
	if unreadOnly {
		query = query.Where("read_at IS NULL")
	}
	if !before.IsZero() && beforeID != "" {
		query = query.Where("(occurred_at < ? OR (occurred_at = ? AND id < ?))", before, before, beforeID)
	}
	if err := query.Order("occurred_at DESC").Order("id DESC").Limit(limit).Find(&records).Error; err != nil {
		return nil, fmt.Errorf("list task notifications: %w", err)
	}
	out := make([]*inbox.Notification, 0, len(records))
	for _, record := range records {
		out = append(out, fromInboxRecord(record))
	}
	return out, nil
}

func (s *InboxStore) Unread(ctx context.Context, userID string) (int, error) {
	var count int64
	if err := s.Store.db.ORM.WithContext(ctx).Model(&inboxRecord{}).
		Where("user_id = ? AND read_at IS NULL", userID).Count(&count).Error; err != nil {
		return 0, fmt.Errorf("count unread task notifications: %w", err)
	}
	return int(count), nil
}

func (s *InboxStore) MarkRead(ctx context.Context, userID string, ids []string, all bool) (int64, error) {
	query := s.Store.db.ORM.WithContext(ctx).Model(&inboxRecord{}).
		Where("user_id = ? AND read_at IS NULL", userID)
	if !all {
		if len(ids) == 0 {
			return 0, nil
		}
		query = query.Where("id IN ?", ids)
	}
	result := query.Update("read_at", time.Now().UTC())
	if result.Error != nil {
		return 0, fmt.Errorf("mark task notifications read: %w", result.Error)
	}
	return result.RowsAffected, nil
}

func (s *InboxStore) Create(ctx context.Context, item *inbox.Notification) error {
	if item == nil {
		return errors.New("task notification is nil")
	}
	if err := item.Validate(); err != nil {
		return err
	}
	if item.ID == "" {
		id, err := newUUID()
		if err != nil {
			return fmt.Errorf("generate task notification id: %w", err)
		}
		item.ID = id
	}
	if item.CreatedAt.IsZero() {
		item.CreatedAt = time.Now().UTC()
	}
	record := inboxRecord{
		ID: item.ID, UserID: item.UserID, Kind: item.Kind, Title: item.Title, Body: item.Body,
		TaskID: optionalString(item.TaskID), EventID: item.EventID,
		OccurredAt: item.OccurredAt.UTC(), ReadAt: item.ReadAt, CreatedAt: item.CreatedAt.UTC(),
	}
	// MySQL: ON DUPLICATE KEY UPDATE id = id. A replay of the same event for the
	// same user is dropped instead of surfacing twice.
	if err := s.Store.db.ORM.WithContext(ctx).Clauses(clause.OnConflict{DoNothing: true}).Create(&record).Error; err != nil {
		return fmt.Errorf("insert task notification: %w", err)
	}
	return nil
}

// Purge deletes messages past their retention window. Read messages use the
// shorter window; created_at is fine here because retention is wall-clock, not
// product ordering.
func (s *InboxStore) Purge(ctx context.Context, readBefore, unreadBefore time.Time, limit int) (int64, error) {
	if limit <= 0 || limit > 10000 {
		limit = 1000
	}
	result := s.Store.db.ORM.WithContext(ctx).Exec(
		"DELETE FROM "+inboxTable+" WHERE (read_at IS NOT NULL AND read_at < ?) OR (read_at IS NULL AND created_at < ?) LIMIT ?",
		readBefore, unreadBefore, limit,
	)
	if result.Error != nil {
		return 0, fmt.Errorf("purge task notifications: %w", result.Error)
	}
	return result.RowsAffected, nil
}

func fromInboxRecord(record inboxRecord) *inbox.Notification {
	return &inbox.Notification{
		ID: record.ID, UserID: record.UserID, Kind: record.Kind, Title: record.Title, Body: record.Body,
		TaskID: stringValue(record.TaskID), EventID: record.EventID,
		OccurredAt: record.OccurredAt, ReadAt: record.ReadAt, CreatedAt: record.CreatedAt,
	}
}
