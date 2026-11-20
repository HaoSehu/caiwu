-- 补齐 Go 侧缺失的三张业务表（数据库重构 D-A2）
--
-- 结构真源：backend/database/schema/mysql-schema.sql（旧库 111 表基线）
--   · api_call_logs       — 约 :166 之后
--   · approval_requests   — 约 :300 之后
--   · marketing_product_groups — 约 :1200 之后
--
-- 为什么一次性补三张：它们互相独立、都无外键、都由本轮端点实现直接依赖，
-- 分三个迁移只会增加版本号噪声。
--
-- 与旧库的差异（统一到 Go 侧规范）：
--   1. 表名加域前缀：api_call_logs → identity_api_call_logs，
--      approval_requests → catalog_approval_requests，
--      marketing_product_groups → marketing_product_groups（已有域前缀，不变）。
--   2. 时间列统一 DATETIME(3)（旧库是 DATETIME/TIMESTAMP 无精度）。
--   3. 补 CHECK 约束：状态闭集、duration 非负、method 大写。
--   4. 去掉旧库的 INVISIBLE 索引（那是性能调优的产物，新库先按常规建）。

-- ── 1. API 密钥调用日志 ────────────────────────────────────────────────
--
-- 为什么需要：开放 API 的调用审计与「密钥调用日志」端点（clientListApiKeyCallLogs）。
-- append-only：只增不改，清理交给归档任务。
CREATE TABLE identity_api_call_logs (
  id            BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
  api_key_id    BIGINT UNSIGNED NOT NULL COMMENT '被调用的 API 密钥（identity_api_keys.id，跨域只存 ID 不建 FK）',
  user_id       BIGINT UNSIGNED NOT NULL COMMENT '密钥所属会员 ID',
  method        CHAR(8) NOT NULL COMMENT 'HTTP 方法：GET/POST/DELETE',
  path          VARCHAR(120) NOT NULL COMMENT '请求路径，**不含** query string',
  status        SMALLINT NOT NULL COMMENT 'HTTP 响应状态码',
  business_code INT NOT NULL DEFAULT 0 COMMENT '响应体里的业务 code，0 表示成功',
  ip_address    VARCHAR(45) NOT NULL COMMENT '客户端 IP（IPv6 最长 45 字符）',
  duration_ms   INT UNSIGNED NOT NULL DEFAULT 0 COMMENT '服务端处理耗时（毫秒）',
  request_id    VARCHAR(64) NOT NULL DEFAULT '' COMMENT '与响应头同源的请求链路标识',
  created_at    DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3) COMMENT '调用发生时间',
  PRIMARY KEY (id),
  KEY idx_key_time (api_key_id, created_at),
  KEY idx_user_time (user_id, created_at),
  CONSTRAINT ck_apilog_status CHECK (status BETWEEN 100 AND 599),
  CONSTRAINT ck_apilog_method CHECK (method IN ('GET','POST','PUT','PATCH','DELETE','HEAD','OPTIONS'))
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci
  COMMENT='开放 API 调用记录：审计元信息与业务码，不记录请求体';

-- ── 2. 审批请求 ────────────────────────────────────────────────────────
--
-- 为什么需要：商品发布/改价/下线/改模板都需要审批（spec 的 admin/product_approvals）。
-- append-only 证据链：审批历史不可改，状态推进只写新行或更新 decided_* 三列。
CREATE TABLE catalog_approval_requests (
  id           BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
  subject_type VARCHAR(32) NOT NULL COMMENT '审批对象类型：product_release/template/product',
  subject_id   BIGINT UNSIGNED NOT NULL COMMENT '审批对象 ID',
  action       VARCHAR(32) NOT NULL COMMENT '动作：publish/price_change/offline/template_change',
  risk_level   VARCHAR(16) NOT NULL DEFAULT 'medium' COMMENT 'low/medium/high',
  payload_hash VARCHAR(64) NOT NULL DEFAULT '' COMMENT '提交内容指纹，防止审批后内容被篡改',
  status       VARCHAR(16) NOT NULL DEFAULT 'pending' COMMENT 'pending/approved/rejected/expired',
  requested_by BIGINT UNSIGNED NULL COMMENT '提交人（identity_admin_users.id）',
  decided_by   BIGINT UNSIGNED NULL COMMENT '决策人',
  reason       VARCHAR(255) NOT NULL DEFAULT '' COMMENT '提交或驳回原因',
  decided_at   DATETIME(3) NULL COMMENT '决策时间',
  created_at   DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3),
  updated_at   DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3) ON UPDATE CURRENT_TIMESTAMP(3),
  PRIMARY KEY (id),
  KEY idx_status_created (status, created_at),
  KEY idx_subject (subject_type, subject_id),
  CONSTRAINT ck_approval_status CHECK (status IN ('pending','approved','rejected','expired')),
  CONSTRAINT ck_approval_risk CHECK (risk_level IN ('low','medium','high'))
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci
  COMMENT='商品发布审批队列：编辑与发布权限分离，append-only 证据';

-- ── 3. 营销商品分组 ────────────────────────────────────────────────────
--
-- 为什么需要：会员等级折扣按「营销分组」提供商品范围（admin/marketing_groups）。
-- 与 catalog 的三级商品分组是**不同概念**：那个管目录层级，这个管营销范围。
CREATE TABLE marketing_product_groups (
  id         BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
  name       VARCHAR(50) NOT NULL COMMENT '营销分组名',
  sort_order INT UNSIGNED NOT NULL DEFAULT 0 COMMENT '排序值，越小越靠前',
  created_at DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3),
  updated_at DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3) ON UPDATE CURRENT_TIMESTAMP(3),
  PRIMARY KEY (id),
  UNIQUE KEY uk_name (name),
  KEY idx_sort (sort_order, id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci
  COMMENT='营销商品分组：为会员等级折扣的营销规则提供商品范围';
