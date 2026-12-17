package promotionapp

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"cityflow/app/promotion/internal/domain/coupon"
)

type fakeLocker struct {
	mu         sync.Mutex
	held       map[string]string
	acquires   int
	failErr    error
	lastKey    string
	released   int
	releasedAt []string
}

func (l *fakeLocker) Acquire(_ context.Context, key string, _ time.Duration) (string, bool, error) {
	if l.failErr != nil {
		return "", false, l.failErr
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.acquires++
	l.lastKey = key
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

func (l *fakeLocker) Release(_ context.Context, key, token string) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.released++
	l.releasedAt = append(l.releasedAt, key)
	if current, ok := l.held[key]; ok && current == token {
		delete(l.held, key)
	}
	return nil
}

func (l *fakeLocker) heldCount() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.held)
}

// stubStore 只实现测试用到的方法；其余方法由嵌入的 nil 接口承接，
// 一旦被调用就会 panic，能立刻暴露“测试覆盖不到的分支”。
type stubStore struct {
	Store
	claims int
}

func (s *stubStore) ClaimCoupon(_ context.Context, _, _ string, _ string, _ time.Time) (*coupon.UserCoupon, error) {
	s.claims++
	return &coupon.UserCoupon{ID: "claim-1"}, nil
}

// ClaimByIdempotency 模拟“还没有结果”，让请求走真实的抢锁路径。
func (s *stubStore) ClaimByIdempotency(context.Context, string, string, string) (*coupon.UserCoupon, error) {
	return nil, coupon.ErrNotFound
}

// 锁是优化项，不是依赖项：Redis 挂了必须继续领券，正确性由 DB 唯一键兜底。
func TestClaimFallsBackWhenLockIsUnavailable(t *testing.T) {
	store := &stubStore{}
	locker := &fakeLocker{failErr: errors.New("redis down")}
	service := New(store).WithClaimLock(locker, time.Second, 10*time.Millisecond)

	item, err := service.ClaimWithIdempotency(context.Background(), "user-1", "coupon-1", "idem-1")
	if err != nil {
		t.Fatalf("lock failure must not block claiming: %v", err)
	}
	if item == nil || store.claims != 1 {
		t.Fatalf("claim should fall back to database: item=%+v claims=%d", item, store.claims)
	}
}

// 同一 (user, coupon) 被占用超过等待时间时快速失败，而不是无限排队。
func TestClaimLockTimesOutInsteadOfQueueingForever(t *testing.T) {
	store := &stubStore{}
	locker := &fakeLocker{}
	service := New(store).WithClaimLock(locker, time.Second, 30*time.Millisecond)

	key := claimLockKey("user-1", "coupon-1")
	if _, acquired, err := locker.Acquire(context.Background(), key, time.Second); err != nil || !acquired {
		t.Fatalf("pre-hold lock: acquired=%v err=%v", acquired, err)
	}

	_, err := service.ClaimWithIdempotency(context.Background(), "user-1", "coupon-1", "idem-1")
	if !errors.Is(err, coupon.ErrConflict) {
		t.Fatalf("expected a conflict when the lock is held, got %v", err)
	}
	if store.claims != 0 {
		t.Fatalf("no database work should happen without the lock, got %d", store.claims)
	}
}

// 锁必须在使用同一套业务 key 的前提下释放，且释放发生在事务之后。
func TestClaimReleasesLockAfterSuccessfulClaim(t *testing.T) {
	store := &stubStore{}
	locker := &fakeLocker{}
	service := New(store).WithClaimLock(locker, time.Second, 10*time.Millisecond)

	if _, err := service.ClaimWithIdempotency(context.Background(), "user-2", "coupon-2", "idem-2"); err != nil {
		t.Fatalf("claim: %v", err)
	}
	if locker.heldCount() != 0 {
		t.Fatalf("lock was not released after the claim: %d still held", locker.heldCount())
	}
	want := claimLockKey("user-2", "coupon-2")
	if locker.lastKey != want {
		t.Fatalf("lock key = %q, want %q", locker.lastKey, want)
	}
	if len(locker.releasedAt) != 1 || locker.releasedAt[0] != want {
		t.Fatalf("released keys = %v, want [%s]", locker.releasedAt, want)
	}
}

// 不同用户之间不应互斥，否则整张券会被一把锁串行化。
func TestClaimLockIsScopedPerUser(t *testing.T) {
	store := &stubStore{}
	locker := &fakeLocker{}
	service := New(store).WithClaimLock(locker, time.Second, 20*time.Millisecond)

	if _, acquired, _ := locker.Acquire(context.Background(), claimLockKey("user-a", "coupon-1"), time.Second); !acquired {
		t.Fatal("pre-hold user-a")
	}
	if _, err := service.ClaimWithIdempotency(context.Background(), "user-b", "coupon-1", "idem-b"); err != nil {
		t.Fatalf("another user must not be blocked: %v", err)
	}
}
