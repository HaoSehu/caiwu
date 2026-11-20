-- 补齐系统安装/升级记录与营销分组明细（数据库重构 D-A3）
--
-- 结构真源：backend/database/schema/mysql-schema.sql（旧库 111 表基线）
--
-- 为什么需要：
--   · system_installation / system_upgrade_runs —— 运维页需要看到「当前版本」
--     与「历次升级记录」；migrate 工具本身不记录这些，它们由安装器/升级器写入。
--
--   注：旧库的 `marketing_product_group_items` 在 Go 侧已存在，名为
--   `catalog_product_group_items`（000011 建，域前缀改名）——不重复建。
--
-- 与旧库的差异：
--   1. system_* 保持无域前缀：它们描述「这个部署」本身，不属于任何业务域。
--   2. 时间列统一 DATETIME(3)。
--   3. `system_upgrade_runs.status` 加 CHECK 闭集（旧库靠注释约束）。
--   4. 跨域只存 ID 不建 FK（`product_id` 指向 catalog 域）。

CREATE TABLE system_installation (
  id          TINYINT UNSIGNED NOT NULL COMMENT '安装记录主键，恒为 1',
  app_version VARCHAR(32) NOT NULL COMMENT '数据库构建成功时的代码版本',
  adopted_at  DATETIME(3) NULL COMMENT '首次采纳既有数据库的时间，NULL 表示未采纳',
  upgraded_at DATETIME(3) NULL COMMENT '最后一次成功升级的时间',
  created_at  DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3),
  updated_at  DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3) ON UPDATE CURRENT_TIMESTAMP(3),
  PRIMARY KEY (id),
  CONSTRAINT ck_installation_singleton CHECK (id = 1)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci
  COMMENT='系统安装版本账本：单行记录数据库构建成功时的代码版本';

CREATE TABLE system_upgrade_runs (
  id                   BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
  from_version         VARCHAR(32) NULL COMMENT '来源代码版本；首次采纳时为 NULL',
  to_version           VARCHAR(32) NOT NULL COMMENT '目标代码版本',
  status               VARCHAR(20) NOT NULL COMMENT '执行状态：running/completed/failed/recovery_required/adopted',
  pending_count        INT UNSIGNED NOT NULL DEFAULT 0 COMMENT '本次开始时待执行迁移数',
  executed_count       INT UNSIGNED NOT NULL DEFAULT 0 COMMENT '本次实际执行迁移数',
  executed_migrations  JSON NULL COMMENT '本次执行的迁移文件名列表（JSON 数组）',
  backup_path          VARCHAR(500) NULL COMMENT '升级前数据库备份文件路径',
  error_message        TEXT NULL COMMENT '失败摘要，最多 1000 字符',
  operator             VARCHAR(50) NULL COMMENT '执行者；系统自动记为 SYSTEM',
  client_ip            VARCHAR(45) NULL COMMENT '触发者 IP',
  started_at           DATETIME(3) NOT NULL COMMENT '升级开始时间',
  finished_at          DATETIME(3) NULL COMMENT '升级结束时间，未结束时 NULL',
  created_at           DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3),
  updated_at           DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3) ON UPDATE CURRENT_TIMESTAMP(3),
  PRIMARY KEY (id),
  KEY idx_status_started (status, started_at),
  KEY idx_started (started_at),
  CONSTRAINT ck_upgrade_status CHECK (
    status IN ('running','completed','failed','recovery_required','adopted'))
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci
  COMMENT='系统升级执行记录：每次升级的来源/目标版本、状态、失败摘要';
