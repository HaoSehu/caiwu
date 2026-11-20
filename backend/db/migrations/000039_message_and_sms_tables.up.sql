-- 补齐消息与短信的明细表（数据库重构 D-A4）
--
-- 结构真源：backend/database/schema/mysql-schema.sql（旧库 111 表基线）
--
-- 为什么需要：
--   · notification_message_recipients —— 站内信的收件人与已读状态
--     （client/notifications 列表与未读数依赖）
--   · notification_message_logs —— 消息投递的逐条日志（排障与审计）
--   · sms_messages —— 短信发送批次（sms 域 47 个端点的核心表）
--   · sms_message_recipients —— 短信的号码级明细（计费与风控证据）
--
-- 与旧库的差异：
--   1. 表名加域前缀：message_recipients → notification_message_recipients，
--      message_logs → notification_message_logs；sms_* 已有前缀不变。
--   2. 时间列统一 DATETIME(3)。
--   3. 状态列加 CHECK 闭集（旧库靠注释）。
--   4. 金额列一律 BIGINT/INT UNSIGNED（分），禁 DECIMAL。

-- ── 1. 站内信收件人 ────────────────────────────────────────────────────
CREATE TABLE notification_message_recipients (
  id          BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
  message_id  BIGINT UNSIGNED NOT NULL COMMENT '逻辑消息 ID（notification_messages.id）',
  audience    VARCHAR(16) NOT NULL COMMENT 'customer 客户 / admin 管理员 / robot 群机器人',
  account_id  BIGINT UNSIGNED NOT NULL DEFAULT 0 COMMENT '客户或管理员账号；群机器人恒为 0',
  target_key  VARCHAR(64) NOT NULL COMMENT '账号或机器人的唯一标识',
  group_key   VARCHAR(64) NOT NULL DEFAULT '' COMMENT '来源分组标识',
  group_name  VARCHAR(128) NOT NULL DEFAULT '' COMMENT '来源分组名称快照',
  read_at     DATETIME(3) NULL COMMENT '站内信阅读时间；NULL 表示未读',
  created_at  DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3),
  PRIMARY KEY (id),
  UNIQUE KEY uk_message_target (message_id, audience, target_key),
  KEY idx_audience_account (audience, account_id, read_at),
  CONSTRAINT ck_recipient_audience CHECK (audience IN ('customer','admin','robot'))
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci
  COMMENT='消息的接收人明细：记录投递对象与站内信已读状态';

-- ── 2. 消息投递日志 ────────────────────────────────────────────────────
CREATE TABLE notification_message_logs (
  id            BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
  plugin_id     BIGINT UNSIGNED NULL COMMENT 'plugin 域插件 ID（跨域只存 ID 不建 FK）',
  driver_key    VARCHAR(64) NOT NULL DEFAULT '' COMMENT '驱动标识（smtp/aliyun/…）',
  trace_id      VARCHAR(64) NOT NULL DEFAULT '' COMMENT '链路追踪号',
  delivery_key  VARCHAR(64) NOT NULL DEFAULT '' COMMENT '投递幂等键',
  channel       VARCHAR(24) NOT NULL COMMENT '渠道：email/sms/webhook/...',
  recipient     VARCHAR(255) NOT NULL DEFAULT '' COMMENT '接收方（已脱敏或哈希，视渠道而定）',
  template_code VARCHAR(64) NOT NULL DEFAULT '' COMMENT '模板编码',
  subject       VARCHAR(255) NOT NULL DEFAULT '' COMMENT '主题（邮件用）',
  content       MEDIUMTEXT NULL COMMENT '渲染后的正文',
  params_json   JSON NULL COMMENT '模板参数快照',
  provider      VARCHAR(64) NOT NULL DEFAULT '' COMMENT '上游服务商标识',
  request_id    VARCHAR(64) NOT NULL DEFAULT '' COMMENT '上游请求 ID',
  status        VARCHAR(16) NOT NULL DEFAULT 'pending' COMMENT 'pending/sent/failed',
  error_msg     TEXT NULL COMMENT '失败摘要',
  sent_at       DATETIME(3) NULL COMMENT '发送成功时间',
  origin_type   VARCHAR(32) NULL COMMENT '来源业务类型',
  origin_id     BIGINT UNSIGNED NULL COMMENT '来源业务 ID',
  created_at    DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3),
  updated_at    DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3) ON UPDATE CURRENT_TIMESTAMP(3),
  PRIMARY KEY (id),
  KEY idx_delivery_key (delivery_key),
  KEY idx_trace (trace_id),
  KEY idx_channel_created (channel, created_at),
  KEY idx_status_created (status, created_at),
  CONSTRAINT ck_msglog_status CHECK (status IN ('pending','sent','failed'))
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci
  COMMENT='消息投递日志：逐条记录渠道、模板、参数快照与失败原因';

-- ── 3. 短信发送批次 ────────────────────────────────────────────────────
--
-- 一次发送 = 一个批次，覆盖多号码；金额按分计。
-- 与 notification_* 的区别：这条链路是**计费**的，记录单价与实扣。
CREATE TABLE sms_messages (
  id                      BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
  message_id              VARCHAR(24) NOT NULL COMMENT '平台批次号（SMS+YYMMDD+8 位序列），全局唯一',
  user_id                 BIGINT UNSIGNED NOT NULL COMMENT '发送租户',
  api_key_id              BIGINT UNSIGNED NULL COMMENT '开放 API 调用时的密钥 ID；控制台直发为 NULL',
  source                  VARCHAR(16) NOT NULL DEFAULT 'console_test' COMMENT '来源：console_test/open_api',
  idempotency_key         VARCHAR(128) NOT NULL DEFAULT '' COMMENT '客户幂等键，(user_id,idempotency_key) 唯一',
  request_hash            CHAR(64) NOT NULL DEFAULT '' COMMENT '请求内容摘要，同键不同内容返回 409',
  signature_id            BIGINT UNSIGNED NULL COMMENT '使用的签名 ID',
  signature_name_snapshot VARCHAR(64) NOT NULL DEFAULT '' COMMENT '签名原文快照',
  channel_id              BIGINT UNSIGNED NULL COMMENT '平台通道 ID；NULL=渠道默认',
  channel_name_snapshot   VARCHAR(64) NOT NULL DEFAULT '' COMMENT '通道名称快照',
  provider_message_id     VARCHAR(120) NOT NULL DEFAULT '' COMMENT '上游批次号',
  template_code           VARCHAR(32) NOT NULL DEFAULT '' COMMENT '平台业务模板编码；空=直接发正文',
  template_id             BIGINT UNSIGNED NULL COMMENT '租户/平台模板 ID；直接发正文时为 NULL',
  content_rendered        MEDIUMTEXT NOT NULL COMMENT '渲染后的正文（模板变量已替换）',
  request_snapshot_json   JSON NULL COMMENT '请求参数的原始快照（签名/模板/通道等）',
  total_count             INT UNSIGNED NOT NULL DEFAULT 0 COMMENT '去重后的号码数',
  success_count           INT UNSIGNED NOT NULL DEFAULT 0 COMMENT '发送成功号码数',
  failed_count            INT UNSIGNED NOT NULL DEFAULT 0 COMMENT '发送失败号码数',
  blocked_count           INT UNSIGNED NOT NULL DEFAULT 0 COMMENT '被平台风控/黑名单拦截的号码数',
  consumed_count          INT UNSIGNED NOT NULL DEFAULT 0 COMMENT '本次计费的条数（按 per_count 累加成本口径）',
  billable_count          INT UNSIGNED NOT NULL DEFAULT 0 COMMENT '平台计费条数（= 发送成功条数，按售价口径）',
  package_consumed        INT UNSIGNED NOT NULL DEFAULT 0 COMMENT '资源包扣减的条数',
  unit_price_cents        INT UNSIGNED NOT NULL DEFAULT 0 COMMENT '下单时单价（分/条）',
  balance_cost_cents      INT UNSIGNED NOT NULL DEFAULT 0 COMMENT '本次从余额扣除的金额（分）',
  status                  VARCHAR(16) NOT NULL DEFAULT 'pending' COMMENT '批次状态',
  settlement_status       VARCHAR(16) NOT NULL DEFAULT 'none' COMMENT '结算状态：none/settled/released/failed',
  error_code              SMALLINT UNSIGNED NOT NULL DEFAULT 0 COMMENT '批次级错误码，0=无',
  error_message           VARCHAR(500) NOT NULL DEFAULT '' COMMENT '批次级错误文本',
  ip_address              VARCHAR(45) NOT NULL DEFAULT '' COMMENT '调用方 IP（开放 API 场景）',
  trace_id                VARCHAR(64) NOT NULL DEFAULT '' COMMENT '链路追踪号',
  finished_at             DATETIME(3) NULL COMMENT '批次完成时间',
  created_at              DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3),
  updated_at              DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3) ON UPDATE CURRENT_TIMESTAMP(3),
  PRIMARY KEY (id),
  UNIQUE KEY uk_message_id (message_id),
  UNIQUE KEY uk_user_idem (user_id, idempotency_key),
  KEY idx_user_time (user_id, created_at),
  KEY idx_user_status_time (user_id, status, created_at),
  KEY idx_api_key_time (api_key_id, created_at),
  KEY idx_signature_time (signature_id, created_at),
  KEY idx_provider_msg (provider_message_id),
  CONSTRAINT ck_sms_status CHECK (
    status IN ('pending','partial','success','failed','blocked','unknown')),
  CONSTRAINT ck_sms_settlement CHECK (
    settlement_status IN ('none','settled','released','failed'))
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci
  COMMENT='短信发送批次：一次发送一条，含计费结果与状态';

-- ── 4. 短信号码级明细 ──────────────────────────────────────────────────
CREATE TABLE sms_message_recipients (
  id                 BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
  batch_id           BIGINT UNSIGNED NOT NULL COMMENT '所属批次（sms_messages.id）',
  message_id         VARCHAR(24) NOT NULL COMMENT '批次号冗余，用于按批次号查询',
  seq                INT UNSIGNED NOT NULL DEFAULT 0 COMMENT '号码序号，保持发送顺序',
  recipient          VARCHAR(255) NOT NULL DEFAULT '' COMMENT '号码（密文存储，仅发送与合规查看）',
  recipient_masked   VARCHAR(32) NOT NULL DEFAULT '' COMMENT '脱敏号码 138****1234，列表默认展示',
  recipient_hash     CHAR(64) NOT NULL DEFAULT '' COMMENT '号码 HMAC，用于筛选与黑名单命中判断',
  status             VARCHAR(16) NOT NULL DEFAULT 'pending' COMMENT 'pending/success/failed/blocked',
  blocked_by         VARCHAR(24) NOT NULL DEFAULT '' COMMENT '拦截方；空=未拦截',
  reason_code        VARCHAR(48) NOT NULL DEFAULT '' COMMENT '原因码',
  reason_text        VARCHAR(255) NOT NULL DEFAULT '' COMMENT '原因文本（面向用户）',
  provider_code      VARCHAR(32) NOT NULL DEFAULT '' COMMENT '上游错误码',
  billable_count     SMALLINT UNSIGNED NOT NULL DEFAULT 0 COMMENT '该号码计费条数（成功且 >0）',
  created_at         DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3),
  PRIMARY KEY (id),
  KEY idx_batch_seq (batch_id, seq),
  KEY idx_message_id (message_id),
  KEY idx_batch_status (batch_id, status),
  KEY idx_hash_time (recipient_hash, created_at),
  CONSTRAINT ck_sms_recipient_status CHECK (
    status IN ('pending','success','failed','blocked')),
  CONSTRAINT fk_sms_recipient_batch FOREIGN KEY (batch_id)
    REFERENCES sms_messages (id) ON DELETE RESTRICT
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci
  COMMENT='短信号码级明细：状态、原因码与计费条数，是风控与计费的共同证据';
