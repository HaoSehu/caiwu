-- identity 域初始化（用户 / 管理员 / RBAC / 会员等级 / 实名认证 / 站内通知）
--
-- 依据：
--   - 结构真源：backend/database/schema/mysql-schema.sql（旧库 111 表实测 DDL）
--   - 设计：docs/SCHEMA-DESIGN.md §4.1 identity_users、§0 设计原则、§4.2 referral_accounts
--   - 域模型：docs/DOMAIN-MODEL.md §3.4
--   - 表名映射：docs/TABLE-MAP.md §identity（旧名 → 新名一律加域前缀）
--
-- 硬规则落地：
--   1. 金额一律 BIGINT 分，字段名 *_cents；**无 DECIMAL / FLOAT 金额列**。
--      本域唯一旧金额列：users.total_sales_amount DECIMAL(12,2) → total_sales_cents；
--      member_level_group_discounts.discount_value DECIMAL(12,2) → 按类型拆两列（见该表）。
--   2. 时间一律 DATETIME(3)。
--   3. 外键仅限域内：identity_* 之间可建 FK；跨域引用（marketing_product_groups、
--      promotion_ambassadors）只存 ID 不建 FK。
--   4. 加密列命名 *_encrypted，注释标明「加密存储」；解密失败必须 fail-fast（P0 R-23）。
--   5. 不写触发器（本机 DB 用户无 SUPER 权限，见 000001 注释）。
--
-- 与旧表的差异（REDESIGN，ETL 必读）：
--   - users：旧 email/phone 唯一索引因软删释放而改为普通索引（SCHEMA-DESIGN §4.1），
--     登录凭据收敛为 account + password_hash + password_algo（P0 R-28 legacy md5 惰性 rehash）。
--   - users.is_verified 不再独立成列：由 verification_status = 2 表达，ETL 需校验两者一致。
--   - users.total_sales_amount → total_sales_cents（分）。
--   - user_accounts 拆分（MIGRATION-MAP §5、SCHEMA-DESIGN §4.2）：
--     cash_balance → finance_accounts；referral_* 四列 → referral_accounts（独立资金真源）。
--     本域只保留 identity_user_accounts（授信额度），**不重复建余额列**，避免第二资金真源。
--   - admin_users.mfa_secret → mfa_secret_encrypted（后缀规范）。
--   - verification_histories.id_card → id_card_encrypted（旧为 LegacyEncrypted）。

-- 1. 会员等级（users.member_level_id 的依赖）
CREATE TABLE identity_member_levels (
  id          BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
  name        VARCHAR(50) NOT NULL,
  status      TINYINT NOT NULL DEFAULT 1 COMMENT '0=禁用 1=启用',
  remark      VARCHAR(255) NULL,
  created_at  DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3),
  updated_at  DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3) ON UPDATE CURRENT_TIMESTAMP(3),
  PRIMARY KEY (id),
  CONSTRAINT ck_member_level_status CHECK (status IN (0, 1))
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci
  COMMENT='会员等级：名称、启用状态与备注';

-- 2. 管理端角色（admin_users.role_id 的依赖）
CREATE TABLE identity_roles (
  id          BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
  name        VARCHAR(50) NOT NULL COMMENT '角色标识（唯一）',
  label       VARCHAR(100) NULL COMMENT '显示名',
  -- 旧 permission_ids JSON 数组的语义保留为权限码数组；原子权限码见
  -- app/Support/AdminPermissions.php（80 常量 / 16 分组）。P3 若拆 role_permissions 表，
  -- 本列作为迁移来源保留。
  permissions JSON NOT NULL COMMENT '权限码数组',
  created_at  DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3),
  updated_at  DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3) ON UPDATE CURRENT_TIMESTAMP(3),
  PRIMARY KEY (id),
  UNIQUE KEY uk_name (name)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci
  COMMENT='管理端角色：角色标识、显示名与权限码数组';

-- 3. 管理员账号
CREATE TABLE identity_admin_users (
  id                   BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
  username             VARCHAR(50) NOT NULL COMMENT '管理员登录账号，全局唯一',
  password_hash        VARCHAR(255) NOT NULL COMMENT '登录密码哈希（bcrypt）',
  mfa_secret_encrypted VARCHAR(512) NULL COMMENT '加密存储：TOTP 密钥密文；未绑定为 NULL',
  mfa_enabled_at       DATETIME(3) NULL COMMENT 'MFA 启用时间，NULL 表示未启用',
  mfa_recovery_codes   JSON NULL COMMENT '恢复码哈希数组，仅存 Hash 结果',
  role_id              BIGINT UNSIGNED NOT NULL COMMENT '所属管理员角色',
  nickname             VARCHAR(50) NULL COMMENT '显示昵称',
  email                VARCHAR(100) NULL COMMENT '联系邮箱',
  status               TINYINT NOT NULL DEFAULT 1 COMMENT '0=禁用 1=正常',
  last_login_at        DATETIME(3) NULL,
  last_login_ip        VARCHAR(45) NULL COMMENT '兼容 IPv6',
  created_at           DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3),
  updated_at           DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3) ON UPDATE CURRENT_TIMESTAMP(3),
  PRIMARY KEY (id),
  UNIQUE KEY uk_username (username),
  KEY idx_role (role_id),
  KEY idx_email (email),
  CONSTRAINT fk_admin_users_role FOREIGN KEY (role_id)
    REFERENCES identity_roles (id) ON DELETE RESTRICT,
  CONSTRAINT ck_admin_user_status CHECK (status IN (0, 1))
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci
  COMMENT='管理员账号：登录凭据、MFA 密文、启用状态与最近登录信息';

-- 4. 管理员-角色关联
CREATE TABLE identity_admin_user_roles (
  id            BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
  admin_user_id BIGINT UNSIGNED NOT NULL,
  role_id       BIGINT UNSIGNED NOT NULL,
  PRIMARY KEY (id),
  UNIQUE KEY uk_admin_role (admin_user_id, role_id),
  KEY idx_role (role_id),
  CONSTRAINT fk_aur_admin_user FOREIGN KEY (admin_user_id)
    REFERENCES identity_admin_users (id) ON DELETE CASCADE,
  CONSTRAINT fk_aur_role FOREIGN KEY (role_id)
    REFERENCES identity_roles (id) ON DELETE RESTRICT
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci
  COMMENT='管理员角色关联：一行一条管理员与角色的绑定';

-- 5. 会员（口令、资料、等级、推荐关系、实名状态）
CREATE TABLE identity_users (
  id                        BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
  account                   VARCHAR(191) NOT NULL COMMENT '登录账号（手机号/邮箱/用户名）',
  password_hash             VARCHAR(255) NOT NULL,
  password_algo             VARCHAR(24) NOT NULL DEFAULT 'bcrypt'
                            COMMENT 'bcrypt / legacy_zjmf_md5（登录成功后惰性 rehash）',
  email                     VARCHAR(191) NULL,
  phone                     VARCHAR(32) NULL,
  phone_masked              VARCHAR(32) NULL COMMENT 'PII 脱敏列；列表接口只查此列',
  display_name              VARCHAR(64) NOT NULL DEFAULT '' COMMENT '显示昵称，空串=未设置',
  customer_type             VARCHAR(16) NOT NULL DEFAULT 'personal'
                            COMMENT 'personal 个人 / enterprise 企业 / channel 渠道',
  member_level_id           BIGINT UNSIGNED NULL COMMENT '会员等级，NULL=未分级',
  company                   VARCHAR(100) NOT NULL DEFAULT '' COMMENT '公司名称',
  qq                        VARCHAR(30) NOT NULL DEFAULT '',
  alipay_real_name          VARCHAR(80) NOT NULL DEFAULT '' COMMENT '支付宝收款人姓名（退款打款）',
  alipay_account            VARCHAR(254) NULL COMMENT '支付宝收款账号（退款打款）',
  real_name                 VARCHAR(50) NOT NULL DEFAULT '' COMMENT '实名认证姓名',
  id_card_encrypted         VARCHAR(512) NULL COMMENT '加密存储：证件号（旧 LegacyEncrypted 重加密）',
  verification_status       TINYINT NOT NULL DEFAULT 0
                            COMMENT '0=未认证 1=认证中 2=已认证 3=认证失败（旧 is_verified 由此推导）',
  verification_message      VARCHAR(255) NOT NULL DEFAULT '' COMMENT '实名认证状态描述',
  verification_certify_id   VARCHAR(100) NULL COMMENT '实名平台 certify_id',
  verified_at               DATETIME(3) NULL COMMENT '实名认证通过时间',
  referral_code             VARCHAR(24) NULL COMMENT '推荐码，唯一',
  referrer_user_id          BIGINT UNSIGNED NULL COMMENT '推荐人，NULL=无推荐关系',
  referred_at               DATETIME(3) NULL COMMENT '推荐关系建立时间',
  promotion_ambassador_id   BIGINT UNSIGNED NULL COMMENT '推广大使档位（marketing 域，仅存 ID）',
  total_sales_cents         BIGINT NOT NULL DEFAULT 0 COMMENT '累计消费（分），推荐业绩口径',
  -- 通知偏好（旧 7 个 tinyint 开关，语义原样保留）
  login_email_alert         TINYINT(1) NOT NULL DEFAULT 1 COMMENT '登录邮件提醒 0关闭 1开启',
  login_notify              TINYINT(1) NOT NULL DEFAULT 1 COMMENT '账号登录提醒',
  login_location_alert      TINYINT(1) NOT NULL DEFAULT 1 COMMENT '异地登录提醒',
  password_change_alert     TINYINT(1) NOT NULL DEFAULT 1 COMMENT '密码变更提醒',
  phone_change_alert        TINYINT(1) NOT NULL DEFAULT 1 COMMENT '手机号变更提醒',
  email_change_alert        TINYINT(1) NOT NULL DEFAULT 1 COMMENT '邮箱变更提醒',
  marketing_alert           TINYINT(1) NOT NULL DEFAULT 0 COMMENT '营销提醒接收',
  status                    TINYINT NOT NULL DEFAULT 1 COMMENT '0=禁用 1=正常',
  last_login_ip             VARCHAR(45) NULL,
  last_login_at             DATETIME(3) NULL,
  admin_note                TEXT NULL COMMENT '管理员备注',
  deleted_at                DATETIME(3) NULL COMMENT '软删时间（软删时释放 email/phone/referral_code 唯一性）',
  created_at                DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3),
  updated_at                DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3) ON UPDATE CURRENT_TIMESTAMP(3),
  PRIMARY KEY (id),
  UNIQUE KEY uk_account (account),
  UNIQUE KEY uk_referral_code (referral_code),
  -- 设计取舍（SCHEMA-DESIGN §4.1）：email/phone 因「软删释放唯一性」不做唯一索引，
  -- 冲突检测由应用层加锁完成；账号唯一性由 uk_account 保证。
  KEY idx_email (email),
  KEY idx_phone (phone),
  KEY idx_status_id (status, id),
  KEY idx_verification (verification_status, id),
  KEY idx_customer_type (customer_type),
  KEY idx_member_level (member_level_id),
  KEY idx_referrer_referred (referrer_user_id, referred_at),
  KEY idx_promotion_ambassador (promotion_ambassador_id),
  KEY idx_created_at (created_at),
  KEY idx_deleted_at (deleted_at),
  CONSTRAINT fk_users_member_level FOREIGN KEY (member_level_id)
    REFERENCES identity_member_levels (id) ON DELETE SET NULL,
  CONSTRAINT fk_users_referrer FOREIGN KEY (referrer_user_id)
    REFERENCES identity_users (id) ON DELETE SET NULL,
  CONSTRAINT ck_user_status CHECK (status IN (0, 1)),
  CONSTRAINT ck_user_customer_type CHECK (customer_type IN ('personal', 'enterprise', 'channel')),
  CONSTRAINT ck_user_verification_status CHECK (verification_status BETWEEN 0 AND 3),
  CONSTRAINT ck_user_password_algo CHECK (password_algo IN ('bcrypt', 'legacy_zjmf_md5')),
  CONSTRAINT ck_user_total_sales CHECK (total_sales_cents >= 0)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci
  COMMENT='会员：登录凭据、资料、等级、推荐关系与实名认证状态；软删保留 deleted_at';

-- 6. 账户扩展（仅授信；现金与推荐奖励余额分属 finance / referral 域）
--
-- 旧 user_accounts 的处置（MIGRATION-MAP §5、DOMAIN-MODEL §2.1.1）：
--   cash_balance            → finance_accounts.available_cents（唯一真源，000001）
--   referral_* 四列         → referral_accounts（独立资金真源，红队 B-3）
--   credit_limit            → 本表
-- 本表**不重复存任何余额**，否则会出现第二个资金真源。
CREATE TABLE identity_user_accounts (
  user_id            BIGINT UNSIGNED NOT NULL COMMENT '同时作为主键，与 identity_users 1:1',
  credit_limit_cents BIGINT NOT NULL DEFAULT 0 COMMENT '授信额度（分）',
  version            BIGINT UNSIGNED NOT NULL DEFAULT 0 COMMENT '乐观锁版本',
  created_at         DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3),
  updated_at         DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3) ON UPDATE CURRENT_TIMESTAMP(3),
  PRIMARY KEY (user_id),
  CONSTRAINT fk_user_accounts_user FOREIGN KEY (user_id)
    REFERENCES identity_users (id) ON DELETE RESTRICT,
  CONSTRAINT ck_credit_limit_nonneg CHECK (credit_limit_cents >= 0)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci
  COMMENT='账户扩展：仅授信额度；现金余额在 finance_accounts，推荐奖励在 referral_accounts';

-- 7. 站内通知（用户端消息中心）
CREATE TABLE identity_user_notifications (
  id                BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
  user_id           BIGINT UNSIGNED NOT NULL,
  type              VARCHAR(50) NOT NULL
                    COMMENT 'order_paid/service_renew_reminder/service_expire_reminder 等',
  title             VARCHAR(191) NOT NULL,
  content           TEXT NULL,
  link              VARCHAR(255) NULL COMMENT '点击跳转的前端路由',
  data              JSON NULL COMMENT '附加业务数据',
  read_at           DATETIME(3) NULL,
  created_at        DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3),
  updated_at        DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3) ON UPDATE CURRENT_TIMESTAMP(3),
  PRIMARY KEY (id),
  KEY idx_user_read (user_id, read_at),
  KEY idx_user_created (user_id, created_at),
  KEY idx_type (type),
  CONSTRAINT fk_user_notifications_user FOREIGN KEY (user_id)
    REFERENCES identity_users (id) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci
  COMMENT='站内通知：通知类型、标题正文、跳转链接与已读时间';

-- 8. 实名认证历史（append 语义，逐次提交一条）
CREATE TABLE identity_verification_histories (
  id                         BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
  user_id                    BIGINT UNSIGNED NOT NULL,
  real_name                  VARCHAR(50) NOT NULL DEFAULT '',
  id_card_encrypted          VARCHAR(512) NOT NULL DEFAULT ''
                             COMMENT '加密存储：证件号（旧 LegacyEncrypted 重加密）',
  verification_status        TINYINT NOT NULL DEFAULT 1 COMMENT '1=认证中 2=已认证 3=认证失败',
  verification_message       VARCHAR(255) NOT NULL DEFAULT '',
  verification_certify_id    VARCHAR(100) NULL,
  verification_biz_code      VARCHAR(30) NOT NULL DEFAULT 'FACE',
  verification_type          VARCHAR(20) NOT NULL DEFAULT 'personal',
  -- 认证渠道插件快照（plugin 域，仅存 ID/键，不建 FK）
  plugin_id                  BIGINT UNSIGNED NULL COMMENT '实名认证插件 ID 快照',
  plugin_key                 VARCHAR(120) NULL COMMENT '插件标识快照',
  plugin_name                VARCHAR(120) NULL COMMENT '插件名称快照',
  driver_key                 VARCHAR(120) NULL COMMENT '驱动标识快照，渠道排障用',
  submitted_at               DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3),
  completed_at               DATETIME(3) NULL,
  created_at                 DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3),
  updated_at                 DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3) ON UPDATE CURRENT_TIMESTAMP(3),
  PRIMARY KEY (id),
  KEY idx_user_submitted (user_id, submitted_at),
  KEY idx_certify_id (verification_certify_id),
  KEY idx_user_id_ordered (user_id, id),
  KEY idx_plugin_submitted (plugin_id, submitted_at),
  CONSTRAINT fk_verification_histories_user FOREIGN KEY (user_id)
    REFERENCES identity_users (id) ON DELETE RESTRICT,
  CONSTRAINT ck_verification_history_status CHECK (verification_status IN (1, 2, 3))
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci
  COMMENT='实名认证历史：每次提交的证件信息、认证状态与完成时间';

-- 9. 会员等级 × 营销组折扣矩阵
--
-- 旧 discount_value DECIMAL(12,2) 的语义（旧注释）：discount_type=1 时为保留比例
-- （90 表示九折），=2 时为固定减免额。DECIMAL 金额列被硬规则禁止，故拆两列：
--   type=1 → discount_ratio_bp 万分比（9000 = 九折 = 保留 90%）
--   type=2 → discount_amount_cents 分
-- 二者互斥，由 CHECK 保证；ETL：90.00 → 9000，12.34 → 1234。
CREATE TABLE identity_member_level_group_discounts (
  id                          BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
  member_level_id             BIGINT UNSIGNED NOT NULL,
  marketing_product_group_id  BIGINT UNSIGNED NOT NULL
                              COMMENT 'marketing 域营销组 ID（跨域仅存 ID，不建 FK）',
  discount_type               TINYINT NOT NULL COMMENT '1=保留比例（万分比） 2=固定减免（分）',
  discount_ratio_bp           INT UNSIGNED NULL COMMENT '保留比例，万分比；9000=九折',
  discount_amount_cents       BIGINT NULL COMMENT '固定减免金额（分）',
  created_at                  DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3),
  updated_at                  DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3) ON UPDATE CURRENT_TIMESTAMP(3),
  PRIMARY KEY (id),
  UNIQUE KEY uk_level_group (member_level_id, marketing_product_group_id),
  KEY idx_group (marketing_product_group_id),
  CONSTRAINT fk_mlgd_level FOREIGN KEY (member_level_id)
    REFERENCES identity_member_levels (id) ON DELETE RESTRICT,
  CONSTRAINT ck_mlgd_shape CHECK (
    (discount_type = 1 AND discount_ratio_bp IS NOT NULL
       AND discount_ratio_bp BETWEEN 0 AND 10000 AND discount_amount_cents IS NULL)
    OR (discount_type = 2 AND discount_amount_cents IS NOT NULL
       AND discount_amount_cents >= 0 AND discount_ratio_bp IS NULL)
  )
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci
  COMMENT='会员等级与营销组折扣矩阵：比例按万分比、固定减免按分';

-- 10. 管理员登录审计
--
-- admin_user_id 允许 NULL（未知账号尝试），故**不建 FK**，避免审计行被约束阻塞；
-- 快照列（username/nickname/role_name）保证管理员改名或删除后审计仍可读。
CREATE TABLE identity_admin_login_logs (
  id               BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
  admin_user_id    BIGINT UNSIGNED NULL COMMENT '管理员 ID；未知账号为 NULL',
  username         VARCHAR(64) NOT NULL COMMENT '登录时输入的账号快照',
  nickname         VARCHAR(64) NOT NULL DEFAULT '' COMMENT '昵称快照',
  role_name        VARCHAR(64) NOT NULL DEFAULT '' COMMENT '角色名称快照',
  status           TINYINT UNSIGNED NOT NULL DEFAULT 0 COMMENT '登录结果：1成功 0失败',
  failure_reason   VARCHAR(32) NOT NULL DEFAULT ''
                   COMMENT 'invalid_credentials / account_disabled',
  client_ip        VARCHAR(45) NOT NULL DEFAULT '' COMMENT '客户端 IP',
  browser          VARCHAR(64) NOT NULL DEFAULT '',
  operating_system VARCHAR(64) NOT NULL DEFAULT '',
  logged_at        DATETIME(3) NOT NULL COMMENT '登录尝试时间',
  created_at       DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3),
  updated_at       DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3) ON UPDATE CURRENT_TIMESTAMP(3),
  PRIMARY KEY (id),
  KEY idx_logged_at_id (logged_at, id),
  KEY idx_admin_logged_at (admin_user_id, logged_at),
  KEY idx_ip_logged_at (client_ip, logged_at),
  KEY idx_status_logged_at (status, logged_at),
  CONSTRAINT ck_admin_login_status CHECK (status IN (0, 1))
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci
  COMMENT='管理员登录尝试审计：账号/昵称/角色快照与失败原因、客户端环境';
