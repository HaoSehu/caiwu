-- 支付回调凭证的唯一键补上 signature_ok
--
-- # 缺陷
--
-- 原唯一键 `uk_payment_type (payment_id, callback_type)` 只覆盖两列，而
-- `insertRejected` 写入验签失败凭证时 callback_type 同样是 'notify'：
--   - 网关先发一条**合法**通知 → 写入 (payment_id, 'notify', signature_ok=1)
--   - 攻击者/网关再发一条**伪签名**通知 → insertRejected 写
--     (payment_id, 'notify', signature_ok=0) → **撞唯一键 1062**
--
-- `insertRejected` 没有 isDuplicateKey 分支（它被设计为「可重复、不参与幂等」，
-- 见 billing_callback.go 的注释），于是 1062 直接上抛成 500。
-- 结果是：一个持有效 payment_id 的人可用一次伪签名请求把回调端点打成 500，
-- 而这条 500 同时让「验签失败要留痕」的审计目标落空。
--
-- # 修法
--
-- 唯一键扩成 `(payment_id, callback_type, signature_ok)`：
--   - 同一支付单的「一条通过 + 任意多条未通过」各自独立成行，互不冲突；
--   - 已通过的那条仍然唯一 → 幂等语义（`insertVerified` 的 1062 →
--     ErrCallbackDuplicate）完全不变；
--   - 未通过的可重复写入，与「失败凭证据实记录、不折叠」的设计一致。
--
-- **幂等 DDL**：先查 information_schema，force 后重跑不会因索引已存在而失败。

-- **必须先补一个仅含 payment_id 的索引**。
--
-- `fk_callback_payment (payment_id) -> billing_payments(id)` 依赖
-- `uk_payment_type (payment_id, callback_type)` 的**首列**作为外键索引。
-- MySQL 报错 1553「Cannot drop index 'uk_payment_type': needed in a foreign
-- key constraint」——外键要求被引用列上始终有一个可用索引。
--
-- 因此在 DROP 之前先建 `idx_callback_payment`（单列 payment_id）。
-- 它是纯功能性索引（为满足外键约束），不承载业务语义；
-- 新唯一键 `uk_payment_type_sig` 的首列同样是 payment_id，但**创建顺序
-- 不能调换**：先建唯一键再删旧键同样会撞 1553，因为 MySQL 在一次 ALTER
-- 里判定外键所需的索引是「执行前」的状态。
SET @has_fk_idx := (
  SELECT COUNT(*) FROM information_schema.statistics
  WHERE table_schema = DATABASE()
    AND table_name = 'billing_payment_callbacks'
    AND index_name = 'idx_callback_payment'
);
SET @ddl_fk_idx := IF(@has_fk_idx = 0,
  'ALTER TABLE billing_payment_callbacks ADD KEY idx_callback_payment (payment_id)',
  'SELECT ''idx_callback_payment already exists, skipping'' AS note');
PREPARE stmt_fk_idx FROM @ddl_fk_idx;
EXECUTE stmt_fk_idx;
DEALLOCATE PREPARE stmt_fk_idx;

SET @has_old := (
  SELECT COUNT(*) FROM information_schema.statistics
  WHERE table_schema = DATABASE()
    AND table_name = 'billing_payment_callbacks'
    AND index_name = 'uk_payment_type'
);
SET @ddl_drop_old := IF(@has_old > 0,
  'ALTER TABLE billing_payment_callbacks DROP INDEX uk_payment_type',
  'SELECT ''uk_payment_type already dropped, skipping'' AS note');
PREPARE stmt_drop_old FROM @ddl_drop_old;
EXECUTE stmt_drop_old;
DEALLOCATE PREPARE stmt_drop_old;

SET @has_new := (
  SELECT COUNT(*) FROM information_schema.statistics
  WHERE table_schema = DATABASE()
    AND table_name = 'billing_payment_callbacks'
    AND index_name = 'uk_payment_type_sig'
);
SET @ddl_add_new := IF(@has_new = 0,
  'ALTER TABLE billing_payment_callbacks ADD UNIQUE KEY uk_payment_type_sig (payment_id, callback_type, signature_ok)',
  'SELECT ''uk_payment_type_sig already exists, skipping'' AS note');
PREPARE stmt_add_new FROM @ddl_add_new;
EXECUTE stmt_add_new;
DEALLOCATE PREPARE stmt_add_new;
