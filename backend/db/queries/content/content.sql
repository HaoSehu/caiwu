-- content 域：公告 / 帮助文章、分类、媒体库
--
-- 表真源：db/migrations/000018_content.up.sql
-- 软删约定：只有 content_articles 有 deleted_at；categories / media_files 没有。
--   所有「列表」查询一律带 deleted_at IS NULL；
--   只有 GetArticleByID / GetArticleBySlug 故意不过滤（管理员要能查看已删文章，
--   且 notice_reads 可能仍指向它，见迁移文件第 12-13 行）。
-- 状态约定：content_articles.status 0=草稿 1=已发布 2=已下线（迁移第 61 行）。
-- 本域无金额列，故无 *_cents；size_bytes 是文件字节数，不做换算。

-- ─────────────────────────────────────────────────────────────
-- 文章：详情
-- ─────────────────────────────────────────────────────────────

-- name: GetArticleByID :one
-- 详情页 / 管理端编辑回显。
-- **不过滤 deleted_at**：管理员需要查看并核对已软删文章，notice_reads 也可能仍引用它。
-- 调用方注意：面向普通用户的接口必须先判断返回行的 DeletedAt.Valid，非空即视为不存在。
SELECT id, content_type, category_id, title, slug, summary, excerpt, content,
       category_name, keywords, cover_image, status, is_pinned, is_recommended,
       sort_order, view_count, require_reread_at, publish_at, last_published_at,
       created_by, updated_by, operator, remark, trace_id,
       created_at, updated_at, deleted_at
FROM content_articles
WHERE id = ?;

-- name: GetArticleBySlug :one
-- 按 slug 取文章（用户端详情、站内互链、SEO 路由）。
-- 同样**不过滤 deleted_at**，理由同 GetArticleByID；slug 有全局唯一键 uk_slug，
-- 因此软删后 slug 不会释放给新文章，调用方不要用「slug 查不到就新建」的写法。
SELECT id, content_type, category_id, title, slug, summary, excerpt, content,
       category_name, keywords, cover_image, status, is_pinned, is_recommended,
       sort_order, view_count, require_reread_at, publish_at, last_published_at,
       created_by, updated_by, operator, remark, trace_id,
       created_at, updated_at, deleted_at
FROM content_articles
WHERE slug = ?;

-- ─────────────────────────────────────────────────────────────
-- 文章：用户端已发布列表
-- ─────────────────────────────────────────────────────────────

-- name: ListPublishedArticles :many
-- 用户端文章列表（公告 / 帮助中心）。
-- 必须 deleted_at IS NULL + status = 1；按 content_type 分开取，
-- 因为公告与帮助是两套独立的导航（迁移第 79 行 idx_type_status_publish 即为此设计）。
-- 不按 publish_at 过滤：定时发布由调度器改 status，status=1 即对外可见；
-- 但排序仍用 publish_at，保证「新发布的在前」。
-- **不返回 content 正文**（LONGTEXT）：列表只给摘要，正文走 GetArticleBySlug。
-- 分页 LIMIT/OFFSET，总数由 CountPublishedArticles 单独查（不用 SQL_CALC_FOUND_ROWS）。
SELECT id, content_type, category_id, title, slug, summary, excerpt,
       category_name, keywords, cover_image, status, is_pinned, is_recommended,
       sort_order, view_count, require_reread_at, publish_at, last_published_at,
       created_at, updated_at
FROM content_articles
WHERE content_type = ?
  AND status = 1
  AND deleted_at IS NULL
ORDER BY is_pinned DESC, sort_order ASC, publish_at DESC, id DESC
LIMIT ? OFFSET ?;

-- name: CountPublishedArticles :one
-- ListPublishedArticles 的配套总数。**筛选条件必须与列表逐字一致**，
-- 否则前端分页会出现「最后一页为空 / 页码越界」。
SELECT COUNT(*)
FROM content_articles
WHERE content_type = ?
  AND status = 1
  AND deleted_at IS NULL;

-- name: ListArticlesByCategory :many
-- 分类下的已发布文章（用户端分类浏览页）。
-- 过滤与 ListPublishedArticles 对齐：status = 1 且未软删；
-- 管理端要看草稿/已下线文章请不要复用本查询（它没有 status 参数，
-- 这是有意的：避免调用方传 0/2 把内部状态泄到用户端）。
-- 不返回 content 正文。
SELECT id, content_type, category_id, title, slug, summary, excerpt,
       category_name, cover_image, is_pinned, sort_order, view_count, publish_at,
       created_at, updated_at
FROM content_articles
WHERE category_id = ?
  AND status = 1
  AND deleted_at IS NULL
ORDER BY is_pinned DESC, sort_order ASC, publish_at DESC, id DESC
LIMIT ? OFFSET ?;

-- ─────────────────────────────────────────────────────────────
-- 文章：写操作
-- ─────────────────────────────────────────────────────────────

-- name: UpdateArticleStatus :execresult
-- 发布 / 下线 / 退回草稿：CAS 更新，参数顺序为 (新状态, 文章 ID, 期望的旧状态)。
-- **必须在事务内调用**，并在拿到 RowsAffected == 0 时按「状态已被他人改变」处理
-- （重读当前状态再决定重试还是报 409），不要静默当成功。
-- 带 deleted_at IS NULL：已软删文章不允许改状态，恢复走单独的恢复流程。
-- 本查询**不写** publish_at / last_published_at：若目标状态是 1，调用方需要在同一事务里
-- 另行补写（last_published_at 是发布审计时间，不能由本 CAS 猜）。
-- updated_at 显式赋值，避免依赖列上的 ON UPDATE 语义在批量场景下产生歧义。
UPDATE content_articles
SET status = ?,
    updated_at = CURRENT_TIMESTAMP(3)
WHERE id = ?
  AND status = ?
  AND deleted_at IS NULL;

-- ─────────────────────────────────────────────────────────────
-- 分类
-- ─────────────────────────────────────────────────────────────

-- name: ListCategories :many
-- 分类管理页 / 用户端导航。
-- 返回扁平行，由上层按 content_type 分组组装成「公告分类 / 帮助分类」两组。
-- 注意：**当前 schema 没有 parent_id 列**（迁移第 24-44 行只有 content_type 一层），
-- 所以这里是两层结构而非任意树；若将来引入父子分类，必须先改迁移，再在此返回 parent_id。
-- 不过滤 status：管理端需要看到被禁用的分类；用户端调用方自行丢弃 status = 0 的行。
SELECT id, content_type, name, slug, description, status, sort_order,
       created_by, updated_by, created_at, updated_at
FROM content_categories
ORDER BY content_type ASC, sort_order ASC, id ASC;

-- name: GetCategoryByID :one
-- 文章保存时校验 / 展示分类名，以及分类编辑回显。
-- 不过滤 status：已禁用的分类仍需要能读出名称来展示历史文章。
SELECT id, content_type, name, slug, description, status, sort_order,
       created_by, updated_by, created_at, updated_at
FROM content_categories
WHERE id = ?;

-- ─────────────────────────────────────────────────────────────
-- 媒体库
-- ─────────────────────────────────────────────────────────────

-- name: ListMediaFiles :many
-- 媒体库选择器（文章封面、编辑器插图）。
-- 按 group_name 分组取，主键倒序（最新上传在前）；分页 LIMIT/OFFSET。
-- 注意：group_name 必填，不接受空串表示「全部分组」——
-- 无过滤的全表扫描会随素材增长变慢，需要「全部」的场景请由上层按分组分别取。
SELECT id, filename, path, url, mime_type, size_bytes, width, height,
       group_name, disk, object_key, uploaded_by, created_at, updated_at
FROM content_media_files
WHERE group_name = ?
ORDER BY id DESC
LIMIT ? OFFSET ?;

-- name: GetMediaFileByID :one
-- 引用校验 / 删除前确认 / 详情弹窗。
-- 本表无软删列，取不到就是真的不存在。
SELECT id, filename, path, url, mime_type, size_bytes, width, height,
       group_name, disk, object_key, uploaded_by, created_at, updated_at
FROM content_media_files
WHERE id = ?;

-- name: InsertMediaFile :execresult
-- 上传落库。**先写文件存储、再插本表**：插入失败要回滚已落盘文件，
-- 否则会出现「有对象没登记」的孤儿文件（清理任务只能靠对象存储侧扫描发现）。
-- 用 :execresult 取 LastInsertId；created_at / updated_at 走列默认值，不在此赋值。
-- width / height 传 NULL 表示未知（非图片或未探测）；object_key 传 NULL 表示本地磁盘。
INSERT INTO content_media_files (
  filename, path, url, mime_type, size_bytes, width, height,
  group_name, disk, object_key, uploaded_by
) VALUES (
  ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?
);

-- ─────────────────────────────────────────────────────────────
-- 公开端按 slug 读取 + 管理端列表 / 修改
-- ─────────────────────────────────────────────────────────────

-- name: GetArticleBySlugPublic :one
-- 公开端「按 slug 读文章」：**同时**过滤软删、published 与定时发布时间。
--
-- 与上面的 GetArticleBySlug 刻意分开：后者不过滤任何可见性条件（管理员要能
-- 查看草稿与已删文章），把它直接用在 `/site/*` 上就是一次内容泄漏。三条不可见
-- 原因在适配器里统一翻译成同一个「不存在」，否则状态码差异本身就是存在性探测器
-- （见 internal/content/article.go 文件头）。
--
-- `published_at <= ?` 的时间点由服务层传入而不是在 SQL 里取 NOW()：计数与取页
-- 必须用同一个时刻，否则边界附近的定时文章会让「列表里没有、详情却能打开」。
SELECT id, content_type, category_id, title, slug, summary, excerpt, content,
       category_name, keywords, cover_image, status, is_pinned, is_recommended,
       sort_order, view_count, require_reread_at, publish_at, last_published_at,
       created_by, updated_by, operator, remark, trace_id,
       created_at, updated_at, deleted_at
FROM content_articles
WHERE slug = ?
  AND status = 1
  AND deleted_at IS NULL
  AND (publish_at IS NULL OR publish_at <= ?);

-- name: ListArticlesForAdmin :many
-- 管理端文章列表：默认含草稿与已下线；include_deleted = 1 时连已软删行也返回
-- （公告删除后 notification 的已读记录仍指向它，客诉排查需要看到）。
--
-- 过滤条件全部可空（NULL = 不过滤）：
--   content_type  —— notice / help（管理端没有「两套导航」的约束，可跨类型浏览）
--   status        —— 0 草稿 / 1 已发布 / 2 已下线
--   category_id   —— 分类过滤
--   keyword       —— 标题 / slug 模糊搜索（**转义后的 LIKE 模式**由调用方传入，
--                    把用户输入直接拼进 LIKE 是注入面）
--
-- include_deleted 用 sqlc.arg（必传 0/1）而不是 narg：可见性开关是布尔语义，
-- 允许「不传」会让调用方误以为默认包含已删行。
--
-- 排序 `is_pinned DESC, sort_order ASC, publish_at DESC, id DESC`：与公开列表同一
-- 口径，管理端看到的相对顺序与站点一致；publish_at 可重复，id 兜底保证分页稳定。
-- 分页 LIMIT/OFFSET；总数由 CountArticlesForAdmin 单独查，WHERE 必须逐字一致。
SELECT id, content_type, category_id, title, slug, summary, excerpt,
       category_name, keywords, cover_image, status, is_pinned, is_recommended,
       sort_order, view_count, require_reread_at, publish_at, last_published_at,
       created_by, updated_by, operator, remark, trace_id,
       created_at, updated_at, deleted_at
FROM content_articles
WHERE (CAST(sqlc.arg('include_deleted') AS SIGNED) = 1 OR deleted_at IS NULL)
  AND (sqlc.narg('content_type') IS NULL OR content_type = sqlc.narg('content_type'))
  AND (sqlc.narg('status') IS NULL OR status = sqlc.narg('status'))
  AND (sqlc.narg('category_id') IS NULL OR category_id = sqlc.narg('category_id'))
  AND (sqlc.narg('keyword') IS NULL
       OR title LIKE sqlc.narg('keyword') ESCAPE '!'
       OR slug  LIKE sqlc.narg('keyword') ESCAPE '!')
ORDER BY is_pinned DESC, sort_order ASC, publish_at DESC, id DESC
LIMIT ? OFFSET ?;

-- name: CountArticlesForAdmin :one
-- ListArticlesForAdmin 的配对数。WHERE 必须与列表**逐字一致**。
SELECT COUNT(*)
FROM content_articles
WHERE (CAST(sqlc.arg('include_deleted') AS SIGNED) = 1 OR deleted_at IS NULL)
  AND (sqlc.narg('content_type') IS NULL OR content_type = sqlc.narg('content_type'))
  AND (sqlc.narg('status') IS NULL OR status = sqlc.narg('status'))
  AND (sqlc.narg('category_id') IS NULL OR category_id = sqlc.narg('category_id'))
  AND (sqlc.narg('keyword') IS NULL
       OR title LIKE sqlc.narg('keyword') ESCAPE '!'
       OR slug  LIKE sqlc.narg('keyword') ESCAPE '!');

-- name: UpdateArticle :execresult
-- 管理端修改文章：**全量替换**可编辑字段，并以当前状态为 CAS 前置条件。
--
-- 为什么带 status 前置：管理端「改内容」与「发布/下线」是两条并发路径。
-- 若编辑者在读到 published 之后、写回之前被另一位管理员下线，无条件 UPDATE 会把
-- 下线后的文章按草稿内容覆盖写回（或反之），两条操作互相抹掉。CAS 失败时
-- 返回受影响行数 0，调用方必须重读后再决定是否重试，不得静默当成功。
--
-- 带 deleted_at IS NULL：已软删文章不允许编辑（恢复走单独流程）。
--
-- **publish_at 参与全量替换**（与 ArticleInput 的契约一致：可选标量没有「未提供」
-- 语义，nil 即 NULL）。不能在这里省略它：请求体里明确带了的定时发布时间若被
-- 静默丢弃，管理员会看到「保存成功但发布时间没变」——这是最难自证的一类缺陷。
-- **last_published_at 不写**：那是发布审计时刻，只由状态机（UpdateArticleStatus）
-- 在真正发布时刷新；编辑内容不应改写「上次发布时间」。
--
-- updated_at 由 DB 时钟（CURRENT_TIMESTAMP(3)）生成，而不是由 Go 侧传入：
-- 编辑时间属于「写入事实」，用应用时钟会让多实例间的时钟漂移写进审计列。
-- category_name 由调用方传入当前分类名快照（分类被删除后历史文章仍能展示归属）；
-- category_id 为 NULL 时调用方应同时传 NULL。
UPDATE content_articles
SET content_type    = sqlc.arg('content_type'),
    category_id     = sqlc.arg('category_id'),
    category_name   = sqlc.arg('category_name'),
    title           = sqlc.arg('title'),
    slug            = sqlc.arg('slug'),
    summary         = sqlc.arg('summary'),
    content         = sqlc.arg('content'),
    keywords        = sqlc.arg('keywords'),
    cover_image     = sqlc.arg('cover_image'),
    is_pinned       = sqlc.arg('is_pinned'),
    is_recommended  = sqlc.arg('is_recommended'),
    sort_order      = sqlc.arg('sort_order'),
    require_reread_at = sqlc.arg('require_reread_at'),
    publish_at      = sqlc.arg('publish_at'),
    operator        = sqlc.arg('operator'),
    remark          = sqlc.arg('remark'),
    updated_by      = sqlc.arg('updated_by'),
    updated_at      = CURRENT_TIMESTAMP(3)
WHERE id = sqlc.arg('id')
  AND status = sqlc.arg('expected_status')
  AND deleted_at IS NULL;
