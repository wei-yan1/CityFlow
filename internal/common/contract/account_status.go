package contract

const AccountStatusChangedEventType = "identity.user.status.changed.v1"

type AccountStatusChangedEvent struct {
	UserID string `json:"user_id"`
	Status string `json:"status"`
}
