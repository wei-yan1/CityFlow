package authn

import (
	"context"
	"encoding/json"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"cityflow/internal/common/contract"
	"cityflow/internal/platform/messaging"
)

func TestStatusCacheReusesAnswerWithinTTL(t *testing.T) {
	var calls atomic.Int32
	cache := NewStatusCache(time.Minute, func(context.Context, string, string) (bool, error) {
		calls.Add(1)
		return true, nil
	})

	active, err := cache.IsActive(context.Background(), "user-1", "token-1")
	if err != nil || !active {
		t.Fatalf("first check = %v, %v", active, err)
	}
	active, err = cache.IsActive(context.Background(), "user-1", "token-2")
	if err != nil || !active {
		t.Fatalf("second check = %v, %v", active, err)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("authority calls = %d, want 1", got)
	}
}

func TestStatusCacheExpiresAndCachesInactive(t *testing.T) {
	var calls atomic.Int32
	activeValue := true
	cache := NewStatusCache(time.Second, func(context.Context, string, string) (bool, error) {
		calls.Add(1)
		return activeValue, nil
	})
	now := time.Now().UTC()
	cache.now = func() time.Time { return now }

	if active, err := cache.IsActive(context.Background(), "user-2", "token"); err != nil || !active {
		t.Fatalf("initial check = %v, %v", active, err)
	}
	activeValue = false
	now = now.Add(2 * time.Second)
	if active, err := cache.IsActive(context.Background(), "user-2", "token"); err != nil || active {
		t.Fatalf("expired check = %v, %v", active, err)
	}
	if active, err := cache.IsActive(context.Background(), "user-2", "token"); err != nil || active {
		t.Fatalf("cached inactive check = %v, %v", active, err)
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("authority calls = %d, want 2", got)
	}
}

func TestStatusCacheDoesNotCacheAuthorityFailure(t *testing.T) {
	var calls atomic.Int32
	cache := NewStatusCache(time.Minute, func(context.Context, string, string) (bool, error) {
		calls.Add(1)
		return false, errors.New("identity unavailable")
	})
	if _, err := cache.IsActive(context.Background(), "user-3", "token"); err == nil {
		t.Fatal("expected authority error")
	}
	if _, err := cache.IsActive(context.Background(), "user-3", "token"); err == nil {
		t.Fatal("expected fail-closed cooldown error")
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("authority calls during cooldown = %d, want 1", got)
	}
	cache.mu.Lock()
	cache.failures["user-3"] = time.Time{}
	cache.mu.Unlock()
	if _, err := cache.IsActive(context.Background(), "user-3", "token"); err == nil {
		t.Fatal("expected authority error after cooldown")
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("authority calls after cooldown = %d, want 2", got)
	}
}

func TestStatusCacheRememberSeedsActive(t *testing.T) {
	var calls atomic.Int32
	cache := NewStatusCache(time.Minute, func(context.Context, string, string) (bool, error) {
		calls.Add(1)
		return false, nil
	})
	cache.Remember("user-4", true)
	if active, err := cache.IsActive(context.Background(), "user-4", ""); err != nil || !active {
		t.Fatalf("remembered status = %v, %v", active, err)
	}
	if got := calls.Load(); got != 0 {
		t.Fatalf("authority calls = %d, want 0", got)
	}
}

func TestStatusCacheCoalescesConcurrentMissesAndInvalidates(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	var calls atomic.Int32
	cache := NewStatusCache(time.Minute, func(ctx context.Context, _, _ string) (bool, error) {
		calls.Add(1)
		close(started)
		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case <-release:
			return true, nil
		}
	})

	const workers = 24
	results := make(chan error, workers)
	for range workers {
		go func() {
			active, err := cache.IsActive(context.Background(), "shared-user", "token")
			if err == nil && !active {
				err = errors.New("expected active result")
			}
			results <- err
		}()
	}
	<-started
	time.Sleep(20 * time.Millisecond)
	close(release)
	for range workers {
		if err := <-results; err != nil {
			t.Fatal(err)
		}
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("authority calls = %d, want 1", got)
	}
	cache.Invalidate("shared-user")
	if _, ok := cache.lookup("shared-user"); ok {
		t.Fatal("expected invalidated cache entry")
	}
}

func TestStatusCacheBoundsAuthorityCall(t *testing.T) {
	cache := NewStatusCacheWithOptions(StatusCacheOptions{
		TTL: time.Second, CheckTimeout: 20 * time.Millisecond, FailureBackoff: time.Second,
	}, func(ctx context.Context, _, _ string) (bool, error) {
		<-ctx.Done()
		return false, ctx.Err()
	})
	started := time.Now()
	if _, err := cache.IsActive(context.Background(), "slow-user", "token"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("check error = %v, want deadline exceeded", err)
	}
	if time.Since(started) > time.Second {
		t.Fatal("authority check exceeded its configured timeout")
	}
}

func TestStatusCacheInvalidationFencesInflightActiveResult(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	cache := NewStatusCache(time.Minute, func(context.Context, string, string) (bool, error) {
		close(started)
		<-release
		return true, nil
	})
	result := make(chan error, 1)
	go func() {
		active, err := cache.IsActive(context.Background(), "disable-race", "token")
		if err == nil && !active {
			err = errors.New("expected active authority result")
		}
		result <- err
	}()
	<-started
	cache.Invalidate("disable-race")
	close(release)
	if err := <-result; err == nil {
		t.Fatal("expected invalidation to fence the in-flight result")
	}
	if _, ok := cache.lookup("disable-race"); ok {
		t.Fatal("invalidated in-flight result was cached")
	}
}

func TestAccountStatusEventInvalidatesCache(t *testing.T) {
	cache := NewStatusCache(time.Minute, func(context.Context, string, string) (bool, error) { return true, nil })
	cache.Remember("user-event", true)
	payload, err := json.Marshal(contract.AccountStatusChangedEvent{UserID: "user-event", Status: "DISABLED"})
	if err != nil {
		t.Fatal(err)
	}
	handler := HandleAccountStatusChanged(cache)
	if err := handler(context.Background(), messaging.Message{Type: contract.AccountStatusChangedEventType, Payload: payload}); err != nil {
		t.Fatal(err)
	}
	if _, ok := cache.lookup("user-event"); ok {
		t.Fatal("expected account status event to invalidate cached status")
	}
}
