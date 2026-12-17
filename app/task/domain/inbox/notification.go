// Package inbox is the Task-owned in-app inbox. A notification row records
// "this event was delivered to this user and whether they read it"; the task
// itself stays in Task's task tables and is never duplicated here.
package inbox

import (
	"encoding/base64"
	"fmt"
	"strings"
	"time"

	"cityflow/internal/common/domain"
)

// Kind is the message category. The set is deliberately small: Task only
// publishes task lifecycle events today, and the inbox renders copy per kind.
const (
	KindTaskCreated   = "TASK_CREATED"
	KindTaskCompleted = "TASK_COMPLETED"
	KindTaskCancelled = "TASK_CANCELLED"
)

// Event types consumed from the task outbox.
const (
	EventTaskCreated   = "task.created.v1"
	EventTaskCompleted = "task.completed.v1"
	EventTaskCancelled = "task.cancelled.v1"
)

// Notification is one inbox row.
type Notification struct {
	ID         string
	UserID     string
	Kind       string
	Title      string
	Body       string
	TaskID     string
	EventID    string
	OccurredAt time.Time
	ReadAt     *time.Time
	CreatedAt  time.Time
}

func (n *Notification) Read() bool { return n != nil && n.ReadAt != nil }

// Render turns an event type into the copy stored with the message. Keeping the
// mapping here means the consumer never carries product text.
func Render(eventType, taskTitle string) (kind, title, body string, ok bool) {
	switch eventType {
	case EventTaskCreated:
		return KindTaskCreated, "任务已创建", "任务「" + taskTitle + "」已创建，请完成支付。", true
	case EventTaskCompleted:
		return KindTaskCompleted, "任务已完成", "本次配送已完成，感谢使用 CityFlow。", true
	case EventTaskCancelled:
		return KindTaskCancelled, "任务已取消", "本次任务已取消。", true
	default:
		return "", "", "", false
	}
}

// Validate rejects rows that could not be deduplicated or ordered.
func (n *Notification) Validate() error {
	if n == nil {
		return fmt.Errorf("%w: notification is nil", domain.ErrInvalidRequest)
	}
	if strings.TrimSpace(n.UserID) == "" {
		return fmt.Errorf("%w: user id is required", domain.ErrInvalidRequest)
	}
	if strings.TrimSpace(n.EventID) == "" {
		return fmt.Errorf("%w: event id is required", domain.ErrInvalidRequest)
	}
	if strings.TrimSpace(n.Kind) == "" {
		return fmt.Errorf("%w: kind is required", domain.ErrInvalidRequest)
	}
	if n.OccurredAt.IsZero() {
		return fmt.Errorf("%w: occurred_at is required", domain.ErrInvalidRequest)
	}
	return nil
}

// EncodeCursor makes the (occurred_at, id) keyset opaque to clients.
func EncodeCursor(occurredAt time.Time, id string) string {
	raw := occurredAt.UTC().Format(time.RFC3339Nano) + "|" + id
	return base64.RawURLEncoding.EncodeToString([]byte(raw))
}

// DecodeCursor parses a cursor produced by EncodeCursor. An empty cursor means
// "start from the newest message".
func DecodeCursor(cursor string) (time.Time, string, error) {
	cursor = strings.TrimSpace(cursor)
	if cursor == "" {
		return time.Time{}, "", nil
	}
	raw, err := base64.RawURLEncoding.DecodeString(cursor)
	if err != nil {
		return time.Time{}, "", fmt.Errorf("%w: 收件箱游标无效", domain.ErrInvalidRequest)
	}
	parts := strings.SplitN(string(raw), "|", 2)
	if len(parts) != 2 || parts[1] == "" {
		return time.Time{}, "", fmt.Errorf("%w: 收件箱游标无效", domain.ErrInvalidRequest)
	}
	occurredAt, err := time.Parse(time.RFC3339Nano, parts[0])
	if err != nil {
		return time.Time{}, "", fmt.Errorf("%w: 收件箱游标无效", domain.ErrInvalidRequest)
	}
	return occurredAt, parts[1], nil
}
