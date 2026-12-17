// Package lock provides the shared, best-effort distributed mutex used by every
// service. It is intentionally a mechanism-only package: key naming, wait
// budgets and conflict wording are business contracts and stay with the caller.
//
// 三条约定，每一条都对应一个真实踩过的坑：
//  1. 锁不可用时继续执行业务，而不是拒绝请求。锁是优化项，正确性由数据库
//     唯一键和条件更新保证；Redis 全挂也不能让领券和下单停摆。
//  2. Release 必须校验 token，否则过期后的旧持有者会删掉新持有者的锁。
//  3. 释放使用脱离取消的 context：客户端断开也要把锁还回去，不能等 TTL。
package lock

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"time"
)

// Locker 是最小接口。实现必须保证 Release 只删除自己持有的锁，
// 以及 Acquire 返回的 token 不会被其他调用者猜到。
type Locker interface {
	Acquire(ctx context.Context, key string, ttl time.Duration) (token string, acquired bool, err error)
	Release(ctx context.Context, key, token string) error
}

// ErrBusy 表示锁被他人持有超过调用方愿意等待的时长。
// 调用方通常把它映射成自己的业务冲突错误，而不是直接暴露给用户。
var ErrBusy = errors.New("lock is busy")

const (
	// releaseTimeout 要短：请求已经结束，不能因为释放失败把调用方拖住。
	releaseTimeout = 2 * time.Second
	// retryPeriod 是抢锁轮询间隔，兼顾延迟与 Redis 压力。
	retryPeriod = 20 * time.Millisecond
)

// With 在持有 key 期间执行 fn。
//
// 参数说明：
//   - locker 为 nil 或 Acquire 失败时直接执行 fn（降级，不阻断业务）
//   - 等待超过 wait 返回 ErrBusy
//   - fn 的返回值原样透传；释放失败只记日志，不覆盖 fn 的结果
func With(ctx context.Context, locker Locker, key string, ttl, wait time.Duration, fn func(context.Context) error) error {
	if fn == nil {
		return nil
	}
	if locker == nil {
		return fn(ctx)
	}
	if ttl <= 0 {
		ttl = 3 * time.Second
	}
	token, acquired, err := acquire(ctx, locker, key, ttl, wait)
	if err != nil {
		// 锁服务故障：记录后降级，绝不阻断业务。
		log.Printf("lock: %s unavailable, running without lock: %v", key, err)
		return fn(ctx)
	}
	if !acquired {
		return ErrBusy
	}
	defer func() {
		releaseCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), releaseTimeout)
		defer cancel()
		if releaseErr := locker.Release(releaseCtx, key, token); releaseErr != nil {
			// 释放失败只会让这把锁等到 TTL 自然过期，不影响本次业务结果。
			log.Printf("lock: release %s: %v", key, releaseErr)
		}
	}()
	return fn(ctx)
}

// newToken 必须是随机值：如果拿线程名、进程号或请求 ID 当 token，
// 两个并发请求可能产生同一个 token，Release 就会误删别人的锁。
func newToken() (string, error) {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", fmt.Errorf("generate lock token: %w", err)
	}
	return hex.EncodeToString(raw[:]), nil
}

func acquire(ctx context.Context, locker Locker, key string, ttl, wait time.Duration) (string, bool, error) {
	deadline := time.Now().Add(wait)
	for {
		token, acquired, err := locker.Acquire(ctx, key, ttl)
		if err != nil {
			return "", false, err
		}
		if acquired {
			return token, true, nil
		}
		// wait<=0 时快速失败：等待预算为零的调用方希望立刻拿到结果。
		if !time.Now().Before(deadline) {
			return "", false, nil
		}
		timer := time.NewTimer(retryPeriod)
		select {
		case <-ctx.Done():
			timer.Stop()
			return "", false, ctx.Err()
		case <-timer.C:
		}
	}
}
