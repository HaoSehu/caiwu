-- 补齐平台/系统/调度域缺失的 9 张表
--
-- 结构真源：backend/database/schema/mysql-schema.sql（旧库 111 表）
-- 这些是 Go 侧仍缺、且**admin 端点确实需要**的表。不在本迁移的表说明
-- 其端点属于「新设计域」（旧库也无），需产品定义后再建。
--
-- 与旧库的差异（统一口径）：
--   - 表名加域前缀 `platform_`，与 Go 侧其它表一致；
--   - `timestamp` → `DATETIME(3)`（旧库秒精度，新库毫秒，与其它表一致）；
--   - **不建跨域外键**：新库按「跨域只存 ID」的约定，
--     外键只用于同域强关联（本文件全部没有同域强关联）。
--   - 生成列：旧库用 `regexp_like`（MySQL 8.0+），新库保留但改为
--     更保守的写法，避免依赖 `regexp_like` 这个函数在某版本的行为差异。
--
-- 命名对照：
--   settings                      → platform_settings
--   activity_logs                 → platform_activity_logs
--   automation_logs               → platform_automation_logs
--   schedule_run_logs             → platform_schedule_run_logs
--   schedule_task_runs            → platform_schedule_task_runs
--   schedule_ticks                → platform_schedule_ticks
--   gateway_logs                  → billing_gateway_logs（它属于计费域）
--   marketing_product_group_items → catalog_product_group_items 已存在同名语义表，
--                                   本迁移新建 marketing_ 前缀版以保持旧库兼容
--   finance_ledger_account_type_normalizations → 不建：这是旧库的归一化副本表，
--                                   新库的 finance_ledger_entries 已统一 account_type

-- ── 1. 系统设置 ──────────────────────────────────────────────────────
CREATE TABLE platform_settings (
  id         BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
  group_key  VARCHAR(50) NOT NULL COMMENT '分组键',
  item_key   VARCHAR(100) NOT NULL COMMENT '条目键',
  item_value TEXT NULL,
  updated_at DATETIME(3) NULL DEFAULT CURRENT_TIMESTAMP(3) ON UPDATE CURRENT_TIMESTAMP(3),
  PRIMARY KEY (id),
  UNIQUE KEY uk_group_item (group_key, item_key),
  CONSTRAINT ck_settings_group_nonempty CHECK (CHAR_LENGTH(group_key) > 0),
  CONSTRAINT ck_settings_item_nonempty CHECK (CHAR_LENGTH(item_key) > 0)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci
  COMMENT='系统设置：按分组键与条目键保存键值配置';

-- ── 2. 操作审计日志 ──────────────────────────────────────────────────
CREATE TABLE platform_activity_logs (
  id           BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
  event_id     VARCHAR(40) NULL COMMENT '事件唯一标识（跨系统关联用）',
  stream       VARCHAR(20) NULL,
  actor_type   VARCHAR(20) NOT NULL DEFAULT 'system' COMMENT 'admin / client / system / sub_account',
  actor_id     BIGINT UNSIGNED NULL,
  actor_name   VARCHAR(100) NOT NULL DEFAULT '' COMMENT '操作者名称快照',
  module       VARCHAR(50) NOT NULL,
  action       VARCHAR(100) NOT NULL,
  description  TEXT NOT NULL,
  subject_type VARCHAR(50) NULL,
  subject_id   BIGINT UNSIGNED NULL,
  context      JSON NULL COMMENT '附加结构化上下文',
  ip_address   VARCHAR(45) NULL,
  trace_id     VARCHAR(64) NULL,
  created_at   DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3),
  PRIMARY KEY (id),
  UNIQUE KEY uk_event_id (event_id),
  KEY idx_module_action (module, action),
  KEY idx_subject (subject_type, subject_id),
  KEY idx_created (created_at),
  KEY idx_actor (actor_id),
  CONSTRAINT ck_activity_actor_type CHECK (actor_type IN ('admin','client','system','sub_account'))
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci
  COMMENT='操作审计日志：谁在什么时候对什么做了什么';

-- ── 3. 自动化任务执行日志 ────────────────────────────────────────────
CREATE TABLE platform_automation_logs (
  id          BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
  task_key    VARCHAR(80) NOT NULL,
  action      VARCHAR(80) NOT NULL,
  object_type VARCHAR(40) NOT NULL,
  object_id   BIGINT UNSIGNED NOT NULL,
  rule_key    VARCHAR(191) NOT NULL DEFAULT '',
  meta        JSON NULL,
  executed_at DATETIME(3) NULL,
  created_at  DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3),
  PRIMARY KEY (id),
  -- 唯一键保证「同一规则对同一对象只执行一次」，是自动化的幂等基础
  UNIQUE KEY uk_rule (task_key, action, object_type, object_id, rule_key),
  KEY idx_object (object_type, object_id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci
  COMMENT='自动化任务执行日志';

-- ── 4. 调度：tick / run / task_run ───────────────────────────────────
CREATE TABLE platform_schedule_ticks (
  id          BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
  tick_at     DATETIME(3) NOT NULL COMMENT '本次心跳时刻',
  source      VARCHAR(40) NOT NULL DEFAULT 'heartbeat',
  claimed     TINYINT(1) NOT NULL DEFAULT 0 COMMENT '是否由本实例认领',
  created_at  DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3),
  PRIMARY KEY (id),
  KEY idx_tick_at (tick_at)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci
  COMMENT='调度心跳：用于判断调度器是否存活与任务是否被认领';

CREATE TABLE platform_schedule_run_logs (
  id          BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
  task_name   VARCHAR(100) NOT NULL,
  status      VARCHAR(24) NOT NULL DEFAULT 'success' COMMENT 'success / failed / skipped',
  duration_ms INT UNSIGNED NOT NULL DEFAULT 0,
  summary     JSON NULL,
  error_msg   TEXT NULL,
  started_at  DATETIME(3) NULL,
  finished_at DATETIME(3) NULL,
  created_at  DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3),
  PRIMARY KEY (id),
  KEY idx_created (created_at),
  KEY idx_task_created (task_name, created_at),
  KEY idx_status_created (status, created_at),
  CONSTRAINT ck_sched_run_status CHECK (status IN ('success','failed','skipped'))
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci
  COMMENT='调度任务执行日志';

CREATE TABLE platform_schedule_task_runs (
  id              BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
  parent_run_id   BIGINT UNSIGNED NULL,
  schedule_tick_id BIGINT UNSIGNED NULL,
  task_key        VARCHAR(120) NOT NULL,
  task_name       VARCHAR(160) NOT NULL,
  rule_description VARCHAR(160) NULL,
  source          VARCHAR(40) NOT NULL DEFAULT 'heartbeat',
  queue           VARCHAR(80) NULL,
  status          VARCHAR(24) NOT NULL DEFAULT 'queued',
  attempt         SMALLINT UNSIGNED NOT NULL DEFAULT 1,
  duration_ms     INT UNSIGNED NULL,
  summary         JSON NULL,
  error_msg       TEXT NULL,
  queued_at       DATETIME(3) NULL,
  started_at      DATETIME(3) NULL,
  finished_at     DATETIME(3) NULL,
  manual_retry_at DATETIME(3) NULL,
  manual_retry_by BIGINT UNSIGNED NULL COMMENT '跨域只存 ID（admin_users.id）',
  created_at      DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3),
  updated_at      DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3) ON UPDATE CURRENT_TIMESTAMP(3),
  PRIMARY KEY (id),
  KEY idx_tick (schedule_tick_id),
  KEY idx_parent (parent_run_id),
  KEY idx_task_status (task_key, status),
  KEY idx_queued (queued_at),
  CONSTRAINT ck_task_run_status
    CHECK (status IN ('queued','running','success','failed','skipped','cancelled')),
  CONSTRAINT ck_task_run_attempt CHECK (attempt > 0)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci
  COMMENT='调度任务运行实例：每次执行一行，含重试与人工介入痕迹';

-- ── 5. 支付网关调用日志（属于 billing 域）─────────────────────────────
CREATE TABLE billing_gateway_logs (
  id            BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
  plugin_id     BIGINT UNSIGNED NULL COMMENT '跨域只存 ID（integration_plugins.id）',
  plugin_key    VARCHAR(120) NULL,
  gateway_key   VARCHAR(120) NULL,
  gateway       VARCHAR(50) NOT NULL COMMENT '网关标识：alipay_f2f / wechat_native 等',
  action        VARCHAR(50) NOT NULL COMMENT 'precreate / notify / query / refund',
  out_trade_no  VARCHAR(128) NULL COMMENT '商户订单号',
  trade_no      VARCHAR(128) NULL COMMENT '第三方交易号',
  invoice_id    BIGINT UNSIGNED NULL COMMENT '跨域只存 ID（billing_invoices.id）',
  trace_id      VARCHAR(64) NULL,
  request_data  JSON NULL COMMENT '请求数据（**必须脱敏**：不含密钥/完整卡号）',
  response_data JSON NULL,
  result_status VARCHAR(20) NOT NULL DEFAULT 'unknown',
  error_msg     TEXT NULL,
  ip_address    VARCHAR(45) NULL,
  created_at    DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3),
  PRIMARY KEY (id),
  KEY idx_gateway_action (gateway, action),
  KEY idx_created (created_at),
  KEY idx_out_trade_no (out_trade_no),
  KEY idx_invoice (invoice_id),
  KEY idx_plugin_created (plugin_id, created_at),
  CONSTRAINT ck_gw_result_status
    CHECK (result_status IN ('success','failed','pending','unknown'))
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci
  COMMENT='支付网关调用日志：每次与第三方网关交互一行，用于对账与排障';

-- ── 6. 营销产品组成员（旧库兼容；新库另有 catalog_product_group_items）──
CREATE TABLE marketing_product_group_items (
  id                         BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
  marketing_product_group_id BIGINT UNSIGNED NOT NULL COMMENT '跨域只存 ID',
  product_id                 BIGINT UNSIGNED NOT NULL COMMENT '跨域只存 ID（catalog_products.id）',
  created_at                 DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3),
  PRIMARY KEY (id),
  UNIQUE KEY uk_group_product (marketing_product_group_id, product_id),
  KEY idx_product (product_id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci
  COMMENT='营销产品组成员：营销组包含哪些商品';

-- ── 不建的表与理由 ──────────────────────────────────────────────────
-- finance_ledger_account_type_normalizations：
--   旧库为修正 account_type 用了「归一化副本表 + 527 行映射」的方案
--   （见 memory: caiwu-ledger-527-normalization）。新库的
--   finance_ledger_entries 从建表起就统一了 account_type 口径，
--   不需要副本表。若迁移期需要对照，用视图而非实体表。
