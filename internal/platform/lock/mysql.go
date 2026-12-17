package lock

import (
	"context"
	"fmt"
	"time"

	"gorm.io/gorm"
)

// MySQL 是基于租约表的实现，给不依赖 Redis 的服务用。
//
// 同一个 Locker 接口、同一套 With 语义，只是底层换成了数据库：
// Payment 至今没有 Redis 依赖，为了“减少一次唯一键冲突”再引入一个存储
// 并不划算；而它本来就有 MySQL，用一行租约就够。
//
// 代价要说清楚：这把锁的互斥强度取决于数据库的事务隔离，性能也远低于 Redis。
// 它适合“低频、短临界区、宁可慢也要少一个依赖”的场景，不适合热点路径。
type MySQL struct {
	orm *gorm.DB
	// table 允许调用方复用已有的租约表；默认 lock_leases。
	table string
}

var _ Locker = (*MySQL)(nil)

func NewMySQL(orm *gorm.DB) *MySQL {
	return &MySQL{orm: orm, table: "lock_leases"}
}

// WithTable 指向另一张同结构表（lock_key 主键 + owner + expires_at）。
func (m *MySQL) WithTable(table string) *MySQL {
	if table != "" {
		m.table = table
	}
	return m
}

// Acquire 先清过期租约，再抢插入。分两步而不是一条 ON DUPLICATE KEY：
// MySQL 在 ON DUPLICATE 里按顺序求值，前一个赋值会污染后面条件里的列值，
// 很容易写出“过期了也抢不到”的锁。
func (m *MySQL) Acquire(ctx context.Context, key string, ttl time.Duration) (string, bool, error) {
	if ttl <= 0 {
		ttl = 3 * time.Second
	}
	token, err := newToken()
	if err != nil {
		return "", false, err
	}
	now := time.Now().UTC()
	if err := m.orm.WithContext(ctx).Exec(
		fmt.Sprintf("DELETE FROM %s WHERE lock_key = ? AND expires_at <= ?", m.table), key, now,
	).Error; err != nil {
		return "", false, fmt.Errorf("clear expired lease %s: %w", key, err)
	}
	insert := m.orm.WithContext(ctx).Exec(
		fmt.Sprintf("INSERT IGNORE INTO %s (lock_key, owner, expires_at, updated_at) VALUES (?, ?, ?, ?)", m.table),
		key, token, now.Add(ttl), now,
	)
	if insert.Error != nil {
		return "", false, fmt.Errorf("acquire lease %s: %w", key, insert.Error)
	}
	if insert.RowsAffected == 1 {
		return token, true, nil
	}
	return "", false, nil
}

func (m *MySQL) Release(ctx context.Context, key, token string) error {
	if token == "" {
		return nil
	}
	if err := m.orm.WithContext(ctx).Exec(
		fmt.Sprintf("DELETE FROM %s WHERE lock_key = ? AND owner = ?", m.table), key, token,
	).Error; err != nil {
		return fmt.Errorf("release lease %s: %w", key, err)
	}
	return nil
}

// Renew 只能延长自己持有的租约。
func (m *MySQL) Renew(ctx context.Context, key, token string, ttl time.Duration) (bool, error) {
	if ttl <= 0 {
		ttl = 3 * time.Second
	}
	now := time.Now().UTC()
	res := m.orm.WithContext(ctx).Exec(
		fmt.Sprintf("UPDATE %s SET expires_at = ?, updated_at = ? WHERE lock_key = ? AND owner = ?", m.table),
		now.Add(ttl), now, key, token,
	)
	if res.Error != nil {
		return false, fmt.Errorf("renew lease %s: %w", key, res.Error)
	}
	return res.RowsAffected == 1, nil
}
