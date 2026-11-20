-- content 域：管理端内容补全 + 站点补全查询
--
-- # 对应端点
--
--   GET /api/v1/admin/content/categories   → ListContentCategoriesForAdmin
--   GET /api/v1/admin/content/articles/{id} → 复用 content.sql 的 GetArticleByID
--   GET /api/v1/admin/media_files          → List/CountMediaFilesForAdmin
--   GET /api/v1/site/help_articles         → 复用 content.sql 的 ListPublishedArticles
--   GET /api/v1/site/help_articles/{id}    → 复用 content.sql 的 GetArticleByID
--   GET /api/v1/site/notices               → List/CountPublishedNoticesForSite
--   GET /api/v1/site/notices/{id}          → GetPublishedNoticeForSite
--   GET /api/v1/site/content/overview      → ListPublishedArticlesForOverview
--                                            + ListEnabledContentCategories
--
-- # 与本文件对应的 Go 实现
--
-- `cmd/adapter/content_admin_extra.go`（`ContentAdminExtraRepo`）。与
-- `cmd/adapter/content.go` 同一先例：本批不允许执行 `sqlc generate`，
-- 适配器以**手写 SQL** 实现（列清单集中为常量，扫描与 SQL 共用同一顺序）。
-- 本文件先登记语句供协调者统一生成；生成后适配器可逐条迁到生成函数，
-- 迁移时列集与参数顺序不得变化。
--
-- # 不变量
--
--   · content_articles 只有软删：列表/统计默认 `deleted_at IS NULL`；
--     管理端详情**不过滤**（审计与已读记录仍需能读到），已由 GetArticleByID 提供；
--   · content_categories / content_media_files 无软删，取不到就是真的不存在；
--   · 媒体列表按 kind 过滤（image/video/document/other）时，kind 由 mime_type
--     前缀派生，**不落库**——落库会让「mime 改了但 kind 没改」成为第二种真源。
--     因此 SQL 里用 mime 前缀条件表达，避免全表取回再在 Go 里过滤（分页会错）。
--   · 本域无金额列，故无 *_cents；size_bytes 是文件字节数，不做换算。

-- ─────────────────────────────────────────────────────────────
-- 文章分类（管理端：含禁用）
-- ─────────────────────────────────────────────────────────────

-- name: ListContentCategoriesForAdmin :many
-- 管理端分类列表：**不过滤 status**（运营需要看到被禁用的分类并重新启用）。
-- 返回扁平行，按 (content_type, sort_order, id) 排序：公告与帮助是两套独立
-- 导航，调用方按 content_type 分组后即可直接渲染。
--
-- article_count 用相关子查询：分类数是个位数，按分类各扫一次
-- idx_type_status 的成本可忽略；换成 JOIN + GROUP BY 会把没有文章的分类漏掉。
SELECT c.id, c.content_type, c.name, c.slug, c.description, c.status,
       c.sort_order, c.created_by, c.updated_by, c.created_at, c.updated_at,
       (SELECT COUNT(*)
          FROM content_articles a
         WHERE a.category_id = c.id
           AND a.deleted_at IS NULL) AS article_count
FROM content_categories c
ORDER BY c.content_type ASC, c.sort_order ASC, c.id ASC;

-- ─────────────────────────────────────────────────────────────
-- 媒体库（管理端）
-- ─────────────────────────────────────────────────────────────

-- name: ListMediaFilesForAdmin :many
-- 管理端媒体列表：可按分组（空串 = 全部分组）与 kind 过滤。
--
-- kind 是**派生值**（由 mime_type 前缀推出），SQL 里用前缀条件表达：
--   image    → mime_type LIKE 'image/%'
--   video    → mime_type LIKE 'video/%'
--   document → 常见文档/文本/表格 mime 集合
--   other    → 以上都不命中（含 mime_type IS NULL）
-- `kind` 空串表示不过滤。
--
-- 排序 (created_at DESC, id DESC)：最新上传在前；同一毫秒按 ID 兜底，
-- 否则分页会漏行或重行。总数由 CountMediaFilesForAdmin 单独查，
-- WHERE 必须逐字一致。
SELECT id, filename, path, url, mime_type, size_bytes, width, height,
       group_name, disk, object_key, uploaded_by, created_at, updated_at
FROM content_media_files
WHERE (sqlc.arg('group_name') = '' OR group_name = sqlc.arg('group_name'))
  AND (sqlc.arg('kind') = ''
       OR (sqlc.arg('kind') = 'image'
           AND mime_type IS NOT NULL AND mime_type LIKE 'image/%')
       OR (sqlc.arg('kind') = 'video'
           AND mime_type IS NOT NULL AND mime_type LIKE 'video/%')
       OR (sqlc.arg('kind') = 'document'
           AND mime_type IS NOT NULL
           AND (mime_type LIKE 'text/%'
                OR mime_type LIKE 'application/pdf'
                OR mime_type LIKE 'application/msword%'
                OR mime_type LIKE 'application/vnd.ms-%'
                OR mime_type LIKE 'application/vnd.openxmlformats-officedocument.%'
                OR mime_type LIKE 'application/rtf%'
                OR mime_type LIKE 'application/json%'
                OR mime_type LIKE 'application/xml%'))
       OR (sqlc.arg('kind') = 'other'
           AND (mime_type IS NULL
                OR (mime_type NOT LIKE 'image/%'
                    AND mime_type NOT LIKE 'video/%'
                    AND mime_type NOT LIKE 'text/%'
                    AND mime_type NOT LIKE 'application/pdf'
                    AND mime_type NOT LIKE 'application/msword%'
                    AND mime_type NOT LIKE 'application/vnd.ms-%'
                    AND mime_type NOT LIKE 'application/vnd.openxmlformats-officedocument.%'
                    AND mime_type NOT LIKE 'application/rtf%'
                    AND mime_type NOT LIKE 'application/json%'
                    AND mime_type NOT LIKE 'application/xml%'))))
ORDER BY created_at DESC, id DESC
LIMIT ? OFFSET ?;

-- name: CountMediaFilesForAdmin :one
-- ListMediaFilesForAdmin 的配对数。WHERE 必须与列表**逐字一致**。
SELECT COUNT(*)
FROM content_media_files
WHERE (sqlc.arg('group_name') = '' OR group_name = sqlc.arg('group_name'))
  AND (sqlc.arg('kind') = ''
       OR (sqlc.arg('kind') = 'image'
           AND mime_type IS NOT NULL AND mime_type LIKE 'image/%')
       OR (sqlc.arg('kind') = 'video'
           AND mime_type IS NOT NULL AND mime_type LIKE 'video/%')
       OR (sqlc.arg('kind') = 'document'
           AND mime_type IS NOT NULL
           AND (mime_type LIKE 'text/%'
                OR mime_type LIKE 'application/pdf'
                OR mime_type LIKE 'application/msword%'
                OR mime_type LIKE 'application/vnd.ms-%'
                OR mime_type LIKE 'application/vnd.openxmlformats-officedocument.%'
                OR mime_type LIKE 'application/rtf%'
                OR mime_type LIKE 'application/json%'
                OR mime_type LIKE 'application/xml%'))
       OR (sqlc.arg('kind') = 'other'
           AND (mime_type IS NULL
                OR (mime_type NOT LIKE 'image/%'
                    AND mime_type NOT LIKE 'video/%'
                    AND mime_type NOT LIKE 'text/%'
                    AND mime_type NOT LIKE 'application/pdf'
                    AND mime_type NOT LIKE 'application/msword%'
                    AND mime_type NOT LIKE 'application/vnd.ms-%'
                    AND mime_type NOT LIKE 'application/vnd.openxmlformats-officedocument.%'
                    AND mime_type NOT LIKE 'application/rtf%'
                    AND mime_type NOT LIKE 'application/json%'
                    AND mime_type NOT LIKE 'application/xml%'))));

-- ─────────────────────────────────────────────────────────────
-- 站点：公告列表 / 详情
-- ─────────────────────────────────────────────────────────────
-- 公告与帮助共用同一张表，只有 content_type 不同；可见性口径与
-- ListPublishedArticles 完全一致（status=1 + 未软删）。这里**不**按
-- publish_at 过滤的原因同 content.sql：定时发布由调度器改 status。
-- 区别只在排序之外的字段：公告列表要 is_pinned（置顶优先），
-- 而 is_read / read_at 属于登录态（notification_notice_reads），
-- 公开端点不查它，由客户端端点单独提供。

-- name: ListPublishedNoticesForSite :many
-- 站点公告列表（分页）。不返回正文。
SELECT id, content_type, category_id, title, slug, summary, excerpt,
       category_name, cover_image, is_pinned, sort_order, view_count, publish_at,
       created_at, updated_at
FROM content_articles
WHERE content_type = 'notice'
  AND status = 1
  AND deleted_at IS NULL
ORDER BY is_pinned DESC, sort_order ASC, publish_at DESC, id DESC
LIMIT ? OFFSET ?;

-- name: CountPublishedNoticesForSite :one
-- ListPublishedNoticesForSite 的配对数。WHERE 必须与列表**逐字一致**。
SELECT COUNT(*)
FROM content_articles
WHERE content_type = 'notice'
  AND status = 1
  AND deleted_at IS NULL;

-- name: GetPublishedNoticeForSite :one
-- 站点公告详情（含正文）。可见性三条件与 GetArticleBySlugPublic 同口径；
-- 时间点由调用方传入（`publish_at IS NULL OR publish_at <= ?`），
-- 不在 SQL 里取 NOW()：列表与详情的「现在」必须来自同一个时钟。
-- 调用方注意：无行返回 sql.ErrNoRows，须与「不存在」同形处理。
SELECT id, content_type, category_id, title, slug, summary, excerpt, content,
       category_name, keywords, cover_image, status, is_pinned, is_recommended,
       sort_order, view_count, require_reread_at, publish_at, last_published_at,
       created_by, updated_by, operator, remark, trace_id,
       created_at, updated_at, deleted_at
FROM content_articles
WHERE id = ?
  AND content_type = 'notice'
  AND status = 1
  AND deleted_at IS NULL
  AND (publish_at IS NULL OR publish_at <= ?);

-- ─────────────────────────────────────────────────────────────
-- 站点内容概览（公告 + 帮助 + 分类）
-- ─────────────────────────────────────────────────────────────

-- name: ListPublishedArticlesForOverview :many
-- 站点概览的两段内容**各取一次**（调用方两次调用本查询，参数不同）：
--   content_type = 'notice' + notice_limit
--   content_type = 'help'   + help_limit
--
-- 为什么不用窗口函数一次取回两段：`ROW_NUMBER()` 的子查询在 sqlc 的 MySQL
-- 分析器里无法带出外层过滤列（实测报 `column "rn" does not exist`）。
-- 两次查询的代价可忽略（各自命中 idx_type_pin_sort），而窗口函数版本会让
-- 协调者执行 `sqlc generate` 直接失败。
--
-- 已发布口径与 ListPublishedArticles 一致：status = 1 且未软删。
-- 不返回正文（概览只给摘要）。
SELECT id, content_type, category_id, title, slug, summary, excerpt,
       category_name, cover_image, is_pinned, sort_order, view_count, publish_at,
       created_at, updated_at
FROM content_articles
WHERE content_type = sqlc.arg('content_type')
  AND status = 1
  AND deleted_at IS NULL
ORDER BY is_pinned DESC, sort_order ASC, publish_at DESC, id DESC
LIMIT ?;

-- name: ListEnabledContentCategories :many
-- 站点概览/导航：只取启用分类（禁用分类在前端没有可达路径）。
-- 排序 (content_type, sort_order, id)，调用方按 content_type 分组。
SELECT id, content_type, name, slug, description, status, sort_order,
       created_by, updated_by, created_at, updated_at
FROM content_categories
WHERE status = 1
ORDER BY content_type ASC, sort_order ASC, id ASC;
