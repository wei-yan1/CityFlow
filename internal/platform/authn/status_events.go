package authn

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"os"
	"strings"

	"cityflow/internal/common/contract"
	"cityflow/internal/platform/messaging"
	"cityflow/internal/platform/mq"
)

// HandleAccountStatusChanged invalidates the subject on every live service
// instance. A subsequent request refreshes status from Identity once per local
// cache TTL; the TTL remains a fallback if an instance misses the broadcast.
func HandleAccountStatusChanged(cache *StatusCache) messaging.Handler {
	return func(_ context.Context, message messaging.Message) error {
		if message.Type != contract.AccountStatusChangedEventType {
			return nil
		}
		var event contract.AccountStatusChangedEvent
		if err := json.Unmarshal(message.Payload, &event); err != nil {
			log.Printf("discard malformed account status event %s: %v", message.ID, err)
			return nil
		}
		event.UserID = strings.TrimSpace(event.UserID)
		if event.UserID == "" || strings.TrimSpace(event.Status) == "" {
			log.Printf("discard incomplete account status event %s", message.ID)
			return nil
		}
		if cache != nil {
			cache.Invalidate(event.UserID)
		}
		return nil
	}
}

// RunStatusInvalidations subscribes this process to account-status changes.
// The broker queue is per-process and temporary so every live instance gets
// each event; a restarted process starts with an empty cache.
func RunStatusInvalidations(ctx context.Context, cache *StatusCache, configuredURL ...string) error {
	if cache == nil {
		return errors.New("account status cache is required")
	}
	url := ""
	if len(configuredURL) > 0 {
		url = strings.TrimSpace(configuredURL[0])
	}
	if url == "" {
		url = strings.TrimSpace(os.Getenv("RABBITMQ_URL"))
	}
	if url == "" {
		log.Printf("account status invalidation consumer disabled: RABBITMQ_URL is empty; cache TTL is the fallback")
		return nil
	}
	consumer := mq.NewBroadcastConsumer(url, contract.AccountStatusChangedEventType)
	return consumer.Consume(ctx, HandleAccountStatusChanged(cache))
}
