package lock

import (
	"context"
	"fmt"
	"time"

	goredis "github.com/redis/go-redis/v9"
)

// Redis 是 SET key token NX PX 的实现。
//
// token 必须是随机值：如果拿线程名、进程号或请求 ID 当 token，
// 两个并发请求可能产生同一个 token，Release 就会误删别人的锁。
type Redis struct {
	client *goredis.Client
}

var _ Locker = (*Redis)(nil)

func NewRedis(client *goredis.Client) *Redis {
	return &Redis{client: client}
}

// releaseScript 只删除自己持有的锁。token 不匹配说明锁已经过期并被别人拿走，
// 此时绝不能 DEL。
var releaseScript = goredis.NewScript(`
if redis.call('GET', KEYS[1]) == ARGV[1] then
    return redis.call('DEL', KEYS[1])
end
return 0
`)

// renewScript 续期同样校验 token，避免给别人的锁续命。
var renewScript = goredis.NewScript(`
if redis.call('GET', KEYS[1]) == ARGV[1] then
    return redis.call('PEXPIRE', KEYS[1], ARGV[2])
end
return 0
`)

func (l *Redis) Acquire(ctx context.Context, key string, ttl time.Duration) (string, bool, error) {
	if ttl <= 0 {
		ttl = 3 * time.Second
	}
	token, err := newToken()
	if err != nil {
		return "", false, err
	}
	acquired, err := l.client.SetNX(ctx, key, token, ttl).Result()
	if err != nil {
		return "", false, fmt.Errorf("acquire lock %s: %w", key, err)
	}
	if !acquired {
		return "", false, nil
	}
	return token, true, nil
}

// Renew 给长任务续期。短临界区用不到它，但把续期能力留在实现上，
// 比让调用方“调大 TTL 赌任务能跑完”更可靠。
func (l *Redis) Renew(ctx context.Context, key, token string, ttl time.Duration) (bool, error) {
	if ttl <= 0 {
		ttl = 3 * time.Second
	}
	renewed, err := renewScript.Run(ctx, l.client, []string{key}, token, ttl.Milliseconds()).Int()
	if err != nil {
		return false, fmt.Errorf("renew lock %s: %w", key, err)
	}
	return renewed == 1, nil
}

func (l *Redis) Release(ctx context.Context, key, token string) error {
	if token == "" {
		return nil
	}
	if err := releaseScript.Run(ctx, l.client, []string{key}, token).Err(); err != nil {
		return fmt.Errorf("release lock %s: %w", key, err)
	}
	return nil
}
