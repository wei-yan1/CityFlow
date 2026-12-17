package lock_test

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"cityflow/internal/platform/lock"
	platformmysql "cityflow/internal/platform/mysql"
)

// 集成测试：设置 CITYFLOW_LOCK_TEST_DSN 才会执行，避免 CI 未配库时失败。
// 返回的 cleanup 用来删掉本用例自己的租约：有的用例故意不释放锁（验证过期
// 接管），不清理就会在测试库里留垃圾。
func testMySQL(t *testing.T) (*lock.MySQL, func(key string)) {
	t.Helper()
	dsn := os.Getenv("CITYFLOW_LOCK_TEST_DSN")
	if dsn == "" {
		t.Skip("set CITYFLOW_LOCK_TEST_DSN to run MySQL lease integration test")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	db, err := platformmysql.Open(ctx, dsn)
	if err != nil {
		t.Fatalf("open mysql: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := platformmysql.MigrateService(ctx, db, "payment"); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	cleanup := func(key string) {
		_ = db.ORM.Exec("DELETE FROM lock_leases WHERE lock_key = ?", key).Error
	}
	return lock.NewMySQL(db.ORM), cleanup
}

func newLeaseKey(t *testing.T, cleanup func(string)) string {
	t.Helper()
	key := fmt.Sprintf("cityflow:test:lease:%d", time.Now().UnixNano())
	t.Cleanup(func() { cleanup(key) })
	return key
}

// 租约实现必须和 Redis 实现有完全相同的外部行为，否则调用方无法互换。
func TestMySQLLeaseMutualExclusionAndOwnership(t *testing.T) {
	ctx := context.Background()
	locker, cleanup := testMySQL(t)
	key := newLeaseKey(t, cleanup)

	token, acquired, err := locker.Acquire(ctx, key, 5*time.Second)
	if err != nil || !acquired || token == "" {
		t.Fatalf("first acquire: token=%q acquired=%v err=%v", token, acquired, err)
	}

	if _, acquired, err := locker.Acquire(ctx, key, 5*time.Second); err != nil || acquired {
		t.Fatalf("second acquire must be rejected: acquired=%v err=%v", acquired, err)
	}

	// 错误 token 释放不能生效，否则会删掉别人的租约。
	if err := locker.Release(ctx, key, "bogus-token"); err != nil {
		t.Fatalf("release with wrong token: %v", err)
	}
	if _, acquired, _ := locker.Acquire(ctx, key, 5*time.Second); acquired {
		t.Fatal("a wrong-token release must not free the lease")
	}

	if err := locker.Release(ctx, key, token); err != nil {
		t.Fatalf("release with owner token: %v", err)
	}
	if _, acquired, err := locker.Acquire(ctx, key, 5*time.Second); err != nil || !acquired {
		t.Fatalf("reacquire after release: acquired=%v err=%v", acquired, err)
	}
}

// 持有者崩溃后必须能被接管，否则这个任务就永久锁死。
func TestMySQLLeaseExpiresAndCanBeTakenOver(t *testing.T) {
	ctx := context.Background()
	locker, cleanup := testMySQL(t)
	key := newLeaseKey(t, cleanup)

	if _, acquired, err := locker.Acquire(ctx, key, 200*time.Millisecond); err != nil || !acquired {
		t.Fatalf("acquire: acquired=%v err=%v", acquired, err)
	}
	time.Sleep(300 * time.Millisecond)
	if _, acquired, err := locker.Acquire(ctx, key, 5*time.Second); err != nil || !acquired {
		t.Fatalf("expired lease must be takeoverable: acquired=%v err=%v", acquired, err)
	}
}

func TestMySQLLeaseRenewKeepsOwnership(t *testing.T) {
	ctx := context.Background()
	locker, cleanup := testMySQL(t)
	key := newLeaseKey(t, cleanup)

	token, acquired, err := locker.Acquire(ctx, key, 200*time.Millisecond)
	if err != nil || !acquired {
		t.Fatalf("acquire: acquired=%v err=%v", acquired, err)
	}
	if renewed, err := locker.Renew(ctx, key, token, 5*time.Second); err != nil || !renewed {
		t.Fatalf("renew: renewed=%v err=%v", renewed, err)
	}
	if renewed, err := locker.Renew(ctx, key, "bogus-token", 5*time.Second); err != nil || renewed {
		t.Fatalf("renew with wrong token must fail: renewed=%v err=%v", renewed, err)
	}
	time.Sleep(300 * time.Millisecond)
	if _, acquired, _ := locker.Acquire(ctx, key, 5*time.Second); acquired {
		t.Fatal("renewed lease must still be held after the original ttl")
	}
}
