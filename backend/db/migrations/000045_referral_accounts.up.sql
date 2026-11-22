-- 000045_referral_accounts.up.sql
--
-- 推荐账户余额真源。
--
-- # 为什么必须独立成表
--
-- 旧 `user_accounts` 同时存现金余额与推荐奖励四列，导致「一笔钱属于哪个域」
-- 无从判定。新库把现金拆到 `finance_accounts`（000001），推荐奖励单独一张表
-- （红队 B-3）。两表互不引用：推荐余额的加减归 finance 域的
-- `ReferralService`，本表只是它的持久化落脚点。
--
-- # 四列语义（与 `finance.ReferralAccount` 一一对应）
--
--   frozen_cents             冻结（已发放但未到可提现时点）
--   available_cents          可提现
--   pending_withdrawal_cents 提现处理中
--   withdrawn_cents          已提现
--
-- 四列之和是推荐奖励总额；`finance.ReferralService` 的每个动作只在两列之间
-- 搬移，因此「总额守恒」是可以断言的（`ReferralAccount.Total()`）。
--
-- # version 是乐观锁
--
-- 与 `finance_accounts.version` 同口径：CAS 更新时比对 `version - 1`，
-- 0 行受影响即冲突。没有它，「读-算-写」在并发下会丢更新——而丢更新在
-- 资金表上等于凭空多钱或少钱。
--
-- # 为什么 CHECK 要求非负
--
-- 四个余额列都不可能为负。放开负数会让一个 bug（例如重复扣减）静默记账，
-- 事后对账才暴露；CHECK 让它在写入瞬间失败。
CREATE TABLE referral_accounts (
  id                       BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
  user_id                  BIGINT UNSIGNED NOT NULL COMMENT '会员 ID（identity 域，跨域只存 ID 不建 FK）',
  frozen_cents             BIGINT NOT NULL DEFAULT 0 COMMENT '冻结（分）',
  available_cents          BIGINT NOT NULL DEFAULT 0 COMMENT '可提现（分）',
  pending_withdrawal_cents BIGINT NOT NULL DEFAULT 0 COMMENT '提现处理中（分）',
  withdrawn_cents          BIGINT NOT NULL DEFAULT 0 COMMENT '已提现（分）',
  version                  BIGINT UNSIGNED NOT NULL DEFAULT 0 COMMENT '乐观锁版本',
  created_at               DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3),
  updated_at               DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3) ON UPDATE CURRENT_TIMESTAMP(3),
  PRIMARY KEY (id),
  -- 一个会员只有一个推荐账户。业务上「开户」是幂等的：不存在即建、存在即读。
  UNIQUE KEY uk_user (user_id),
  CONSTRAINT ck_referral_frozen_nonneg      CHECK (frozen_cents >= 0),
  CONSTRAINT ck_referral_available_nonneg   CHECK (available_cents >= 0),
  CONSTRAINT ck_referral_pending_nonneg     CHECK (pending_withdrawal_cents >= 0),
  CONSTRAINT ck_referral_withdrawn_nonneg   CHECK (withdrawn_cents >= 0)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci
  COMMENT='推荐账户余额真源：四列余额 + 乐观锁版本';
