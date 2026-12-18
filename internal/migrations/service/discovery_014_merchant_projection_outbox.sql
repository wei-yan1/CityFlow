-- 商家地图投影的事件来源：merchant_profiles.revision 每次写入自增，作为
-- merchant.changed.v1 的 source_version（消费者按它丢弃乱序旧事件）。
-- discovery_outbox 与商家行的改动在同一个 MySQL 事务里提交，中继发布后
-- 由 Discovery 的 merchant-geo 消费组投影到 MongoDB 的 merchant_geo。
ALTER TABLE merchant_profiles
    ADD COLUMN revision BIGINT UNSIGNED NOT NULL DEFAULT 1;

CREATE TABLE IF NOT EXISTS discovery_outbox (
    id            CHAR(36) NOT NULL,
    event_type    VARCHAR(96) NOT NULL,
    aggregate_id  CHAR(36) NOT NULL,
    payload       JSON NOT NULL,
    status        VARCHAR(16) NOT NULL DEFAULT 'PENDING',
    attempts      INT UNSIGNED NOT NULL DEFAULT 0,
    available_at  DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3),
    locked_until  DATETIME(3) NULL,
    published_at  DATETIME(3) NULL,
    last_error    VARCHAR(255) NULL,
    created_at    DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3),
    PRIMARY KEY (id),
    KEY discovery_outbox_dispatch_idx (status, available_at, locked_until, created_at),
    KEY discovery_outbox_aggregate_idx (aggregate_id, created_at),
    CONSTRAINT discovery_outbox_status_check CHECK (status IN ('PENDING', 'PUBLISHING', 'PUBLISHED', 'FAILED'))
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci;