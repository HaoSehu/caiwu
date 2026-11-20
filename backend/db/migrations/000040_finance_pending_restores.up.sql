-- finance 域：滞留的余额回补记录（C-BIL-009b）
--
-- 为什么需要这张表：
--   混付失败时余额已预扣，回补要按 ref 精确执行。若回补本身也失败，
--   用户的钱就**永久滞留**——没有这张表，失败只留在日志里，
--   运营既看不到、也无法补跑。旧系统只有心跳任务 + JSON 错误字段。
--
-- 与 billing 域的 `billing.MixPaymentService.PendingRestore` 一一对应；
-- 本表是它的持久化，字段语义以该结构体的注释为准。
--
-- 设计取舍：
--   1. **ref 必须是唯一键**：同一笔扣款只能有一条滞留记录，否则重放会重复加钱。
--   2. `replayed_at IS NULL` 是「未闭环」的唯一判据；不开额外的 status 列
--      （两处状态一旦漂移就无从判断谁对）。
--   3. 金额 CHECK > 0：回补金额为 0 意味着「这笔记录没有意义」，应物理拒绝。
--   4. 不建跨域 FK：invoice_id / user_id 分属 billing / identity 域。

CREATE TABLE finance_pending_restores (
  id            BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
  invoice_id    BIGINT UNSIGNED NOT NULL COMMENT '触发回补的账单（billing 域，跨域只存 ID）',
  user_id       BIGINT UNSIGNED NOT NULL COMMENT '被预扣余额的用户（identity 域）',
  amount_cents  BIGINT NOT NULL COMMENT '应回补金额（分），不是账单金额',
  ref           VARCHAR(64) NOT NULL COMMENT 'Deduct 返回的资金流水号；回补的唯一凭据',
  last_error    VARCHAR(1000) NOT NULL DEFAULT '' COMMENT '最近一次回补失败原因，供运营判断是否人工冲正',
  replayed_at   DATETIME(3) NULL COMMENT '成功回补的闭环时间；NULL = 尚未闭环',
  created_at    DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3),
  updated_at    DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3) ON UPDATE CURRENT_TIMESTAMP(3),
  PRIMARY KEY (id),
  UNIQUE KEY uk_ref (ref),
  KEY idx_pending_created (replayed_at, created_at),
  KEY idx_user (user_id),
  KEY idx_invoice (invoice_id),
  CONSTRAINT ck_pending_amount_positive CHECK (amount_cents > 0)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci
  COMMENT='滞留的余额回补：回补失败时落库，运营可枚举/手动重放，避免用户资金永久滞留';
