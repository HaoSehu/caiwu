package adapter

// notification 域「客户端消息中心」的仓储适配器（并行批次，见 BATCH-PLAN.md 4-F / 4-G）。
//
// # 对应关系
//
//	NotificationNoticeRepo → notification.ClientInbox
//
// 七个方法放在同一个类型上：依赖完全相同（一个 `*sql.DB`），且
// `notification.NewNoticeHandler` 要求整体非 nil——拆开只会让装配层多几次
// nil 判断（同 NotificationAdminRepo 的理由）。
//
// # 为什么手写参数化 SQL 而不是直接用 sqlc 生成物
//
// `db/queries/notification/notice.sql` 已登记本文件使用的全部语句（供 sqlc
// 生成同名函数），但存在两个与生成物冲突的地方：
//
//  1. `MarkAllClientNoticesRead` 需要 `INSERT … SELECT … LEFT JOIN` 形态的
//     「只补缺失行」，sqlc 的 MySQL 引擎对带 JOIN 的 INSERT…SELECT 推断不稳；
//  2. 公告/帮助的可见性谓词要在列表、配对数、详情、未读数四处**逐字一致**
//     （不一致会让分页出现「最后一页之后还有数据」）。适配器用常量拼接保证
//     单源，而生成物是四条独立 SQL 文本，只能靠人工对照。
//
// 项目允许 sqlc + 手写参数化 SQL（禁止的是 ORM 与拼接用户输入；先例见
// cmd/adapter/billing_admin_extra.go 与 db/queries/billing/admin_extra.sql）。
// 本文件构造的 SQL **只拼接包内常量**，用户输入一律走 `?` 占位符。
//
// # 跨域只读
//
// 两处读别的域的表，都在装配层完成（`internal/**` 不得跨域 import）：
//
//  1. `content_articles`（公告 / 帮助）：只读投影，与 content 域公开列表同谓词；
//  2. `identity_user_notifications`（站内信）：只读投影。
//
// 两处都不做业务裁决，只做形状转换。读 `content_articles` 而不复用
// `content.PublicArticles` 的原因：那套能力按 slug 定位，且没有「带上当前用户
// 已读状态」的形态；为它加一个 userId 参数会把 notification 的已读语义
// 推进 content 域（内容域不应知道「谁读了什么」）。
//
// # 身份边界（本文件最重要的一条）
//
// 所有查询的 user_id 一律来自调用方据 claims 得出的值。`assertUserID` 在入口
// 强制非零：0 在库里是「不存在的用户」，按 0 查询会静默返回空列表，把
// 「claims 解析漏了」伪装成「该用户没有消息」——那是最难排查的一类线上故障。
//
// # 时区
//
// `CURRENT_TIMESTAMP(3)` 依赖连接级 time_zone（DSN 已固定 `+00:00`，
// 见 internal/platform/db.buildDSN），与列注释「UTC 存储」一致。
// 已读写入使用 DB 时钟而不是 Go 时钟：多实例的应用时钟漂移不应写进审计列。

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"

	"caiwu/reconstruction/internal/notification"
	"caiwu/reconstruction/internal/platform/errs"
)

// errNoticeRepoNotReady 表示适配器未初始化（绕过构造函数）。
var errNoticeRepoNotReady = errors.New(
	"adapter: notification 消息中心适配器未初始化（请用 NewNotificationNoticeRepo 构造）")

// noticeLikeEscapeChar 是 LIKE 的显式转义符。
//
// 不用反斜杠：`NO_BACKSLASH_ESCAPES` 模式下反斜杠不是转义符，`ESCAPE '\'`
// 本身会解析失败。`!` 在两种模式下都是普通字符（与 content / identity /
// upstream 的选择一致）。
const noticeLikeEscapeChar = "!"

// 公告 / 帮助的可见性谓词。
//
// 列表、配对数、详情、未读数**必须共用**这些片段：任何一处漂移都会让
// 「角标说有 3 条未读、点进去列表只有 2 条」这类故障悄悄上线。
const (
	// noticeVisibleWhere 是公告可见性（已发布 + 未软删 + 定时发布已到点）。
	noticeVisibleWhere = ` a.content_type = 'notice'
  AND a.status = 1
  AND a.deleted_at IS NULL
  AND (a.publish_at IS NULL OR a.publish_at <= CURRENT_TIMESTAMP(3))`

	// helpVisibleWhere 是帮助文章的可见性（同上，类型不同）。
	helpVisibleWhere = ` a.content_type = 'help'
  AND a.status = 1
  AND a.deleted_at IS NULL
  AND (a.publish_at IS NULL OR a.publish_at <= CURRENT_TIMESTAMP(3))`

	// noticeUnreadWhere 是「当前用户对该公告未读」的谓词。
	//
	// 未读 = 没有已读行，或已读行早于 require_reread_at（强制复读）。
	// 已读行由 `LEFT JOIN notification_notice_reads r ON r.article_id = a.id
	// AND r.user_id = ?` 提供，因此这里只判断 r 侧。
	noticeUnreadWhere = ` (r.id IS NULL
       OR (a.require_reread_at IS NOT NULL AND r.read_at < a.require_reread_at))`
)

// NotificationNoticeRepo 实现 `notification.ClientInbox`。
//
// 无内部可变状态，可并发共享；零值不可用，必须以 NewNotificationNoticeRepo 构造。
type NotificationNoticeRepo struct {
	db *sql.DB
}

// 编译期断言：适配器满足域接口。
var _ notification.ClientInbox = (*NotificationNoticeRepo)(nil)

// NewNotificationNoticeRepo 构造消息中心适配器；nil DB 直接拒绝（fail-closed）。
func NewNotificationNoticeRepo(db *sql.DB) (*NotificationNoticeRepo, error) {
	if db == nil {
		return nil, errors.New("adapter: *sql.DB 不能为 nil（NotificationNoticeRepo）")
	}
	return &NotificationNoticeRepo{db: db}, nil
}

// ── 公告 ────────────────────────────────────────────────────────────────

// ListNotices 分页列出当前用户可见的公告（可只看未读）。
func (r *NotificationNoticeRepo) ListNotices(
	ctx context.Context, q *notification.NoticeQuery,
) ([]notification.Notice, int64, error) {
	if q == nil {
		return nil, 0, errors.New("adapter: 公告列表查询条件不能为 nil")
	}
	if err := assertUserID(q.UserID, "公告列表"); err != nil {
		return nil, 0, err
	}
	limit, offset, err := pageArgs(q.Limit, q.Offset)
	if err != nil {
		return nil, 0, err
	}
	conn, err := r.conn(ctx)
	if err != nil {
		return nil, 0, err
	}

	where, args := noticeListWhere(q.UserID, q.UnreadOnly)

	var total int64
	countSQL := `SELECT COUNT(*) FROM content_articles a` +
		` LEFT JOIN notification_notice_reads r ON r.article_id = a.id AND r.user_id = ?` +
		` WHERE` + where
	if err = conn.QueryRowContext(ctx, countSQL, args...).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("adapter: 统计用户 %d 的公告失败: %w", q.UserID, err)
	}

	// 列表不取 content 正文（LONGTEXT）：列表只给摘要，正文走 GetNotice。
	listSQL := `SELECT a.id, a.title, a.summary, a.excerpt, a.is_pinned,
       a.require_reread_at, a.publish_at, a.created_at, r.read_at
FROM content_articles a
LEFT JOIN notification_notice_reads r ON r.article_id = a.id AND r.user_id = ?
WHERE` + where + `
ORDER BY a.is_pinned DESC, a.sort_order ASC,
         COALESCE(a.publish_at, a.created_at) DESC, a.id DESC
LIMIT ? OFFSET ?`
	rows, err := conn.QueryContext(ctx, listSQL, append(args, limit, offset)...)
	if err != nil {
		return nil, 0, fmt.Errorf("adapter: 列出用户 %d 的公告失败: %w", q.UserID, err)
	}
	defer func() { _ = rows.Close() }()

	out := make([]notification.Notice, 0, limit)
	for rows.Next() {
		var (
			n               notification.Notice
			summary         sql.NullString
			excerpt         sql.NullString
			isPinned        uint8
			requireRereadAt sql.NullTime
			publishAt       sql.NullTime
			readAt          sql.NullTime
		)
		if serr := rows.Scan(
			&n.ID, &n.Title, &summary, &excerpt, &isPinned,
			&requireRereadAt, &publishAt, &n.CreatedAt, &readAt,
		); serr != nil {
			return nil, 0, fmt.Errorf("adapter: 扫描公告行失败: %w", serr)
		}
		n.Summary = summary.String
		n.Excerpt = excerpt.String
		n.IsPinned = isPinned == 1
		n.RequireRereadAt = nullTimePtr(requireRereadAt)
		n.PublishAt = nullTimePtr(publishAt)
		n.ReadAt = nullTimePtr(readAt)
		out = append(out, n)
	}
	if rerr := rows.Err(); rerr != nil {
		return nil, 0, fmt.Errorf("adapter: 遍历公告结果集失败: %w", rerr)
	}
	return out, total, nil
}

// GetNotice 读取单条公告（含正文），并**幂等标记已读**。
//
// 不可见（不存在 / 未发布 / 已软删 / 未到发布时间）一律返回
// `notification.ErrNoticeNotFound`：对外同形，避免枚举草稿。
//
// # 为什么 GET 会写已读
//
// 与旧实现等价（旧 ContentController::noticeDetail 在读取后调
// NoticeReadService::markRead）：现有前端只在「铃铛下拉」里显式调
// `read_state`，公告详情页进入时**不会**自己调。若这里不标已读，
// 用户从公告列表点进正文后角标不会清除——这是一次可见的功能回归。
//
// 这不是「GET 有副作用所以不可缓存」的反例：该端点按用户鉴权、
// 结果包含 per-user 的已读状态，本就不可共享缓存；标记已读是幂等事实，
// 重复读取不改变结果（read_at 保留首次时间）。
//
// **刻意不自增 view_count**（旧实现会）：view_count 属于 content 域的计数器，
// 且 Notice schema 不暴露该字段，客户端观察不到差异；把它搬进 notification
// 的读路径会让两个域共同写同一列。
func (r *NotificationNoticeRepo) GetNotice(
	ctx context.Context, userID, noticeID uint64,
) (*notification.Notice, error) {
	if err := assertUserID(userID, "公告详情"); err != nil {
		return nil, err
	}
	if noticeID == 0 {
		return nil, errsValidation("公告 ID 必须为正整数")
	}
	conn, err := r.conn(ctx)
	if err != nil {
		return nil, err
	}

	const query = `SELECT a.id, a.title, a.summary, a.excerpt, a.content, a.is_pinned,
       a.require_reread_at, a.publish_at, a.created_at, r.read_at
FROM content_articles a
LEFT JOIN notification_notice_reads r ON r.article_id = a.id AND r.user_id = ?
WHERE a.id = ? AND` + noticeVisibleWhere

	var (
		n               notification.Notice
		summary         sql.NullString
		excerpt         sql.NullString
		content         string
		isPinned        uint8
		requireRereadAt sql.NullTime
		publishAt       sql.NullTime
		readAt          sql.NullTime
	)
	err = conn.QueryRowContext(ctx, query, userID, noticeID).Scan(
		&n.ID, &n.Title, &summary, &excerpt, &content, &isPinned,
		&requireRereadAt, &publishAt, &n.CreatedAt, &readAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, notification.ErrNoticeNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("adapter: 读取公告 %d 失败: %w", noticeID, err)
	}
	n.Summary = summary.String
	n.Excerpt = excerpt.String
	n.Content = content
	n.IsPinned = isPinned == 1
	n.RequireRereadAt = nullTimePtr(requireRereadAt)
	n.PublishAt = nullTimePtr(publishAt)
	n.ReadAt = nullTimePtr(readAt)

	// 已读行不存在时才需要写：读到的 read_at 为 NULL 说明此前未读。
	// 先判后写省掉一次无意义的 INSERT（详情页是高频路径）。
	// **写失败不阻断读取**（与注释一致）：已读标记只影响角标，写失败不应让用户
	// 看不到公告（NTF-NOTICE-GETWRITE）。记日志而非返回错误。
	if n.ReadAt == nil {
		if err := r.insertNoticeRead(ctx, conn, userID, noticeID); err != nil {
			slog.WarnContext(ctx, "公告已读标记写入失败（不阻断详情读取）",
				slog.String("notice_id", strconv.FormatUint(noticeID, 10)),
				slog.String("error", err.Error()))
		}
	}
	return &n, nil
}

// MarkNoticeRead 幂等标记公告已读。
//
// 先做存在性判定再插入：命中 0 行时「公告不可见」必须返回 404，
// 而「此前已读」是正常路径（幂等），两者不能混为一谈——
// 旧实现 updateOrCreate 不校验公告可见性，任意 id 都能写一行已读记录。
//
// 已读时间**不覆盖**：`ON DUPLICATE KEY UPDATE read_at = read_at` 保留首次
// 阅读时间（审计事实）。强制复读场景由 MarkAllNoticesRead 的第二步刷新。
func (r *NotificationNoticeRepo) MarkNoticeRead(
	ctx context.Context, userID, noticeID uint64,
) error {
	if err := assertUserID(userID, "标记公告已读"); err != nil {
		return err
	}
	if noticeID == 0 {
		return errsValidation("公告 ID 必须为正整数")
	}
	conn, err := r.conn(ctx)
	if err != nil {
		return err
	}

	const existsQuery = `SELECT a.id FROM content_articles a WHERE a.id = ? AND` + noticeVisibleWhere
	var found uint64
	err = conn.QueryRowContext(ctx, existsQuery, noticeID).Scan(&found)
	if errors.Is(err, sql.ErrNoRows) {
		return notification.ErrNoticeNotFound
	}
	if err != nil {
		return fmt.Errorf("adapter: 校验公告 %d 可见性失败: %w", noticeID, err)
	}
	return r.insertNoticeRead(ctx, conn, userID, noticeID)
}

// noticeReadInsert 是公告已读的唯一写入语句。
//
// `ON DUPLICATE KEY UPDATE read_at = read_at` 是**刻意的 no-op**：已读行
// 已存在时保持首次阅读时间，覆盖它会抹掉审计事实（客户端的「首次阅读时间」）。
// 强制复读的刷新走 MarkAllNoticesRead 的第二步（TouchRereadNotices），
// 那是唯一允许改写 read_at 的路径。
const noticeReadInsert = `INSERT INTO notification_notice_reads (user_id, article_id, read_at)
VALUES (?, ?, CURRENT_TIMESTAMP(3))
ON DUPLICATE KEY UPDATE read_at = notification_notice_reads.read_at`

// insertNoticeRead 写一行公告已读（幂等）。
//
// 调用方已完成可见性判定；本函数只负责写入与错误包装。
func (r *NotificationNoticeRepo) insertNoticeRead(
	ctx context.Context, conn sqlExecer, userID, noticeID uint64,
) error {
	if _, err := conn.ExecContext(ctx, noticeReadInsert, userID, noticeID); err != nil {
		return fmt.Errorf("adapter: 标记公告 %d 已读失败: %w", noticeID, err)
	}
	return nil
}

// MarkAllNoticesRead 把当前用户可见的公告全部标记为已读。
//
// 两步（与旧实现的关键差异）：
//
//  1. 为「尚无已读行」的可见公告补行——只插入缺失行，不覆盖既有 read_at；
//  2. 刷新「已读行早于 require_reread_at」的强制复读公告。
//
// 旧实现用 upsert(read_at) 把所有已读行的时间覆盖成 now，等于抹掉
// 「首次阅读时间」；运营统计的打开率因此失去意义。这里保持单条标记路径的
// 语义：已读时间只在「首次」或「强制复读」时写入。
func (r *NotificationNoticeRepo) MarkAllNoticesRead(ctx context.Context, userID uint64) error {
	if err := assertUserID(userID, "全部公告已读"); err != nil {
		return err
	}
	conn, err := r.conn(ctx)
	if err != nil {
		return err
	}

	const insert = `INSERT INTO notification_notice_reads (user_id, article_id, read_at)
SELECT ?, a.id, CURRENT_TIMESTAMP(3)
FROM content_articles a
LEFT JOIN notification_notice_reads r ON r.article_id = a.id AND r.user_id = ?
WHERE` + noticeVisibleWhere + `
  AND r.id IS NULL
ON DUPLICATE KEY UPDATE read_at = notification_notice_reads.read_at`
	if _, err := conn.ExecContext(ctx, insert, userID, userID); err != nil {
		return fmt.Errorf("adapter: 为用户 %d 批量补公告已读失败: %w", userID, err)
	}

	const touch = `UPDATE notification_notice_reads r
JOIN content_articles a ON a.id = r.article_id
SET r.read_at = CURRENT_TIMESTAMP(3)
WHERE r.user_id = ?
  AND a.content_type = 'notice'
  AND a.status = 1
  AND a.deleted_at IS NULL
  AND a.require_reread_at IS NOT NULL
  AND r.read_at < a.require_reread_at`
	if _, err := conn.ExecContext(ctx, touch, userID); err != nil {
		return fmt.Errorf("adapter: 为用户 %d 刷新强制复读公告失败: %w", userID, err)
	}
	return nil
}

// ── 站内信 ──────────────────────────────────────────────────────────────

// ListNotifications 分页列出当前用户的站内信（可只看未读）。
func (r *NotificationNoticeRepo) ListNotifications(
	ctx context.Context, q *notification.InboxQuery,
) ([]notification.InboxMessage, int64, error) {
	if q == nil {
		return nil, 0, errors.New("adapter: 站内信列表查询条件不能为 nil")
	}
	if err := assertUserID(q.UserID, "站内信列表"); err != nil {
		return nil, 0, err
	}
	limit, offset, err := pageArgs(q.Limit, q.Offset)
	if err != nil {
		return nil, 0, err
	}
	conn, err := r.conn(ctx)
	if err != nil {
		return nil, 0, err
	}

	where := ""
	args := []any{q.UserID}
	if q.UnreadOnly {
		where = " AND read_at IS NULL"
	}

	var total int64
	countSQL := `SELECT COUNT(*) FROM identity_user_notifications WHERE user_id = ?` + where
	if err = conn.QueryRowContext(ctx, countSQL, args...).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("adapter: 统计用户 %d 的站内信失败: %w", q.UserID, err)
	}

	listSQL := `SELECT id, type, title, content, link, read_at, created_at
FROM identity_user_notifications
WHERE user_id = ?` + where + `
ORDER BY created_at DESC, id DESC
LIMIT ? OFFSET ?`
	rows, err := conn.QueryContext(ctx, listSQL, append(args, limit, offset)...)
	if err != nil {
		return nil, 0, fmt.Errorf("adapter: 列出用户 %d 的站内信失败: %w", q.UserID, err)
	}
	defer func() { _ = rows.Close() }()

	out := make([]notification.InboxMessage, 0, limit)
	for rows.Next() {
		var (
			n       notification.InboxMessage
			content sql.NullString
			link    sql.NullString
			readAt  sql.NullTime
		)
		if serr := rows.Scan(&n.ID, &n.Scene, &n.Title, &content, &link, &readAt, &n.CreatedAt); serr != nil {
			return nil, 0, fmt.Errorf("adapter: 扫描站内信行失败: %w", serr)
		}
		n.Body = content.String
		n.Link = link.String
		n.ReadAt = nullTimePtr(readAt)
		out = append(out, n)
	}
	if rerr := rows.Err(); rerr != nil {
		return nil, 0, fmt.Errorf("adapter: 遍历站内信结果集失败: %w", rerr)
	}
	return out, total, nil
}

// CountUnread 统计站内信与公告的未读数。
//
// 两个数字来自两张表，**不做单语句 JOIN**：合并计数会让「公告未读」
// 随用户已读行数增长而多扫一遍站内信索引，且任何一个子查询出错时
// 整体都拿不到数字。分别查询后由 handler 求和，失败语义更清晰。
func (r *NotificationNoticeRepo) CountUnread(
	ctx context.Context, userID uint64,
) (notification.UnreadCounts, error) {
	var counts notification.UnreadCounts
	if err := assertUserID(userID, "未读数"); err != nil {
		return counts, err
	}
	conn, err := r.conn(ctx)
	if err != nil {
		return counts, err
	}

	const notificationSQL = `SELECT COUNT(*)
FROM identity_user_notifications
WHERE user_id = ? AND read_at IS NULL`
	if err := conn.QueryRowContext(ctx, notificationSQL, userID).Scan(&counts.Notifications); err != nil {
		return notification.UnreadCounts{}, fmt.Errorf("adapter: 统计用户 %d 的站内信未读数失败: %w", userID, err)
	}

	noticeSQL := `SELECT COUNT(*)
FROM content_articles a
LEFT JOIN notification_notice_reads r ON r.article_id = a.id AND r.user_id = ?
WHERE` + noticeVisibleWhere + `
  AND` + noticeUnreadWhere
	if err := conn.QueryRowContext(ctx, noticeSQL, userID).Scan(&counts.Notices); err != nil {
		return notification.UnreadCounts{}, fmt.Errorf("adapter: 统计用户 %d 的公告未读数失败: %w", userID, err)
	}
	return counts, nil
}

// ── 帮助文章 ────────────────────────────────────────────────────────────

// ListHelpArticles 分页列出可见的帮助文章（可选分类与关键字过滤）。
//
// 列表不取 content 正文（LONGTEXT）；摘要为空时由 handler 回落到 excerpt。
func (r *NotificationNoticeRepo) ListHelpArticles(
	ctx context.Context, q *notification.HelpArticleQuery,
) ([]notification.HelpArticle, int64, error) {
	if q == nil {
		return nil, 0, errors.New("adapter: 帮助文章查询条件不能为 nil")
	}
	limit, offset, err := pageArgs(q.Limit, q.Offset)
	if err != nil {
		return nil, 0, err
	}
	conn, err := r.conn(ctx)
	if err != nil {
		return nil, 0, err
	}

	// 过滤片段是包内常量，值全部走占位符：不存在拼接用户输入的位置。
	where := ""
	var args []any
	if q.CategoryID != nil {
		if *q.CategoryID == 0 {
			return nil, 0, errsValidation("分类 ID 必须为正整数")
		}
		where += ` AND a.category_id = ?`
		args = append(args, *q.CategoryID)
	}
	if keyword := strings.TrimSpace(q.Keyword); keyword != "" {
		pattern := "%" + noticeEscapeLike(keyword) + "%"
		where += ` AND (a.title LIKE ? ESCAPE '!'
       OR a.summary LIKE ? ESCAPE '!'
       OR a.keywords LIKE ? ESCAPE '!'
       OR a.category_name LIKE ? ESCAPE '!'
       OR a.content LIKE ? ESCAPE '!')`
		args = append(args, pattern, pattern, pattern, pattern, pattern)
	}

	var total int64
	countSQL := `SELECT COUNT(*) FROM content_articles a WHERE` + helpVisibleWhere + where
	if err = conn.QueryRowContext(ctx, countSQL, args...).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("adapter: 统计帮助文章失败: %w", err)
	}

	listSQL := `SELECT a.id, a.title, a.slug, a.category_id, a.category_name,
       a.summary, a.excerpt, a.view_count, a.updated_at
FROM content_articles a
WHERE` + helpVisibleWhere + where + `
ORDER BY a.is_pinned DESC, a.sort_order ASC,
         COALESCE(a.publish_at, a.created_at) DESC, a.id DESC
LIMIT ? OFFSET ?`
	rows, err := conn.QueryContext(ctx, listSQL, append(args, limit, offset)...)
	if err != nil {
		return nil, 0, fmt.Errorf("adapter: 列出帮助文章失败: %w", err)
	}
	defer func() { _ = rows.Close() }()

	out := make([]notification.HelpArticle, 0, limit)
	for rows.Next() {
		var (
			a            notification.HelpArticle
			categoryID   sql.NullInt64
			categoryName sql.NullString
			summary      sql.NullString
			excerpt      sql.NullString
		)
		if serr := rows.Scan(
			&a.ID, &a.Title, &a.Slug, &categoryID, &categoryName,
			&summary, &excerpt, &a.ViewCount, &a.UpdatedAt,
		); serr != nil {
			return nil, 0, fmt.Errorf("adapter: 扫描帮助文章行失败: %w", serr)
		}
		// category_id 是 BIGINT UNSIGNED NULL：负值只可能来自数据损坏，
		// 转 uint64 前必须显式拒绝（复用 content 适配器的 nullUint64，
		// 它已处理 -1 会静默变成 18446744073709551615 的坑）。
		cid, cerr := nullUint64(categoryID)
		if cerr != nil {
			return nil, 0, fmt.Errorf("adapter: 帮助文章 %d 的 category_id 非法: %w", a.ID, cerr)
		}
		a.CategoryID = cid
		a.CategoryName = categoryName.String
		a.Summary = summary.String
		a.Excerpt = excerpt.String
		out = append(out, a)
	}
	if rerr := rows.Err(); rerr != nil {
		return nil, 0, fmt.Errorf("adapter: 遍历帮助文章结果集失败: %w", rerr)
	}
	return out, total, nil
}

// ── 消息流（feed） ──────────────────────────────────────────────────────

// 消息流条目来源标记（与 feedUnionSQL 的两个分支逐字一致）。
const (
	feedSourceNotice  = "notice"
	feedSourceMessage = "message"
)

// feedUnionSQL 是消息流的**单条**归并语句（公告 + 站内信 → 统一列集）。
//
// # 为什么在 SQL 里归并而不是各查一遍再在 Go 里合并
//
// 分页要求「全局第 N 页」。若两类来源各自 `LIMIT offset+limit` 再内存合并，
// 深翻页时每条来源都要扫过 offset 行，整体成本 O(offset) 且随页数线性增长；
// 而 UNION ALL 后由数据库按统一排序键排序 + LIMIT，扫描量只与页深相关的一次排序
// 有关。更重要的是：内存合并无法给出**正确的总数**——总数必须来自两类计数之和，
// 与列表同一份谓词，否则会出现「最后一页之后还有数据」。
//
// # 列集与排序键
//
//	source       'notice' / 'message'
//	item_id      两类来源各自的主键
//	scene        公告固定 'notice'；站内信取 type 列
//	title        标题
//	body         公告取 summary（列表不带正文）；站内信取 content
//	link         公告固定前端路由；站内信取 link（可为空）
//	is_read      公告含强制复读判定；站内信 read_at IS NOT NULL
//	read_at      已读时间（未读为 NULL）
//	sort_at      统一时间键：公告 COALESCE(publish_at, created_at)，站内信 created_at
//
// 排序 `sort_at DESC, source ASC, item_id DESC`：时间相同是常态（同一事务批量写入），
// source 与 item_id 作为决胜键保证分页稳定；不加决胜键会在翻页时出现行漂移/重复。
//
// # 参数顺序（与下方 QueryContext 的实参逐项对应）
//
//  1. user_id        （公告 LEFT JOIN 的已读行）
//  2. user_id        （站内信 WHERE）
//  3. limit
//  4. offset
const feedUnionSQL = `SELECT 'notice' AS source, a.id AS item_id, 'notice' AS scene,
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
  ON r.article_id = a.id AND r.user_id = ?
WHERE` + noticeVisibleWhere + `
UNION ALL
SELECT 'message' AS source, n.id AS item_id, n.type AS scene,
       n.title AS title, COALESCE(n.content, '') AS body,
       n.link AS link,
       (n.read_at IS NOT NULL) AS is_read,
       n.read_at AS read_at,
       n.created_at AS sort_at
FROM identity_user_notifications n
WHERE n.user_id = ?
ORDER BY sort_at DESC, source ASC, item_id DESC
LIMIT ? OFFSET ?`

// feedCountSQL 是 feedUnionSQL 的配对数：两类来源各自计数后相加。
//
// 两个子查询的 WHERE 必须与上面 UNION 的两个分支**逐字一致**（同一份
// noticeVisibleWhere 常量）；任何一处漂移都会让分页的 total 与列表不符。
const feedCountSQL = `SELECT
  (SELECT COUNT(*)
   FROM content_articles a
   WHERE` + noticeVisibleWhere + `)
  +
  (SELECT COUNT(*)
   FROM identity_user_notifications n
   WHERE n.user_id = ?)`

// ListFeed 返回公告与站内信归并后的消息流（按时间倒序分页）。
//
// 归并在 SQL 内完成（见 feedUnionSQL 的理由）。公告条目的 ID 在 Go 侧编码为
// `notice-<id>`：两张表主键各自从 1 开始，裸数字必然撞号。
func (r *NotificationNoticeRepo) ListFeed(
	ctx context.Context, q *notification.FeedQuery,
) ([]notification.FeedItem, int64, error) {
	if q == nil {
		return nil, 0, errors.New("adapter: 消息流查询条件不能为 nil")
	}
	if err := assertUserID(q.UserID, "消息流"); err != nil {
		return nil, 0, err
	}
	limit, offset, err := pageArgs(q.Limit, q.Offset)
	if err != nil {
		return nil, 0, err
	}
	conn, err := r.conn(ctx)
	if err != nil {
		return nil, 0, err
	}

	// 计数：公告侧不需要 user_id（可见性谓词与用户无关），站内信侧需要。
	var total int64
	if err = conn.QueryRowContext(ctx, feedCountSQL, q.UserID).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("adapter: 统计用户 %d 的消息流失败: %w", q.UserID, err)
	}

	rows, err := conn.QueryContext(ctx, feedUnionSQL, q.UserID, q.UserID, limit, offset)
	if err != nil {
		return nil, 0, fmt.Errorf("adapter: 列出用户 %d 的消息流失败: %w", q.UserID, err)
	}
	defer func() { _ = rows.Close() }()

	out := make([]notification.FeedItem, 0, limit)
	for rows.Next() {
		var (
			it     notification.FeedItem
			source string
			itemID uint64
			body   sql.NullString
			link   sql.NullString
			readAt sql.NullTime
		)
		if serr := rows.Scan(
			&source, &itemID, &it.Scene, &it.Title, &body, &link,
			&it.IsRead, &readAt, &it.Created,
		); serr != nil {
			return nil, 0, fmt.Errorf("adapter: 扫描消息流行失败: %w", serr)
		}
		it.Source = source
		it.ID = feedItemID(source, itemID)
		it.Body = body.String
		it.Link = link.String
		it.ReadAt = nullTimePtr(readAt)
		out = append(out, it)
	}
	if rerr := rows.Err(); rerr != nil {
		return nil, 0, fmt.Errorf("adapter: 遍历消息流结果集失败: %w", rerr)
	}
	return out, total, nil
}

// feedItemID 编码消息流条目的对外 ID。
//
// 站内信：十进制字符串（可直接用于 PUT /client/notifications/{id}/read_state）；
// 公告  ：`notice-<id>`（与站内信区分，且明确「已读走公告端点」）。
//
// 未知 source 视为实现缺陷：返回带 `unknown-` 前缀的 ID 而不是空串，
// 让问题在响应里可见（空 ID 会被前端当成「没有主键」而静默丢弃该条）。
func feedItemID(source string, id uint64) string {
	switch source {
	case feedSourceNotice:
		return feedSourceNotice + "-" + strconv.FormatUint(id, 10)
	case feedSourceMessage:
		return strconv.FormatUint(id, 10)
	default:
		return "unknown-" + strconv.FormatUint(id, 10)
	}
}

// MarkNotificationRead 标记一条站内信已读（幂等，保留首次阅读时间）。
//
// # 三条口径
//
//  1. **不存在或不属于当前用户 → ErrNoticeNotFound**（对外 404）。
//     查询条件同时含 user_id 与 id，命中 0 行时二者不可区分——这正是反枚举
//     想要的效果：区分它们等于承认「这条消息存在但归别人」。
//  2. **幂等**：已读行不覆盖 read_at（`COALESCE(read_at, now)`），
//     重复标记返回 nil，handler 输出 204。
//  3. **不新增行**：站内信已读是 UPDATE 而非 upsert——消息行本身由投递链路
//     写入，读侧凭空创建消息行等于伪造数据。
func (r *NotificationNoticeRepo) MarkNotificationRead(
	ctx context.Context, userID, notificationID uint64,
) error {
	if err := assertUserID(userID, "标记站内信已读"); err != nil {
		return err
	}
	if notificationID == 0 {
		return errsValidation("站内信 ID 必须为正整数")
	}
	conn, err := r.conn(ctx)
	if err != nil {
		return err
	}

	// 先查存在性：命中 0 行 → 404（与公告已读同形）。
	const existsQuery = `SELECT id FROM identity_user_notifications WHERE id = ? AND user_id = ?`
	var found uint64
	err = conn.QueryRowContext(ctx, existsQuery, notificationID, userID).Scan(&found)
	if errors.Is(err, sql.ErrNoRows) {
		return notification.ErrNoticeNotFound
	}
	if err != nil {
		return fmt.Errorf("adapter: 校验站内信 %d 归属失败: %w", notificationID, err)
	}

	// 幂等：已有 read_at 时保持首次阅读时间（审计事实）。
	const markRead = `UPDATE identity_user_notifications
SET read_at = COALESCE(read_at, CURRENT_TIMESTAMP(3))
WHERE id = ? AND user_id = ?`
	if _, err = conn.ExecContext(ctx, markRead, notificationID, userID); err != nil {
		return fmt.Errorf("adapter: 标记站内信 %d 已读失败: %w", notificationID, err)
	}
	return nil
}

// ── 内部工具 ────────────────────────────────────────────────────────────

// conn 返回「当前应当使用的连接」：有事务作用域就用事务的连接。
func (r *NotificationNoticeRepo) conn(ctx context.Context) (sqlExecer, error) {
	if s := scopeFrom(ctx); s != nil {
		if s.tx == nil {
			return nil, errors.New("adapter: 事务作用域里的连接为 nil")
		}
		return s.tx, nil
	}
	if r == nil || r.db == nil {
		return nil, errNoticeRepoNotReady
	}
	return r.db, nil
}

// noticeListWhere 构造公告列表与配对数**共用**的 WHERE（从 `WHERE` 之后开始）。
//
// 返回值里的 user_id 占位符在前（LEFT JOIN 的 ON 条件），与调用方传入的
// args 一一对应。返回的 where 以换行 + 空格开头，拼接处保持 `WHERE` + 片段。
func noticeListWhere(userID uint64, unreadOnly bool) (where string, args []any) {
	where = noticeVisibleWhere
	args = []any{userID}
	if unreadOnly {
		where += "\n  AND" + noticeUnreadWhere
	}
	return where, args
}

// assertUserID 拒绝 user_id = 0。
//
// 0 在库里是「不存在的用户」，按 0 查询会静默返回空列表——把
// 「claims 解析漏了」伪装成「该用户没有消息」。这是本适配器最重要的一条护栏。
func assertUserID(userID uint64, label string) error {
	if userID == 0 {
		return errsValidation(label + "的 user_id 不能为 0（用户身份必须来自访问令牌）")
	}
	return nil
}

// noticeEscapeLike 转义 LIKE 通配符，使关键字按字面量匹配。
//
// 顺序要紧：先转义转义符自身，再转义 `%` 与 `_`，否则会产生二次转义。
func noticeEscapeLike(s string) string {
	return strings.NewReplacer(
		noticeLikeEscapeChar, noticeLikeEscapeChar+noticeLikeEscapeChar,
		"%", noticeLikeEscapeChar+"%",
		"_", noticeLikeEscapeChar+"_",
	).Replace(s)
}

// errsValidation 构造 422 参数校验错误（字段名由调用点补充更具体时自行 WithFields）。
func errsValidation(detail string) error {
	return errs.New(errs.CodePLTValidationFailed, detail)
}
