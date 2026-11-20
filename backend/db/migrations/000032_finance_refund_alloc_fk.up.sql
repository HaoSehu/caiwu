-- 000032：退款分摊补 `consumption_id` 外键（FIN-REF-2）
--
-- 问题（审计 FIN-REF-2）：`finance_refund_allocations` 只有
-- `fk_alloc_refund`，`consumption_id` 没有外键。退款分摊证据可以指向
-- **不存在的消费记录**（打错 ID、程序 bug），而库不会拒绝。
-- 等到对账/审计沿 consumption → lot → entry 回溯资金来源时，
-- 血缘链断在一个不存在的节点上，且无法区分「数据错误」与「历史迁移垃圾」。
--
-- 为什么必须新增外键而不是只靠应用层校验：
--   应用层校验是「读 → 判断 → 写」的 TOCTOU，且只覆盖新代码；
--   外键是 DB 级约束，对所有写入方（含 ETL、运维脚本）生效。
--
-- 为什么先清洗再加约束：
--   存量库可能已有孤儿行（这正是本迁移要防的问题），直接 ADD CONSTRAINT
--   会失败。这里**不静默删除**孤儿行——那等于消灭证据。改为：
--   1. 把孤儿行拷贝到 `finance_refund_allocations_orphans` 留证；
--   2. 原表删除这些行（否则约束加不上）；
--   3. 加外键。
--   运维应在上线前检查孤儿表是否为空；非空说明历史数据有真实问题，
--   需人工核对退款分摊。
--
-- 注意：本迁移会创建一张新的留证表，down 里一并删除。

-- ── 1. 留证表（结构与主表一致，多一列 orphan_reason）──────────────
CREATE TABLE IF NOT EXISTS finance_refund_allocations_orphans (
  id             BIGINT UNSIGNED NOT NULL,
  refund_id      BIGINT UNSIGNED NOT NULL,
  consumption_id BIGINT UNSIGNED NOT NULL,
  amount_cents   BIGINT NOT NULL,
  created_at     DATETIME(3) NOT NULL,
  orphan_reason  VARCHAR(64) NOT NULL COMMENT '迁移 000032 清洗时记录的原因',
  detected_at    DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3),
  PRIMARY KEY (id),
  KEY idx_orphan_consumption (consumption_id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci
  COMMENT='退款分摊孤儿行留证（迁移 000032 发现，待人工核对）';

-- ── 2. 把孤儿行搬到留证表 ───────────────────────────────────────
INSERT INTO finance_refund_allocations_orphans
  (id, refund_id, consumption_id, amount_cents, created_at, orphan_reason)
SELECT a.id, a.refund_id, a.consumption_id, a.amount_cents, a.created_at,
       'consumption_missing'
FROM finance_refund_allocations a
LEFT JOIN finance_consumptions c ON c.id = a.consumption_id
WHERE c.id IS NULL;

-- ── 3. 删除孤儿行（约束加不上的前置条件）────────────────────────
DELETE a
FROM finance_refund_allocations a
LEFT JOIN finance_consumptions c ON c.id = a.consumption_id
WHERE c.id IS NULL;

-- ── 4. 加外键 ───────────────────────────────────────────────────
--
-- 与其它 finance 表的 FK 一样用 `ON DELETE RESTRICT`：
-- 消费记录是资金来源证据，被退款分摊引用后不得删除（append-only 语义）。
-- **幂等**：重复 up 会撞 1826（同名外键已存在），用 information_schema
-- 先查再动态执行，保证 UP → DOWN → UP 可重复。
SET @has_fk := (
  SELECT COUNT(*) FROM information_schema.table_constraints
  WHERE table_schema = DATABASE()
    AND table_name = 'finance_refund_allocations'
    AND constraint_name = 'fk_alloc_consumption'
    AND constraint_type = 'FOREIGN KEY'
);
SET @ddl_fk := IF(@has_fk = 0,
  'ALTER TABLE finance_refund_allocations
     ADD CONSTRAINT fk_alloc_consumption FOREIGN KEY (consumption_id)
     REFERENCES finance_consumptions (id) ON DELETE RESTRICT',
  'SELECT ''fk_alloc_consumption already exists, skipping'' AS note');
PREPARE stmt_fk FROM @ddl_fk;
EXECUTE stmt_fk;
DEALLOCATE PREPARE stmt_fk;

-- ── 5. 放宽 object_type 到 64（FIN-RECON-1）──────────────────────
--
-- 对账差异的唯一键是 `uk_object(object_type, object_id)`。为了让同一用户的
-- 多类差异（ledger_vs_account / lots_vs_account / ledger_chain）各占一行，
-- 域层把 kind 编进 object_type（`finance_account:ledger_vs_account`）。
-- 原列宽 32 装不下（最长 33 字符），Upsert 会被领域校验拒成 422。
--
-- 放宽到 64：给「对象类型 + 细分维度」留余量，且 VARCHAR 扩宽不改行格式，
-- 是 MySQL 的在线 DDL（INSTANT）。**幂等**：先查当前长度再决定是否 ALTER。
SET @cur_len := (
  SELECT CHARACTER_MAXIMUM_LENGTH FROM information_schema.columns
  WHERE table_schema = DATABASE()
    AND table_name = 'finance_reconciliation_diffs'
    AND column_name = 'object_type'
);
SET @ddl_widen := IF(@cur_len IS NOT NULL AND @cur_len < 64,
  'ALTER TABLE finance_reconciliation_diffs MODIFY COLUMN object_type VARCHAR(64) NOT NULL',
  'SELECT ''object_type already wide enough, skipping'' AS note');
PREPARE stmt_widen FROM @ddl_widen;
EXECUTE stmt_widen;
DEALLOCATE PREPARE stmt_widen;
