-- notification 域初始化（消息流水 / 事务 Outbox / 投递尝试 / 模板 / 公告已读）
--
-- 依据：
--   - 结构真源：backend/database/schema/mysql-schema.sql:1131-1354（旧库实测 DDL）
--   - 表名映射：docs/TABLE-MAP.md:46-53（旧名 → 新名，一律加域前缀）
--   - 域模型：docs/DOMAIN-MODEL.md §3.5（:365-376：事务 Outbox、租约状态机、DB 为队列真源）
--   - 能力：docs/CAPABILITY-MATRIX.md C-NTF-001 ~ C-NTF-009
--   - 取证：backend/app/Models/MessageDelivery.php:32-42（6 状态常量）、
--           app/Models/MessageDeliveryAttemptLog.php:17-23（4 状态常量）、
--           app/Models/Message.php:13-19（3 种 purpose）、
--           app/Services/Messaging/MessageRepository.php:120-231（claim/finish/recoverExpired）
--
-- 硬规则落地：
--   1. 本域**没有任何金额列**（旧表实测无 price/amount 字段），因此不存在
--      DECIMAL/FLOAT 金额列；以后若引入计费（如短信成本），必须用 BIGINT `*_cents`，禁 DECIMAL。
--   2. 时间一律 DATETIME(3)（旧库混用 timestamp/datetime，ETL 需按 UTC 统一解释）。
--   3. 加密列命名 `*_encrypted` 并在注释标明「加密存储」：
--      message_configurations.configuration_encrypted、message_deliveries.payload_encrypted。
--      解密失败必须 fail-fast（P0 R-23，旧系统静默退化）。
--   4. 外键仅限域内。旧库的跨域外键
--      （notice_reads → users / content_articles，mysql-schema.sql:1323-1324）
--      **一律不建**：跨域只能经 api.go 接口或领域事件交互。
--   5. 不写触发器（本机 DB 用户无 SUPER 权限，mysql error 1419，见 000001 注释）；
--      append-only / 不可回显等语义由 repository 只暴露必要方法 + DB 权限两层保证。
--
-- 与旧表的差异（ETL 必读）：
--   - 表名按 TABLE-MAP 加前缀；`notification_templates` → `notification_notification_templates`
--     （双前缀是 TABLE-MAP 的既定映射，为避免 ETL 改名歧义不擅自简化）。
--   - 旧 `message_recipients`、`message_logs` **不在本迁移的 8 表清单内**，但
--     `message_deliveries.recipient_id` 与 `message_delivery_attempts.message_log_id`
--     分别指向它们。因此这两列**不建外键**（父表尚不存在），且 ETL 插入顺序必须为：
--     notification_messages → notification_message_recipients → notification_message_deliveries。
--     两张父表按 docs/design/p1/LEGACY-TABLES.md §0/§2.2/§2.3 裁决为「必须 MIGRATE」，
--     需独立批次补建（`notification_message_recipients` 另须丢列 `read_at`：0 行有值）。
--   - `message_delivery_attempt_logs` 是本域唯一带域内外键的表：attempt 不可能脱离 delivery 存在。
--   - `notice_reads` 去掉两条 ON DELETE CASCADE 外键：删除一致性改由 content 软删 +
--     应用层清理承担（LEGACY-TABLES.md:239 已要求公告引用方必须仍能 join 到软删主体）。
--   - 所有 `timestamp NULL` 列改为 DATETIME(3)，毫秒精度由新系统统一提供。
--   - 本域 8 张表均**无软删需求**：流水/投递/尝试是审计事实，模板与配置用 is_enabled 下线，
--     公告已读是事实行（SCHEMA-DESIGN §0 原则 7：软删只在必要时使用）。

-- 1. 通知模板（按渠道维护正文、变量与运营商模板号）
CREATE TABLE notification_notification_templates (
  id                      BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
  channel                 VARCHAR(20) NOT NULL COMMENT '渠道：email、sms、message（站内）',
  code                    VARCHAR(64) NOT NULL COMMENT '模板编码，渠道内唯一',
  name                    VARCHAR(120) NOT NULL,
  description             VARCHAR(500) NOT NULL DEFAULT '',
  -- 旧库存量值同时存在 user / customer / admin（种子脚本 'audience' => 'user'，
  -- 场景关联生成 customer/admin），故不收紧枚举，避免 ETL 失败。
  audience                VARCHAR(20) NOT NULL DEFAULT 'user' COMMENT '受众：user / customer / admin（旧库存量值）',
  scene_code              VARCHAR(64) NULL COMMENT '所属消息场景编码；未映射为 __unmapped',
  subject                 VARCHAR(255) NULL COMMENT '邮件主题；非邮件渠道为空',
  content                 LONGTEXT NOT NULL COMMENT '模板正文（管理员维护的公开内容，非密文）',
  variables_json          JSON NULL COMMENT '模板变量名数组',
  provider_variables_json JSON NULL COMMENT '供应商变量名映射',
  provider_template_id    VARCHAR(120) NULL COMMENT '运营商/供应商模板号',
  is_enabled              TINYINT NOT NULL DEFAULT 1 COMMENT '1=启用 0=停用',
  is_custom               TINYINT NOT NULL DEFAULT 0 COMMENT '1=后台自定义模板 0=内置',
  sort_order              INT UNSIGNED NOT NULL DEFAULT 0,
  created_at              DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3),
  updated_at              DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3) ON UPDATE CURRENT_TIMESTAMP(3),
  PRIMARY KEY (id),
  UNIQUE KEY uk_channel_code (channel, code),
  KEY idx_channel_audience_enabled (channel, audience, is_enabled),
  KEY idx_scene_channel (scene_code, channel),
  CONSTRAINT ck_ntf_template_enabled CHECK (is_enabled IN (0, 1)),
  CONSTRAINT ck_ntf_template_custom CHECK (is_custom IN (0, 1))
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci
  COMMENT='通知模板：按渠道维护模板编码、正文、变量与运营商模板号';

-- 2. 业务消息流水（一条业务事件一行，event_key 保证重复发布不重复投递）
CREATE TABLE notification_messages (
  id            BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
  event_key     VARCHAR(64) NOT NULL COMMENT '业务事件幂等摘要 sha256(eventKey:scene:businessType:businessId)，旧库实测 64 位十六进制',
  scene         VARCHAR(64) NOT NULL COMMENT '固定消息场景编码',
  purpose       VARCHAR(24) NOT NULL COMMENT '用途：notification、system、verification',
  business_type VARCHAR(64) NOT NULL COMMENT '业务对象类型',
  business_id   BIGINT UNSIGNED NOT NULL COMMENT '关联业务对象主键（跨域只存 ID，不建 FK）',
  created_at    DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3) COMMENT '事件记录时间',
  PRIMARY KEY (id),
  UNIQUE KEY uk_event_key (event_key),
  KEY idx_scene_created (scene, created_at) COMMENT '与旧库 messages_scene_created_idx 对齐',
  -- 不为 (business_type, business_id) 建索引：旧库无该索引，且全仓 app/ 实测没有
  -- 按业务对象反查 messages 的查询（MessageRepository::record 只按 event_key 加锁读）。
  CONSTRAINT ck_ntf_message_purpose CHECK (purpose IN ('notification', 'system', 'verification'))
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci
  COMMENT='业务消息流水：幂等事件与业务对象引用';

-- 3. 消息场景配置（按受众 + 场景整条加密，revision 乐观锁）
CREATE TABLE notification_message_configurations (
  id                      BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
  audience                VARCHAR(16) NOT NULL COMMENT '接收对象：customer 客户、admin 管理员',
  message_type            VARCHAR(64) NOT NULL COMMENT '核心声明的消息场景编码，不允许后台自由新增',
  configuration_encrypted MEDIUMTEXT NOT NULL COMMENT '该场景全部接收组与渠道配置的密文（加密存储）；禁止回显、禁止写日志或队列',
  revision                INT UNSIGNED NOT NULL DEFAULT 1 COMMENT '整条配置的乐观锁修订号，从 1 递增；并发保存必须带 revision 比对',
  created_at              DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3),
  updated_at              DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3) ON UPDATE CURRENT_TIMESTAMP(3),
  PRIMARY KEY (id),
  UNIQUE KEY uk_audience_type (audience, message_type),
  CONSTRAINT ck_ntf_config_revision CHECK (revision >= 1)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci
  COMMENT='消息场景配置：按受众与场景加密保存接收组与渠道策略';

-- 4. 场景 ↔ 模板关联（一个场景多渠道多模板，sort_order 为候选顺序）
-- 不建 FK 到 notification_notification_templates：旧库无 FK，且模板维护历史上
-- 存在改名/下线，FK 会让维护顺序变成硬约束；关联完整性由模板维护接口保证，
-- 用 idx_channel_template 保证 join 效率。
CREATE TABLE notification_message_scene_templates (
  id            BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
  audience      VARCHAR(16) NOT NULL COMMENT 'customer 客户、admin 管理员',
  scene_code    VARCHAR(64) NOT NULL COMMENT '消息场景编码',
  channel       VARCHAR(20) NOT NULL COMMENT '模板渠道：email、sms、message',
  template_code VARCHAR(64) NOT NULL COMMENT '通知模板编码（对应 notification_notification_templates.code）',
  sort_order    INT UNSIGNED NOT NULL DEFAULT 0 COMMENT '同场景同渠道内的候选顺序',
  created_at    DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3),
  updated_at    DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3) ON UPDATE CURRENT_TIMESTAMP(3),
  PRIMARY KEY (id),
  UNIQUE KEY uk_audience_scene_channel_template (audience, scene_code, channel, template_code),
  KEY idx_scene_channel (scene_code, channel),
  KEY idx_channel_template (channel, template_code)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci
  COMMENT='消息场景与通知模板关联：承载一个场景多渠道多模板关系';

-- 5. 投递任务（事务 Outbox + 租约状态机）
-- 与业务写入同事务落库（MessageRepository::record 在事务内调用，否则抛 LogicException）；
-- DB 是待投递队列真源，Redis 只是加速通道（DOMAIN-MODEL §3.5）。
-- 状态机：pending → processing → accepted / delivered / failed / unknown；
-- 只有 failed 且传输层标记可重试才回到 pending，unknown 一律终态（不自动重发）。
CREATE TABLE notification_message_deliveries (
  id               BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
  -- 父表 notification_message_recipients（旧 message_recipients）不在本迁移 8 表内，
  -- 故不建外键；ETL 插入顺序 messages → recipients → deliveries。
  recipient_id     BIGINT UNSIGNED NOT NULL COMMENT '接收对象主键（notification_message_recipients.id）',
  request_key      CHAR(36) NOT NULL COMMENT '固定发送请求 UUID；重试保持不变',
  channel          VARCHAR(24) NOT NULL COMMENT '发送渠道编码：message、email、sms 等',
  channel_name     VARCHAR(128) NOT NULL DEFAULT '' COMMENT '发送通道名称快照',
  payload_encrypted MEDIUMTEXT NOT NULL COMMENT '收件地址与模板渲染结果的密文（加密存储）；禁止写入日志或队列',
  status           VARCHAR(24) NOT NULL DEFAULT 'pending' COMMENT 'pending、processing、accepted、delivered、failed、unknown',
  attempts         INT UNSIGNED NOT NULL DEFAULT 0 COMMENT '实际领取次数',
  next_attempt_at  DATETIME(3) NOT NULL COMMENT '允许再次投递的时间（指数退避）',
  queue_after      DATETIME(3) NOT NULL COMMENT '队列补投租约到期时间，避免重复推送',
  lease_key        VARCHAR(64) NOT NULL DEFAULT '' COMMENT '发送进程领取令牌；空闲时为空串',
  lease_until      DATETIME(3) NULL COMMENT '领取租约截止时间；空闲时为 NULL',
  error_code       VARCHAR(64) NOT NULL DEFAULT '' COMMENT '不含厂商响应正文的安全错误编码',
  created_at       DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3),
  updated_at       DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3) ON UPDATE CURRENT_TIMESTAMP(3),
  PRIMARY KEY (id),
  UNIQUE KEY uk_recipient_channel (recipient_id, channel) COMMENT '同一接收对象的同一渠道只允许一个投递任务',
  UNIQUE KEY uk_request_key (request_key),
  KEY idx_due (status, next_attempt_at, queue_after) COMMENT 'due()/recoverExpired() 扫描',
  CONSTRAINT ck_ntf_delivery_status CHECK (
    status IN ('pending', 'processing', 'accepted', 'delivered', 'failed', 'unknown')
  )
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci
  COMMENT='消息投递任务：事务 Outbox 与租约状态机';

-- 6. 投递逐次尝试（以 delivery_id 关联，服务于重试判定；不存地址/正文/凭据）
CREATE TABLE notification_message_delivery_attempt_logs (
  id          BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
  delivery_id BIGINT UNSIGNED NOT NULL COMMENT '投递任务主键',
  attempt_no  INT UNSIGNED NOT NULL COMMENT '任务尝试序号，与 deliveries.attempts 对应',
  -- 状态取自 app/Models/MessageDeliveryAttemptLog.php:17-23：
  -- claim 时写 processing，finish 写 success / failed / unknown(invalid)，租约过期写 failed/unknown。
  status      VARCHAR(24) NOT NULL COMMENT 'processing、success、failed、unknown',
  error_code  VARCHAR(64) NOT NULL DEFAULT '' COMMENT '安全错误编码（如 worker_lease_expired）',
  duration_ms INT UNSIGNED NOT NULL DEFAULT 0 COMMENT '发送耗时毫秒',
  created_at  DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3) COMMENT '领取开始时间',
  finished_at DATETIME(3) NULL COMMENT '尝试结束时间；processing 期间为 NULL',
  PRIMARY KEY (id),
  UNIQUE KEY uk_delivery_attempt (delivery_id, attempt_no),
  KEY idx_delivery_created (delivery_id, created_at),
  CONSTRAINT fk_ntf_attempt_log_delivery FOREIGN KEY (delivery_id)
    REFERENCES notification_message_deliveries (id) ON DELETE CASCADE,
  CONSTRAINT ck_ntf_attempt_log_status CHECK (
    status IN ('processing', 'success', 'failed', 'unknown')
  )
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci
  COMMENT='消息投递逐次尝试：状态、安全错误码与耗时';

-- 7. 消息投递尝试（旧 message_logs 维度，服务于审计日志的逐次结果）
-- message_log_id 指向 notification_message_logs（旧 message_logs，本批未建表）：
-- 该表由 LEGACY-TABLES.md §0/§2.2 裁决「必须 MIGRATE（全量 468 行，不得过滤）」，
-- 需独立批次补建，因此此处只存 ID 不建外键。
CREATE TABLE notification_message_delivery_attempts (
  id            BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
  message_log_id BIGINT UNSIGNED NOT NULL COMMENT '消息日志主键（notification_message_logs.id）',
  attempt_no    INT UNSIGNED NOT NULL COMMENT '同一投递内的尝试序号，从 1 开始',
  status        VARCHAR(24) NOT NULL COMMENT '尝试结果：success、failed',
  error_code    VARCHAR(64) NOT NULL DEFAULT '' COMMENT '异常类名等安全错误编码，不含厂商响应正文',
  error_msg     VARCHAR(500) NULL COMMENT '失败摘要，最多 500 字',
  duration_ms   INT UNSIGNED NOT NULL DEFAULT 0 COMMENT '本次尝试耗时毫秒',
  created_at    DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3) COMMENT '尝试开始时间',
  finished_at   DATETIME(3) NULL COMMENT '尝试结束时间',
  PRIMARY KEY (id),
  UNIQUE KEY uk_message_log_attempt (message_log_id, attempt_no),
  KEY idx_message_log_created (message_log_id, created_at),
  CONSTRAINT ck_ntf_attempt_status CHECK (status IN ('success', 'failed'))
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci
  COMMENT='消息投递尝试：同一逻辑投递可有多条尝试，记录结果与耗时';

-- 8. 公告已读
-- 旧库有两条 ON DELETE CASCADE 外键（notice_reads → users / content_articles，
-- mysql-schema.sql:1323-1324）。按「外键仅限域内」，此处只存 ID 不建 FK；
-- 删除一致性由 content_articles 软删 + 应用层清理承担
-- （LEGACY-TABLES.md:239：引用方必须仍能 join 到被删主体）。
CREATE TABLE notification_notice_reads (
  id         BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
  user_id    BIGINT UNSIGNED NOT NULL COMMENT '会员主键（identity_users.id，跨域只存 ID）',
  article_id BIGINT UNSIGNED NOT NULL COMMENT '公告主键（content_content_articles.id，跨域只存 ID）',
  read_at    DATETIME(3) NOT NULL COMMENT '阅读时间',
  created_at DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3),
  PRIMARY KEY (id),
  UNIQUE KEY uk_user_article (user_id, article_id),
  KEY idx_article (article_id) COMMENT '按公告统计已读数'
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci
  COMMENT='公告已读：记录会员阅读公告的时间';

-- ─────────────────────────────────────────────────────────────
-- 本域不建触发器（无 SUPER 权限，见 000001 注释）。
-- 待补建（独立批次，勿在本文件追加）：
--   notification_message_logs / notification_message_recipients
--   —— 父表缺失期间 deliveries.recipient_id 与 attempts.message_log_id 无外键，
--      ETL 必须自己做孤儿校验（父行 0 缺失；旧库实测 message_recipients 97 行
--      与 messages/message_deliveries 各 97 行一一对应）。
-- ─────────────────────────────────────────────────────────────
