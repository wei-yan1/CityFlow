package lock_test

import (
	"context"
	"os"
	"testing"
	"time"

	goredis "github.com/redis/go-redis/v9"

	"cityflow/internal/platform/lock"
)

func testRedis(t *testing.T) *goredis.Client {
	t.Helper()
	addr := os.Getenv("CITYFLOW_REDIS_ADDR")
	if addr == "" {
		addr = "127.0.0.1:6379"
	}
	client := goredis.NewClient(&goredis.Options{Addr: addr, DB: 15})
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := client.Ping(ctx).Err(); err != nil {
		t.Skipf("redis %s unavailable: %v", addr, err)
	}
	t.Cleanup(func() { _ = client.Close() })
	return client
}

// 锁的核心性质只有三条：同一 key 互斥、错误 token 不能删、过期可被接管。
func TestRedisLockerMutualExclusionAndTokenOwnership(t *testing.T) {
	ctx := context.Background()
	client := testRedis(t)
	locker := lock.NewRedis(client)

	key := "cityflow:test:lock:" + time.Now().Format("150405.000000")
	t.Cleanup(func() { _ = client.Del(ctx, key).Err() })

	token, acquired, err := locker.Acquire(ctx, key, 5*time.Second)
	if err != nil || !acquired || token == "" {
		t.Fatalf("first acquire: token=%q acquired=%v err=%v", token, acquired, err)
	}

	if _, acquired, err := locker.Acquire(ctx, key, 5*time.Second); err != nil || acquired {
		t.Fatalf("second acquire must be rejected: acquired=%v err=%v", acquired, err)
	}

	// 拿错 token 释放不能生效，否则会删掉别人的锁。
	if err := locker.Release(ctx, key, "bogus-token"); err != nil {
		t.Fatalf("release with wrong token: %v", err)
	}
	if _, acquired, _ := locker.Acquire(ctx, key, 5*time.Second); acquired {
		t.Fatal("a wrong-token release must not free the lock")
	}

	if err := locker.Release(ctx, key, token); err != nil {
		t.Fatalf("release with owner token: %v", err)
	}
	if _, acquired, err := locker.Acquire(ctx, key, 5*time.Second); err != nil || !acquired {
		t.Fatalf("reacquire after release: acquired=%v err=%v", acquired, err)
	}
}

// 续期必须校验 token，并且真的延长了 TTL。
func TestRedisLockerRenewKeepsOwnership(t *testing.T) {
	ctx := context.Background()
	client := testRedis(t)
	locker := lock.NewRedis(client)

	key := "cityflow:test:renew:" + time.Now().Format("150405.000000")
	t.Cleanup(func() { _ = client.Del(ctx, key).Err() })

	token, acquired, err := locker.Acquire(ctx, key, 80*time.Millisecond)
	if err != nil || !acquired {
		t.Fatalf("acquire: acquired=%v err=%v", acquired, err)
	}
	if renewed, err := locker.Renew(ctx, key, token, 5*time.Second); err != nil || !renewed {
		t.Fatalf("renew: renewed=%v err=%v", renewed, err)
	}
	if renewed, err := locker.Renew(ctx, key, "bogus-token", 5*time.Second); err != nil || renewed {
		t.Fatalf("renew with wrong token must fail: renewed=%v err=%v", renewed, err)
	}
	time.Sleep(120 * time.Millisecond)
	if _, acquired, _ := locker.Acquire(ctx, key, 5*time.Second); acquired {
		t.Fatal("renewed lock must still be held after the original ttl")
	}
}

// 持有者崩溃后锁必须能被别的实例接手，否则这张券/这个任务就永久锁死。
func TestRedisLockerExpiresAndCanBeTakenOver(t *testing.T) {
	ctx := context.Background()
	client := testRedis(t)
	locker := lock.NewRedis(client)

	key := "cityflow:test:expire:" + time.Now().Format("150405.000000")
	t.Cleanup(func() { _ = client.Del(ctx, key).Err() })

	if _, acquired, err := locker.Acquire(ctx, key, 80*time.Millisecond); err != nil || !acquired {
		t.Fatalf("acquire: acquired=%v err=%v", acquired, err)
	}
	time.Sleep(150 * time.Millisecond)
	if _, acquired, err := locker.Acquire(ctx, key, 5*time.Second); err != nil || !acquired {
		t.Fatalf("expired lock must be takeoverable: acquired=%v err=%v", acquired, err)
	}
}
