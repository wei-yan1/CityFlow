-- 通用短租约锁表：给不依赖 Redis 的服务复用 internal/platform/lock 的 MySQL 实现。
--
-- 语义与 Redis 实现完全一致（lock_key + owner + expires_at），只是把互斥放在
-- 数据库里。它只用于“低频、短临界区、宁可慢也要少一个依赖”的场景：
-- 支付单创建这类热点路径的正确定性仍然由唯一索引保证，这里的锁只减少冲突回滚。
CREATE TABLE IF NOT EXISTS lock_leases (
  lock_key VARCHAR(191) NOT NULL PRIMARY KEY,
  owner VARCHAR(128) NOT NULL,
  expires_at DATETIME(3) NOT NULL,
  updated_at DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3) ON UPDATE CURRENT_TIMESTAMP(3),
  KEY lock_leases_expiry (expires_at)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci;
