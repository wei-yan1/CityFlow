-- Task 自有的站内收件箱。和 task_notifications 相关的读状态、去重键、
-- 保留窗口都归 Task；其他服务不再拥有通知表。
CREATE TABLE IF NOT EXISTS task_notifications (
    id          CHAR(36) NOT NULL,
    user_id     CHAR(36) NOT NULL,
    kind        VARCHAR(48) NOT NULL,
    title       VARCHAR(160) NOT NULL,
    body        TEXT NOT NULL,
    task_id     CHAR(36) NULL,
    -- 每条消息对应一个集成事件。NOT NULL 是去重的前提：唯一键里出现 NULL
    -- 时 MySQL 允许重复插入，重放事件就会写出多条同样的消息。
    event_id    CHAR(36) NOT NULL,
    -- 事件发生时间，列表排序和游标都用它；created_at 只表示落库时间。
    occurred_at DATETIME(3) NOT NULL,
    read_at     DATETIME(3) NULL,
    created_at  DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3),
    PRIMARY KEY (id),
    UNIQUE KEY task_notifications_event_user (event_id, user_id),
    KEY task_notifications_user_time (user_id, occurred_at, id),
    KEY task_notifications_user_unread (user_id, read_at, occurred_at, id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci;
