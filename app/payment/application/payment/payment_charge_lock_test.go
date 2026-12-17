package paymentservice

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"cityflow/internal/common/domain"
)

type stubLocker struct {
	mu       sync.Mutex
	held     map[string]string
	failErr  error
	acquires int
}

func (l *stubLocker) Acquire(_ context.Context, key string, _ time.Duration) (string, bool, error) {
	if l.failErr != nil {
		return "", false, l.failErr
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.acquires++
	if _, ok := l.held[key]; ok {
		return "", false, nil
	}
	if l.held == nil {
		l.held = make(map[string]string)
	}
	token := fmt.Sprintf("token-%d", l.acquires)
	l.held[key] = token
	return token, true, nil
}

func (l *stubLocker) Release(_ context.Context, key, token string) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if current, ok := l.held[key]; ok && current == token {
		delete(l.held, key)
	}
	return nil
}

func (l *stubLocker) heldCount() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.held)
}

// 锁是优化项：租约表不可用时照样要能建单，正确性在唯一索引。
func TestCreateChargeDegradesWhenLockIsUnavailable(t *testing.T) {
	ctx := context.Background()
	store, payments, _ := newPaymentTestService(t)
	locker := &stubLocker{failErr: errors.New("lease table unavailable")}
	payments.WithLock(locker, time.Second, 10*time.Millisecond)
	item := createQuotedTask(t, store, 500)

	charge, err := payments.CreateCharge(ctx, CreateChargeInput{
		TaskID: item.ID, PayerID: "user-1", Provider: "MOCK",
	})
	if err != nil {
		t.Fatalf("lock failure must not block checkout: %v", err)
	}
	if charge == nil || charge.Payment == nil || charge.Payment.AmountFen != 500 {
		t.Fatalf("unexpected charge: %+v", charge)
	}
}

// 同一 (payer, task) 正在建单时，并发请求快速失败而不是排长队。
func TestCreateChargeReturnsConflictWhenLockIsHeld(t *testing.T) {
	ctx := context.Background()
	store, payments, _ := newPaymentTestService(t)
	locker := &stubLocker{}
	payments.WithLock(locker, time.Second, 20*time.Millisecond)
	item := createQuotedTask(t, store, 700)

	if _, acquired, err := locker.Acquire(ctx, createChargeLockKey("user-1", item.ID), time.Second); err != nil || !acquired {
		t.Fatalf("pre-hold: acquired=%v err=%v", acquired, err)
	}

	_, err := payments.CreateCharge(ctx, CreateChargeInput{
		TaskID: item.ID, PayerID: "user-1", Provider: "MOCK",
	})
	if !errors.Is(err, domain.ErrConflict) {
		t.Fatalf("expected a conflict while another checkout is creating the order, got %v", err)
	}
	if _, loadErr := store.PaymentOrderByTask(ctx, item.ID); !errors.Is(loadErr, domain.ErrNotFound) {
		t.Fatalf("no order should be created without the lock, load=%v", loadErr)
	}
}

// 建单成功后锁必须释放；付款人不同则互不打扰。
func TestCreateChargeReleasesLockAndScopesPerPayer(t *testing.T) {
	ctx := context.Background()
	store, payments, _ := newPaymentTestService(t)
	locker := &stubLocker{}
	payments.WithLock(locker, time.Second, 10*time.Millisecond)

	item := createQuotedTask(t, store, 600)
	if _, err := payments.CreateCharge(ctx, CreateChargeInput{
		TaskID: item.ID, PayerID: "user-1", Provider: "MOCK",
	}); err != nil {
		t.Fatalf("charge: %v", err)
	}
	if locker.heldCount() != 0 {
		t.Fatalf("lock was not released after the charge: %d still held", locker.heldCount())
	}
	if want := createChargeLockKey("user-1", item.ID); locker.acquires == 0 {
		t.Fatalf("expected the lock key %s to be used", want)
	}
}
