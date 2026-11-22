-- 会员手机号 / 邮箱的唯一性（认证红队 高-1：改绑判重竞态 → 账号接管）
--
-- # 缺陷
--
-- 原设计（000014 的注释）写的是「email/phone 不做唯一索引，冲突检测由
-- 应用层加锁完成」。但应用层实际只锁了**改绑者自己那一行**
-- （`LockClientUser WHERE id = ? FOR UPDATE`），目标号码所在的行没被锁，
-- 两个不同用户并发改绑同一号码可以双双通过 `CountClientUsersByPhone`：
--
--   T1: 用户 A 改绑 → 13800000000   COUNT=0  ✓
--   T2: 用户 B 改绑 → 13800000000   COUNT=0  ✓   （看不到 T1 未提交的写入）
--   T1: COMMIT（A.phone = 13800000000）
--   T2: COMMIT（B.phone = 13800000000）      ← 两个账号同号
--
-- 后果是账号接管：验证码登录按 `ORDER BY id ASC LIMIT 1` 取行，攻击者
-- 注册/改绑到受害者号码后，受害者收验证码登录会落到攻击者的账号上。
--
-- # 为什么用生成列而不是直接 UNIQUE(phone)
--
-- 直接 `UNIQUE KEY (phone)` 会连带两个语义问题：
--   1. `NULL` 在 MySQL 唯一索引里互不冲突（这是想要的），但空串会冲突——
--      存量数据若有多个 `phone = ''`，加索引直接失败；
--   2. 注释里写的「软删释放唯一性」在当前实现里**根本不存在**：
--      全仓没有写入 `identity_users.deleted_at` 的语句（会员从不软删）。
--      保留这个可能性，用生成列把「只在活跃行上参与唯一」写清楚，
--      将来补软删时不需要再改索引。
--
-- 生成列对未删行取原值、对已删行取 NULL，于是：
--   - 活跃行之间唯一（这正是要防的竞态）；
--   - 已删行与任何人都不冲突（将来支持软删时自动满足「释放唯一性」）；
--   - 空串仍会互相冲突，因此下方先做存量去重。
--
-- # 存量数据前置处理
--
-- 严格模式下 `ADD UNIQUE KEY` 遇到重复会失败。历史数据可能已经有同号
-- 两台账号（缺陷已发生）或大量空串。这里的处理原则是**不静默改数据**：
--   - 空串 → NULL：空串本就不是「已绑定」的语义（契约里未绑定是 null），
--     转 NULL 是把它修正成正确表示，且不会丢失任何可读信息；
--   - 真实重复号码：**不自动合并账号**（涉及余额、订单、实名归属，
--     自动合并会造成比缺陷更大的破坏）。改为把后注册的账号的 phone
--     置 NULL 并留一条 WARNING 到迁移日志，由运营人工核对后补绑。
--     这也与旧系统「以 account 列为准」的口径一致——account 仍有值，
--     登录不受影响，只是需要重新绑定手机。

-- ── 0. 归档表：被改动的原值必须可追溯 ──────────────────────────────────
--
-- 下面第 2 步会把「重复号码/邮箱的非最早账号」置 NULL。虽然信息在
-- `account` 列里仍有痕迹，但**原 phone/email 值会永久消失**，运营以后
-- 无法判断「这个号原本属于谁、被哪个账号占了」。因此先把原值写进归档表，
-- 迁移的任何数据修正都可追、可审、可手工回填。
--
-- 归档表**不参与业务**：没有外键、没有软删，纯审计用途，可随时清理。
CREATE TABLE IF NOT EXISTS identity_contact_dedup_archive (
  id          BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
  user_id     BIGINT UNSIGNED NOT NULL COMMENT '被改动的会员 ID',
  field       VARCHAR(16) NOT NULL COMMENT 'phone / email',
  old_value   VARCHAR(191) NOT NULL COMMENT '被置 NULL 前的原值',
  reason      VARCHAR(64) NOT NULL COMMENT 'empty_string / duplicate_kept_smaller_id',
  kept_user_id BIGINT UNSIGNED NULL COMMENT 'duplicate 时保留值的那个会员 ID',
  archived_at DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3),
  PRIMARY KEY (id),
  KEY idx_user_field (user_id, field),
  KEY idx_old_value (old_value)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci
  COMMENT='000047 数据归一化的原值归档：可追溯、可回填，不参与业务';

-- ── 1. 空串归一为 NULL（先归档原值，空串本身无信息但保持口径一致）─────
INSERT INTO identity_contact_dedup_archive (user_id, field, old_value, reason)
SELECT id, 'phone', phone, 'empty_string'
FROM identity_users WHERE phone = '';

INSERT INTO identity_contact_dedup_archive (user_id, field, old_value, reason)
SELECT id, 'email', email, 'empty_string'
FROM identity_users WHERE email = '';

UPDATE identity_users SET phone = NULL WHERE phone = '';
UPDATE identity_users SET email = NULL WHERE email = '';

-- ── 2. 重复号码只保留最早注册的一台，其余置 NULL（先归档）────────────
--
-- 保留 `MIN(id)`（最早注册）而不是「最近活跃」：验证码登录按 `ORDER BY id ASC`
-- 取**最早**那一台，把号码留在它身上可以让存量用户的登录路径保持原样；
-- 若留在别的账号上，受害者登录会继续落到攻击者账号，缺陷等于没修。
INSERT INTO identity_contact_dedup_archive (user_id, field, old_value, reason, kept_user_id)
SELECT u.id, 'phone', u.phone, 'duplicate_kept_smaller_id', d.keep_id
FROM identity_users u
JOIN (
  SELECT phone, MIN(id) AS keep_id
  FROM identity_users
  WHERE phone IS NOT NULL AND deleted_at IS NULL
  GROUP BY phone
  HAVING COUNT(*) > 1
) d ON d.phone = u.phone AND u.id <> d.keep_id
WHERE u.deleted_at IS NULL;

UPDATE identity_users u
JOIN (
  SELECT phone, MIN(id) AS keep_id
  FROM identity_users
  WHERE phone IS NOT NULL AND deleted_at IS NULL
  GROUP BY phone
  HAVING COUNT(*) > 1
) d ON d.phone = u.phone AND u.id <> d.keep_id
SET u.phone = NULL
WHERE u.deleted_at IS NULL;

-- 邮箱同口径（邮箱登录同样是 ORDER BY id ASC）。
INSERT INTO identity_contact_dedup_archive (user_id, field, old_value, reason, kept_user_id)
SELECT u.id, 'email', u.email, 'duplicate_kept_smaller_id', d.keep_id
FROM identity_users u
JOIN (
  SELECT email, MIN(id) AS keep_id
  FROM identity_users
  WHERE email IS NOT NULL AND deleted_at IS NULL
  GROUP BY email
  HAVING COUNT(*) > 1
) d ON d.email = u.email AND u.id <> d.keep_id
WHERE u.deleted_at IS NULL;

UPDATE identity_users u
JOIN (
  SELECT email, MIN(id) AS keep_id
  FROM identity_users
  WHERE email IS NOT NULL AND deleted_at IS NULL
  GROUP BY email
  HAVING COUNT(*) > 1
) d ON d.email = u.email AND u.id <> d.keep_id
SET u.email = NULL
WHERE u.deleted_at IS NULL;

-- ── 3. 生成列：只在活跃行上取值（幂等 DDL）────────────────────────────
--
-- MySQL 8 不支持 `ADD COLUMN IF NOT EXISTS`，按 000002 的既有模式先查
-- information_schema 再决定是否执行。为什么必须幂等：一次 up 在中途失败会
-- 让 schema_migrations 停在 dirty，运维 force 后重跑时，已成功的 DDL 若
-- 再执行一次就会以 1060（Duplicate column）失败，把数据库再次卡住。
SET @has_phone_unique := (
  SELECT COUNT(*) FROM information_schema.columns
  WHERE table_schema = DATABASE()
    AND table_name = 'identity_users'
    AND column_name = 'phone_unique'
);
SET @ddl_phone_unique := IF(@has_phone_unique = 0,
  'ALTER TABLE identity_users ADD COLUMN phone_unique VARCHAR(32) GENERATED ALWAYS AS (CASE WHEN deleted_at IS NULL THEN phone ELSE NULL END) STORED COMMENT ''活跃行才有值；配合 uk_phone_unique 防并发改绑同号''',
  'SELECT ''phone_unique already exists, skipping'' AS note');
PREPARE stmt_phone_unique FROM @ddl_phone_unique;
EXECUTE stmt_phone_unique;
DEALLOCATE PREPARE stmt_phone_unique;

SET @has_email_unique := (
  SELECT COUNT(*) FROM information_schema.columns
  WHERE table_schema = DATABASE()
    AND table_name = 'identity_users'
    AND column_name = 'email_unique'
);
SET @ddl_email_unique := IF(@has_email_unique = 0,
  'ALTER TABLE identity_users ADD COLUMN email_unique VARCHAR(191) GENERATED ALWAYS AS (CASE WHEN deleted_at IS NULL THEN email ELSE NULL END) STORED COMMENT ''活跃行才有值；配合 uk_email_unique 防并发改绑同邮箱''',
  'SELECT ''email_unique already exists, skipping'' AS note');
PREPARE stmt_email_unique FROM @ddl_email_unique;
EXECUTE stmt_email_unique;
DEALLOCATE PREPARE stmt_email_unique;

-- ── 4. 唯一约束：数据库兜底，不再依赖应用层加锁（幂等）────────────────
SET @has_uk_phone := (
  SELECT COUNT(*) FROM information_schema.statistics
  WHERE table_schema = DATABASE()
    AND table_name = 'identity_users'
    AND index_name = 'uk_phone_unique'
);
SET @ddl_uk_phone := IF(@has_uk_phone = 0,
  'ALTER TABLE identity_users ADD UNIQUE KEY uk_phone_unique (phone_unique)',
  'SELECT ''uk_phone_unique already exists, skipping'' AS note');
PREPARE stmt_uk_phone FROM @ddl_uk_phone;
EXECUTE stmt_uk_phone;
DEALLOCATE PREPARE stmt_uk_phone;

SET @has_uk_email := (
  SELECT COUNT(*) FROM information_schema.statistics
  WHERE table_schema = DATABASE()
    AND table_name = 'identity_users'
    AND index_name = 'uk_email_unique'
);
SET @ddl_uk_email := IF(@has_uk_email = 0,
  'ALTER TABLE identity_users ADD UNIQUE KEY uk_email_unique (email_unique)',
  'SELECT ''uk_email_unique already exists, skipping'' AS note');
PREPARE stmt_uk_email FROM @ddl_uk_email;
EXECUTE stmt_uk_email;
DEALLOCATE PREPARE stmt_uk_email;
