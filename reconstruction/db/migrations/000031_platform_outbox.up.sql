-- 000031：事务性发件箱（platform_outbox）
--
-- 来自审计 BE-OUTBOX-1 / AUDIT-DEBT D-2：
--   `internal/platform/outbox` 只有接口与投递器，**没有 Store 实现、没有表、
--   没有调用方**。于是「先回收权益再落退款单」这类跨域副作用仍然没有原子保障：
--   权益已收回、退款单写入失败时，没有任何记录能证明「这笔钱该退」。
--
-- 设计要点（与 outbox 包注释的不变式一致）：
--   1. 写入必须与业务变更同事务 → 表在本库，Append 走调用方事务连接；
--   2. 投递必须幂等 → 消费方按 event_id 去重；
--   3. 投递失败不删除事件 → 状态机 pending/processing/delivered/failed/dead；
--   4. 同一聚合按创建顺序投递 → `idx_claim` 按 (next_attempt_at, id)。
--
-- 为什么单独一个迁移：platform 是横切层，本表被任意域的事件写入，
-- 不属于任何业务域的 schema。编号接在 000030_platform 之后。

CREATE TABLE platform_outbox (
  id              BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
  event_id        VARCHAR(64)  NOT NULL COMMENT '事件唯一 ID（消费方按它去重）',
  event_type      VARCHAR(64)  NOT NULL COMMENT 'domain.verb，如 invoice.paid',
  aggregate_type  VARCHAR(64)  NOT NULL COMMENT '聚合类型，如 invoice',
  aggregate_id    VARCHAR(64)  NOT NULL COMMENT '聚合 ID（字符串，容忍非数字聚合键）',
  payload         JSON         NULL COMMENT '事件载荷；空载荷写 NULL',
  trace_id        VARCHAR(64)  NULL COMMENT '全链路追踪 ID',
  occurred_at     DATETIME(3)  NOT NULL COMMENT '业务发生时刻（不是写入时刻）',
  -- 状态机：pending → processing → delivered / failed → dead
  -- processing 是「已被某实例取走、尚未回报」的租约态；claim 时设置租约，
  -- 租约过期后允许被重新取走（见 claimOutboxSQL 的租约条件），
  -- 避免实例崩溃后事件永久卡在 processing。
  status          VARCHAR(16)  NOT NULL DEFAULT 'pending'
                  COMMENT 'pending/processing/delivered/failed/dead',
  attempts        INT UNSIGNED NOT NULL DEFAULT 0,
  last_error      VARCHAR(1000) NULL,
  -- **默认值只是兜底，应用层必须显式写 `UTC_TIMESTAMP(3)`**（见 outbox_store.go
  -- 的 insertOutboxSQL）。原因：CURRENT_TIMESTAMP(3) 跟随会话 time_zone，
  -- 而 claim 的比较基准是 UTC_TIMESTAMP(3)；以 SYSTEM 时区连接的会话会让
  -- `next_attempt_at <= UTC_TIMESTAMP(3)` 因时区偏移恒为假，事件静默地
  -- 永远不被取走（本机 UTC+8 实测复现）。
  -- 默认值保留 CURRENT_TIMESTAMP(3) 是因为 sqlc 解析器不接受
  -- `DEFAULT (UTC_TIMESTAMP(3))`（会让 `make generate` 失败）；写入路径已
  -- 显式给值，绕过应用直接写库的脚本须自行用 UTC_TIMESTAMP。
  next_attempt_at DATETIME(3)  NOT NULL DEFAULT CURRENT_TIMESTAMP(3),
  claimed_at      DATETIME(3)  NULL COMMENT 'processing 租约开始时刻',
  -- claim_token 标识「哪一次 claim 取走了本行」。
  --
  -- 为什么需要它：`UPDATE ... LIMIT n` 只告诉调用方「改了 n 行」，
  -- 不告诉它**是哪 n 行**。回读时若按时间/状态筛，并发实例的批次会互相污染。
  -- 每次 claim 生成一个新 token 写进本列，随后按 token 精确回读本批次。
  -- 不参与任何唯一约束，delivered/dead 后仍是最后一次 claim 的 token（仅留证）。
  claim_token     VARCHAR(48)  NULL,
  -- created_at/updated_at 不参与任何时间比较（仅审计追溯），
  -- 因此保留 CURRENT_TIMESTAMP 家族（sqlc 可解析；MySQL 也不接受
  -- `ON UPDATE UTC_TIMESTAMP(...)`）。
  created_at      DATETIME(3)  NOT NULL DEFAULT CURRENT_TIMESTAMP(3),
  updated_at      DATETIME(3)  NOT NULL DEFAULT CURRENT_TIMESTAMP(3)
                  ON UPDATE CURRENT_TIMESTAMP(3),
  PRIMARY KEY (id),
  UNIQUE KEY uk_event (event_id) COMMENT '同一事件不得重复入队',
  KEY idx_claim (status, next_attempt_at, id) COMMENT '投递器取件与退避',
  KEY idx_aggregate (aggregate_type, aggregate_id, id) COMMENT '按聚合重放',
  CONSTRAINT ck_outbox_status CHECK (
    status IN ('pending', 'processing', 'delivered', 'failed', 'dead')
  ),
  CONSTRAINT ck_outbox_payload CHECK (payload IS NULL OR JSON_VALID(payload))
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci
  COMMENT='事务性发件箱：与业务同事务写入，异步投递，失败可重试/转 dead';
