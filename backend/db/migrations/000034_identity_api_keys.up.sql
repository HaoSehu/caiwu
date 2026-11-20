-- identity 域：会员 API 密钥（开放 API 的签名凭据）
--
-- 结构真源：backend/database/schema/mysql-schema.sql:166（旧库 api_keys）
-- 旧库 111 表中 Go 侧缺失的一张；5 个 client/api_keys 端点依赖它。
--
-- 设计取舍：
--   1. **表名加域前缀** `identity_`：与 Go 侧其它表一致（旧库无前缀）。
--   2. `api_id` 是对外公开 ID（AKID + 16 位 base62），`secret_ciphertext`
--      是密文——两者分离，公开 ID 可进日志，密文不行。
--   3. `scopes` 是 JSON 数组（如 ["service:read","network:write"]），
--      **不做 CHECK 白名单**：新增 scope 不应要求改迁移。
--   4. `allowed_ips` 存逗号分隔或空串（空 = 不限）；不建单独的表，
--      因为它是密钥的附属属性，单独建表会让「删密钥」留下孤儿。
--   5. 金额：本表无金额列（密钥不计费）。
--
-- 与旧库的差异：
--   - 时间列统一 `DATETIME(3)`（旧库是 DATETIME 无精度），与其它表一致；
--   - 增加 `CHECK` 约束：`secret_ciphertext` 不得为空串（空串等于无密钥）；
--   - `rate_limit_per_minute` 加 CHECK > 0（0 会被误读为「不限」）。

CREATE TABLE identity_api_keys (
  id                    BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
  user_id               BIGINT UNSIGNED NOT NULL COMMENT '会员 ID（identity_users.id，跨域只存 ID 不建 FK）',
  name                  VARCHAR(50) NOT NULL COMMENT '密钥名称，用户自定义的可读标识',
  api_id                CHAR(20) NOT NULL COMMENT '对外公开的 API ID（AKID + 16 位 base62）',
  secret_ciphertext     VARCHAR(512) NOT NULL COMMENT 'API Key 密文的加密密文（签名校验用，禁止哈希替代）',
  secret_hint           CHAR(4) NOT NULL COMMENT 'API Key 末 4 位，用于控制台列表提示',
  scopes                JSON NOT NULL COMMENT '授权范围枚举数组，如 ["service:read","network:write"]',
  allowed_ips           TEXT NULL COMMENT 'IP 白名单，换行或逗号分隔；空表示不限制',
  rate_limit_per_minute SMALLINT UNSIGNED NOT NULL DEFAULT 60 COMMENT '每把密钥每分钟请求上限（软限速，不替代全局限流）',
  expires_at            DATETIME(3) NULL COMMENT '过期时间，NULL 表示永不过期',
  last_used_at          DATETIME(3) NULL COMMENT '最后一次验签成功的时间',
  last_used_ip          VARCHAR(45) NULL COMMENT '最后一次验签成功时使用的客户端 IP',
  disabled_at           DATETIME(3) NULL COMMENT '禁用时间，NULL 表示未禁用',
  created_at            DATETIME(3) NULL DEFAULT CURRENT_TIMESTAMP(3),
  updated_at            DATETIME(3) NULL DEFAULT CURRENT_TIMESTAMP(3) ON UPDATE CURRENT_TIMESTAMP(3),
  PRIMARY KEY (id),
  UNIQUE KEY uk_api_id (api_id),
  KEY idx_user_created (user_id, created_at),
  CONSTRAINT ck_apikey_secret_nonempty CHECK (OCTET_LENGTH(secret_ciphertext) > 0),
  CONSTRAINT ck_apikey_hint_len CHECK (CHAR_LENGTH(secret_hint) = 4),
  CONSTRAINT ck_apikey_rate_positive CHECK (rate_limit_per_minute > 0)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci
  COMMENT='会员 API 密钥：对外公开 ID 与密文分离，支持签名校验、作用域授权、限速与过期';
