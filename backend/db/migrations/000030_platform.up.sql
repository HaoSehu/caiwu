-- platform 域：横切层表（不属于任何业务域）
--
-- 来源：P1 设计文档
--   - platform_secrets        ← docs/design/p1/ENCRYPTED-SECRETS.md
--   - platform_archive_*      ← docs/design/p1/LEGACY-TABLES.md
--
-- 为什么单独一个迁移：platform 是纯横切层，不归属任何业务域；
-- 放在所有业务域（000010~000022）之后，避免业务域表反过来依赖它。

-- ─────────────────────────────────────────────────────────────
-- 1. 加密机密（收敛旧系统 10 类散落的加密存储点）
-- ─────────────────────────────────────────────────────────────
--
-- 核心设计：**无行 = 未配置**，**有行 = 配置过**（能否打开取决于 keyring）。
-- 这样「从未配置」与「配过但解密失败」在**结构上**不同形，
-- 而旧系统把两者压成了同一个零值（'' / [] / null / 密文原文），
-- 导致 7 处静默退化被误判为「本来就没配置」。
CREATE TABLE platform_secrets (
  id               BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
  scope            VARCHAR(128) NOT NULL COMMENT '如 identity.admin_users.mfa_secret',
  owner_kind       VARCHAR(32)  NOT NULL COMMENT 'admin/user/plugin/supplier/service/setting',
  owner_id         BIGINT UNSIGNED NOT NULL,
  secret_name      VARCHAR(64)  NOT NULL COMMENT '同一 owner 下的字段名，如 api_key',
  ciphertext       VARBINARY(8192) NOT NULL COMMENT 'cw1 信封；永不为空串',
  key_id           VARCHAR(16)  NOT NULL COMMENT '冗余自信封，供普查与索引',
  version          BIGINT UNSIGNED NOT NULL DEFAULT 1 COMMENT '写入序号，乐观锁',
  configured_at    DATETIME(3) NOT NULL,
  configured_by    BIGINT UNSIGNED NULL COMMENT '操作者 id；系统写入为 NULL',
  last_verified_at DATETIME(3) NULL,
  PRIMARY KEY (id),
  UNIQUE KEY uk_owner_secret (scope, owner_kind, owner_id, secret_name),
  KEY idx_kid (key_id) COMMENT 'crypto:verify 的扫描入口',
  KEY idx_owner (owner_kind, owner_id) COMMENT '按 owner 批量读取',
  -- 空串不可能表示「已配置」——这条约束让「静默退化为空」在 DB 层就失败
  CONSTRAINT ck_not_empty CHECK (OCTET_LENGTH(ciphertext) >= 40)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci
  COMMENT='加密机密：无行=未配置；有行=配过（能否打开看 keyring）';

-- ─────────────────────────────────────────────────────────────
-- 2. 归档（半死表的数据去向）
-- ─────────────────────────────────────────────────────────────
--
-- schedule_run_logs 等已停写但仍被读的表，迁到这里后从在线库 DROP。
-- 归档必须可追溯：记来源表、时间范围、行数、sha256。
CREATE TABLE platform_archive_batches (
  id              BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
  batch_no        VARCHAR(40) NOT NULL COMMENT '归档批次号 AB+时间+随机',
  source_table    VARCHAR(64) NOT NULL COMMENT '来源表名（旧库原名）',
  source_rows     BIGINT UNSIGNED NOT NULL COMMENT '归档行数',
  min_id          BIGINT UNSIGNED NULL COMMENT '来源表主键范围下界',
  max_id          BIGINT UNSIGNED NULL COMMENT '来源表主键范围上界',
  time_from       DATETIME(3) NULL,
  time_to         DATETIME(3) NULL,
  -- 归档物必须能被独立校验：sha256 覆盖导出的 NDJSON 全文
  sha256          CHAR(64) NOT NULL,
  object_path     VARCHAR(512) NOT NULL COMMENT '归档文件路径（对象存储或本地）',
  -- 归档时用过的密钥 id：用于 crypto:verify 判断「归档例外」
  key_kids        VARCHAR(512) NULL COMMENT '逗号分隔；归档物保持旧 kid 时记录',
  status          VARCHAR(16) NOT NULL DEFAULT 'completed' COMMENT 'completed/failed',
  note            VARCHAR(500) NOT NULL DEFAULT '',
  created_at      DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3),
  PRIMARY KEY (id),
  UNIQUE KEY uk_batch_no (batch_no),
  KEY idx_source (source_table, created_at),
  CONSTRAINT ck_rows_positive CHECK (source_rows > 0)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci
  COMMENT='归档批次：半死表迁出后的数据去向与校验凭据';

CREATE TABLE platform_archive_items (
  id             BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
  batch_id       BIGINT UNSIGNED NOT NULL,
  source_pk      BIGINT UNSIGNED NOT NULL COMMENT '来源表主键值',
  -- 整行快照用 JSON（归档不再需要按列查询；保留原样便于回灌）
  row_json       JSON NOT NULL,
  created_at     DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3),
  PRIMARY KEY (id),
  KEY idx_batch (batch_id, source_pk),
  CONSTRAINT fk_ai_batch FOREIGN KEY (batch_id)
    REFERENCES platform_archive_batches (id) ON DELETE RESTRICT
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci
  COMMENT='归档条目：逐行快照';

CREATE TABLE platform_archive_audit_logs (
  id          BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
  batch_id    BIGINT UNSIGNED NULL,
  action      VARCHAR(32) NOT NULL COMMENT 'export/verify/restore/purge',
  actor_type  VARCHAR(16) NOT NULL COMMENT 'admin/system',
  actor_id    BIGINT UNSIGNED NULL,
  detail      VARCHAR(1000) NOT NULL DEFAULT '',
  key_kids    VARCHAR(512) NULL,
  created_at  DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3),
  PRIMARY KEY (id),
  KEY idx_batch (batch_id),
  KEY idx_action_created (action, created_at)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci
  COMMENT='归档审计：谁在什么时候导出/校验/回灌/清除了什么';
