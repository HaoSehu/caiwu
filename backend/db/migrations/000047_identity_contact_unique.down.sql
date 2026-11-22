-- 回滚 000047：撤掉联系方式唯一约束与生成列。
--
-- **不回滚第 1、2 步的数据修正**：空串转 NULL 与重复号码置 NULL 都是
-- 不可逆的信息丢失（原始重复值已被覆盖），把它们写回没有意义，也不安全
-- ——回滚后若再跑一次 up，重复号码会被再次判断。数据修正只在 up 里做一次。
ALTER TABLE identity_users
  DROP INDEX uk_phone_unique,
  DROP INDEX uk_email_unique,
  DROP COLUMN phone_unique,
  DROP COLUMN email_unique;
