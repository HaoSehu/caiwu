-- 手工调账审批单（`finance_adjustment_requests`）
--
-- # 为什么必须有这张表
--
-- 手工改余额是最危险的操作。旧系统只需一道权限码（`finance.manual_reversal`）
-- 单人即可完成；新系统要求**双人复核**（申请人 ≠ 复核人），状态机
--
--     pending → approved → executed
--             ↘ rejected
--
-- 每一步都靠 CAS（`UPDATE … WHERE status='…'`）推进。这四个 CAS 必须有承载表，
-- 否则「双人复核」只是代码里的一个 if，重启后没有任何证据。
--
-- 此前 `db/migrations/` 全目录没有这张表，因此端点只能返回 501。
-- 本迁移补上它——这也正是原 501 detail 里写明的解除条件 ①。
--
-- # 为什么金额用 BIGINT 分而不是 DECIMAL
--
-- 全库统一口径（CLAUDE.md / repository.md）：金额一律 BIGINT 分，Go 侧 int64。
-- 用 DECIMAL 会诱使调用方经 float64 中转，`0.1 + 0.2 != 0.3` 在钱上是事故。
--
-- # 为什么 amount_cents 允许负数、但不允许 0
--
-- 负数是**调减**（扣钱），正数是**调增**（加钱）。0 是无意义的操作，
-- 且会让「方向」二义（+0 与 -0 无法区分）。约束在 DB 层挡住。
--
-- # 与台账的关系
--
-- `ledger_entry_id` 在执行（executed）时才写入，指向 `finance_ledger_entries.id`。
-- 它让「这笔调账改了哪一行账」可追溯——这也是 C-FIN-013 的要求。
-- 不建外键：跨域/大表外键会让 DDL 变慢，且台账是 append-only（行不会消失）。

CREATE TABLE IF NOT EXISTS finance_adjustment_requests (
  id              BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
  user_id         BIGINT UNSIGNED NOT NULL COMMENT '被调账会员（identity_users.id，跨域只存 ID）',
  amount_cents    BIGINT NOT NULL COMMENT '调账金额（分）：正=调增，负=调减，禁止 0',
  reason          VARCHAR(500) NOT NULL COMMENT '调账理由（必填，写进审计）',
  requested_by    BIGINT UNSIGNED NOT NULL COMMENT '申请人（identity_admin_users.id）',
  approved_by     BIGINT UNSIGNED NULL COMMENT '复核人：**必须不同于申请人**',
  status          VARCHAR(16) NOT NULL DEFAULT 'pending'
                  COMMENT 'pending / approved / executed / rejected',
  reject_reason   VARCHAR(500) NOT NULL DEFAULT '' COMMENT '驳回理由（rejected 时必填）',
  ledger_entry_id BIGINT UNSIGNED NULL COMMENT '执行后写入的台账行（finance_ledger_entries.id）',
  created_at      DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3),
  approved_at     DATETIME(3) NULL COMMENT '复核通过时刻',
  executed_at     DATETIME(3) NULL COMMENT '执行（写台账）时刻',
  PRIMARY KEY (id),
  -- 状态机查询：列表页按状态过滤 + 按时间倒序
  KEY idx_status_created (status, created_at),
  -- 「我的待复核」「我提交的」两个常用视角
  KEY idx_approved_by (approved_by),
  KEY idx_requested_by (requested_by),
  -- 会员维度的调账历史（客服查「这个用户被调过几次」）
  KEY idx_user_created (user_id, created_at),
  CONSTRAINT ck_adj_status CHECK (status IN ('pending', 'approved', 'executed', 'rejected')),
  -- 0 金额无意义，且让方向二义
  CONSTRAINT ck_adj_amount_nonzero CHECK (amount_cents <> 0),
  -- 双人复核的**数据库层**保证：复核人存在时必须不等于申请人。
  -- 应用层已校验，这里再挡一次——代码可以回滚，历史行不能。
  CONSTRAINT ck_adj_reviewer_differs CHECK (approved_by IS NULL OR approved_by <> requested_by),
  -- 状态与时间列必须一致：
  --   approved/executed 必须有 approved_at；executed 必须有 ledger_entry_id。
  CONSTRAINT ck_adj_approved_at CHECK (
    status NOT IN ('approved', 'executed') OR approved_at IS NOT NULL),
  CONSTRAINT ck_adj_executed_ledger CHECK (
    status <> 'executed' OR ledger_entry_id IS NOT NULL)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci
  COMMENT='手工调账审批单：双人复核状态机 + 台账追溯';
