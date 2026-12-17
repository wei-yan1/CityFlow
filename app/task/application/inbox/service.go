// Package inbox is the application layer of Task's in-app inbox. Reads are
// synchronous (list, unread badge, mark read); writes come from the task outbox
// through the task.inbox consumer, so a notification failure never rolls back a
// task state change.
package inbox

import (
	"context"
	"fmt"
	"strings"
	"time"

	inboxdomain "cityflow/app/task/domain/inbox"
	"cityflow/internal/common/domain"
)

const (
	defaultLimit = 20
	maxLimit     = 100
	// A single mark-read call is bounded so one request cannot build an
	// unbounded IN list against MySQL.
	maxMarkReadIDs = 200
)

// Store is the persistence port; MySQL implements it.
type Store interface {
	List(ctx context.Context, userID string, unreadOnly bool, before time.Time, beforeID string, limit int) ([]*inboxdomain.Notification, error)
	Unread(ctx context.Context, userID string) (int, error)
	MarkRead(ctx context.Context, userID string, ids []string, all bool) (int64, error)
	Create(ctx context.Context, item *inboxdomain.Notification) error
	Purge(ctx context.Context, readBefore, unreadBefore time.Time, limit int) (int64, error)
}

// Service is the inbox module's public surface. RPC logic and the event
// consumer share it, so the cache is invalidated on both paths.
type Service struct {
	store Store
	cache *unreadCache
}

func New(store Store, cacheEntries int) *Service {
	return &Service{store: store, cache: newUnreadCache(cacheEntries, unreadCacheTTL, time.Now)}
}

// Item is one message as returned to the Gateway. Times are Unix milliseconds
// because the HTTP contract is JSON, not protobuf Timestamp.
type Item struct {
	ID           string `json:"id"`
	Kind         string `json:"kind"`
	Title        string `json:"title"`
	Body         string `json:"body"`
	TaskID       string `json:"task_id,omitempty"`
	Read         bool   `json:"read"`
	OccurredAtMS int64  `json:"occurred_at_ms"`
	CreatedAtMS  int64  `json:"created_at_ms"`
	ReadAtMS     *int64 `json:"read_at_ms,omitempty"`
}

// ListResult is the list response body. NextCursor is empty on the last page.
type ListResult struct {
	Notifications []Item `json:"notifications"`
	Unread        int    `json:"unread"`
	Limit         int    `json:"limit"`
	NextCursor    string `json:"next_cursor,omitempty"`
}

// MarkResult reports how many rows changed and the badge afterwards.
type MarkResult struct {
	Updated int `json:"updated"`
	Unread  int `json:"unread"`
}

// List returns one page ordered by (occurred_at, id) descending. The cursor is
// the keyset of the last row, so pages stay stable even while new messages
// arrive. Replayed events do not shift the page: rows are deduplicated by
// (event_id, user_id) and ordering uses the immutable occurred_at.
func (s *Service) List(ctx context.Context, userID string, unreadOnly bool, cursor string, limit int) (*ListResult, error) {
	userID = strings.TrimSpace(userID)
	if userID == "" {
		return nil, fmt.Errorf("%w: user id is required", domain.ErrInvalidRequest)
	}
	limit = normalizeLimit(limit)
	before, beforeID, err := inboxdomain.DecodeCursor(cursor)
	if err != nil {
		return nil, err
	}
	rows, err := s.store.List(ctx, userID, unreadOnly, before, beforeID, limit+1)
	if err != nil {
		return nil, err
	}
	result := &ListResult{Notifications: make([]Item, 0, limit), Limit: limit}
	if len(rows) > limit {
		rows = rows[:limit]
		last := rows[len(rows)-1]
		result.NextCursor = inboxdomain.EncodeCursor(last.OccurredAt, last.ID)
	}
	for _, row := range rows {
		result.Notifications = append(result.Notifications, toItem(row))
	}
	unread, err := s.Unread(ctx, userID)
	if err != nil {
		return nil, err
	}
	result.Unread = unread
	return result, nil
}

// Unread is the badge count, cached for one second per instance.
func (s *Service) Unread(ctx context.Context, userID string) (int, error) {
	userID = strings.TrimSpace(userID)
	if userID == "" {
		return 0, fmt.Errorf("%w: user id is required", domain.ErrInvalidRequest)
	}
	if count, ok := s.cache.Get(userID); ok {
		return count, nil
	}
	count, err := s.store.Unread(ctx, userID)
	if err != nil {
		return 0, err
	}
	s.cache.Set(userID, count)
	return count, nil
}

// MarkRead marks the given messages read, or every unread message when all is
// true. Marking an already-read id is a no-op, which keeps retries safe.
func (s *Service) MarkRead(ctx context.Context, userID string, ids []string, all bool) (*MarkResult, error) {
	userID = strings.TrimSpace(userID)
	if userID == "" {
		return nil, fmt.Errorf("%w: user id is required", domain.ErrInvalidRequest)
	}
	clean := make([]string, 0, len(ids))
	seen := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		id = strings.TrimSpace(id)
		if id == "" {
			continue
		}
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		clean = append(clean, id)
	}
	if !all && len(clean) == 0 {
		unread, err := s.Unread(ctx, userID)
		if err != nil {
			return nil, err
		}
		return &MarkResult{Unread: unread}, nil
	}
	if len(clean) > maxMarkReadIDs {
		return nil, fmt.Errorf("%w: 一次最多标记 %d 条消息", domain.ErrInvalidRequest, maxMarkReadIDs)
	}
	updated, err := s.store.MarkRead(ctx, userID, clean, all)
	if err != nil {
		return nil, err
	}
	s.cache.Delete(userID)
	unread, err := s.Unread(ctx, userID)
	if err != nil {
		return nil, err
	}
	return &MarkResult{Updated: int(updated), Unread: unread}, nil
}

// TaskEvent is the subset of a task.* payload the inbox needs.
type TaskEvent struct {
	EventID    string
	Type       string
	OccurredAt time.Time
	EntityID   string
	TaskID     string
	UserID     string
	CreatedBy  string
	Title      string
}

// Ingest writes one message for one event. It is safe under at-least-once
// delivery: the (event_id, user_id) unique key makes a replay a no-op, and the
// message keeps the event's own occurred_at so ordering survives replays.
func (s *Service) Ingest(ctx context.Context, event TaskEvent) error {
	kind, title, body, ok := inboxdomain.Render(event.Type, event.Title)
	if !ok {
		return nil
	}
	userID := firstNonEmpty(event.CreatedBy, event.UserID)
	taskID := firstNonEmpty(event.TaskID, event.EntityID)
	if userID == "" || taskID == "" {
		// Nothing addressable in this event; drop it instead of retrying forever.
		return nil
	}
	item := &inboxdomain.Notification{
		UserID: userID, Kind: kind, Title: title, Body: body,
		TaskID: taskID, EventID: event.EventID, OccurredAt: event.OccurredAt.UTC(),
	}
	// A message without event id or occurred_at would break dedup and ordering;
	// surface it as an error so the broker retries and eventually dead-letters it
	// instead of writing a half-valid row.
	if err := item.Validate(); err != nil {
		return err
	}
	if err := s.store.Create(ctx, item); err != nil {
		return err
	}
	s.cache.Delete(userID)
	return nil
}

// PurgeRetention deletes read messages after the shorter window and unread
// messages after the longer one. Both windows come from configuration.
func (s *Service) PurgeRetention(ctx context.Context, readRetention, unreadRetention time.Duration, batch, maxPasses int) (int64, error) {
	if readRetention <= 0 || unreadRetention <= 0 {
		return 0, fmt.Errorf("inbox retention must be positive")
	}
	if batch <= 0 {
		batch = 1000
	}
	if maxPasses <= 0 {
		maxPasses = 5
	}
	now := time.Now().UTC()
	readBefore := now.Add(-readRetention)
	unreadBefore := now.Add(-unreadRetention)
	var total int64
	for pass := 0; pass < maxPasses; pass++ {
		if err := ctx.Err(); err != nil {
			return total, err
		}
		deleted, err := s.store.Purge(ctx, readBefore, unreadBefore, batch)
		if err != nil {
			return total, err
		}
		total += deleted
		if deleted < int64(batch) {
			break
		}
	}
	return total, nil
}

func toItem(row *inboxdomain.Notification) Item {
	item := Item{
		ID: row.ID, Kind: row.Kind, Title: row.Title, Body: row.Body, TaskID: row.TaskID,
		Read: row.Read(), OccurredAtMS: row.OccurredAt.UnixMilli(), CreatedAtMS: row.CreatedAt.UnixMilli(),
	}
	if row.ReadAt != nil {
		ms := row.ReadAt.UnixMilli()
		item.ReadAtMS = &ms
	}
	return item
}

func normalizeLimit(limit int) int {
	if limit <= 0 {
		return defaultLimit
	}
	if limit > maxLimit {
		return maxLimit
	}
	return limit
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if trimmed := strings.TrimSpace(value); trimmed != "" {
			return trimmed
		}
	}
	return ""
}
