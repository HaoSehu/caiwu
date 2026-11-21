-- notification 域：客户端「消息中心」（公告 / 站内信 / 帮助文章）
--
-- 对应端点（api/openapi.yaml）：
--   GET  /api/v1/client/notices                     clientListNotices
--   GET  /api/v1/client/notices/{id}                clientGetNotice
--   PUT  /api/v1/client/notices/{id}/read_state     clientUpdateNoticeReadState
--   POST /api/v1/client/notices/read_all            clientMarkAllNoticesRead
--   GET  /api/v1/client/notifications               clientListNotifications
--   GET  /api/v1/client/notifications/unread_count  clientGetNotificationsUnreadCount
--   GET  /api/v1/client/help_articles               clientListHelpArticles
--
-- 数据来源（**跨域只读投影**，由 cmd/adapter 装配层承担，internal/** 不跨域）：
--   · 公告 / 帮助 → content.content_articles（content_type = notice / help）
--   · 公告已读   → notification.notification_notice_reads（本域表）
--   · 站内信     → identity.identity_user_notifications（旧 user_notifications）
--
-- 为什么站内信读 identity_user_notifications 而不是 notification_message_recipients：
--   旧系统里两条链路是分开的——
--     · MessageDispatcher（messages / message_recipients / message_deliveries）负责
--       email / sms 的投递 Outbox，且**显式跳过 channel = 'message'**
--       （MessageDispatcher.php:192：站内消息统一由 UserNotificationService 写入）；
--     · 客户端收件箱（InboxService / NotificationController）读的是 user_notifications。
--   因此客户端的「站内信」在 Go 侧对应 identity_user_notifications；
--   notification_message_recipients 是投递链路的收件人维度，不进客户端收件箱。
--
-- 与旧实现的差异（有意为之，均在 client_notice.go 文件头登记）：
--   1. 旧 `GET /v2/client/notifications` 在「非 unread_only」时只返回
--      「未读 + 最近 7 天已读」（InboxService::list），本实现返回全部。
--      7 天窗口是旧实现的隐藏规则，spec 未声明；按 spec 简化为「过滤条件只有 unread_only」。
--   2. 旧 `GET /notices/{id}` 会在读取时自动标记已读并自增 view_count。
--      本实现**保留「读取即已读」**（现有公告详情页不会自己调 read_state，
--      去掉会让角标不清除），但**不自增 view_count**（content 域计数器，
--      Notice schema 也不暴露它）。GetClientNotice 是读侧，已读写入由
--      适配器在同一请求内幂等完成（保留首次阅读时间）。
--
-- 公共谓词在适配器里以常量拼接（`cmd/adapter/notification_notice.go`），
-- 列表与配对数**必须共用同一份 WHERE**，否则分页会出现「最后一页之后还有数据」。
--
-- 说明：本文件登记查询供 sqlc 生成；适配器当前使用等价的手写参数化 SQL
-- （先例：db/queries/billing/admin_extra.sql）。协调者统一 `sqlc generate` 后
-- 可迁移到生成函数。`db/gen/querier.go` 与 `db/gen/models.go` 是全局聚合文件，
-- 只能串行重生成，见 BATCH-PLAN.md「并行硬约束」。

-- ─────────────────────────────────────────────────────────────
-- 公告
-- ─────────────────────────────────────────────────────────────

-- name: ListClientNotices :many
-- 客户端公告列表。
--
-- 可见性：content_type = 'notice' 且已发布（status = 1）、未软删、
-- 定时发布已到点（publish_at 为 NULL 视为已可见）。
-- 已读状态：LEFT JOIN notification_notice_reads，**user_id 由鉴权 claims 传入**，
-- 绝不接受请求参数（否则任何登录用户都能枚举他人的阅读状态）。
--
-- 「未读」= 没有已读行，或该行早于 require_reread_at（强制复读）。
-- unread_only = 1 时只返回未读；= 0 时全部返回。
--
-- 排序 `is_pinned DESC, sort_order ASC, COALESCE(publish_at, created_at) DESC, id DESC`
-- 与 content 域公开列表同口径：置顶优先、人工排序次之、新发布在前；
-- publish_at 可重复，id 兜底保证分页稳定。
-- **不返回 content 正文**（LONGTEXT）：列表只给摘要，正文走 GetClientNotice。
SELECT a.id, a.title, a.summary, a.excerpt, a.is_pinned,
       a.require_reread_at, a.publish_at, a.created_at, r.read_at
FROM content_articles a
LEFT JOIN notification_notice_reads r
  ON r.article_id = a.id AND r.user_id = sqlc.arg('user_id')
WHERE a.content_type = 'notice'
  AND a.status = 1
  AND a.deleted_at IS NULL
  AND (a.publish_at IS NULL OR a.publish_at <= CURRENT_TIMESTAMP(3))
  AND (CAST(sqlc.arg('unread_only') AS SIGNED) = 0
       OR r.id IS NULL
       OR (a.require_reread_at IS NOT NULL AND r.read_at < a.require_reread_at))
ORDER BY a.is_pinned DESC, a.sort_order ASC, COALESCE(a.publish_at, a.created_at) DESC, a.id DESC
LIMIT ? OFFSET ?;

-- name: CountClientNotices :one
-- ListClientNotices 的配对数。WHERE（含 unread_only 分支）必须与列表**逐字一致**。
SELECT COUNT(*)
FROM content_articles a
LEFT JOIN notification_notice_reads r
  ON r.article_id = a.id AND r.user_id = sqlc.arg('user_id')
WHERE a.content_type = 'notice'
  AND a.status = 1
  AND a.deleted_at IS NULL
  AND (a.publish_at IS NULL OR a.publish_at <= CURRENT_TIMESTAMP(3))
  AND (CAST(sqlc.arg('unread_only') AS SIGNED) = 0
       OR r.id IS NULL
       OR (a.require_reread_at IS NOT NULL AND r.read_at < a.require_reread_at));

-- name: GetClientNotice :one
-- 客户端公告详情：在列表列集之上追加正文。
-- 可见性判据与列表一致；不存在 / 未发布 / 已软删 / 未到发布时间一律查无此行，
-- 由适配器统一映射为 ErrNoticeNotFound（对外 404，不区分具体原因，反枚举）。
SELECT a.id, a.title, a.summary, a.excerpt, a.content, a.is_pinned,
       a.require_reread_at, a.publish_at, a.created_at, r.read_at
FROM content_articles a
LEFT JOIN notification_notice_reads r
  ON r.article_id = a.id AND r.user_id = sqlc.arg('user_id')
WHERE a.id = sqlc.arg('id')
  AND a.content_type = 'notice'
  AND a.status = 1
  AND a.deleted_at IS NULL
  AND (a.publish_at IS NULL OR a.publish_at <= CURRENT_TIMESTAMP(3));

-- name: ClientNoticeExists :one
-- 标记已读前的存在性判定（只回主键，不取 LONGTEXT 正文）。
-- 用途：MarkNoticeRead 命中 0 行时区分「公告不存在」与「此前已读」——
-- 前者 404，后者是幂等命中。
SELECT a.id
FROM content_articles a
WHERE a.id = sqlc.arg('id')
  AND a.content_type = 'notice'
  AND a.status = 1
  AND a.deleted_at IS NULL
  AND (a.publish_at IS NULL OR a.publish_at <= CURRENT_TIMESTAMP(3));

-- name: CountClientUnreadNotices :one
-- 公告未读数（/client/notifications/unread_count 的 notices 字段）。
-- 与列表的 unread_only = 1 分支同一谓词；只算可见公告。
SELECT COUNT(*)
FROM content_articles a
LEFT JOIN notification_notice_reads r
  ON r.article_id = a.id AND r.user_id = sqlc.arg('user_id')
WHERE a.content_type = 'notice'
  AND a.status = 1
  AND a.deleted_at IS NULL
  AND (a.publish_at IS NULL OR a.publish_at <= CURRENT_TIMESTAMP(3))
  AND (r.id IS NULL
       OR (a.require_reread_at IS NOT NULL AND r.read_at < a.require_reread_at));

-- name: MarkAllClientNoticesRead :execresult
-- 全部公告已读（POST /client/notices/read_all），两步：
--   1. 本语句为「尚无已读行」的可见公告补行；
--   2. TouchRereadNotices 刷新「已读行早于 require_reread_at」的强制复读公告。
--
-- 两步而不是一条 upsert：旧实现用 upsert(read_at) 会把所有已读行的时间覆盖成 now，
-- 等于抹掉「首次阅读时间」这一审计事实（单条标记路径已明确保持首次时间）。
-- 本语句只插入缺失行；并发下已有人插入时走 ON DUPLICATE 的 no-op 分支。
INSERT INTO notification_notice_reads (user_id, article_id, read_at)
SELECT sqlc.arg('user_id'), a.id, CURRENT_TIMESTAMP(3)
FROM content_articles a
LEFT JOIN notification_notice_reads r
  ON r.article_id = a.id AND r.user_id = sqlc.arg('user_id')
WHERE a.content_type = 'notice'
  AND a.status = 1
  AND a.deleted_at IS NULL
  AND (a.publish_at IS NULL OR a.publish_at <= CURRENT_TIMESTAMP(3))
  AND r.id IS NULL
ON DUPLICATE KEY UPDATE read_at = notification_notice_reads.read_at;

-- name: TouchRereadNotices :execresult
-- 强制复读：公告设置了 require_reread_at 且用户的已读时间早于它时，
-- 刷新为当前时间。MarkAllClientNoticesRead 的第二步（见上）。
UPDATE notification_notice_reads r
JOIN content_articles a ON a.id = r.article_id
SET r.read_at = CURRENT_TIMESTAMP(3)
WHERE r.user_id = sqlc.arg('user_id')
  AND a.content_type = 'notice'
  AND a.status = 1
  AND a.deleted_at IS NULL
  AND a.require_reread_at IS NOT NULL
  AND r.read_at < a.require_reread_at;

-- ─────────────────────────────────────────────────────────────
-- 站内信
-- ─────────────────────────────────────────────────────────────

-- name: ListClientNotifications :many
-- 客户端站内信列表。
-- `type` 是旧系统的消息场景 key（order_paid / service_renew_reminder …），
-- 对外映射为 Notification.scene；channel 恒为 inapp（本表只有站内信）。
-- 未读 = read_at IS NULL。unread_only = 1 时只返回未读。
-- 排序 `created_at DESC, id DESC`：最新在前；同毫秒用 id 兜底保证分页稳定。
-- 走 idx_user_read / idx_user_created（migration 000014）。
SELECT id, type, title, content, link, read_at, created_at
FROM identity_user_notifications
WHERE user_id = sqlc.arg('user_id')
  AND (CAST(sqlc.arg('unread_only') AS SIGNED) = 0 OR read_at IS NULL)
ORDER BY created_at DESC, id DESC
LIMIT ? OFFSET ?;

-- name: CountClientNotifications :one
-- ListClientNotifications 的配对数。WHERE 必须与列表逐字一致。
SELECT COUNT(*)
FROM identity_user_notifications
WHERE user_id = sqlc.arg('user_id')
  AND (CAST(sqlc.arg('unread_only') AS SIGNED) = 0 OR read_at IS NULL);

-- name: CountClientUnreadNotifications :one
-- 站内信未读数（/client/notifications/unread_count 的 notifications 字段）。
SELECT COUNT(*)
FROM identity_user_notifications
WHERE user_id = sqlc.arg('user_id')
  AND read_at IS NULL;

-- ─────────────────────────────────────────────────────────────
-- 帮助文章
-- ─────────────────────────────────────────────────────────────

-- name: ListClientHelpArticles :many
-- 客户端帮助文章列表。
-- 过滤：可选分类、可选关键字（标题 / 摘要 / 关键字 / 分类名 / 正文模糊匹配）。
-- keyword 为**转义后的 LIKE 模式**（`%kw%`，`!` 作 ESCAPE 符），由调用方构造——
-- 把用户输入直接拼进 LIKE 是注入面（与 content / identity 查询同口径）。
-- **不返回 content 正文**（LONGTEXT）：列表只给摘要，正文由详情端点提供
-- （clientGetHelpArticle 尚未实现，不在本批范围）。
SELECT a.id, a.title, a.slug, a.category_id, a.category_name,
       a.summary, a.excerpt, a.view_count, a.updated_at
FROM content_articles a
WHERE a.content_type = 'help'
  AND a.status = 1
  AND a.deleted_at IS NULL
  AND (a.publish_at IS NULL OR a.publish_at <= CURRENT_TIMESTAMP(3))
  AND (sqlc.narg('category_id') IS NULL OR a.category_id = sqlc.narg('category_id'))
  AND (sqlc.narg('keyword') IS NULL
       OR a.title LIKE sqlc.narg('keyword') ESCAPE '!'
       OR a.summary LIKE sqlc.narg('keyword') ESCAPE '!'
       OR a.keywords LIKE sqlc.narg('keyword') ESCAPE '!'
       OR a.category_name LIKE sqlc.narg('keyword') ESCAPE '!'
       OR a.content LIKE sqlc.narg('keyword') ESCAPE '!')
ORDER BY a.is_pinned DESC, a.sort_order ASC, COALESCE(a.publish_at, a.created_at) DESC, a.id DESC
LIMIT ? OFFSET ?;

-- name: CountClientHelpArticles :one
-- ListClientHelpArticles 的配对数。五个 LIKE 条件必须与列表逐字一致。
SELECT COUNT(*)
FROM content_articles a
WHERE a.content_type = 'help'
  AND a.status = 1
  AND a.deleted_at IS NULL
  AND (a.publish_at IS NULL OR a.publish_at <= CURRENT_TIMESTAMP(3))
  AND (sqlc.narg('category_id') IS NULL OR a.category_id = sqlc.narg('category_id'))
  AND (sqlc.narg('keyword') IS NULL
       OR a.title LIKE sqlc.narg('keyword') ESCAPE '!'
       OR a.summary LIKE sqlc.narg('keyword') ESCAPE '!'
       OR a.keywords LIKE sqlc.narg('keyword') ESCAPE '!'
       OR a.category_name LIKE sqlc.narg('keyword') ESCAPE '!'
       OR a.content LIKE sqlc.narg('keyword') ESCAPE '!');

-- ─────────────────────────────────────────────────────────────
-- 消息流（feed）与站内信已读（第 2 批）
-- ─────────────────────────────────────────────────────────────

-- name: ListClientFeed :many
-- 客户端消息流：公告与站内信归并为一条时间线（GET /client/notifications/feed）。
--
-- 必须在 SQL 内 UNION ALL 后统一排序分页：若两类来源各取 offset+limit 再在
-- Go 里合并，深翻页会退化成 O(offset) 行扫描，且无法给出正确 total。
--
-- 列集（下标与 cmd/adapter/notification_notice.go 的 Scan 顺序一致）：
--   source / item_id / scene / title / body / link / is_read / read_at / sort_at
--
-- is_read 的公告分支含**强制复读**判定（已读行早于 require_reread_at 视为未读），
-- 与 CountClientUnreadNotices 同源；两处漂移会出现「列表说已读、角标还在加一」。
--
-- 排序 `sort_at DESC, source ASC, item_id DESC`：时间相同是常态（同事务批量写入），
-- source + item_id 作决胜键保证翻页稳定。
-- 公告分支的可见性谓词与 ListClientNotices **逐字一致**。
SELECT 'notice' AS source, a.id AS item_id, 'notice' AS scene,
       a.title AS title, COALESCE(a.summary, a.excerpt, '') AS body,
       CONCAT('/client/notices/', a.id) AS link,
       (r.id IS NOT NULL
        AND (a.require_reread_at IS NULL OR r.read_at >= a.require_reread_at)) AS is_read,
       CASE WHEN r.id IS NOT NULL
             AND (a.require_reread_at IS NULL OR r.read_at >= a.require_reread_at)
            THEN r.read_at ELSE NULL END AS read_at,
       COALESCE(a.publish_at, a.created_at) AS sort_at
FROM content_articles a
LEFT JOIN notification_notice_reads r
  ON r.article_id = a.id AND r.user_id = sqlc.arg('user_id')
WHERE a.content_type = 'notice'
  AND a.status = 1
  AND a.deleted_at IS NULL
  AND (a.publish_at IS NULL OR a.publish_at <= CURRENT_TIMESTAMP(3))
UNION ALL
SELECT 'message' AS source, n.id AS item_id, n.type AS scene,
       n.title AS title, COALESCE(n.content, '') AS body,
       n.link AS link,
       (n.read_at IS NOT NULL) AS is_read,
       n.read_at AS read_at,
       n.created_at AS sort_at
FROM identity_user_notifications n
WHERE n.user_id = sqlc.arg('user_id')
ORDER BY sort_at DESC, source ASC, item_id DESC
LIMIT ? OFFSET ?;

-- name: CountClientFeed :one
-- ListClientFeed 的配对数：两类来源各自计数后相加。
-- 两个子查询的 WHERE 必须与 ListClientFeed 的两个分支**逐字一致**。
SELECT
  (SELECT COUNT(*)
   FROM content_articles a
   WHERE a.content_type = 'notice'
     AND a.status = 1
     AND a.deleted_at IS NULL
     AND (a.publish_at IS NULL OR a.publish_at <= CURRENT_TIMESTAMP(3)))
  +
  (SELECT COUNT(*)
   FROM identity_user_notifications n
   WHERE n.user_id = sqlc.arg('user_id'));

-- name: NotificationExistsForUser :one
-- 标记已读前的归属判定（只回主键）。
-- 命中 0 行时「不存在」与「不属于该用户」不可区分——这正是反枚举想要的效果，
-- 由适配器统一映射为 ErrNoticeNotFound（对外 404）。
SELECT id
FROM identity_user_notifications
WHERE id = sqlc.arg('id')
  AND user_id = sqlc.arg('user_id');

-- name: MarkClientNotificationRead :execresult
-- 标记一条站内信已读（PUT /client/notifications/{id}/read_state）。
--
-- **幂等且保留首次阅读时间**：`COALESCE(read_at, ...)` 让重复标记成为 no-op。
-- 覆盖 read_at 会抹掉审计事实（客户端的首次阅读时间）。
-- 不新增行：消息行由投递链路写入，读侧凭空造行等于伪造数据。
UPDATE identity_user_notifications
SET read_at = COALESCE(read_at, CURRENT_TIMESTAMP(3))
WHERE id = sqlc.arg('id')
  AND user_id = sqlc.arg('user_id');
