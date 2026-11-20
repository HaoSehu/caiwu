-- referral 域建表：推荐账户流水 / 推荐奖励 / 推荐提现
--
-- 结构真源（唯一）：backend/database/schema/mysql-schema.sql
--   referral_account_logs  1699-1720（6 行）
--   referral_rewards       1726-1758（6 行）
--   referral_withdrawals   1764-1785（0 行）
-- 表名映射：docs/TABLE-MAP.md:77-79（旧名 → 新名一律加域前缀）
--   referral_account_logs → referral_referral_account_logs
--   referral_rewards      → referral_referral_rewards
--   referral_withdrawals  → referral_referral_withdrawals
-- 设计依据：docs/SCHEMA-DESIGN.md §0 设计原则、§4.2 referral_accounts（独立资金真源）、
--           docs/DOMAIN-MODEL.md §2.1（B-3 第四条资金写路径）、docs/MIGRATION-MAP.md §8
--
-- 硬规则落实：
--   ① 金额一律 BIGINT 分，列名 *_cents；本文件无任何 DECIMAL / FLOAT 金额列。
--      旧列均为 DECIMAL(12,2)，ETL 必须从十进制**字符串**定点解析为分（禁 float 中转，
--      见 MIGRATION-MAP.md §13 与 docs/design/p1/OPS-MISC.md:553）：
--        referral_account_logs.change_amount / frozen_balance / available_balance
--          / pending_withdrawal_balance / withdrawn_balance → *_cents
--        referral_rewards.order_amount / reward_amount → *_cents
--        referral_withdrawals.amount → amount_cents
--   ② 比率不落 DECIMAL：旧 referral_rewards.reward_rate DECIMAL(5,2)（百分数，0-100）
--      → reward_rate_bps INT UNSIGNED（基点，1 bps = 0.01%，10000 bps = 100%）。
--      ETL 映射：bps = ROUND(old.reward_rate * 100)（12.50 → 1250）。
--      与已落地的 marketing_promotion_ambassadors（00020_marketing.up.sql）保持同一口径。
--   ③ 时间一律 DATETIME(3)；旧 timestamp 列 ETL 必须显式写入源值，
--      不得落成迁移时刻（OPS-MISC 已列 referral_account_logs.created_at 为 DEFAULT_GENERATED）。
--   ④ 外键仅限域内：三表的 user_id / order_id / invoice_id / product_id 分属
--      identity / billing / catalog 域，只存 ID 不建 FK（域隔离硬规则）。
--      本域内两表不互引，故本文件无任何 FOREIGN KEY。
--   ⑤ 不写触发器：旧库实测无 SUPER 权限（MySQL error 1419），触发器会让 migrate up 失败，
--      与 000001_init_finance.up.sql 第 9 节的分层方案一致。
--   ⑥ 本域无加密列：提现收款账号（account_name / account_no）在旧库为明文 PII，
--      沿用 identity_users.alipay_account 的处置（明文 + 列表只返回脱敏值），
--      不新增 *_encrypted 列以免与 ETL 及旧契约脱节。
--   ⑦ 软删：旧库三表均无 deleted_at，本域无软删表，故不新增该列。
--
-- 关于 referral_accounts（余额真源）：
--   任务说明称其已在 000001 建；实测本仓库 db/migrations/ 全目录 grep
--   "CREATE TABLE referral" 零命中，000001 只含 finance_* 八表。
--   本文件按指定范围只建上述 3 张流水/业务表，**不越界补建** referral_accounts；
--   三表均不引用它（流水只保存事件后余额快照），故本迁移可独立执行。
--   该缺口需主会话裁决后单独补迁移。
--
-- 旧库状态码注释与实际代码不一致的两处（按代码取值域建 CHECK，需 ETL 注意）：
--   1. referral_withdrawals.status：schema 注释只写 0/1/2，实际模型有 5 态
--      （0 待处理 / 1 已通过 / 2 已拒绝 / 3 已打款 / 4 打款失败，
--      app/Models/ReferralWithdrawal.php:10-28）。
--   2. referral_account_logs.event_type：schema 注释列 5 种，实际常量有 6 种
--      （多 reward_reversed，app/Constants/FinanceLedgerEventType.php:19-32）。
--      event_type 不加 CHECK —— 旧列是 VARCHAR(30) 自由文本且枚举已演进过一次，
--      CHECK 会把 ETL 卡在未知历史值上；取值口径见列注释与 finance 域先例
--      （000001 的 finance_ledger_entries.event_type 同样只用注释约束）。

-- ─────────────────────────────────────────────────────────────
-- 1. 推荐账户流水（append-only，事件后余额快照）
-- ─────────────────────────────────────────────────────────────
-- 旧表 6 行。业务写口是 ReferralService::createAccountLogEntry（PHP），
-- 与 finance_ledger_entries 同事务写入；本表是「推荐子账户」的可读快照，
-- 不改不删 —— 新系统由 repository 只暴露 Insert（同 000001 的分层方案）。
CREATE TABLE referral_referral_account_logs (
  id                       BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
  user_id                  BIGINT UNSIGNED NOT NULL
                           COMMENT '归属会员（identity 域，跨域只存 ID 不建 FK）',
  event_type               VARCHAR(32) NOT NULL
                           COMMENT 'reward_frozen/reward_released/reward_reversed/withdraw_apply/withdraw_approved/withdraw_rejected',
  change_cents             BIGINT NOT NULL COMMENT '变动额（分）：正=增加 负=减少',
  frozen_cents             BIGINT NOT NULL DEFAULT 0
                           COMMENT '事件后快照（分）：冻结奖励余额',
  available_cents          BIGINT NOT NULL DEFAULT 0
                           COMMENT '事件后快照（分）：可提现余额',
  pending_withdrawal_cents BIGINT NOT NULL DEFAULT 0
                           COMMENT '事件后快照（分）：提现处理中余额',
  withdrawn_cents          BIGINT NOT NULL DEFAULT 0
                           COMMENT '事件后快照（分）：已提现余额',
  remark                   VARCHAR(255) NOT NULL DEFAULT '',
  reference_id             BIGINT UNSIGNED NULL
                           COMMENT '关联业务主键（reference_type=reward/withdrawal）',
  reference_type           VARCHAR(30) NULL COMMENT '关联类型：reward / withdrawal',
  operator                 VARCHAR(50) NULL COMMENT '操作人：client / admin / system',
  trace_id                 VARCHAR(64) NULL,
  created_at               DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3),
  PRIMARY KEY (id),
  KEY idx_user_event (user_id, event_type) COMMENT '会员端按事件类型筛选流水',
  KEY idx_user_created_id (user_id, created_at, id) COMMENT '会员端游标分页',
  KEY idx_reference (reference_type, reference_id) COMMENT '按奖励单/提现单反查流水',
  KEY idx_created (created_at) COMMENT '管理端全站按时间扫描',
  -- 四个快照列是 referral_accounts 四列的同构投影；旧代码写入前一律 max(...,0)，
  -- 且 SCHEMA-DESIGN §4.2 对账户表设 ck_referral_nonneg。若存量出现负快照，
  -- 说明历史账实不符，应让 ETL 失败并暴露，不得静默放行（同 000002 的取舍）。
  CONSTRAINT ck_account_log_balances CHECK (
    frozen_cents >= 0 AND available_cents >= 0
    AND pending_withdrawal_cents >= 0 AND withdrawn_cents >= 0
  )
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci
  COMMENT='推荐账户流水表，记录奖励冻结/释放/反转与提现各事件后的余额快照';

-- ─────────────────────────────────────────────────────────────
-- 2. 推荐奖励（冻结 → 释放 / 回退）
-- ─────────────────────────────────────────────────────────────
-- 旧表 6 行。status 取值：0=冻结中 1=已发放 2=已回退（app/Models/ReferralReward.php:10-14）。
-- 不变量（D-REF-002「先冻结、到期释放」）：
--   · 一条订单/账单最多产生一条奖励 → 保留旧库两个唯一键（NULL 允许多行）。
--     这两个唯一键是**发放幂等**的 DB 兜底，旧系统 2026-08-28 专门补过 invoice 唯一索引。
--   · 释放任务按 (status, available_at) 扫描到期冻结奖励。
CREATE TABLE referral_referral_rewards (
  id                  BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
  referrer_user_id    BIGINT UNSIGNED NOT NULL
                      COMMENT '推荐人（identity 域，跨域只存 ID 不建 FK）',
  referred_user_id    BIGINT UNSIGNED NOT NULL
                      COMMENT '被推荐人（identity 域，跨域只存 ID 不建 FK）',
  order_id            BIGINT UNSIGNED NULL
                      COMMENT '来源订单（billing_orders.id，跨域只存 ID 不建 FK）',
  invoice_id          BIGINT UNSIGNED NULL
                      COMMENT '来源账单（billing_invoices.id，跨域只存 ID 不建 FK）',
  product_id          BIGINT UNSIGNED NULL
                      COMMENT '来源商品（catalog_products.id，跨域只存 ID 不建 FK）',
  order_amount_cents  BIGINT NOT NULL DEFAULT 0 COMMENT '被推荐人订单金额（分）',
  reward_rate_bps     INT UNSIGNED NOT NULL DEFAULT 0
                      COMMENT '返利比例，基点（1 bps=0.01%，10000=100%）；旧 DECIMAL(5,2) 百分数乘 100',
  reward_amount_cents BIGINT NOT NULL DEFAULT 0 COMMENT '奖励金额（分）',
  available_at        DATETIME(3) NULL COMMENT '冻结期满、可释放时间',
  released_at         DATETIME(3) NULL COMMENT '实际释放时间',
  status              TINYINT NOT NULL DEFAULT 0 COMMENT '0=冻结中 1=已发放 2=已回退',
  operator            VARCHAR(50) NULL COMMENT '操作人：client / admin / system',
  remark              VARCHAR(255) NULL,
  trace_id            VARCHAR(64) NULL,
  rewarded_at         DATETIME(3) NULL COMMENT '发放确认时间（旧库列，语义保留）',
  created_at          DATETIME(3) NULL DEFAULT CURRENT_TIMESTAMP(3),
  updated_at          DATETIME(3) NULL DEFAULT CURRENT_TIMESTAMP(3)
                      ON UPDATE CURRENT_TIMESTAMP(3),
  PRIMARY KEY (id),
  -- 保留旧库 referral_rewards_order_id_unique / referral_rewards_invoice_id_unique：
  -- 同一订单/账单只发一次奖励，重放插入直接冲突（幂等兜底）。
  UNIQUE KEY uk_order (order_id),
  UNIQUE KEY uk_invoice (invoice_id),
  KEY idx_referrer_status (referrer_user_id, status) COMMENT '推荐人奖励列表',
  KEY idx_referred_status (referred_user_id, status) COMMENT '被推荐人贡献查询',
  KEY idx_status_available (status, available_at) COMMENT '释放任务扫描到期冻结奖励',
  KEY idx_product (product_id),
  KEY idx_rewarded_at (rewarded_at),
  CONSTRAINT ck_reward_status CHECK (status IN (0, 1, 2)),
  CONSTRAINT ck_reward_amounts CHECK (
    order_amount_cents >= 0 AND reward_amount_cents >= 0
  ),
  -- 比例上限 100%：旧 PromotionAmbassadorService.php:88 即校验 0-100。
  CONSTRAINT ck_reward_rate CHECK (reward_rate_bps <= 10000)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci
  COMMENT='推荐奖励表，记录被推荐人订单金额、返利比例、奖励金额与发放状态';

-- ─────────────────────────────────────────────────────────────
-- 3. 推荐提现（申请 → 审批 → 打款）
-- ─────────────────────────────────────────────────────────────
-- 旧表 0 行。method：balance（转余额）/ alipay（线下打款）。
-- status 5 态见 app/Models/ReferralWithdrawal.php:10-28。
-- 「单用户仅一笔待审提现」在旧系统靠事务内行锁 + 复查实现
-- （ReferralService.php:689-698）；这里用函数唯一索引做 DB 兜底，
-- 防止并发/重放产生两笔待审单（重复打款是资金事故）。
CREATE TABLE referral_referral_withdrawals (
  id            BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
  user_id       BIGINT UNSIGNED NOT NULL
                COMMENT '申请人（identity 域，跨域只存 ID 不建 FK）',
  amount_cents  BIGINT NOT NULL COMMENT '提现金额（分）',
  method        VARCHAR(20) NOT NULL DEFAULT 'alipay'
                COMMENT '收款方式：balance 转余额 / alipay 支付宝',
  account_name  VARCHAR(80) NOT NULL DEFAULT ''
                COMMENT '收款人姓名快照（敏感 PII；申请时取 identity_users.alipay_real_name）',
  account_no    VARCHAR(120) NOT NULL DEFAULT ''
                COMMENT '收款账号快照（敏感 PII；列表/详情只返回脱敏值，旧 maskAccountNo）',
  status        TINYINT NOT NULL DEFAULT 0
                COMMENT '0=待处理 1=已通过 2=已拒绝 3=已打款 4=打款失败',
  payment_no    VARCHAR(120) NULL COMMENT '打款凭证号（管理员确认打款时回填）',
  remark        VARCHAR(255) NULL,
  operator      VARCHAR(50) NULL COMMENT '操作人：client / admin / system',
  paid_at       DATETIME(3) NULL COMMENT '实际打款时间',
  trace_id      VARCHAR(64) NOT NULL COMMENT '链路追踪号；旧库 NOT NULL + 唯一',
  processed_at  DATETIME(3) NULL COMMENT '审批处理时间',
  created_at    DATETIME(3) NULL DEFAULT CURRENT_TIMESTAMP(3),
  updated_at    DATETIME(3) NULL DEFAULT CURRENT_TIMESTAMP(3)
                ON UPDATE CURRENT_TIMESTAMP(3),
  PRIMARY KEY (id),
  UNIQUE KEY uk_trace (trace_id),
  -- 仅 status=0（待处理）参与唯一：非待审行的表达式为 NULL，唯一索引允许多个 NULL。
  UNIQUE KEY uk_pending_user ((CASE WHEN status = 0 THEN user_id END)),
  KEY idx_user_status (user_id, status) COMMENT '会员端提现记录列表',
  KEY idx_status_created (status, created_at) COMMENT '管理端待审队列',
  -- 旧库默认 0.00 且业务校验 amount > 0（ReferralService.php:671），
  -- 故不设 0 默认值，CHECK 直接拒绝非正金额。
  CONSTRAINT ck_withdrawal_amount CHECK (amount_cents > 0),
  CONSTRAINT ck_withdrawal_method CHECK (method IN ('balance', 'alipay')),
  CONSTRAINT ck_withdrawal_status CHECK (status IN (0, 1, 2, 3, 4))
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci
  COMMENT='推荐提现表，记录提现金额、收款方式、处理状态与打款单号';
