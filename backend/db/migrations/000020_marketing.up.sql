-- marketing 域初始化
--
-- 结构真源：backend/database/schema/mysql-schema.sql（旧库实测 DDL）
--   experience_templates    :474-489
--   promotion_ambassadors   :1637-1648
--   release_events          :1828-1845
--   release_rollouts        :1851-1864
-- 表名映射：docs/TABLE-MAP.md:73-76（旧名 → 新名，一律加域前缀）
--   experience_templates  → **不属于本域**（已裁决归 catalog，见 000011）
--   promotion_ambassadors → marketing_promotion_ambassadors
--   release_events        → marketing_release_events
--   release_rollouts      → marketing_release_rollouts
-- 设计原则：docs/SCHEMA-DESIGN.md §0（时间 DATETIME(3)、无跨域 FK、索引服务查询）。
--
-- 表名前缀冲突（已按本批指令裁决）：
--   docs/design/p1/LEGACY-TABLES.md:347 冲突 ① 主张 experience_templates 归 catalog 前缀
--   （其 :24/:178 亦写 catalog_experience_templates），而 docs/TABLE-MAP.md:73
--   与 docs/MIGRATION-MAP.md:112 互相矛盾（前者 marketing、后者 catalog）。
--   本迁移按本批任务指令取 **TABLE-MAP**：marketing_experience_templates。
--   若主会话统一改判为 catalog，仅需改表名前缀，列结构与索引不变。
--
--   promotion_ambassadors 亦有同类冲突：docs/TABLE-MAP.md:74 写 marketing_promotion_ambassadors，
--   而 docs/MIGRATION-MAP.md:206 写 referral.ambassadors。同样按本批指令取 TABLE-MAP，
--   故表名为 marketing_promotion_ambassadors；identity_users.promotion_ambassador_id
--   （000014_identity.up.sql:128）注明的「marketing 域」与此一致。
--
-- 硬规则落地：
--   1. 本域**没有任何金额列**（旧四表无 price/amount/cost 字段），故不存在 DECIMAL/FLOAT
--      金额列。唯一的数值比率列（推广大使返利比例）在旧库为 DECIMAL(5,2) 百分比，
--      新库按整数**基点**存储（INT UNSIGNED；10000 bp = 100%），
--      与 billing 的 discount_percent_bp（00010_billing.up.sql:61）、
--      identity 的 discount_ratio_bp（000014_identity.up.sql:259）同一口径。
--   2. 本域**没有任何加密列**（无 secret/token/connection 配置字段）；
--      故无「加密存储」标注，也无 platform_secrets 收敛项。
--   3. 时间一律 DATETIME(3)；旧库 timestamp NULL 列在此改为 NOT NULL + CURRENT_TIMESTAMP(3)，
--      ETL 遇到 NULL created_at 必须显式 COALESCE（见下方「ETL 必读」）。
--   4. 不写触发器：旧库实测 DB 用户无 SUPER 权限（mysql error 1419），
--      触发器会让 migrate up 失败，处理方式同 000001_init_finance.up.sql 第 9 节。
--      append-only（marketing_release_events）由两层保证：
--        ① repository 只暴露 Insert，不提供 Update/Delete（主防线）；
--        ② DBA 侧 REVOKE UPDATE, DELETE ON marketing_release_events（运维手册记录）。
--   5. 不建跨域外键：release_id → catalog_product_releases、product_id → catalog_products、
--      actor_id → identity_admin_users 均只存 ID 并在注释标明；跨域只能经 api.go 或领域事件交互。
--      本域四表之间也无父子依赖，故本迁移内零外键。
--   6. 软删：旧四表均无 deleted_at，本迁移也不引入（模板用 is_enabled 下线，
--      发布事件是不可变事实，不做软删）。
--
-- ETL 必读（与旧表的结构差异）：
--   - experience_templates.key 是 MySQL 保留字，新列名 template_key；ETL 需列改名
--     `SELECT kind, `key` AS template_key, ...`。索引 (kind, key) 语义不变。
--   - promotion_ambassadors.reward_rate / renewal_reward_rate 由「百分比 DECIMAL」改为
--     「基点 INT」：bp = ROUND(old_value * 100)（12.50 → 1250；100.00 → 10000）。
--   - 旧 timestamp NULL（created_at/updated_at）→ DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3)，
--     ETL 须 COALESCE(old_created_at, old_updated_at, '1970-01-01 00:00:00') 以免 NULL 插入失败。
--   - release_events.occurred_at 旧为 datetime（秒精度），新为 DATETIME(3)。
--   - 旧 release_events 无 updated_at（模型 UPDATED_AT=null），新表同样不设，保持 append-only 语义。


-- ─────────────────────────────────────────────────────────────
-- 2. 推广大使（新购 / 续费返利比例）
-- ─────────────────────────────────────────────────────────────
-- 旧表 0 行（docs/MIGRATION-MAP.md:206）。旧列 DECIMAL(5,2) 为百分比 0-100。
-- 金额/比率禁用 DECIMAL（本批硬约束），故改整数基点：
--   reward_rate_bp INT UNSIGNED，10000 bp = 100%，1 bp = 0.01%。
-- ETL：bp = ROUND(reward_rate * 100)。CHECK 上限 10000 会在存量 >100% 时拒绝——
-- 这是期望行为（先暴露异常数据再迁移），旧注释已声明取值范围 0-100。
CREATE TABLE marketing_promotion_ambassadors (
  id                       BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
  name                     VARCHAR(50) NOT NULL COMMENT '大使名称',
  reward_rate_bp           INT UNSIGNED NOT NULL DEFAULT 0
                           COMMENT '新购返利比例，基点（10000=100%）；旧 DECIMAL(5,2) 百分比 ×100',
  renewal_reward_rate_bp   INT UNSIGNED NOT NULL DEFAULT 0
                           COMMENT '续费返利比例，基点（10000=100%）；旧 DECIMAL(5,2) 百分比 ×100',
  status                   TINYINT(1) NOT NULL DEFAULT 1 COMMENT '0=禁用 1=启用',
  remark                   VARCHAR(255) NULL COMMENT '备注',
  created_at               DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3),
  updated_at               DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3)
                           ON UPDATE CURRENT_TIMESTAMP(3),
  PRIMARY KEY (id),
  -- 原索引 idx_promotion_ambassador_status
  KEY idx_status (status) COMMENT '原索引 idx_promotion_ambassador_status',
  CONSTRAINT ck_ambassador_reward_rate CHECK (reward_rate_bp <= 10000),
  CONSTRAINT ck_ambassador_renewal_rate CHECK (renewal_reward_rate_bp <= 10000)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci
  COMMENT='推广大使表，记录新购与续费返利比例（基点）及启用状态';

-- ─────────────────────────────────────────────────────────────
-- 3. 发布灰度定向（白名单 / 分群 / 百分比，稳定哈希命中）
-- ─────────────────────────────────────────────────────────────
-- 旧表 0 行（docs/MIGRATION-MAP.md:104）。scope_type=all/user/segment/percent；
-- percent 按 user_id + salt 稳定哈希，同一用户每次请求落同一侧（不做随机）。
-- release_id 为跨域逻辑外键 → catalog_product_releases(id)，只存 ID 不建 FK。
CREATE TABLE marketing_release_rollouts (
  id           BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
  release_id   BIGINT UNSIGNED NOT NULL
               COMMENT '目标发布包（逻辑外键 → catalog_product_releases.id，跨域不建 FK）',
  scope_type   VARCHAR(16) NOT NULL DEFAULT 'all'
               COMMENT 'all/user/segment/percent',
  scope_value  JSON NULL COMMENT '白名单用户 ID（user）或分群值（segment）',
  percentage   TINYINT UNSIGNED NOT NULL DEFAULT 100
               COMMENT '百分比 0-100，按 user_id+salt 稳定哈希',
  starts_at    DATETIME(3) NULL COMMENT '开始时间，空=立即生效',
  ends_at      DATETIME(3) NULL COMMENT '结束时间，空=长期',
  is_enabled   TINYINT(1) NOT NULL DEFAULT 1 COMMENT '是否启用',
  created_at   DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3),
  updated_at   DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3)
               ON UPDATE CURRENT_TIMESTAMP(3),
  PRIMARY KEY (id),
  -- 原索引 release_rollouts_release_enabled_idx
  KEY idx_release_enabled (release_id, is_enabled)
    COMMENT '原索引 release_rollouts_release_enabled_idx',
  -- 以下三条为新增约束（旧库仅靠应用层校验），0 行存量，ETL 无失败风险
  CONSTRAINT ck_rollout_scope CHECK (
    scope_type IN ('all', 'user', 'segment', 'percent')
  ),
  CONSTRAINT ck_rollout_percentage CHECK (percentage <= 100),
  -- 时间窗必须有序；任一端为空（立即生效 / 长期）时豁免
  CONSTRAINT ck_rollout_window CHECK (
    starts_at IS NULL OR ends_at IS NULL OR ends_at > starts_at
  )
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci
  COMMENT='发布灰度定向：白名单、分群、百分比，按稳定哈希命中';

-- ─────────────────────────────────────────────────────────────
-- 4. 发布事件账本（append-only，无删除入口）
-- ─────────────────────────────────────────────────────────────
-- 旧表 131 行（docs/MIGRATION-MAP.md:103）。DOMAIN-MODEL.md:286：append-only，无删除入口，
-- 用于发布 / 审批 / 回滚 / 灰度举证；不依赖 activity_logs（后者在线仅 30 天且可物理删除）。
-- 与 app/Models/ReleaseEvent.php:36（UPDATED_AT=null）一致：只有 created_at，无 updated_at。
-- event 枚举取自 ReleaseEvent::EVENT_*（:20-32）；ETL 前应 SELECT DISTINCT event 核对，
-- 若存在枚举外值，迁移期先暴露再决定是否放宽。
-- 跨域逻辑外键（均只存 ID）：release_id → catalog_product_releases.id、
-- product_id → catalog_products.id、actor_id → identity_admin_users.id。
CREATE TABLE marketing_release_events (
  id           BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
  release_id   BIGINT UNSIGNED NULL
               COMMENT '关联发布包（逻辑外键 → catalog_product_releases.id，跨域不建 FK）',
  product_id   BIGINT UNSIGNED NULL
               COMMENT '关联商品（逻辑外键 → catalog_products.id，跨域不建 FK）',
  event        VARCHAR(32) NOT NULL
               COMMENT 'submitted/approved/rejected/published/rollout_changed/rolled_back/offline',
  actor_id     BIGINT UNSIGNED NULL
               COMMENT '操作人（逻辑外键 → identity_admin_users.id，跨域不建 FK）',
  actor_name   VARCHAR(100) NOT NULL DEFAULT '' COMMENT '操作人名称快照',
  before_json  JSON NULL COMMENT '变更前快照',
  after_json   JSON NULL COMMENT '变更后快照',
  checksum     VARCHAR(64) NOT NULL DEFAULT '' COMMENT '事件内容校验和（sha256）',
  reason       VARCHAR(255) NOT NULL DEFAULT '' COMMENT '原因',
  trace_id     VARCHAR(64) NOT NULL DEFAULT '' COMMENT '链路 ID',
  occurred_at  DATETIME(3) NOT NULL COMMENT '业务发生时间（UTC）',
  created_at   DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3),
  PRIMARY KEY (id),
  -- 原索引 release_events_product_time_idx
  KEY idx_product_occurred (product_id, occurred_at)
    COMMENT '原索引 release_events_product_time_idx',
  -- 原索引 release_events_release_time_idx
  KEY idx_release_occurred (release_id, occurred_at)
    COMMENT '原索引 release_events_release_time_idx',
  CONSTRAINT ck_release_event CHECK (
    event IN ('submitted', 'approved', 'rejected', 'published',
              'rollout_changed', 'rolled_back', 'offline')
  )
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci
  COMMENT='发布事件账本，append-only，无删除入口，用于发布/回滚/灰度举证';

-- ─────────────────────────────────────────────────────────────
-- 5. append-only 强制（marketing_release_events）
-- ─────────────────────────────────────────────────────────────
-- 同 000001 第 9 节：本机 DB 用户无 SUPER 权限，触发器不能进迁移。
-- ① 应用层（必选）：repository 只暴露 Insert，不提供 Update/Delete。
-- ② DB 权限层（推荐，DBA 执行，非迁移内容）：
--    REVOKE UPDATE, DELETE ON marketing_release_events FROM 'caiwu_app'@'%';
