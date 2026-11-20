-- sms 域初始化（商品化短信，高风险域）
--
-- 结构真源：
--   1. backend/database/schema/mysql-schema.sql:2194-2593（旧库 13 张 sms_* 表）
--   2. 该 dump 早于 2026-11-15 的两个线上迁移，故以下增量以迁移文件为准：
--      - sms_signatures.is_platform + (is_platform,status) 索引
--        （backend/database/migrations/2026_11_15_000010_add_is_platform_to_sms_signatures.php）
--      - sms_templates.code 已在 2026_11_15_000004 删除；dump 中已无该列，一致。
--
-- 表名：TABLE-MAP.md 的字面映射是「域前缀 + 旧表名」，对已含域词的旧名会产生
--   sms_sms_channels 这类双前缀（docs/RUNLOG.md「机械加前缀产生重复」已记录为缺陷）。
--   本域按 docs/SCHEMA-DESIGN.md §4.3 的既定写法（sms_channels / sms_channel_routes /
--   sms_resource_packs / sms_pack_transactions）保留单前缀，与 000011_catalog、
--   000018_content、000016_ticket 的落地约定一致；任务约定「SCHEMA-DESIGN 优先」。
--   13 张表：sms_accounts, sms_anomaly_events, sms_channel_routes, sms_channels,
--   sms_guard_events, sms_pack_transactions, sms_package_skus, sms_payg_charges,
--   sms_pricing_rules, sms_provider_templates, sms_resource_packs, sms_signatures,
--   sms_templates。
--
-- 原则（docs/SCHEMA-DESIGN.md §0）：
--   1. 金额一律 BIGINT 存「分」，字段名 *_cents；禁 DECIMAL / FLOAT。
--      旧库的 INT UNSIGNED 金额列（sms_channels.price_cents_per_segment、
--      sms_package_skus.price_cents、sms_pricing_rules.unit_price_cents、
--      sms_resource_packs.unit_price_cents、sms_payg_charges.unit_price_cents /
--      amount_cents）统一升为 BIGINT，避免条数/单价放大后溢出。
--   2. 时间统一 DATETIME(3)。旧库可空的时间列保持 NULL 可空（DEFAULT CURRENT_TIMESTAMP(3)
--      只对新插入生效），避免 ETL 把历史 NULL 伪造成迁移时刻（同 000011_catalog 注释）。
--      旧库本身 NOT NULL 的 created_at（sms_anomaly_events / sms_pack_transactions /
--      sms_payg_charges）保持 NOT NULL。
--   3. 不建跨域外键：user_id（identity_users）、invoice_id（billing_invoices）、
--      ledger_entry_id（finance_ledger_entries）、reviewed_by（identity_admin_users）、
--      batch_id/message_id（sms_messages，另批建表）、business_code
--      （notification_templates）均只存 ID 并在列注释标明逻辑外键来源。
--      域内关联保留外键（routes→channels、accounts→pricing_rules、packs→skus、
--      pack_transactions→packs）。
--   4. 不写触发器：旧库实测无 SUPER 权限（MySQL error 1419），触发器会让 migrate up
--      失败（与 000001_init_finance.up.sql 第 9 节一致）。append-only
--      （sms_pack_transactions）由 repository 只暴露 Insert + DB 权限撤销两层保证。
--   5. 软删：13 张旧表均无 deleted_at（旧库以 status 表达停用），故本域不设软删列。
--   6. 加密列：本域 13 张表**无** mfa_secret / secret_json / connection_secret /
--      configuration_encrypted 一类的密文列，故不需要 platform_secrets 收敛。
--      sms_accounts.notify_email 属 PII（design/p1/OPS-MISC.md 敏感列清单），
--      API 与日志层必须脱敏，但不落密文；sms_provider_templates.raw_json 是
--      「脱敏后的运营商响应摘要」，仅审计用，不含凭证。
--   7. 索引：旧库索引与唯一约束逐条保留，新索引名后以 COMMENT 标注原索引名。

-- ─────────────────────────────────────────────────────────────
-- 1. 按量单价规则（必须先于账户创建，账户引用它）
CREATE TABLE sms_pricing_rules (
  id                BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
  scope             VARCHAR(16) NOT NULL COMMENT '生效范围：global 全局、tenant 租户专属',
  user_id           BIGINT UNSIGNED NULL COMMENT 'scope=tenant 时的租户主键；global 必须为空',
  min_count         INT UNSIGNED NOT NULL DEFAULT 0 COMMENT '阶梯起点（按月计费条数）',
  unit_price_cents  BIGINT NOT NULL COMMENT '每条单价（分）；旧库 INT UNSIGNED',
  currency          CHAR(3) NOT NULL DEFAULT 'CNY' COMMENT '币种',
  effective_from    DATETIME(3) NULL COMMENT '生效开始时间，空=立即',
  effective_to      DATETIME(3) NULL COMMENT '生效结束时间，空=长期',
  status            TINYINT(1) NOT NULL DEFAULT 1 COMMENT '启用状态',
  created_at        DATETIME(3) NULL DEFAULT CURRENT_TIMESTAMP(3),
  updated_at        DATETIME(3) NULL DEFAULT CURRENT_TIMESTAMP(3) ON UPDATE CURRENT_TIMESTAMP(3),
  PRIMARY KEY (id),
  KEY idx_scope_user_status (scope, user_id, status) COMMENT '原索引 sms_pricing_scope_user_status_idx',
  KEY idx_scope_min (scope, min_count) COMMENT '原索引 sms_pricing_scope_min_idx',
  CONSTRAINT ck_price_nonneg CHECK (unit_price_cents >= 0),
  -- 与 finance_ledger_entries 的 ck_ledger_account_by_type 同构：
  -- 租户规则必须挂租户，全局规则不得挂租户。ETL 前须按此校验存量。
  CONSTRAINT ck_price_scope_user CHECK (
    (scope = 'tenant' AND user_id IS NOT NULL)
    OR (scope = 'global' AND user_id IS NULL)
  )
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci
  COMMENT='短信按量单价规则：全局阶梯与租户专属，发送时快照进账单批次';

-- ─────────────────────────────────────────────────────────────
-- 2. 发信通道（P0 R-29：结构必须建；解析不到通道要硬失败，禁止回落上游默认）
CREATE TABLE sms_channels (
  id                      BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
  code                    VARCHAR(32) NOT NULL COMMENT '通道编码，平台内唯一',
  name                    VARCHAR(64) NOT NULL COMMENT '通道展示名称',
  provider_key            VARCHAR(64) NOT NULL COMMENT '上游驱动 key（如 stay33、aliyun）；必须等于当前短信驱动绑定，否则 42207 硬失败',
  provider_channel_id     INT NOT NULL DEFAULT 0 COMMENT '上游通道 ID，0=由上游选默认',
  status                  TINYINT(1) NOT NULL DEFAULT 1 COMMENT '启用状态',
  priority                SMALLINT UNSIGNED NOT NULL DEFAULT 100 COMMENT '路由优先级，越小越优先',
  weight                  SMALLINT UNSIGNED NOT NULL DEFAULT 100 COMMENT '同优先级分流权重',
  price_cents_per_segment BIGINT NOT NULL DEFAULT 0 COMMENT '成本单价（分/条），仅成本核算；旧库 INT UNSIGNED',
  daily_cap               INT UNSIGNED NOT NULL DEFAULT 0 COMMENT '单日条数上限，0=不限',
  supports_regions_json   JSON NULL COMMENT '支持地区列表，null=不限制',
  last_health_at          DATETIME(3) NULL COMMENT '最近一次健康检查/测试发送时间',
  created_at              DATETIME(3) NULL DEFAULT CURRENT_TIMESTAMP(3),
  updated_at              DATETIME(3) NULL DEFAULT CURRENT_TIMESTAMP(3) ON UPDATE CURRENT_TIMESTAMP(3),
  PRIMARY KEY (id),
  UNIQUE KEY uk_code (code) COMMENT '原索引 sms_channels_code_unique',
  KEY idx_status_priority (status, priority) COMMENT '原索引 sms_channels_status_priority_idx',
  KEY idx_provider (provider_key) COMMENT '原索引 sms_channels_provider_idx'
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci
  COMMENT='平台可用发信通道，对应上游 channel_id；通道未配好时必须硬失败，禁止静默回落上游默认通道';

-- ─────────────────────────────────────────────────────────────
-- 3. 租户短信账户（与 identity_users 1:1，跨域不建外键）
CREATE TABLE sms_accounts (
  id                         BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
  user_id                    BIGINT UNSIGNED NOT NULL COMMENT '租户用户主键（逻辑外键 → identity_users.id，跨域不建 FK）',
  status                     VARCHAR(16) NOT NULL DEFAULT 'active' COMMENT '账户状态：active 正常、suspended 停用',
  payg_enabled               TINYINT(1) NOT NULL DEFAULT 0 COMMENT '是否开通按量计费（关=只能用资源包）',
  billing_status             VARCHAR(16) NOT NULL DEFAULT 'ok' COMMENT '计费状态：ok 正常、insufficient 欠费',
  pricing_rule_id            BIGINT UNSIGNED NULL COMMENT '绑定的租户专属单价规则，空=用全局阶梯',
  allow_channel_choice       TINYINT(1) NOT NULL DEFAULT 0 COMMENT '是否允许租户自选通道；默认关闭，避免绕开成本路由',
  allow_template_submit      TINYINT(1) NULL COMMENT '是否允许该租户提交模板；null=跟随平台开关',
  observation_until          DATETIME(3) NULL COMMENT '智能检查观察期截止时间，首次开通时按全局值固化',
  notify_email               VARCHAR(191) NOT NULL DEFAULT '' COMMENT '用量异常提醒收件邮箱（PII，API/日志层须脱敏），空=回落到账号邮箱',
  anti_abuse_interval_seconds INT UNSIGNED NOT NULL DEFAULT 30 COMMENT '同一号码最小发送间隔（秒），0=不限',
  anti_abuse_phone_hour_limit SMALLINT UNSIGNED NOT NULL DEFAULT 5 COMMENT '同一号码每小时上限，0=不限',
  anti_abuse_phone_day_limit  SMALLINT UNSIGNED NOT NULL DEFAULT 10 COMMENT '同一号码每天上限，0=不限',
  anti_abuse_account_day_limit INT UNSIGNED NOT NULL DEFAULT 0 COMMENT '本账号每天发送上限，0=不限',
  anti_abuse_enabled         TINYINT(1) NOT NULL DEFAULT 1 COMMENT '防刷总开关',
  smart_check_enabled        TINYINT(1) NOT NULL DEFAULT 0 COMMENT '智能检查开关（告警型，不阻断发送）',
  smart_check_overrides_json JSON NULL COMMENT '租户覆盖的智能检查阈值，null=全用平台默认',
  created_at                 DATETIME(3) NULL DEFAULT CURRENT_TIMESTAMP(3),
  updated_at                 DATETIME(3) NULL DEFAULT CURRENT_TIMESTAMP(3) ON UPDATE CURRENT_TIMESTAMP(3),
  PRIMARY KEY (id),
  UNIQUE KEY uk_user (user_id) COMMENT '原索引 sms_accounts_user_unique',
  KEY idx_status_payg (status, payg_enabled) COMMENT '原索引 sms_accounts_status_payg_idx',
  KEY idx_pricing_rule (pricing_rule_id) COMMENT '原索引 sms_accounts_pricing_rule_idx',
  CONSTRAINT fk_accounts_pricing_rule FOREIGN KEY (pricing_rule_id)
    REFERENCES sms_pricing_rules (id) ON DELETE SET NULL,
  CONSTRAINT ck_abuse_switch CHECK (anti_abuse_enabled IN (0, 1))
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci
  COMMENT='租户短信账户，与 identity_users 1:1；承载按量开通、观察期与租户级配置覆盖';

-- ─────────────────────────────────────────────────────────────
-- 4. 通道路由（租户专线 → 租户规则 → 全局规则 → 硬失败）
CREATE TABLE sms_channel_routes (
  id          BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
  user_id     BIGINT UNSIGNED NULL COMMENT '生效租户（逻辑外键 → identity_users.id），null=全局规则',
  channel_id  BIGINT UNSIGNED NOT NULL COMMENT '命中的通道',
  priority    SMALLINT UNSIGNED NOT NULL DEFAULT 100 COMMENT '匹配优先级，越小越先',
  match_type  VARCHAR(24) NOT NULL DEFAULT 'all' COMMENT '匹配方式：all、phone_prefix、signature',
  match_value VARCHAR(128) NOT NULL DEFAULT '' COMMENT '匹配值（前缀或签名归一化名）',
  status      TINYINT(1) NOT NULL DEFAULT 1 COMMENT '启用状态',
  created_at  DATETIME(3) NULL DEFAULT CURRENT_TIMESTAMP(3),
  updated_at  DATETIME(3) NULL DEFAULT CURRENT_TIMESTAMP(3) ON UPDATE CURRENT_TIMESTAMP(3),
  PRIMARY KEY (id),
  KEY idx_status_priority (status, priority) COMMENT '原索引 sms_channel_routes_status_priority_idx',
  KEY idx_user_status (user_id, status) COMMENT '原索引 sms_channel_routes_user_status_idx',
  KEY idx_channel (channel_id) COMMENT '原索引 sms_channel_routes_channel_idx',
  CONSTRAINT fk_routes_channel FOREIGN KEY (channel_id)
    REFERENCES sms_channels (id) ON DELETE RESTRICT,
  CONSTRAINT ck_route_match_type CHECK (match_type IN ('all', 'phone_prefix', 'signature'))
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci
  COMMENT='通道路由规则：租户专线 → 租户规则 → 全局规则 → 硬失败';

-- ─────────────────────────────────────────────────────────────
-- 5. 资源包货架（售价本域自持，不再借用商品 pricing）
CREATE TABLE sms_package_skus (
  id          BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
  code        VARCHAR(32) NOT NULL COMMENT '货架编码，对外稳定标识',
  name        VARCHAR(100) NOT NULL COMMENT '展示名称',
  count       INT UNSIGNED NOT NULL COMMENT '包含发送条数',
  valid_days  INT UNSIGNED NOT NULL COMMENT '有效期天数（自发放起算）',
  price_cents BIGINT NOT NULL DEFAULT 0 COMMENT '售价（分）；旧库 INT UNSIGNED',
  status      TINYINT(1) NOT NULL DEFAULT 1 COMMENT '上下架状态',
  sort_order  INT UNSIGNED NOT NULL DEFAULT 0 COMMENT '排序值，越小越前',
  description VARCHAR(500) NOT NULL DEFAULT '' COMMENT '货架说明',
  created_at  DATETIME(3) NULL DEFAULT CURRENT_TIMESTAMP(3),
  updated_at  DATETIME(3) NULL DEFAULT CURRENT_TIMESTAMP(3) ON UPDATE CURRENT_TIMESTAMP(3),
  PRIMARY KEY (id),
  UNIQUE KEY uk_code (code) COMMENT '原索引 sms_package_skus_code_unique',
  KEY idx_status_sort (status, sort_order) COMMENT '原索引 sms_package_skus_status_sort_idx',
  CONSTRAINT ck_sku_price_nonneg CHECK (price_cents >= 0)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci
  COMMENT='资源包货架：短信域自持价格（分），不借用商品 pricing';

-- ─────────────────────────────────────────────────────────────
-- 6. 资源包实例（FEFO：可用性以 expires_at 为准，不看 status）
CREATE TABLE sms_resource_packs (
  id               BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
  user_id          BIGINT UNSIGNED NOT NULL COMMENT '所属租户（逻辑外键 → identity_users.id）',
  package_no       VARCHAR(40) NOT NULL COMMENT '资源包编号，对外展示与对账',
  sku_id           BIGINT UNSIGNED NULL COMMENT '来源货架项，管理端发放可为空',
  invoice_id       BIGINT UNSIGNED NULL COMMENT '购买来源账单（逻辑外键 → billing_invoices.id，跨域不建 FK），管理端发放为空',
  source           VARCHAR(24) NOT NULL DEFAULT 'purchase' COMMENT '来源：purchase 购买、admin_grant 赠予、compensation 补偿',
  name_snapshot    VARCHAR(100) NOT NULL DEFAULT '' COMMENT '发放时的名称快照，改价改名不影响存量',
  total_count      INT UNSIGNED NOT NULL COMMENT '总条数',
  used_count       INT UNSIGNED NOT NULL DEFAULT 0 COMMENT '已消耗条数',
  remaining_count  INT UNSIGNED NOT NULL COMMENT '剩余条数 = total - used（过期后归零）',
  unit_price_cents BIGINT NOT NULL DEFAULT 0 COMMENT '购买时折算单价（分），仅供成本核算；旧库 INT UNSIGNED',
  status           VARCHAR(16) NOT NULL DEFAULT 'active' COMMENT '状态：active 有效、expired 已过期、depleted 已耗尽',
  effective_at     DATETIME(3) NOT NULL COMMENT '生效时间',
  expires_at       DATETIME(3) NOT NULL COMMENT '过期时间',
  remark           VARCHAR(255) NOT NULL DEFAULT '' COMMENT '备注（管理端发放原因等）',
  created_at       DATETIME(3) NULL DEFAULT CURRENT_TIMESTAMP(3),
  updated_at       DATETIME(3) NULL DEFAULT CURRENT_TIMESTAMP(3) ON UPDATE CURRENT_TIMESTAMP(3),
  PRIMARY KEY (id),
  UNIQUE KEY uk_package_no (package_no) COMMENT '原索引 sms_resource_packs_no_unique',
  -- invoice_id 可空；MySQL 唯一索引允许多个 NULL，符合「管理端发放无账单」
  UNIQUE KEY uk_invoice (invoice_id) COMMENT '原索引 sms_resource_packs_invoice_unique',
  KEY idx_user_status_exp (user_id, status, expires_at) COMMENT '原索引 sms_resource_packs_user_status_exp_idx',
  -- 新增：FEFO 扣减按 expires_at 升序、不依赖 status（DOMAIN-MODEL §3.6）；
  -- 旧库只有 (user_id,status,expires_at)，状态过滤能覆盖，但「不看 status」的
  -- 过期扫描（WHERE expires_at < now()）走这条更短的前缀。
  KEY idx_fefo (user_id, expires_at),
  CONSTRAINT fk_packs_sku FOREIGN KEY (sku_id)
    REFERENCES sms_package_skus (id) ON DELETE SET NULL,
  -- remaining_count 是冗余列（FEFO 扣减时直接更新），单独兜底防负数漂移
  CONSTRAINT ck_pack_remaining_nonneg CHECK (remaining_count >= 0),
  CONSTRAINT ck_pack_used_le_total CHECK (used_count <= total_count)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci
  COMMENT='租户资源包实例：剩余条数按 FEFO 扣减，过期后剩余冻结不可用';

-- ─────────────────────────────────────────────────────────────
-- 7. 资源包流水（append-only：Σ delta_count 可任意时刻重算剩余）
CREATE TABLE sms_pack_transactions (
  id            BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
  pack_id       BIGINT UNSIGNED NOT NULL COMMENT '资源包主键',
  user_id       BIGINT UNSIGNED NOT NULL COMMENT '所属租户（冗余，便于按租户查询）',
  type          VARCHAR(24) NOT NULL COMMENT '类型：grant 发放、consume 消耗、restore 恢复、expire 过期、revoke 收回、adjust 调整',
  delta_count   INT NOT NULL COMMENT '变动条数，消耗为负、发放为正',
  count_after   INT UNSIGNED NOT NULL COMMENT '变动后剩余条数快照',
  message_id    BIGINT UNSIGNED NULL COMMENT '来源发送批次（逻辑外键 → sms_messages.id，另批建表，不建 FK）',
  operator_type VARCHAR(16) NOT NULL DEFAULT 'system' COMMENT '操作者类型：system、admin、client',
  operator_id   BIGINT UNSIGNED NULL COMMENT '操作者主键',
  remark        VARCHAR(255) NOT NULL DEFAULT '' COMMENT '备注',
  created_at    DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3) COMMENT '发生时间',
  PRIMARY KEY (id),
  KEY idx_pack_id (pack_id, id) COMMENT '原索引 sms_pack_tx_pack_id_idx',
  KEY idx_user_time (user_id, created_at) COMMENT '原索引 sms_pack_tx_user_time_idx',
  KEY idx_message (message_id) COMMENT '原索引 sms_pack_tx_message_idx',
  CONSTRAINT fk_pack_tx_pack FOREIGN KEY (pack_id)
    REFERENCES sms_resource_packs (id) ON DELETE RESTRICT,
  CONSTRAINT ck_pack_tx_after_nonneg CHECK (count_after >= 0)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci
  COMMENT='资源包只增流水：发放/消耗/恢复/过期/收回/调整；退款必须写 revoke 行回收权益（R-26）';

-- ─────────────────────────────────────────────────────────────
-- 8. 按量扣费账（与 finance 台账的耦合点，跨域不建外键）
CREATE TABLE sms_payg_charges (
  id               BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
  user_id          BIGINT UNSIGNED NOT NULL COMMENT '扣费租户（逻辑外键 → identity_users.id）',
  batch_id         BIGINT UNSIGNED NOT NULL COMMENT '来源批次（逻辑外键 → sms_messages.id，另批建表）',
  message_id       VARCHAR(24) NOT NULL DEFAULT '' COMMENT '批次号冗余',
  quantity         INT UNSIGNED NOT NULL COMMENT '按量计费条数',
  unit_price_cents BIGINT NOT NULL COMMENT '单价快照（分/条）；旧库 INT UNSIGNED',
  amount_cents     BIGINT NOT NULL COMMENT '扣款金额（分）；旧库 INT UNSIGNED',
  status           VARCHAR(16) NOT NULL DEFAULT 'charged' COMMENT '状态：charged 已扣、refunded 已退、waived 免收、failed 失败',
  ledger_entry_id  BIGINT UNSIGNED NULL COMMENT '逻辑外键 → finance_ledger_entries.id（跨域不建 FK）',
  created_at       DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3),
  PRIMARY KEY (id),
  -- 一个批次只能扣一次：按量扣费幂等的数据库底线
  UNIQUE KEY uk_batch (batch_id) COMMENT '原索引 sms_payg_charges_batch_unique',
  KEY idx_user_time (user_id, created_at) COMMENT '原索引 sms_payg_charges_user_time_idx',
  KEY idx_status (status) COMMENT '原索引 sms_payg_charges_status_idx',
  CONSTRAINT ck_payg_amount_nonneg CHECK (amount_cents >= 0),
  CONSTRAINT ck_payg_unit_price_nonneg CHECK (unit_price_cents >= 0)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci
  COMMENT='短信按量扣费账：一次批次一条，关联 finance 台账行，便于对账与冲正';

-- ─────────────────────────────────────────────────────────────
-- 9. 租户签名（只有 approved 且已回填上游签名 ID 才可用）
CREATE TABLE sms_signatures (
  id                    BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
  user_id               BIGINT UNSIGNED NOT NULL COMMENT '所属租户（逻辑外键 → identity_users.id）；0=平台预留签名',
  is_platform           TINYINT(1) NOT NULL DEFAULT 0 COMMENT '是否平台预留签名（user_id=0，全租户可选用）；线上迁移 2026_11_15_000010 新增，schema dump 未含',
  name                  VARCHAR(64) NOT NULL COMMENT '签名原文（可含【】〖〗）',
  normalized_name       VARCHAR(64) NOT NULL COMMENT '归一化签名（去括号与空白），发送按它匹配',
  status                VARCHAR(24) NOT NULL DEFAULT 'draft' COMMENT '状态：draft 草稿、pending 审核中、approved 通过、rejected 驳回、offline 已下线',
  channel_type          VARCHAR(16) NOT NULL DEFAULT '' COMMENT '短信通道类型：personal 个人、enterprise 企业；空=未填写',
  sign_type             VARCHAR(16) NOT NULL DEFAULT '' COMMENT '签名类型：app、website、other；空=未填写',
  remark                VARCHAR(255) NOT NULL DEFAULT '' COMMENT '申请备注',
  reject_reason         VARCHAR(500) NOT NULL DEFAULT '' COMMENT '驳回原因',
  provider_sign_id      VARCHAR(120) NOT NULL DEFAULT '' COMMENT '上游签名 ID，审核通过后回填',
  provider_sign_name    VARCHAR(64) NOT NULL DEFAULT '' COMMENT '上游签名名称快照',
  provider_key          VARCHAR(64) NOT NULL DEFAULT '' COMMENT '承接提审的上游插件 key（如 mcloud）；空=尚未提交上游',
  provider_status       VARCHAR(16) NOT NULL DEFAULT '' COMMENT '上游审核状态：pending、approved、rejected、deleted、failed',
  provider_status_text  VARCHAR(32) NOT NULL DEFAULT '' COMMENT '上游状态原文，直接展示给租户',
  provider_reason       VARCHAR(500) NOT NULL DEFAULT '' COMMENT '上游驳回/失败原因原文',
  provider_submitted_at DATETIME(3) NULL COMMENT '最近一次提交上游审核的时间',
  provider_synced_at    DATETIME(3) NULL COMMENT '最近一次从上游同步状态的时间',
  is_default            TINYINT(1) NOT NULL DEFAULT 0 COMMENT '是否该租户默认签名，发送未指定时使用',
  usage_count           INT UNSIGNED NOT NULL DEFAULT 0 COMMENT '累计使用条数，仅用于展示',
  submitted_at          DATETIME(3) NULL COMMENT '最近一次提交审核时间',
  reviewed_by           BIGINT UNSIGNED NULL COMMENT '逻辑外键 → identity_admin_users.id（跨域不建 FK）',
  reviewed_at           DATETIME(3) NULL COMMENT '审核时间',
  created_at            DATETIME(3) NULL DEFAULT CURRENT_TIMESTAMP(3),
  updated_at            DATETIME(3) NULL DEFAULT CURRENT_TIMESTAMP(3) ON UPDATE CURRENT_TIMESTAMP(3),
  PRIMARY KEY (id),
  -- 平台行之间同名互斥、且不与租户签名冲突（user_id=0 独立分组）
  UNIQUE KEY uk_user_name (user_id, normalized_name) COMMENT '原索引 sms_signatures_user_name_unique',
  KEY idx_user_status (user_id, status) COMMENT '原索引 sms_signatures_user_status_idx',
  KEY idx_status_submitted (status, submitted_at) COMMENT '原索引 sms_signatures_status_submitted_idx',
  KEY idx_provider_status (provider_status) COMMENT '原索引 sms_signatures_provider_status_idx',
  KEY idx_platform_status (is_platform, status) COMMENT '原索引 sms_signatures_platform_status_idx',
  CONSTRAINT ck_signature_is_platform CHECK (is_platform IN (0, 1))
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci
  COMMENT='租户/平台短信签名：状态机约束发送，只有 approved 且已回填上游签名 ID 才可用';

-- ─────────────────────────────────────────────────────────────
-- 10. 租户/平台模板（user_id=0 表示平台预置免审核模板）
--     旧库 sms_templates.code 已在 2026_11_15_000004 删除（改用主键 ID 引用），本表不建该列。
CREATE TABLE sms_templates (
  id                    BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
  user_id               BIGINT UNSIGNED NOT NULL COMMENT '所属租户；0=平台免审核模板（全租户可用）',
  is_platform           TINYINT(1) NOT NULL DEFAULT 0 COMMENT '是否平台预置免审核模板',
  name                  VARCHAR(64) NOT NULL COMMENT '模板名称，提审时作为模板名',
  scene                 VARCHAR(16) NOT NULL DEFAULT 'notify' COMMENT '场景：verify 验证码、notify 通知、marketing 营销',
  content               TEXT NOT NULL COMMENT '模板正文，变量用 ${name} 占位',
  variables_json        JSON NULL COMMENT '正文中解析出的变量名列表',
  remark                VARCHAR(255) NOT NULL DEFAULT '' COMMENT '申请说明',
  status                VARCHAR(16) NOT NULL DEFAULT 'draft' COMMENT '状态：draft、pending、approved、rejected、offline',
  reject_reason         VARCHAR(500) NOT NULL DEFAULT '' COMMENT '驳回原因',
  provider_key          VARCHAR(64) NOT NULL DEFAULT '' COMMENT '承接提审的上游插件 key',
  provider_template_id  VARCHAR(120) NOT NULL DEFAULT '' COMMENT '上游模板 ID',
  provider_status       VARCHAR(24) NOT NULL DEFAULT '' COMMENT '运营商审核状态：空/not_required/pending/approved/rejected/deleted/failed',
  provider_status_text  VARCHAR(32) NOT NULL DEFAULT '' COMMENT '运营商状态原文',
  provider_reason       VARCHAR(500) NOT NULL DEFAULT '' COMMENT '运营商驳回/失败原因',
  provider_submitted_at DATETIME(3) NULL COMMENT '最近一次提交运营商时间',
  provider_synced_at    DATETIME(3) NULL COMMENT '最近一次同步运营商状态时间',
  submitted_at          DATETIME(3) NULL COMMENT '最近一次提交审核时间',
  reviewed_by           BIGINT UNSIGNED NULL COMMENT '逻辑外键 → identity_admin_users.id（跨域不建 FK）',
  reviewed_at           DATETIME(3) NULL COMMENT '审核时间',
  usage_count           INT UNSIGNED NOT NULL DEFAULT 0 COMMENT '累计使用条数，仅用于展示',
  created_at            DATETIME(3) NULL DEFAULT CURRENT_TIMESTAMP(3),
  updated_at            DATETIME(3) NULL DEFAULT CURRENT_TIMESTAMP(3) ON UPDATE CURRENT_TIMESTAMP(3),
  PRIMARY KEY (id),
  KEY idx_user_status (user_id, status) COMMENT '原索引 sms_templates_user_status_idx',
  KEY idx_status_submitted (status, submitted_at) COMMENT '原索引 sms_templates_status_submitted_idx'
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci
  COMMENT='租户/平台短信模板：租户提交后经插件推送运营商审核；平台模板免审核直接可用';

-- ─────────────────────────────────────────────────────────────
-- 11. 运营商模板映射（插件同步，发送解析唯一有效态为 approved）
CREATE TABLE sms_provider_templates (
  id                   BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
  plugin_key           VARCHAR(64) NOT NULL COMMENT '短信插件 key（字符串关联，不外键；卸载插件不硬删本表）',
  title                VARCHAR(120) NOT NULL DEFAULT '' COMMENT '模板名称（提交运营商审核时作为 TemplateName）',
  business_code        VARCHAR(32) NULL COMMENT '逻辑外键 → notification_templates.code（跨域不建 FK）；NULL=未挂接业务码',
  provider_template_id VARCHAR(120) NULL COMMENT '运营商原生模板 ID；draft 未提交模板为 NULL',
  provider_sign        VARCHAR(64) NOT NULL DEFAULT '' COMMENT '短信签名（部分运营商模板与签名成对提交）',
  content              LONGTEXT NOT NULL COMMENT '运营商侧模板原文（${var} 占位语法，与本地 {{var}} 不同）',
  remark               VARCHAR(500) NOT NULL DEFAULT '' COMMENT '申请备注',
  variables_json       JSON NULL COMMENT '运营商模板变量名列表（发送解析时与渲染参数求交集校验）',
  status               VARCHAR(20) NOT NULL DEFAULT 'draft' COMMENT '生命周期：draft 未提交、pending 审核中、approved 通过、rejected 驳回、deleted 运营商侧已删除',
  reject_reason        VARCHAR(500) NOT NULL DEFAULT '' COMMENT '审核驳回原因（管理端回显）',
  raw_json             JSON NULL COMMENT '运营商原始响应摘要（脱敏后，仅审计用；不含凭证）',
  synced_at            DATETIME(3) NULL COMMENT '最近一次同步时间（approved 多条时按此取最新，并列按 id）',
  created_at           DATETIME(3) NULL DEFAULT CURRENT_TIMESTAMP(3),
  updated_at           DATETIME(3) NULL DEFAULT CURRENT_TIMESTAMP(3) ON UPDATE CURRENT_TIMESTAMP(3),
  PRIMARY KEY (id),
  -- provider_template_id 可空；NULL 行不参与唯一性冲突（草稿可多条）
  UNIQUE KEY uk_plugin_template (plugin_key, provider_template_id) COMMENT '原索引 sms_provider_templates_plugin_template_unique',
  KEY idx_lookup (plugin_key, business_code, status) COMMENT '原索引 sms_provider_templates_lookup_index'
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci
  COMMENT='短信运营商模板映射（插件同步运营商 API 审核状态，发送解析唯一有效态为 approved）';

-- ─────────────────────────────────────────────────────────────
-- 12. 防刷命中记录（解释「这个号码为什么被拦」，也是智能检查额度规则的输入）
CREATE TABLE sms_guard_events (
  id                BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
  user_id           BIGINT UNSIGNED NOT NULL COMMENT '所属租户（逻辑外键 → identity_users.id）',
  batch_id          BIGINT UNSIGNED NULL COMMENT '来源批次（逻辑外键 → sms_messages.id，另批建表），未产生批次时为空',
  scope             VARCHAR(16) NOT NULL DEFAULT 'phone' COMMENT '判定维度：phone 单号码、account 账号',
  rule_code         VARCHAR(48) NOT NULL COMMENT '规则码：abuse_interval、abuse_phone_hour、abuse_phone_day、abuse_account_day',
  recipient_hash    CHAR(64) NOT NULL DEFAULT '' COMMENT '号码 HMAC，账号级规则为空',
  recipient_masked  VARCHAR(32) NOT NULL DEFAULT '' COMMENT '掩码号码',
  limit_value       INT UNSIGNED NOT NULL DEFAULT 0 COMMENT '命中时的规则上限',
  current_value     INT UNSIGNED NOT NULL DEFAULT 0 COMMENT '命中时的实际值',
  hit_at            DATETIME(3) NOT NULL COMMENT '命中时间',
  PRIMARY KEY (id),
  KEY idx_user_time (user_id, hit_at) COMMENT '原索引 sms_guard_events_user_time_idx',
  KEY idx_user_rule_time (user_id, rule_code, hit_at) COMMENT '原索引 sms_guard_events_user_rule_time_idx',
  KEY idx_batch (batch_id) COMMENT '原索引 sms_guard_events_batch_idx',
  CONSTRAINT ck_guard_scope CHECK (scope IN ('phone', 'account'))
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci
  COMMENT='防刷命中记录：解释「这个号码为什么被拦」，也是智能检查额度规则的输入';

-- ─────────────────────────────────────────────────────────────
-- 13. 智能检查触发记录（只告警不阻断，不得出现在发送链路里）
CREATE TABLE sms_anomaly_events (
  id             BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
  user_id        BIGINT UNSIGNED NOT NULL COMMENT '所属租户（逻辑外键 → identity_users.id）',
  rule_code      VARCHAR(32) NOT NULL COMMENT '规则：hourly_surge、recipient_surge、phone_frequency、quota_blocked',
  window_start   DATETIME(3) NOT NULL COMMENT '判定窗口开始',
  window_end     DATETIME(3) NOT NULL COMMENT '判定窗口结束',
  metric_value   INT UNSIGNED NOT NULL DEFAULT 0 COMMENT '实际观测值',
  threshold      INT UNSIGNED NOT NULL DEFAULT 0 COMMENT '触发阈值',
  baseline_value INT UNSIGNED NOT NULL DEFAULT 0 COMMENT '基线值（如 7 天同小时均值）',
  status         VARCHAR(20) NOT NULL DEFAULT 'triggered' COMMENT '状态：triggered 已触发、suppressed 观察期内抑制、alerted 已发信、no_channel 无邮箱',
  email_sent_at  DATETIME(3) NULL COMMENT '告警邮件发送时间',
  detail_json    JSON NULL COMMENT '判定明细（样本量、窗口内批次等）',
  created_at     DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3),
  PRIMARY KEY (id),
  -- 同一租户同一规则的同一窗口只判定一次
  UNIQUE KEY uk_dedupe (user_id, rule_code, window_start) COMMENT '原索引 sms_anomaly_events_dedupe_unique',
  KEY idx_user_time (user_id, created_at) COMMENT '原索引 sms_anomaly_events_user_time_idx',
  KEY idx_rule_time (rule_code, created_at) COMMENT '原索引 sms_anomaly_events_rule_time_idx'
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci
  COMMENT='智能检查触发记录：只告警不阻断；观察期内写 suppressed，未绑定邮箱写 no_channel';
