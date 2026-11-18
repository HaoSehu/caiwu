-- content 域初始化：文章 / 分类 / 媒体库
-- 依据：docs/SCHEMA-DESIGN.md §0 设计原则、docs/DOMAIN-MODEL.md（content 域，C-CNT-*）、
--       docs/TABLE-MAP.md（旧名 → 新名一律加域前缀）、docs/MIGRATION-MAP.md §8
-- 旧库结构真源：backend/database/schema/mysql-schema.sql（content_articles:309,
--       content_categories:352, media_files:1072）
--
-- 与旧表的差异（有意为之）：
--   1. 表名加域前缀：content_articles → content_articles，
--      content_categories → content_categories，media_files → content_media_files
--   2. 时间列 timestamp → DATETIME(3)（SCHEMA-DESIGN §0-3：毫秒精度，UTC 存储）
--   3. media_files.`group` 是 MySQL 保留字，改名 `group_name`（ETL 需同步）
--   4. 旧库只有 content_articles 有 deleted_at，新 schema 保留软删（MIGRATION-MAP §软删处置：
--      notice_reads 引用文章，已删文章不得消失，否则已读记录悬空）
--   5. 不建跨域外键（SCHEMA-DESIGN §0-1/§0-9）：media_files.uploaded_by 指向 identity 域，
--      只存 ID；唯一外键是域内 articles.category_id → categories.id
--   6. 本域无金额列，故无 *_cents 字段
--
-- 不写触发器：实测本机 DB 用户无 SUPER 权限（MySQL error 1419），
-- 参见 000001_init_finance.up.sql 第 208-235 行的分层方案说明。

-- ─────────────────────────────────────────────────────────────
-- 1. 文章分类
-- ─────────────────────────────────────────────────────────────
CREATE TABLE content_categories (
  id           BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
  content_type VARCHAR(20) NOT NULL COMMENT 'notice 公告 | help 帮助',
  name         VARCHAR(80) NOT NULL,
  slug         VARCHAR(120) NOT NULL,
  description  VARCHAR(255) NULL,
  status       TINYINT NOT NULL DEFAULT 1 COMMENT '0=禁用 1=启用',
  sort_order   INT NOT NULL DEFAULT 0,
  created_by   BIGINT UNSIGNED NULL COMMENT '创建管理员 ID（identity 域，不建外键）',
  updated_by   BIGINT UNSIGNED NULL COMMENT '更新管理员 ID（identity 域，不建外键）',
  created_at   DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3),
  updated_at   DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3) ON UPDATE CURRENT_TIMESTAMP(3),
  PRIMARY KEY (id),
  -- 旧库唯一键：同内容类型下名称与 slug 各自唯一
  UNIQUE KEY uk_type_name (content_type, name),
  UNIQUE KEY uk_type_slug (content_type, slug),
  KEY idx_type_status_sort (content_type, status, sort_order),
  CONSTRAINT ck_category_content_type CHECK (content_type IN ('notice', 'help')),
  CONSTRAINT ck_category_status CHECK (status IN (0, 1))
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci
  COMMENT='文章分类：按内容类型维护分类名称、排序与启用状态';

-- ─────────────────────────────────────────────────────────────
-- 2. 公告与帮助文章（保留软删）
-- ─────────────────────────────────────────────────────────────
CREATE TABLE content_articles (
  id                BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
  content_type      VARCHAR(20) NOT NULL COMMENT 'notice 公告 | help 帮助',
  category_id       BIGINT UNSIGNED NULL COMMENT '域内外键 → content_categories.id',
  title             VARCHAR(200) NOT NULL,
  slug              VARCHAR(220) NOT NULL,
  summary           VARCHAR(500) NULL,
  excerpt           VARCHAR(300) NULL COMMENT '摘要缓存：summary 为空时由正文预渲染固化',
  content           LONGTEXT NOT NULL,
  category_name     VARCHAR(60) NULL COMMENT '分类名冗余快照（旧库既有语义，分类删除后仍可展示）',
  keywords          VARCHAR(255) NULL,
  cover_image       VARCHAR(500) NULL COMMENT '封面图 URL（媒体库 content_media_files）',
  status            TINYINT NOT NULL DEFAULT 0 COMMENT '0=草稿 1=已发布 2=已下线',
  is_pinned         TINYINT UNSIGNED NOT NULL DEFAULT 0 COMMENT '置顶：0=否 1=是',
  is_recommended    TINYINT UNSIGNED NOT NULL DEFAULT 0 COMMENT '推荐：0=否 1=是',
  sort_order        INT NOT NULL DEFAULT 0,
  view_count        BIGINT UNSIGNED NOT NULL DEFAULT 0,
  require_reread_at DATETIME(3) NULL COMMENT '强制复读时间点（用户端需重新确认已读）',
  publish_at        DATETIME(3) NULL,
  last_published_at DATETIME(3) NULL,
  created_by        BIGINT UNSIGNED NULL COMMENT '创建管理员 ID（identity 域，不建外键）',
  updated_by        BIGINT UNSIGNED NULL COMMENT '更新管理员 ID（identity 域，不建外键）',
  operator          VARCHAR(50) NULL,
  remark            VARCHAR(255) NULL,
  trace_id          VARCHAR(64) NULL,
  created_at        DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3),
  updated_at        DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3) ON UPDATE CURRENT_TIMESTAMP(3),
  deleted_at        DATETIME(3) NULL COMMENT '软删：notice_reads 引用文章，删除后不得物理消失',
  PRIMARY KEY (id),
  UNIQUE KEY uk_slug (slug),
  KEY idx_type_status_publish (content_type, status, publish_at),
  KEY idx_type_pin_sort (content_type, is_pinned, sort_order, id),
  KEY idx_type_recommend (content_type, is_recommended, publish_at),
  KEY idx_type_category (content_type, category_id),
  KEY idx_category_published (category_id, status, publish_at),
  KEY idx_deleted_at (deleted_at) COMMENT '软删过滤：WHERE deleted_at IS NULL',
  CONSTRAINT fk_article_category FOREIGN KEY (category_id)
    REFERENCES content_categories (id) ON DELETE SET NULL,
  CONSTRAINT ck_article_content_type CHECK (content_type IN ('notice', 'help')),
  CONSTRAINT ck_article_status CHECK (status IN (0, 1, 2)),
  CONSTRAINT ck_article_pinned CHECK (is_pinned IN (0, 1)),
  CONSTRAINT ck_article_recommended CHECK (is_recommended IN (0, 1))
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci
  COMMENT='公告与帮助文章：正文、分类、发布状态与置顶推荐标记；保留软删';

-- ─────────────────────────────────────────────────────────────
-- 3. 媒体文件登记
-- ─────────────────────────────────────────────────────────────
CREATE TABLE content_media_files (
  id          BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
  filename    VARCHAR(255) NOT NULL,
  path        VARCHAR(500) NOT NULL COMMENT '相对路径，如 /uploads/content/20260419/cover_xxx.jpg',
  url         VARCHAR(500) NOT NULL COMMENT '完整访问 URL',
  mime_type   VARCHAR(100) NULL,
  size_bytes  BIGINT UNSIGNED NOT NULL DEFAULT 0 COMMENT '文件大小（字节）；非金额，无需 *_cents',
  width       INT UNSIGNED NULL COMMENT '图片宽度',
  height      INT UNSIGNED NULL COMMENT '图片高度',
  -- 旧列名 `group` 是 MySQL 保留字，必须反引号或改名；此处改名为 group_name（ETL 需同步）
  group_name  VARCHAR(50) NOT NULL DEFAULT 'content' COMMENT '分组：content / avatar / brand 等',
  disk        VARCHAR(24) NOT NULL DEFAULT 'local'
              COMMENT '存储驱动标识：local 或远程存储插件 slug（plugin 域，不建外键）',
  object_key  VARCHAR(500) NULL COMMENT '远程对象键（完整键，含 media/ 前缀段）；本地行为 NULL',
  uploaded_by BIGINT UNSIGNED NOT NULL DEFAULT 0 COMMENT '上传管理员 ID（identity 域，不建外键）',
  created_at  DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3),
  updated_at  DATETIME(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3) ON UPDATE CURRENT_TIMESTAMP(3),
  PRIMARY KEY (id),
  KEY idx_group (group_name),
  KEY idx_uploaded_by (uploaded_by),
  KEY idx_created_at (created_at),
  KEY idx_disk (disk)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci
  COMMENT='媒体文件登记：素材路径、类型、尺寸与所属分组';
