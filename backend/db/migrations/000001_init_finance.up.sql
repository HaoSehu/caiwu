-- finance 域初始化
-- 原则：金额一律 BIGINT 分；台账 append-only；批次 FIFO；幂等表可人工核销
-- 对应 docs/SCHEMA-DESIGN.md §2

-- 1. 现金账户（余额唯一真源）
CREATE TABLE finance_accounts (
  id                BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
  user_id           BIGINT UNSIGNED NOT NULL COMMENT '归属会员',
  currency          CHAR(3) NOT NULL DEFAULT 'CNY',
  available_cents   BIGINT NOT NULL DEFAULT 0 COMMENT '可用余额（分）',
  frozen_cents      BIGINT NOT NULL DEFAULT 0 COMMENT '冻结余额（分）',
  version           BIGINT UNSIGNED NOT NULL DEFAULT 0 COMMENT '乐观锁版本',
  created_at        DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3),
  updated_at        DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3) ON UPDATE CURRENT_TIMESTAMP(3),
  PRIMARY KEY (id),
  UNIQUE KEY uk_user_currency (user_id, currency),
  -- B-3（P1 审查）：不强制 available_cents >= 0。
  -- 旧系统 allow_negative=true 允许负余额（FinanceAccountService.php:45），
  -- 迁移前 ETL 必须能承载历史负值；负余额的正当性由 calibration 台账行 + 对账脚本保证。
  CONSTRAINT ck_frozen_nonneg CHECK (frozen_cents >= 0)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci
  COMMENT='现金账户：余额唯一真源';

-- 2. 资金台账（append-only）
CREATE TABLE finance_ledger_entries (
  id                  BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
  entry_no            VARCHAR(40) NOT NULL COMMENT '流水号 FL+时间+随机',
  -- BLOCKER-1（P1 红队）：account_id 必须可空。
  -- 旧契约明确「account_id 只指向现金账户，返利等非现金子账户必须为空」
  -- （database/migrations/...finance_ledger...:33 nullable + 注释；
  --  RebuildFinanceLedgerCommand.php:274-286 强制非 cash 行置 null 并警告不得回填）。
  -- 若设为 NOT NULL，存量 12 行 referral 台账迁移必失败，或被迫回填现金账户 id
  -- 导致「按 account_id 聚合把返利流水混入现金视图」。
  account_id          BIGINT UNSIGNED NULL,
  user_id             BIGINT UNSIGNED NOT NULL,
  account_type        VARCHAR(32) NOT NULL DEFAULT 'cash',
  event_type          VARCHAR(48) NOT NULL COMMENT '冻结口径',
  change_cents        BIGINT NOT NULL COMMENT '变动额（分，可负）',
  balance_after_cents BIGINT NOT NULL COMMENT '变动后余额（分）',
  currency            CHAR(3) NOT NULL DEFAULT 'CNY',
  source_type         VARCHAR(32) NULL,
  source_id           BIGINT UNSIGNED NULL,
  origin_type         VARCHAR(32) NULL,
  origin_id           BIGINT UNSIGNED NULL,
  funding_lot_id      BIGINT UNSIGNED NULL,
  operator_type       VARCHAR(16) NULL,
  operator_id         BIGINT UNSIGNED NULL,
  operator_name       VARCHAR(64) NULL,
  remark              VARCHAR(500) NOT NULL DEFAULT '',
  trace_id            VARCHAR(64) NULL,
  created_at          DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3),
  PRIMARY KEY (id),
  UNIQUE KEY uk_entry_no (entry_no),
  KEY idx_account_created (account_id, created_at),
  KEY idx_user_created (user_id, created_at),
  KEY idx_source (source_type, source_id),
  KEY idx_event_created (event_type, created_at),
  CONSTRAINT fk_ledger_account FOREIGN KEY (account_id)
    REFERENCES finance_accounts (id) ON DELETE RESTRICT,
  -- 非 cash 台账行不得挂现金账户；cash 行必须有账户
  CONSTRAINT ck_ledger_account_by_type CHECK (
    (account_type = 'cash' AND account_id IS NOT NULL)
    OR (account_type <> 'cash' AND account_id IS NULL)
  )
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci
  COMMENT='资金台账：append-only，禁止 UPDATE/DELETE';

-- 3. 资金批次（FIFO 消费的来源）
CREATE TABLE finance_funding_lots (
  id                BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
  lot_no            VARCHAR(40) NOT NULL,
  account_id        BIGINT UNSIGNED NOT NULL,
  user_id           BIGINT UNSIGNED NOT NULL,
  entry_id          BIGINT UNSIGNED NOT NULL COMMENT '来源台账行',
  source_type       VARCHAR(32) NULL,
  source_id         BIGINT UNSIGNED NULL,
  origin_type       VARCHAR(32) NULL,
  origin_id         BIGINT UNSIGNED NULL,
  amount_cents      BIGINT NOT NULL,
  remaining_cents   BIGINT NOT NULL,
  data_quality      VARCHAR(24) NOT NULL DEFAULT 'normal'
                    COMMENT 'normal/legacy_restore/...',
  created_at        DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3),
  PRIMARY KEY (id),
  UNIQUE KEY uk_lot_no (lot_no),
  KEY idx_fifo (account_id, id) COMMENT 'FIFO 按主键升序',
  KEY idx_account_remaining (account_id, remaining_cents),
  CONSTRAINT fk_lot_account FOREIGN KEY (account_id)
    REFERENCES finance_accounts (id) ON DELETE RESTRICT,
  CONSTRAINT fk_lot_entry FOREIGN KEY (entry_id)
    REFERENCES finance_ledger_entries (id) ON DELETE RESTRICT,
  -- B-3（P1 审查）：允许 amount_cents < 0 的「校准批次」（calibration），
  -- 其 remaining_cents 同样可为负；非校准批次仍不得超过 amount_cents。
  -- 实测存量（2026-11-16）：data_quality 有 calibration(24) 与 calibration_shortfall(7) 两种，
  -- 后者 7 行的 amount_cents 与 remaining_cents 均为负（-9.90/-48.00/-25.00/-4.51/-7.00/-20.00/-5.00）。
  -- 故必须豁免全部 calibration* 前缀，否则 ETL 必失败 7 行。
  CONSTRAINT ck_lot_remaining CHECK (
    (data_quality LIKE 'calibration%' AND remaining_cents <= amount_cents)
    OR (data_quality NOT LIKE 'calibration%' AND remaining_cents BETWEEN 0 AND amount_cents)
  )
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci
  COMMENT='资金批次：每笔入账一条，FIFO 消费';

-- 4. 消费映射（出账扣了哪些批次）
CREATE TABLE finance_consumptions (
  id                BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
  account_id        BIGINT UNSIGNED NOT NULL,
  user_id           BIGINT UNSIGNED NOT NULL,
  lot_id            BIGINT UNSIGNED NOT NULL,
  entry_id          BIGINT UNSIGNED NOT NULL COMMENT '出账台账行',
  source_type       VARCHAR(32) NULL,
  source_id         BIGINT UNSIGNED NULL,
  amount_cents      BIGINT NOT NULL,
  restored_cents    BIGINT NOT NULL DEFAULT 0 COMMENT '已回补',
  refunded_cents    BIGINT NOT NULL DEFAULT 0 COMMENT '已追认退款',
  restored_entry_id BIGINT UNSIGNED NULL,
  created_at        DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3),
  PRIMARY KEY (id),
  KEY idx_lot (lot_id, id),
  KEY idx_source (account_id, source_type, source_id),
  CONSTRAINT fk_cons_lot FOREIGN KEY (lot_id)
    REFERENCES finance_funding_lots (id) ON DELETE RESTRICT,
  CONSTRAINT fk_cons_entry FOREIGN KEY (entry_id)
    REFERENCES finance_ledger_entries (id) ON DELETE RESTRICT,
  CONSTRAINT ck_cons_amounts CHECK (restored_cents + refunded_cents <= amount_cents)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci
  COMMENT='消费映射：出账从哪个批次扣、已回补/已追认多少';

-- 5. 幂等操作（ack_pending 必须可人工核销）
CREATE TABLE finance_operations (
  id            BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
  scope         VARCHAR(64) NOT NULL,
  actor_type    VARCHAR(16) NOT NULL,
  actor_id      BIGINT UNSIGNED NOT NULL,
  request_key   VARCHAR(128) NOT NULL COMMENT '客户端 Idempotency-Key',
  request_hash  CHAR(64) NOT NULL COMMENT 'sha256(scope+payload)',
  status        VARCHAR(16) NOT NULL DEFAULT 'processing'
                COMMENT 'processing/succeeded/failed/ack_pending',
  result_json   JSON NULL,
  error_message VARCHAR(1000) NULL,
  trace_id      VARCHAR(64) NULL,
  created_at    DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3),
  finished_at   DATETIME(3) NULL,
  PRIMARY KEY (id),
  UNIQUE KEY uk_scope_actor_key (scope, actor_type, actor_id, request_key),
  KEY idx_status_created (status, created_at) COMMENT 'ack_pending 运营查询',
  -- M-2（P1 审查）：ack_pending 必须能追溯到具体请求，否则无法人工核对
  CONSTRAINT ck_ack_pending_has_trace CHECK (
    status <> 'ack_pending' OR trace_id IS NOT NULL
  )
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci
  COMMENT='财务写操作幂等表；ack_pending 必须可人工核销';

-- 6. 对账差异（必须有运营处理入口）
CREATE TABLE finance_reconciliation_diffs (
  id              BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
  object_type     VARCHAR(32) NOT NULL,
  object_id       BIGINT UNSIGNED NOT NULL,
  expected_value  VARCHAR(128) NOT NULL,
  actual_value    VARCHAR(128) NOT NULL,
  status          VARCHAR(16) NOT NULL DEFAULT 'open' COMMENT 'open/resolved/ignored',
  details         JSON NULL,
  created_at      DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3),
  resolved_at     DATETIME(3) NULL,
  resolved_by     BIGINT UNSIGNED NULL,
  resolution_note VARCHAR(1000) NULL,
  PRIMARY KEY (id),
  UNIQUE KEY uk_object (object_type, object_id),
  KEY idx_status_created (status, created_at) COMMENT '运营查询 open 差异'
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci
  COMMENT='对账差异；必须有运营处理入口';

-- 7. 退款单（只走「退款到余额」一条通道）
CREATE TABLE finance_refunds (
  id            BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
  refund_no     VARCHAR(40) NOT NULL,
  user_id       BIGINT UNSIGNED NOT NULL,
  invoice_id    BIGINT UNSIGNED NULL,
  amount_cents  BIGINT NOT NULL,
  status        VARCHAR(16) NOT NULL DEFAULT 'completed',
  reason        VARCHAR(500) NOT NULL DEFAULT '',
  operator_id   BIGINT UNSIGNED NULL,
  created_at    DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3),
  PRIMARY KEY (id),
  UNIQUE KEY uk_refund_no (refund_no),
  KEY idx_user_created (user_id, created_at),
  KEY idx_invoice (invoice_id),
  CONSTRAINT ck_refund_positive CHECK (amount_cents > 0)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci
  COMMENT='退款单：只走「退款到余额」一条通道';

-- 8. 退款分摊证据
CREATE TABLE finance_refund_allocations (
  id             BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
  refund_id      BIGINT UNSIGNED NOT NULL,
  consumption_id BIGINT UNSIGNED NOT NULL,
  amount_cents   BIGINT NOT NULL,
  created_at     DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3),
  PRIMARY KEY (id),
  KEY idx_refund (refund_id),
  CONSTRAINT fk_alloc_refund FOREIGN KEY (refund_id)
    REFERENCES finance_refunds (id) ON DELETE RESTRICT,
  CONSTRAINT ck_alloc_positive CHECK (amount_cents > 0)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci
  COMMENT='退款分摊证据：退款对应哪些原消费';


-- ─────────────────────────────────────────────────────────────
-- 9. append-only 强制
-- ─────────────────────────────────────────────────────────────
-- 实测（2026-11-16）：本机 DB 用户无 SUPER 权限，**触发器创建失败**
--   （MySQL error 1419: You do not have the SUPER privilege and binary logging is enabled）
-- 因此触发器**不能作为迁移的一部分**——它会让 migrate up 失败。
--
-- 改用三层方案，按可用性降级：
--
-- ① 应用层（必选，随 P3 实现）
--    repository 只暴露 Insert，不提供 Update/Delete 方法。
--    这是主防线，不依赖 DB 权限。
--
-- ② DB 权限层（推荐，需 DBA 执行，非迁移内容）
--    REVOKE UPDATE, DELETE ON finance_ledger_entries FROM 'caiwu_app'@'%';
--    运维手册记录该步骤；CI 可断言权限已撤销。
--
-- ③ 触发器层（可选增强，需 SUPER 或 log_bin_trust_function_creators=1）
--    仅在具备权限的环境手工执行，不放入迁移：
--
--    DELIMITER $$
--    CREATE TRIGGER trg_ledger_no_update BEFORE UPDATE ON finance_ledger_entries
--    FOR EACH ROW SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT = 'ledger is append-only';
--    CREATE TRIGGER trg_ledger_no_delete BEFORE DELETE ON finance_ledger_entries
--    FOR EACH ROW SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT = 'ledger is append-only';
--    DELIMITER ;
--
-- P1 审查 M-2 的修正：原文档声称「迁移内含触发器」，实测不可行，已改为上述分层方案。
