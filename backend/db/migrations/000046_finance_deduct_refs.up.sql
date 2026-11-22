-- finance_deduct_refs 是「余额扣款回补凭据」的持久化表（C-3）。
--
-- # 为什么必须落库
--
-- 旧实现把 ref → 扣款明细存在进程内 map：
--   1) 多实例：请求在实例 A 预扣成功，重试落到实例 B，map miss → 再次扣款；
--   2) 重启：map 丢，滞留回补按 ref 找不到记录，用户预扣的钱永远回不来。
-- 跨实例幂等必须由存储唯一约束保证，不能依赖进程内状态。
--
-- # 两态（committed）
--
-- 条目在 Deduct 时写入（committed=0），事务提交后由 CommitDeduct 置 1。
-- Deduct 的幂等命中**只看 committed=1**：committed=0 说明上一次事务结果未知
-- （可能已回滚），必须重新扣款，否则会「不扣钱却把账单置为已付」。
-- 事务回滚时由 DiscardDeduct 删除该行。
CREATE TABLE IF NOT EXISTS finance_deduct_refs (
  ref          VARCHAR(64)  NOT NULL,
  invoice_id   BIGINT UNSIGNED NOT NULL,
  user_id      BIGINT UNSIGNED NOT NULL,
  amount_cents BIGINT       NOT NULL,
  committed    TINYINT(1)   NOT NULL DEFAULT 0,
  created_at   DATETIME(3)  NOT NULL DEFAULT CURRENT_TIMESTAMP(3),
  PRIMARY KEY (ref),
  KEY idx_deduct_refs_user (user_id),
  KEY idx_deduct_refs_created (created_at)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;
