-- identity 域：实名认证（verification）两张表
--
-- 结构真源：
--   · verification_challenges：old_backend/database/schema/mysql-schema.sql:2892-2908
--     （旧库同名表；Laravel 迁移 2026_11_03_000001_create_message_runtime_tables.php:106-124）
--   · 会话表没有旧库对应物：旧系统把「一次认证」直接挂在 users 快照
--     （verification_status / verification_certify_id）与 verification_histories 上，
--     没有独立的会话实体。Go 侧 6 个 client/verification 端点（openapi
--     `clientGetVerification` … `clientCloseVerificationSession`）的
--     VerificationSession 需要 created/redirecting/pending/approved/rejected/
--     expired/closed 七态与 redirect_url / fee_cents / invoice_id，users 快照
--     承载不了（且 users 是高频热表，不应为一次认证塞入 6 个新列），
--     故本迁移同时建立会话表，历史表 identity_verification_histories 继续保留。
--
-- 设计取舍：
--   1. **表名加域前缀** `identity_`：与 Go 侧其它表一致（旧库无前缀）。
--   2. challenges 仅存 HMAC 摘要，**不存明文验证码/账号**：即使库被读，
--      也无法离线爆破出验证码或手机号。与旧表逐列一致。
--   3. 时间列统一 `DATETIME(3)`（旧库是 DATETIME 无精度），与其它表一致。
--   4. 状态/用途用 `VARCHAR` + `CHECK` 闭集：拼错的状态会让「过期清理」
--      静默漏掉整批行，而这类错误在运行时几乎不可见。
--   5. 会话表**不存证件号明文**：只存提交时计算好的掩码（前 4 后 4）。
--      明文既不落库也不进日志（docs/standards/security.md §日志脱敏）。
--   6. 金额一律 `BIGINT` 分（fee_cents），禁止 DECIMAL/FLOAT；`invoice_id`
--      指向 billing 域，跨域只存 ID 不建 FK。
--   7. 幂等：`uk_user_idem (user_id, idempotency_key)`。MySQL 唯一索引允许多个
--      NULL，因此不传幂等键的路径（如 restart）不受影响；重复提交同键请求
--      由唯一键兜底，应用层捕获 1062 后回读首次结果，而不是重复建会话。
--   8. 软删：会话是**追加型事实记录**，不设 deleted_at；关闭用 status='closed'。
--
-- 与旧库的差异（challenges）：
--   - 增加 `CHECK status IN ('pending','active','consumed','expired')`；
--   - 增加 `CHECK method IN ('sms','email')`；
--   - `purpose` 不设 CHECK：旧注释列举 register/login/password_reset，
--     但用途随业务增长，闭集会要求每次新增都改迁移（与 000034 scopes 同理）；
--   - 索引名改为 Go 侧命名：`uk_<表>_<列>` / `idx_<表>_<列>`。

-- ─────────────────────────────────────────────
-- 1. 验证码挑战（旧表原样迁移，本轮无 Go 代码消费）
-- ─────────────────────────────────────────────
CREATE TABLE identity_verification_challenges (
  id           BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
  challenge_id CHAR(32) NOT NULL COMMENT '挑战标识，随机 16 字节十六进制',
  purpose      VARCHAR(32) NOT NULL COMMENT '用途：register、login、password_reset 等（开放取值）',
  method       VARCHAR(16) NOT NULL COMMENT '发送方式：sms、email',
  target_hash  VARCHAR(64) NOT NULL COMMENT '目标账号的 HMAC-SHA256 摘要，不存明文',
  binding_hash VARCHAR(64) NOT NULL COMMENT '会话绑定值的 HMAC-SHA256 摘要',
  code_hash    VARCHAR(64) NOT NULL COMMENT 'challenge_id 与验证码拼接后的 HMAC-SHA256 摘要',
  status       VARCHAR(16) NOT NULL DEFAULT 'pending' COMMENT 'pending、active、consumed、expired',
  attempts     INT UNSIGNED NOT NULL DEFAULT 0 COMMENT '已校验次数',
  expires_at   DATETIME(3) NOT NULL COMMENT '过期时间',
  created_at   DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3) COMMENT '创建时间',
  PRIMARY KEY (id),
  UNIQUE KEY uk_verification_challenges_challenge (challenge_id),
  KEY idx_verification_challenges_status_expiry (status, expires_at),
  CONSTRAINT ck_verif_challenge_status CHECK (status IN ('pending', 'active', 'consumed', 'expired')),
  CONSTRAINT ck_verif_challenge_method CHECK (method IN ('sms', 'email'))
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci
  COMMENT='验证码挑战表，仅保存 HMAC 摘要不存明文';

-- ─────────────────────────────────────────────
-- 2. 实名认证会话（6 个 client/verification 端点的状态载体）
-- ─────────────────────────────────────────────
CREATE TABLE identity_verification_sessions (
  id               BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
  user_id          BIGINT UNSIGNED NOT NULL COMMENT '会员 ID（identity_users.id，跨域只存 ID 不建 FK）',
  customer_type    VARCHAR(16) NOT NULL COMMENT 'personal / enterprise（提交时的类型快照）',
  real_name_masked VARCHAR(64) NOT NULL DEFAULT '' COMMENT '脱敏姓名（首尾各留 1 字）；**不存明文**',
  id_number_masked VARCHAR(64) NOT NULL DEFAULT '' COMMENT '脱敏证件号（前 4 后 4）；**不存明文**',
  company_name     VARCHAR(128) NOT NULL DEFAULT '' COMMENT '企业名称（企业实名时提交）',
  contact_phone    VARCHAR(32) NOT NULL DEFAULT '' COMMENT '联系手机号（原样，仅用于渠道对接）',
  status           VARCHAR(16) NOT NULL DEFAULT 'created'
                   COMMENT 'created/redirecting/pending/approved/rejected/expired/closed',
  provider         VARCHAR(120) NOT NULL DEFAULT '' COMMENT '认证服务商标识（插件 driver_key 快照）',
  provider_ref     VARCHAR(100) NULL COMMENT '服务商侧会话/认证 ID（如 certify_id）',
  redirect_url     VARCHAR(2048) NULL COMMENT '第三方认证跳转地址',
  fee_cents        BIGINT NOT NULL DEFAULT 0 COMMENT '本次认证费用（分）；0=免费',
  invoice_id       BIGINT UNSIGNED NULL COMMENT '收费生成的账单 ID（billing 域，只存 ID 不建 FK）',
  reject_reason    VARCHAR(255) NULL COMMENT '驳回原因',
  idempotency_key  VARCHAR(128) NULL COMMENT '创建幂等键；同用户同键重放返回同一会话',
  created_at       DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3),
  updated_at       DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3) ON UPDATE CURRENT_TIMESTAMP(3),
  finished_at      DATETIME(3) NULL COMMENT '终态时间（approved/rejected/expired/closed）',
  PRIMARY KEY (id),
  KEY idx_verification_sessions_user_created (user_id, created_at) COMMENT '状态查询：取最近一次会话',
  KEY idx_verification_sessions_user_status (user_id, status) COMMENT '冲突判定：同用户活跃会话',
  UNIQUE KEY uk_verification_sessions_user_idem (user_id, idempotency_key),
  CONSTRAINT ck_verif_session_status CHECK (
    status IN ('created', 'redirecting', 'pending', 'approved', 'rejected', 'expired', 'closed')
  ),
  CONSTRAINT ck_verif_session_customer CHECK (customer_type IN ('personal', 'enterprise')),
  CONSTRAINT ck_verif_session_fee CHECK (fee_cents >= 0)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci
  COMMENT='实名认证会话：七态状态机、脱敏证件快照、费用与账单关联';
