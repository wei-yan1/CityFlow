-- 定时作业的租约锁：多实例部署时保证同一时刻只有一个实例执行对账扫描。
--
-- 对账会调用外部支付渠道（Query / 退款重试），重复执行不仅浪费配额，还会让
-- 真实的渠道状态冲突被两份并发日志淹没。这里用一行租约代替分布式锁服务：
-- 租约到期后任何实例都能抢占，进程崩溃不会把作业永久卡死。
CREATE TABLE IF NOT EXISTS service_job_locks (
  job_name VARCHAR(64) NOT NULL PRIMARY KEY,
  owner VARCHAR(128) NOT NULL,
  locked_until DATETIME(3) NOT NULL,
  updated_at DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3) ON UPDATE CURRENT_TIMESTAMP(3)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci;
