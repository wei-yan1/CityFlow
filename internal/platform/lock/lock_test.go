package lock_test

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"cityflow/internal/platform/lock"
)

type fakeLocker struct {
	mu         sync.Mutex
	held       map[string]string
	acquireErr error
	acquires   int
	releases   int
}

func (f *fakeLocker) Acquire(_ context.Context, key string, _ time.Duration) (string, bool, error) {
	if f.acquireErr != nil {
		return "", false, f.acquireErr
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.acquires++
	if _, ok := f.held[key]; ok {
		return "", false, nil
	}
	if f.held == nil {
		f.held = make(map[string]string)
	}
	token := fmt.Sprintf("token-%d", f.acquires)
	f.held[key] = token
	return token, true, nil
}

func (f *fakeLocker) Release(_ context.Context, key, token string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.releases++
	if current, ok := f.held[key]; ok && current == token {
		delete(f.held, key)
	}
	return nil
}

func (f *fakeLocker) heldCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.held)
}

// 锁是优化项：没装锁也要照常执行。
func TestWithRunsWithoutLocker(t *testing.T) {
	ran := false
	err := lock.With(context.Background(), nil, "k", time.Second, 0, func(context.Context) error {
		ran = true
		return nil
	})
	if err != nil || !ran {
		t.Fatalf("err=%v ran=%v, want the function to run without a locker", err, ran)
	}
}

// Redis 挂了必须降级执行，而不是把领券和下单一起打挂。
func TestWithDegradesWhenLockIsUnavailable(t *testing.T) {
	locker := &fakeLocker{acquireErr: errors.New("redis down")}
	ran := false
	err := lock.With(context.Background(), locker, "k", time.Second, 0, func(context.Context) error {
		ran = true
		return nil
	})
	if err != nil {
		t.Fatalf("err=%v, want nil after degrading", err)
	}
	if !ran {
		t.Fatal("function must run when the lock service is unavailable")
	}
}

// 等待预算耗尽时快速失败，且不执行临界区。
func TestWithReturnsBusyWhenLockIsHeld(t *testing.T) {
	locker := &fakeLocker{}
	if _, acquired, err := locker.Acquire(context.Background(), "k", time.Second); err != nil || !acquired {
		t.Fatalf("pre-hold: acquired=%v err=%v", acquired, err)
	}
	ran := false
	err := lock.With(context.Background(), locker, "k", time.Second, 10*time.Millisecond, func(context.Context) error {
		ran = true
		return nil
	})
	if !errors.Is(err, lock.ErrBusy) {
		t.Fatalf("err=%v, want ErrBusy", err)
	}
	if ran {
		t.Fatal("critical section must not run without the lock")
	}
}

func TestWithReleasesAfterFunction(t *testing.T) {
	locker := &fakeLocker{}
	if err := lock.With(context.Background(), locker, "k", time.Second, 0, func(context.Context) error {
		if locker.heldCount() != 1 {
			t.Fatal("lock should be held inside the critical section")
		}
		return nil
	}); err != nil {
		t.Fatalf("err=%v", err)
	}
	if locker.heldCount() != 0 {
		t.Fatal("lock must be released after the function returns")
	}
}

// 业务报错也要把锁还回去，否则下一次请求只能等 TTL。
func TestWithReleasesWhenFunctionFails(t *testing.T) {
	locker := &fakeLocker{}
	boom := errors.New("boom")
	err := lock.With(context.Background(), locker, "k", time.Second, 0, func(context.Context) error {
		return boom
	})
	if !errors.Is(err, boom) {
		t.Fatalf("err=%v, want the function error to be preserved", err)
	}
	if locker.heldCount() != 0 {
		t.Fatal("lock must be released even when the function fails")
	}
}

// 不同 key 之间必须互不干扰，否则热点券会被一把全局锁串行化。
func TestWithDifferentKeysDoNotBlockEachOther(t *testing.T) {
	locker := &fakeLocker{}
	if _, acquired, _ := locker.Acquire(context.Background(), "a", time.Second); !acquired {
		t.Fatal("hold a")
	}
	ran := false
	err := lock.With(context.Background(), locker, "b", time.Second, 10*time.Millisecond, func(context.Context) error {
		ran = true
		return nil
	})
	if err != nil || !ran {
		t.Fatalf("err=%v ran=%v, another key must not be blocked", err, ran)
	}
}
