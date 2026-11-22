-- 回滚 000047：撤掉联系方式唯一约束与生成列。
--
-- **不回滚第 1、2 步的数据修正**：原值已归档在
-- `identity_contact_dedup_archive`（表保留，不随迁移删除），但
-- `identity_users.phone/email` 已被置 NULL。把它写回没有意义——重复号码
-- 写回去只会重现「同号多账号」，也等于把缺陷重新装回库里。
-- 需要手工恢复某条时，从归档表按 user_id + field 取 old_value 即可。
--
-- DDL 同样幂等：force 后重跑 down 不应因「索引已不存在」而失败。
SET @has_uk_phone := (
  SELECT COUNT(*) FROM information_schema.statistics
  WHERE table_schema = DATABASE()
    AND table_name = 'identity_users'
    AND index_name = 'uk_phone_unique'
);
SET @ddl_uk_phone := IF(@has_uk_phone > 0,
  'ALTER TABLE identity_users DROP INDEX uk_phone_unique',
  'SELECT ''uk_phone_unique already dropped, skipping'' AS note');
PREPARE stmt_uk_phone FROM @ddl_uk_phone;
EXECUTE stmt_uk_phone;
DEALLOCATE PREPARE stmt_uk_phone;

SET @has_uk_email := (
  SELECT COUNT(*) FROM information_schema.statistics
  WHERE table_schema = DATABASE()
    AND table_name = 'identity_users'
    AND index_name = 'uk_email_unique'
);
SET @ddl_uk_email := IF(@has_uk_email > 0,
  'ALTER TABLE identity_users DROP INDEX uk_email_unique',
  'SELECT ''uk_email_unique already dropped, skipping'' AS note');
PREPARE stmt_uk_email FROM @ddl_uk_email;
EXECUTE stmt_uk_email;
DEALLOCATE PREPARE stmt_uk_email;

SET @has_phone_col := (
  SELECT COUNT(*) FROM information_schema.columns
  WHERE table_schema = DATABASE()
    AND table_name = 'identity_users'
    AND column_name = 'phone_unique'
);
SET @ddl_phone_col := IF(@has_phone_col > 0,
  'ALTER TABLE identity_users DROP COLUMN phone_unique',
  'SELECT ''phone_unique already dropped, skipping'' AS note');
PREPARE stmt_phone_col FROM @ddl_phone_col;
EXECUTE stmt_phone_col;
DEALLOCATE PREPARE stmt_phone_col;

SET @has_email_col := (
  SELECT COUNT(*) FROM information_schema.columns
  WHERE table_schema = DATABASE()
    AND table_name = 'identity_users'
    AND column_name = 'email_unique'
);
SET @ddl_email_col := IF(@has_email_col > 0,
  'ALTER TABLE identity_users DROP COLUMN email_unique',
  'SELECT ''email_unique already dropped, skipping'' AS note');
PREPARE stmt_email_col FROM @ddl_email_col;
EXECUTE stmt_email_col;
DEALLOCATE PREPARE stmt_email_col;
