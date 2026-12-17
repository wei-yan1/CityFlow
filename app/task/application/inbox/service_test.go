package inbox

import (
	"context"
	"sort"
	"testing"
	"time"

	inboxdomain "cityflow/app/task/domain/inbox"
)

type memoryStore struct {
	rows   []*inboxdomain.Notification
	unread int
	marked int64
}

func (m *memoryStore) List(_ context.Context, userID string, unreadOnly bool, before time.Time, beforeID string, limit int) ([]*inboxdomain.Notification, error) {
	out := make([]*inboxdomain.Notification, 0, len(m.rows))
	for _, row := range m.rows {
		if row.UserID != userID {
			continue
		}
		if unreadOnly && row.Read() {
			continue
		}
		if !before.IsZero() && beforeID != "" {
			if row.OccurredAt.After(before) {
				continue
			}
			if row.OccurredAt.Equal(before) && row.ID >= beforeID {
				continue
			}
		}
		out = append(out, row)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].OccurredAt.Equal(out[j].OccurredAt) {
			return out[i].ID > out[j].ID
		}
		return out[i].OccurredAt.After(out[j].OccurredAt)
	})
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (m *memoryStore) Unread(_ context.Context, userID string) (int, error) {
	count := 0
	for _, row := range m.rows {
		if row.UserID == userID && !row.Read() {
			count++
		}
	}
	m.unread = count
	return count, nil
}

func (m *memoryStore) MarkRead(_ context.Context, userID string, ids []string, all bool) (int64, error) {
	now := time.Now().UTC()
	var updated int64
	for _, row := range m.rows {
		if row.UserID != userID || row.Read() {
			continue
		}
		if !all && !contains(ids, row.ID) {
			continue
		}
		row.ReadAt = &now
		updated++
	}
	m.marked += updated
	return updated, nil
}

func (m *memoryStore) Create(_ context.Context, item *inboxdomain.Notification) error {
	for _, row := range m.rows {
		if row.EventID == item.EventID && row.UserID == item.UserID {
			return nil
		}
	}
	copied := *item
	m.rows = append(m.rows, &copied)
	return nil
}

func (m *memoryStore) Purge(_ context.Context, _, _ time.Time, _ int) (int64, error) { return 0, nil }

func contains(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}

func newRow(id, userID, eventID string, occurredAt time.Time) *inboxdomain.Notification {
	return &inboxdomain.Notification{
		ID: id, UserID: userID, EventID: eventID, Kind: inboxdomain.KindTaskCompleted,
		Title: "任务已完成", Body: "本次配送已完成。", TaskID: "task-1",
		OccurredAt: occurredAt, CreatedAt: occurredAt,
	}
}

func TestListPagesByOccurredAtCursor(t *testing.T) {
	base := time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC)
	store := &memoryStore{}
	store.rows = []*inboxdomain.Notification{
		newRow("a", "u1", "e1", base),
		newRow("b", "u1", "e2", base.Add(time.Minute)),
		newRow("c", "u1", "e3", base.Add(2*time.Minute)),
	}
	service := New(store, 16)

	first, err := service.List(context.Background(), "u1", false, "", 2)
	if err != nil {
		t.Fatalf("first page: %v", err)
	}
	if len(first.Notifications) != 2 || first.Notifications[0].ID != "c" || first.NextCursor == "" {
		t.Fatalf("unexpected first page: %+v", first)
	}
	second, err := service.List(context.Background(), "u1", false, first.NextCursor, 2)
	if err != nil {
		t.Fatalf("second page: %v", err)
	}
	if len(second.Notifications) != 1 || second.Notifications[0].ID != "a" {
		t.Fatalf("unexpected second page: %+v", second)
	}
	if second.NextCursor != "" {
		t.Fatalf("last page must not carry a cursor: %q", second.NextCursor)
	}
}

func TestIngestDeduplicatesReplays(t *testing.T) {
	store := &memoryStore{}
	service := New(store, 16)
	event := TaskEvent{
		EventID: "e1", Type: inboxdomain.EventTaskCreated, Title: "奶茶",
		OccurredAt: time.Now().UTC(), EntityID: "task-1", UserID: "u1",
	}
	for i := 0; i < 3; i++ {
		if err := service.Ingest(context.Background(), event); err != nil {
			t.Fatalf("ingest: %v", err)
		}
	}
	if len(store.rows) != 1 {
		t.Fatalf("replays must deduplicate by event id, got %d rows", len(store.rows))
	}
}

func TestIngestRejectsMissingOccurredAt(t *testing.T) {
	store := &memoryStore{}
	service := New(store, 16)
	err := service.Ingest(context.Background(), TaskEvent{
		EventID: "e1", Type: inboxdomain.EventTaskCreated, EntityID: "task-1", UserID: "u1",
	})
	if err == nil {
		t.Fatal("an event without occurred_at must be retried, not written")
	}
}

func TestMarkReadRefreshesCachedUnread(t *testing.T) {
	store := &memoryStore{}
	store.rows = []*inboxdomain.Notification{
		newRow("a", "u1", "e1", time.Now().UTC()),
		newRow("b", "u1", "e2", time.Now().UTC()),
	}
	service := New(store, 16)
	before, err := service.Unread(context.Background(), "u1")
	if err != nil || before != 2 {
		t.Fatalf("unread before: %d %v", before, err)
	}
	result, err := service.MarkRead(context.Background(), "u1", []string{"a"}, false)
	if err != nil {
		t.Fatalf("mark read: %v", err)
	}
	if result.Updated != 1 || result.Unread != 1 {
		t.Fatalf("unexpected mark result: %+v", result)
	}
	after, err := service.Unread(context.Background(), "u1")
	if err != nil || after != 1 {
		t.Fatalf("cache was not invalidated: %d %v", after, err)
	}
}

func TestUnreadCacheIsBounded(t *testing.T) {
	cache := newUnreadCache(2, time.Minute, time.Now)
	for _, user := range []string{"a", "b", "c"} {
		cache.Set(user, 1)
	}
	if cache.Len() != 2 {
		t.Fatalf("cache must evict to capacity, got %d", cache.Len())
	}
	if _, ok := cache.Get("a"); ok {
		t.Fatal("least recently used entry should have been evicted")
	}
}
