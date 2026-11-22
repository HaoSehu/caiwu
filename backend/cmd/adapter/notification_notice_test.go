package adapter

// 消息中心适配器（`NotificationNoticeRepo`）的 sqlmock 单测。
//
// # 断言对象
//
// 每个方法都钉死三件事：
//   - SQL 文本（必须包含可见性谓词 / 排序 / LIMIT OFFSET 等**语义承载片段**）；
//   - 参数顺序与取值（user_id 必须是第一个参数出现的位置之一，过滤值走占位符）；
//   - 扫描目标（列顺序漂移会把 title 读进 summary 而无人察觉）。
//
// 复用 sqlmock_test.go 的 `newMockDB`（fragmentMatcher：空白归一后子串匹配）
// 与 `mustMet`。
//
// # 重点覆盖的缺陷类型
//
//  1. **user_id = 0**：必须直接报错，不得发起查询（0 会静默返回空列表，
//     把「claims 解析漏了」伪装成「该用户没有消息」）。
//  2. **未读谓词的两条分支**：无已读行 / 已读早于 require_reread_at。
//     少写一条会让「强制复读」的公告从此不再计入未读。
//  3. **公告不可见 → ErrNoticeNotFound**：sql.ErrNoRows 必须翻译成域哨兵，
//     直接返回 sql.ErrNoRows 会让 handler 归一到 500。
//  4. **标记已读不覆盖首次时间**：INSERT 的 ON DUPLICATE 分支必须是 no-op。
//  5. **LIKE 转义**：`%` / `_` / `!` 必须按字面量转义，否则一次搜索变全表扫。

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"

	"caiwu/reconstruction/internal/notification"
	"caiwu/reconstruction/internal/platform/errs"
)

// newNoticeRepoMust 构造适配器；失败即终止用例。
func newNoticeRepoMust(t *testing.T, db *sql.DB) *NotificationNoticeRepo {
	t.Helper()
	repo, err := NewNotificationNoticeRepo(db)
	if err != nil {
		t.Fatalf("NewNotificationNoticeRepo: %v", err)
	}
	return repo
}

// noticeColumnNames 与各 SELECT 的列顺序一致，供 NewRows 使用。
var (
	noticeListColumns = []string{
		"id", "title", "summary", "excerpt", "is_pinned",
		"require_reread_at", "publish_at", "created_at", "read_at",
	}
	notificationColumns = []string{
		"id", "type", "title", "content", "link", "read_at", "created_at",
	}
	helpColumns = []string{
		"id", "title", "slug", "category_id", "category_name",
		"summary", "excerpt", "view_count", "updated_at",
	}
)

// ── 构造与护栏 ──────────────────────────────────────────────────────────

// TestNewNotificationNoticeRepoRejectsNilDB 验证 fail-closed。
func TestNewNotificationNoticeRepoRejectsNilDB(t *testing.T) {
	if _, err := NewNotificationNoticeRepo(nil); err == nil {
		t.Fatal("nil DB 应被拒绝")
	}
}

// TestNoticeRepoRejectsZeroUserID 验证所有方法在 user_id = 0 时直接报错。
//
// **不得发起任何查询**：0 在库里是「不存在的用户」，按 0 查询返回空列表，
// 会把鉴权故障伪装成「没有数据」。这里不给 mock 设期望——一旦有查询发出，
// sqlmock 会以「unexpected call」失败。
func TestNoticeRepoRejectsZeroUserID(t *testing.T) {
	db, _ := newMockDB(t)
	repo := newNoticeRepoMust(t, db)
	ctx := context.Background()

	calls := []struct {
		name string
		call func() error
	}{
		{"ListNotices", func() error {
			_, _, err := repo.ListNotices(ctx, &notification.NoticeQuery{UserID: 0, Limit: 10})
			return err
		}},
		{"GetNotice", func() error { _, err := repo.GetNotice(ctx, 0, 12); return err }},
		{"MarkNoticeRead", func() error { return repo.MarkNoticeRead(ctx, 0, 12) }},
		{"MarkAllNoticesRead", func() error { return repo.MarkAllNoticesRead(ctx, 0) }},
		{"ListNotifications", func() error {
			_, _, err := repo.ListNotifications(ctx, &notification.InboxQuery{UserID: 0, Limit: 10})
			return err
		}},
		{"CountUnread", func() error { _, err := repo.CountUnread(ctx, 0); return err }},
	}
	for _, c := range calls {
		t.Run(c.name, func(t *testing.T) {
			err := c.call()
			if err == nil {
				t.Fatal("user_id = 0 必须报错")
			}
			if e := errs.As(err); e == nil || e.Code != errs.CodePLTValidationFailed {
				t.Fatalf("应为 422 业务错误，实际 %v", err)
			}
		})
	}
}

// TestNoticeRepoRejectsNilQuery 验证 nil 查询条件不会 panic。
func TestNoticeRepoRejectsNilQuery(t *testing.T) {
	db, _ := newMockDB(t)
	repo := newNoticeRepoMust(t, db)
	ctx := context.Background()

	if _, _, err := repo.ListNotices(ctx, nil); err == nil {
		t.Error("nil NoticeQuery 应报错")
	}
	if _, _, err := repo.ListNotifications(ctx, nil); err == nil {
		t.Error("nil InboxQuery 应报错")
	}
	if _, _, err := repo.ListHelpArticles(ctx, nil); err == nil {
		t.Error("nil HelpArticleQuery 应报错")
	}
}

// TestNoticeRepoRejectsBadPathIDs 验证非法 ID 在任何查询前被拒。
func TestNoticeRepoRejectsBadPathIDs(t *testing.T) {
	db, _ := newMockDB(t)
	repo := newNoticeRepoMust(t, db)
	ctx := context.Background()

	if _, err := repo.GetNotice(ctx, 42, 0); err == nil {
		t.Error("公告 ID = 0 应报错")
	}
	if err := repo.MarkNoticeRead(ctx, 42, 0); err == nil {
		t.Error("标记已读的公告 ID = 0 应报错")
	}
	zero := uint64(0)
	if _, _, err := repo.ListHelpArticles(ctx, &notification.HelpArticleQuery{CategoryID: &zero, Limit: 10}); err == nil {
		t.Error("分类 ID = 0 应报错")
	}
}

// TestNoticeRepoRejectsBadPagination 验证分页越界在 SQL 前被拒。
func TestNoticeRepoRejectsBadPagination(t *testing.T) {
	db, _ := newMockDB(t)
	repo := newNoticeRepoMust(t, db)
	ctx := context.Background()

	if _, _, err := repo.ListNotices(ctx, &notification.NoticeQuery{UserID: 42, Limit: 0}); err == nil {
		t.Error("limit = 0 应报错")
	}
	if _, _, err := repo.ListNotifications(ctx, &notification.InboxQuery{UserID: 42, Offset: -1}); err == nil {
		t.Error("负 offset 应报错")
	}
	if _, _, err := repo.ListHelpArticles(ctx, &notification.HelpArticleQuery{Limit: 10, Offset: -5}); err == nil {
		t.Error("负 offset 应报错")
	}
}

// TestNotificationNoticeRepoNotReady 验证零值适配器不 panic 且返回明确错误。
func TestNotificationNoticeRepoNotReady(t *testing.T) {
	var repo NotificationNoticeRepo
	_, _, err := repo.ListNotices(context.Background(), &notification.NoticeQuery{UserID: 42, Limit: 10})
	if !errors.Is(err, errNoticeRepoNotReady) {
		t.Fatalf("应为 errNoticeRepoNotReady，实际 %v", err)
	}
}

// ── 公告列表 ────────────────────────────────────────────────────────────

// TestSQLListNotices 钉死公告列表的配对数 + 列表语句、参数顺序与扫描映射。
func TestSQLListNotices(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newNoticeRepoMust(t, db)

	mock.ExpectQuery(`SELECT COUNT(*) FROM content_articles a LEFT JOIN notification_notice_reads r`).
		WithArgs(uint64(42)).
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(int64(2)))

	mock.ExpectQuery(`SELECT a.id, a.title, a.summary, a.excerpt, a.is_pinned`).
		WithArgs(uint64(42), int32(10), int32(0)).
		WillReturnRows(sqlmock.NewRows(noticeListColumns).
			AddRow(uint64(11), "维护通知", "今晚维护", nil, uint8(1),
				nil, testTime, testTime.Add(-24*time.Hour), nil).
			AddRow(uint64(12), "新功能", nil, "预渲染摘要", uint8(0),
				nil, nil, testTime, testTime))

	items, total, err := repo.ListNotices(context.Background(), &notification.NoticeQuery{
		UserID: 42, Limit: 10,
	})
	if err != nil {
		t.Fatalf("ListNotices: %v", err)
	}
	if total != 2 || len(items) != 2 {
		t.Fatalf("total=%d len=%d, want 2/2", total, len(items))
	}
	// 扫描顺序漂移会在这里立刻变红（summary/excerpt/is_pinned 三者互换）。
	first := items[0]
	if first.ID != 11 || first.Title != "维护通知" || first.Summary != "今晚维护" {
		t.Errorf("首行映射错误（扫描顺序漂移？）: %+v", first)
	}
	if !first.IsPinned {
		t.Error("is_pinned=1 必须映射为 true")
	}
	if first.ReadAt != nil {
		t.Errorf("read_at 为 NULL 时必须是 nil，实际 %v", *first.ReadAt)
	}
	second := items[1]
	if second.Summary != "" || second.Excerpt != "预渲染摘要" {
		t.Errorf("summary/excerpt 映射错误: %+v", second)
	}
	if second.PublishAt != nil {
		t.Errorf("publish_at 为 NULL 时必须是 nil，实际 %v", *second.PublishAt)
	}
	if second.ReadAt == nil || !second.ReadAt.Equal(testTime) {
		t.Errorf("已读行存在时 ReadAt 必须为该时间，实际 %v", second.ReadAt)
	}
	mustMet(t, mock)
}

// TestSQLListNoticesUnreadOnly 验证 unread_only=true 时 WHERE 带上未读谓词。
//
// 未读谓词的**两条分支缺一不可**：无已读行（r.id IS NULL）与
// 已读早于强制复读时间点。少写后者会让「要求复读」的公告永远不算未读。
func TestSQLListNoticesUnreadOnly(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newNoticeRepoMust(t, db)

	mock.ExpectQuery(`SELECT COUNT(*) FROM content_articles a`).
		WithArgs(uint64(42)).
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(int64(1)))

	// 断言里同时包含两条未读分支：任何一条被删掉都会让匹配失败。
	mock.ExpectQuery(`r.id IS NULL OR (a.require_reread_at IS NOT NULL AND r.read_at < a.require_reread_at)`).
		WithArgs(uint64(42), int32(10), int32(0)).
		WillReturnRows(sqlmock.NewRows(noticeListColumns))

	if _, _, err := repo.ListNotices(context.Background(), &notification.NoticeQuery{
		UserID: 42, UnreadOnly: true, Limit: 10,
	}); err != nil {
		t.Fatalf("ListNotices: %v", err)
	}
	mustMet(t, mock)
}

// TestSQLListNoticesVisibilityPredicate 验证可见性谓词完整。
//
// 少任意一条都会让草稿 / 已下线 / 已软删 / 未到发布时间的公告泄露给客户端。
func TestSQLListNoticesVisibilityPredicate(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newNoticeRepoMust(t, db)

	mock.ExpectQuery(`a.content_type = 'notice' AND a.status = 1 AND a.deleted_at IS NULL AND (a.publish_at IS NULL OR a.publish_at <= CURRENT_TIMESTAMP(3))`).
		WithArgs(uint64(42)).
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(int64(0)))
	mock.ExpectQuery(`ORDER BY a.is_pinned DESC, a.sort_order ASC, COALESCE(a.publish_at, a.created_at) DESC, a.id DESC LIMIT ? OFFSET ?`).
		WithArgs(uint64(42), int32(10), int32(20)).
		WillReturnRows(sqlmock.NewRows(noticeListColumns))

	if _, _, err := repo.ListNotices(context.Background(), &notification.NoticeQuery{
		UserID: 42, Limit: 10, Offset: 20,
	}); err != nil {
		t.Fatalf("ListNotices: %v", err)
	}
	mustMet(t, mock)
}

// TestSQLListNoticesDBError 验证 DB 故障不得返回零值+nil。
func TestSQLListNoticesDBError(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newNoticeRepoMust(t, db)

	mock.ExpectQuery(`SELECT COUNT(*) FROM content_articles a`).
		WithArgs(uint64(42)).
		WillReturnError(errors.New("connection refused"))

	items, total, err := repo.ListNotices(context.Background(), &notification.NoticeQuery{UserID: 42, Limit: 10})
	if err == nil {
		t.Fatal("DB 故障必须返回错误")
	}
	if items != nil || total != 0 {
		t.Errorf("故障时不得返回部分数据: items=%v total=%d", items, total)
	}
	mustMet(t, mock)
}

// ── 公告详情 ────────────────────────────────────────────────────────────

// TestSQLGetNotice 钉死详情语句、参数顺序与正文扫描。
func TestSQLGetNotice(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newNoticeRepoMust(t, db)

	mock.ExpectQuery(`SELECT a.id, a.title, a.summary, a.excerpt, a.content, a.is_pinned`).
		WithArgs(uint64(42), uint64(12)).
		WillReturnRows(sqlmock.NewRows([]string{
			"id", "title", "summary", "excerpt", "content", "is_pinned",
			"require_reread_at", "publish_at", "created_at", "read_at",
		}).AddRow(uint64(12), "新功能", "摘要", nil, "<p>正文</p>", uint8(0),
			nil, testTime, testTime, testTime))

	n, err := repo.GetNotice(context.Background(), 42, 12)
	if err != nil {
		t.Fatalf("GetNotice: %v", err)
	}
	if n.ID != 12 || n.Title != "新功能" || n.Content != "<p>正文</p>" {
		t.Errorf("详情映射错误: %+v", n)
	}
	if n.ReadAt == nil {
		t.Error("已读行存在时 ReadAt 必须非 nil")
	}
	// 已读行已存在（read_at 非 NULL）时**不得**再写：详情页是高频路径，
	// 每次打开都执行一次无意义的 INSERT 会放大写压力。
	// 不给 ExpectExec → 一旦写库，sqlmock 以 unexpected call 失败。
	mustMet(t, mock)
}

// TestSQLGetNoticeMarksReadWhenUnread 验证未读公告在读取时被幂等标记已读。
//
// 旧实现（ContentController::noticeDetail）读取公告后即写 notice_reads；
// 现有前端公告详情页不会自己调 read_state，去掉这一步会让角标不清除。
// 写入必须走**保留首次时间**的 ON DUPLICATE 分支（不覆盖 read_at）。
func TestSQLGetNoticeMarksReadWhenUnread(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newNoticeRepoMust(t, db)

	mock.ExpectQuery(`SELECT a.id, a.title, a.summary, a.excerpt, a.content, a.is_pinned`).
		WithArgs(uint64(42), uint64(12)).
		WillReturnRows(sqlmock.NewRows([]string{
			"id", "title", "summary", "excerpt", "content", "is_pinned",
			"require_reread_at", "publish_at", "created_at", "read_at",
		}).AddRow(uint64(12), "新功能", nil, nil, "<p>正文</p>", uint8(0),
			nil, testTime, testTime, nil))

	mock.ExpectExec(`ON DUPLICATE KEY UPDATE read_at = notification_notice_reads.read_at`).
		WithArgs(uint64(42), uint64(12)).
		WillReturnResult(sqlmock.NewResult(0, 1))

	n, err := repo.GetNotice(context.Background(), 42, 12)
	if err != nil {
		t.Fatalf("GetNotice: %v", err)
	}
	if n.ReadAt != nil {
		t.Error("本次读取前未读时，返回的 ReadAt 必须为 nil（已读发生在返回之后）")
	}
	mustMet(t, mock)
}

// TestSQLGetNoticeReadWriteFailureDoesNotBlock 已读写入失败不得阻断详情读取。
//
// 设计承诺「写失败不阻断读取」：已读标记只影响角标，写失败记日志（可观测）
// 而非返回错误，否则用户看不到公告（NTF-NOTICE-GETWRITE）。旧实现返回错误、
// 旧测试也断言「必须报错」，恰好固化了与注释相悖的行为——两者一并纠正。
func TestSQLGetNoticeReadWriteFailureDoesNotBlock(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newNoticeRepoMust(t, db)

	mock.ExpectQuery(`SELECT a.id, a.title, a.summary, a.excerpt, a.content, a.is_pinned`).
		WithArgs(uint64(42), uint64(12)).
		WillReturnRows(sqlmock.NewRows([]string{
			"id", "title", "summary", "excerpt", "content", "is_pinned",
			"require_reread_at", "publish_at", "created_at", "read_at",
		}).AddRow(uint64(12), "新功能", nil, nil, "<p>正文</p>", uint8(0),
			nil, testTime, testTime, nil))
	mock.ExpectExec(`INSERT INTO notification_notice_reads`).
		WithArgs(uint64(42), uint64(12)).
		WillReturnError(errors.New("lock wait timeout"))

	n, err := repo.GetNotice(context.Background(), 42, 12)
	if err != nil {
		t.Fatalf("已读写入失败不应阻断详情读取，实际 %v", err)
	}
	if n == nil || n.ID != 12 {
		t.Fatalf("应返回公告详情，实际 %+v", n)
	}
	mustMet(t, mock)
}

// TestSQLGetNoticeNotFound 验证 sql.ErrNoRows → ErrNoticeNotFound。
//
// 直接透传 sql.ErrNoRows 会让 handler 归一到 500（而非 404），
// 前端会把它当成服务端故障不断重试。
func TestSQLGetNoticeNotFound(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newNoticeRepoMust(t, db)

	mock.ExpectQuery(`FROM content_articles a`).
		WithArgs(uint64(42), uint64(99)).
		WillReturnError(sql.ErrNoRows)

	_, err := repo.GetNotice(context.Background(), 42, 99)
	if !errors.Is(err, notification.ErrNoticeNotFound) {
		t.Fatalf("应返回 ErrNoticeNotFound，实际 %v", err)
	}
	mustMet(t, mock)
}

// ── 标记已读 ────────────────────────────────────────────────────────────

// TestSQLMarkNoticeRead 钉死「存在性校验 → 幂等插入」两步与参数顺序。
func TestSQLMarkNoticeRead(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newNoticeRepoMust(t, db)

	mock.ExpectQuery(`SELECT a.id FROM content_articles a WHERE a.id = ?`).
		WithArgs(uint64(12)).
		WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(uint64(12)))

	// ON DUPLICATE 分支必须是 no-op：覆盖 read_at 会抹掉「首次阅读时间」。
	mock.ExpectExec(`ON DUPLICATE KEY UPDATE read_at = notification_notice_reads.read_at`).
		WithArgs(uint64(42), uint64(12)).
		WillReturnResult(sqlmock.NewResult(0, 1))

	if err := repo.MarkNoticeRead(context.Background(), 42, 12); err != nil {
		t.Fatalf("MarkNoticeRead: %v", err)
	}
	mustMet(t, mock)
}

// TestSQLMarkNoticeReadInvisible 验证不可见公告不写已读行。
//
// 旧实现 updateOrCreate 不校验可见性，任意 id 都能落一行已读记录——
// 那会让「已读」统计被不存在的公告污染。
func TestSQLMarkNoticeReadInvisible(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newNoticeRepoMust(t, db)

	mock.ExpectQuery(`SELECT a.id FROM content_articles a WHERE a.id = ?`).
		WithArgs(uint64(99)).
		WillReturnError(sql.ErrNoRows)

	err := repo.MarkNoticeRead(context.Background(), 42, 99)
	if !errors.Is(err, notification.ErrNoticeNotFound) {
		t.Fatalf("应返回 ErrNoticeNotFound，实际 %v", err)
	}
	mustMet(t, mock)
}

// TestSQLMarkNoticeReadDBError 验证存在性校验的 DB 故障向上传递。
func TestSQLMarkNoticeReadDBError(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newNoticeRepoMust(t, db)

	mock.ExpectQuery(`SELECT a.id FROM content_articles a WHERE a.id = ?`).
		WithArgs(uint64(12)).
		WillReturnError(errors.New("db down"))

	if err := repo.MarkNoticeRead(context.Background(), 42, 12); err == nil {
		t.Fatal("DB 故障必须返回错误")
	}
	mustMet(t, mock)
}

// TestSQLMarkAllNoticesRead 钉死两步写入：补缺失行 + 刷新强制复读。
//
// 第一步必须**只插入缺失行**（`AND r.id IS NULL`）。用 upsert 覆盖所有
// 已读行等于把「首次阅读时间」全部改成 now，运营的打开率统计因此失真。
func TestSQLMarkAllNoticesRead(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newNoticeRepoMust(t, db)

	mock.ExpectExec(`INSERT INTO notification_notice_reads (user_id, article_id, read_at) SELECT ?, a.id, CURRENT_TIMESTAMP(3)`).
		WithArgs(uint64(42), uint64(42)).
		WillReturnResult(sqlmock.NewResult(0, 3))

	mock.ExpectExec(`UPDATE notification_notice_reads r JOIN content_articles a ON a.id = r.article_id`).
		WithArgs(uint64(42)).
		WillReturnResult(sqlmock.NewResult(0, 1))

	if err := repo.MarkAllNoticesRead(context.Background(), 42); err != nil {
		t.Fatalf("MarkAllNoticesRead: %v", err)
	}
	mustMet(t, mock)
}

// TestSQLMarkAllNoticesReadInsertError 验证第一步失败时不再执行第二步。
func TestSQLMarkAllNoticesReadInsertError(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newNoticeRepoMust(t, db)

	mock.ExpectExec(`INSERT INTO notification_notice_reads`).
		WithArgs(uint64(42), uint64(42)).
		WillReturnError(errors.New("lock wait timeout"))
	// 不给第二步设期望：一旦执行，sqlmock 会以 unexpected call 失败。

	if err := repo.MarkAllNoticesRead(context.Background(), 42); err == nil {
		t.Fatal("插入失败必须返回错误")
	}
	mustMet(t, mock)
}

// ── 站内信 ──────────────────────────────────────────────────────────────

// TestSQLListNotifications 钉死站内信列表的过滤、排序与扫描。
func TestSQLListNotifications(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newNoticeRepoMust(t, db)

	mock.ExpectQuery(`SELECT COUNT(*) FROM identity_user_notifications WHERE user_id = ? AND read_at IS NULL`).
		WithArgs(uint64(42)).
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(int64(1)))

	mock.ExpectQuery(`SELECT id, type, title, content, link, read_at, created_at FROM identity_user_notifications`).
		WithArgs(uint64(42), int32(15), int32(0)).
		WillReturnRows(sqlmock.NewRows(notificationColumns).
			AddRow(uint64(501), "order_paid", "订单已支付", "订单 A1 已支付", "/client/orders/1", nil, testTime))

	items, total, err := repo.ListNotifications(context.Background(), &notification.InboxQuery{
		UserID: 42, UnreadOnly: true, Limit: 15,
	})
	if err != nil {
		t.Fatalf("ListNotifications: %v", err)
	}
	if total != 1 || len(items) != 1 {
		t.Fatalf("total=%d len=%d, want 1/1", total, len(items))
	}
	n := items[0]
	if n.ID != 501 || n.Scene != "order_paid" || n.Title != "订单已支付" {
		t.Errorf("映射错误: %+v", n)
	}
	if n.Body != "订单 A1 已支付" || n.Link != "/client/orders/1" {
		t.Errorf("body/link 映射错误: %+v", n)
	}
	if n.ReadAt != nil {
		t.Error("read_at 为 NULL 时必须是 nil")
	}
	mustMet(t, mock)
}

// TestSQLListNotificationsAll 验证 unread_only=false 时不带未读过滤。
func TestSQLListNotificationsAll(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newNoticeRepoMust(t, db)

	mock.ExpectQuery(`SELECT COUNT(*) FROM identity_user_notifications WHERE user_id = ?`).
		WithArgs(uint64(42)).
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(int64(0)))
	mock.ExpectQuery(`ORDER BY created_at DESC, id DESC LIMIT ? OFFSET ?`).
		WithArgs(uint64(42), int32(10), int32(10)).
		WillReturnRows(sqlmock.NewRows(notificationColumns))

	if _, _, err := repo.ListNotifications(context.Background(), &notification.InboxQuery{
		UserID: 42, UnreadOnly: false, Limit: 10, Offset: 10,
	}); err != nil {
		t.Fatalf("ListNotifications: %v", err)
	}
	mustMet(t, mock)
}

// TestSQLCountUnread 钉死两条计数语句。
//
// 公告未读必须走与列表**同一份**可见性 + 未读谓词：
// 两处不一致会让「角标说有 3 条未读、列表只有 2 条」悄悄上线。
func TestSQLCountUnread(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newNoticeRepoMust(t, db)

	mock.ExpectQuery(`SELECT COUNT(*) FROM identity_user_notifications WHERE user_id = ? AND read_at IS NULL`).
		WithArgs(uint64(42)).
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(int64(3)))

	mock.ExpectQuery(`r.id IS NULL OR (a.require_reread_at IS NOT NULL AND r.read_at < a.require_reread_at)`).
		WithArgs(uint64(42)).
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(int64(2)))

	counts, err := repo.CountUnread(context.Background(), 42)
	if err != nil {
		t.Fatalf("CountUnread: %v", err)
	}
	if counts.Notifications != 3 || counts.Notices != 2 {
		t.Errorf("counts = %+v, want {3,2}", counts)
	}
	mustMet(t, mock)
}

// TestSQLCountUnreadNoticeError 验证第二步失败时不返回部分结果。
func TestSQLCountUnreadNoticeError(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newNoticeRepoMust(t, db)

	mock.ExpectQuery(`FROM identity_user_notifications`).
		WithArgs(uint64(42)).
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(int64(3)))
	mock.ExpectQuery(`FROM content_articles a`).
		WithArgs(uint64(42)).
		WillReturnError(errors.New("db down"))

	counts, err := repo.CountUnread(context.Background(), 42)
	if err == nil {
		t.Fatal("DB 故障必须返回错误")
	}
	if counts != (notification.UnreadCounts{}) {
		t.Errorf("故障时不得返回部分计数: %+v", counts)
	}
	mustMet(t, mock)
}

// ── 帮助文章 ────────────────────────────────────────────────────────────

// TestSQLListHelpArticlesFilters 钉死分类 + 关键字过滤的参数展开顺序。
//
// 关键字必须转成**转义后的 LIKE 模式**并重复 5 次（title/summary/keywords/
// category_name/content），顺序与 WHERE 里的占位符一一对应。
func TestSQLListHelpArticlesFilters(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newNoticeRepoMust(t, db)

	escaped := "%" + noticeEscapeLike("100%_退款!") + "%"
	mock.ExpectQuery(`a.title LIKE ? ESCAPE '!' OR a.summary LIKE ? ESCAPE '!'`).
		WithArgs(uint64(9), escaped, escaped, escaped, escaped, escaped).
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(int64(1)))
	mock.ExpectQuery(`LIMIT ? OFFSET ?`).
		WithArgs(uint64(9), escaped, escaped, escaped, escaped, escaped, int32(10), int32(0)).
		WillReturnRows(sqlmock.NewRows(helpColumns).
			AddRow(uint64(301), "如何退款", "refund", uint64(9), "账号",
				"步骤说明", nil, uint64(17), testTime))

	categoryID := uint64(9)
	items, total, err := repo.ListHelpArticles(context.Background(), &notification.HelpArticleQuery{
		CategoryID: &categoryID, Keyword: "100%_退款!", Limit: 10,
	})
	if err != nil {
		t.Fatalf("ListHelpArticles: %v", err)
	}
	if total != 1 || len(items) != 1 {
		t.Fatalf("total=%d len=%d", total, len(items))
	}
	a := items[0]
	if a.ID != 301 || a.Slug != "refund" || a.ViewCount != 17 {
		t.Errorf("映射错误: %+v", a)
	}
	if a.CategoryID == nil || *a.CategoryID != 9 {
		t.Errorf("category_id = %v, want 9", a.CategoryID)
	}
	mustMet(t, mock)
}

// TestSQLListHelpArticlesNoFilters 验证无过滤时不传多余参数。
func TestSQLListHelpArticlesNoFilters(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newNoticeRepoMust(t, db)

	mock.ExpectQuery(`SELECT COUNT(*) FROM content_articles a WHERE`).
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(int64(0)))
	mock.ExpectQuery(`ORDER BY a.is_pinned DESC`).
		WithArgs(int32(20), int32(0)).
		WillReturnRows(sqlmock.NewRows(helpColumns))

	if _, _, err := repo.ListHelpArticles(context.Background(), &notification.HelpArticleQuery{Limit: 20}); err != nil {
		t.Fatalf("ListHelpArticles: %v", err)
	}
	mustMet(t, mock)
}

// TestSQLListHelpArticlesNegativeCategory 验证数据异常不被静默吞掉。
//
// category_id 是 BIGINT UNSIGNED，负值只可能来自数据损坏；
// 直接 uint64(-1) 会变成 18446744073709551615 这一"合法"ID。
func TestSQLListHelpArticlesNegativeCategory(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newNoticeRepoMust(t, db)

	mock.ExpectQuery(`SELECT COUNT(*) FROM content_articles a WHERE`).
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(int64(1)))
	mock.ExpectQuery(`SELECT a.id, a.title, a.slug, a.category_id`).
		WithArgs(int32(10), int32(0)).
		WillReturnRows(sqlmock.NewRows(helpColumns).
			AddRow(uint64(301), "坏数据", "bad", int64(-1), nil,
				nil, nil, uint64(0), testTime))

	_, _, err := repo.ListHelpArticles(context.Background(), &notification.HelpArticleQuery{Limit: 10})
	if err == nil {
		t.Fatal("负数 category_id 必须报错，不得静默转成 uint64 上限")
	}
	if !strings.Contains(err.Error(), "category_id") {
		t.Errorf("错误信息应指明字段，实际 %v", err)
	}
	mustMet(t, mock)
}

// ── 工具函数 ────────────────────────────────────────────────────────────

// TestNoticeEscapeLike 验证 LIKE 转义顺序与结果。
//
// 顺序必须「先转义符自身、再 `%`/`_`」，否则 `!` 先被替换后
// 新插入的 `!%` 会被二次转义成 `!!%`。
func TestNoticeEscapeLike(t *testing.T) {
	cases := []struct{ in, want string }{
		{"", ""},
		{"abc", "abc"},
		{"100%", "100!%"},
		{"a_b", "a!_b"},
		{"!", "!!"},
		{"%_!", "!%!_!!"},
		{"重置密码", "重置密码"},
	}
	for _, c := range cases {
		if got := noticeEscapeLike(c.in); got != c.want {
			t.Errorf("noticeEscapeLike(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

// ── 第 2 批：消息流（feed）与站内信已读 ─────────────────────────────────

// TestSQLListFeed 钉死归并语句的形状：UNION ALL、两类来源、参数顺序、扫描映射。
//
// 三件事必须同时成立，否则分页会静默错乱：
//   - 归并在 SQL 内（UNION ALL）而不是 Go 内；
//   - 公告分支的可见性谓词与公告列表逐字一致（同一常量）；
//   - 参数顺序：user_id（公告已读 JOIN）、user_id（站内信）、limit、offset。
func TestSQLListFeed(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newNoticeRepoMust(t, db)

	mock.ExpectQuery(`(SELECT COUNT(*) FROM content_articles a WHERE`).
		WithArgs(uint64(42)).
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(int64(7)))

	mock.ExpectQuery(`UNION ALL`).
		WithArgs(uint64(42), uint64(42), int32(10), int32(20)).
		WillReturnRows(sqlmock.NewRows([]string{
			"source", "item_id", "scene", "title", "body", "link",
			"is_read", "read_at", "sort_at",
		}).
			AddRow("message", uint64(501), "order_paid", "订单已支付", "订单 A1", "/client/orders/1",
				true, testTime, testTime).
			AddRow("notice", uint64(12), "notice", "系统维护", "9 月维护", "/client/notices/12",
				false, nil, testTime.Add(-time.Hour)))

	items, total, err := repo.ListFeed(context.Background(), &notification.FeedQuery{
		UserID: 42, Limit: 10, Offset: 20,
	})
	if err != nil {
		t.Fatalf("ListFeed: %v", err)
	}
	if total != 7 {
		t.Errorf("total = %d, want 7", total)
	}
	if len(items) != 2 {
		t.Fatalf("条数 = %d, want 2", len(items))
	}

	msg := items[0]
	if msg.Source != "message" || msg.ID != "501" {
		t.Errorf("站内信 source/ID = %q/%q，期望 message/501（裸十进制）", msg.Source, msg.ID)
	}
	if !msg.IsRead || msg.ReadAt == nil {
		t.Errorf("站内信已读状态错误: %+v", msg)
	}
	if msg.Link != "/client/orders/1" || msg.Body != "订单 A1" {
		t.Errorf("站内信 link/body 错误: %+v", msg)
	}

	notice := items[0+1]
	if notice.Source != "notice" || notice.ID != "notice-12" {
		t.Errorf("公告 source/ID = %q/%q，期望 notice/notice-12（前缀避免撞号）", notice.Source, notice.ID)
	}
	if notice.IsRead || notice.ReadAt != nil {
		t.Errorf("未读公告 is_read/read_at 错误: %+v", notice)
	}
	if notice.Scene != "notice" {
		t.Errorf("公告 scene = %q, want notice", notice.Scene)
	}
	mustMet(t, mock)
}

// TestSQLListFeedUsesSharedVisibilityPredicate 验证公告分支与公告列表同谓词。
//
// 两处谓词一旦漂移，会出现「feed 里有这条公告、公告列表里没有」这类
// 只能靠用户投诉发现的不一致。本用例断言 feed 的 SQL 文本包含
// noticeVisibleWhere 的语义承载片段。
func TestSQLListFeedUsesSharedVisibilityPredicate(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newNoticeRepoMust(t, db)

	// 计数侧必须带与公告列表一致的可见性谓词（同一常量）。
	mock.ExpectQuery(`(SELECT COUNT(*) FROM content_articles a WHERE a.content_type = 'notice' AND a.status = 1 AND a.deleted_at IS NULL AND (a.publish_at IS NULL OR a.publish_at <= CURRENT_TIMESTAMP(3))) + (SELECT COUNT(*) FROM identity_user_notifications n WHERE n.user_id = ?)`).
		WithArgs(uint64(7)).
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(int64(0)))

	// 归并侧：可见性谓词 + 强制复读判定 + 决胜排序键必须同时出现。
	// 匹配器按空白归一后的子串比对，因此这里写成紧凑的单行片段。
	mock.ExpectQuery(`WHERE a.content_type = 'notice' AND a.status = 1 AND a.deleted_at IS NULL AND (a.publish_at IS NULL OR a.publish_at <= CURRENT_TIMESTAMP(3)) UNION ALL SELECT 'message' AS source, n.id AS item_id, n.type AS scene, n.title AS title, COALESCE(n.content, '') AS body, n.link AS link, (n.read_at IS NOT NULL) AS is_read, n.read_at AS read_at, n.created_at AS sort_at FROM identity_user_notifications n WHERE n.user_id = ? ORDER BY sort_at DESC, source ASC, item_id DESC LIMIT ? OFFSET ?`).
		WithArgs(uint64(7), uint64(7), int32(15), int32(0)).
		WillReturnRows(sqlmock.NewRows([]string{
			"source", "item_id", "scene", "title", "body", "link",
			"is_read", "read_at", "sort_at",
		}))

	items, total, err := repo.ListFeed(context.Background(), &notification.FeedQuery{
		UserID: 7, Limit: 15,
	})
	if err != nil {
		t.Fatalf("ListFeed: %v", err)
	}
	if total != 0 || len(items) != 0 {
		t.Errorf("total/条数 = %d/%d, want 0/0", total, len(items))
	}
	mustMet(t, mock)
}

// TestSQLListFeedRejectsZeroUserID 验证 feed 在 user_id = 0 时直接报错。
func TestSQLListFeedRejectsZeroUserID(t *testing.T) {
	db, _ := newMockDB(t)
	repo := newNoticeRepoMust(t, db)

	_, _, err := repo.ListFeed(context.Background(), &notification.FeedQuery{UserID: 0, Limit: 10})
	if err == nil {
		t.Fatal("user_id = 0 必须报错")
	}
	if e := errs.As(err); e == nil || e.Code != errs.CodePLTValidationFailed {
		t.Fatalf("应为 422 业务错误，实际 %v", err)
	}
}

// TestSQLListFeedRejectsNilQuery 验证 nil 查询条件不 panic。
func TestSQLListFeedRejectsNilQuery(t *testing.T) {
	db, _ := newMockDB(t)
	repo := newNoticeRepoMust(t, db)

	if _, _, err := repo.ListFeed(context.Background(), nil); err == nil {
		t.Fatal("nil 查询条件必须报错")
	}
}

// TestSQLMarkNotificationRead 钉死标记已读的两步：归属判定 + 幂等 UPDATE。
func TestSQLMarkNotificationRead(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newNoticeRepoMust(t, db)

	mock.ExpectQuery(`SELECT id FROM identity_user_notifications WHERE id = ? AND user_id = ?`).
		WithArgs(uint64(501), uint64(42)).
		WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(uint64(501)))

	// 幂等：read_at 用 COALESCE 保留首次时间，不得整列覆盖。
	mock.ExpectExec(`UPDATE identity_user_notifications SET read_at = COALESCE(read_at, CURRENT_TIMESTAMP(3)) WHERE id = ? AND user_id = ?`).
		WithArgs(uint64(501), uint64(42)).
		WillReturnResult(sqlmock.NewResult(0, 1))

	if err := repo.MarkNotificationRead(context.Background(), 42, 501); err != nil {
		t.Fatalf("MarkNotificationRead: %v", err)
	}
	mustMet(t, mock)
}

// TestSQLMarkNotificationReadNotFound 验证归属不符时返回域哨兵且不写库。
//
// 必须有第二条查询的期望缺失：命中 0 行还继续 UPDATE 就是越权写。
func TestSQLMarkNotificationReadNotFound(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newNoticeRepoMust(t, db)

	mock.ExpectQuery(`SELECT id FROM identity_user_notifications WHERE id = ? AND user_id = ?`).
		WithArgs(uint64(999), uint64(42)).
		WillReturnRows(sqlmock.NewRows([]string{"id"}))

	err := repo.MarkNotificationRead(context.Background(), 42, 999)
	if !errors.Is(err, notification.ErrNoticeNotFound) {
		t.Fatalf("err = %v, want ErrNoticeNotFound", err)
	}
	mustMet(t, mock)
}

// TestSQLMarkNotificationReadRejectsBadIDs 验证零值参数不发查询。
func TestSQLMarkNotificationReadRejectsBadIDs(t *testing.T) {
	db, _ := newMockDB(t)
	repo := newNoticeRepoMust(t, db)
	ctx := context.Background()

	if err := repo.MarkNotificationRead(ctx, 0, 501); err == nil {
		t.Fatal("user_id = 0 必须报错")
	}
	if err := repo.MarkNotificationRead(ctx, 42, 0); err == nil {
		t.Fatal("notification_id = 0 必须报错")
	}
}

// TestSQLMarkNotificationReadDBFailure 验证 DB 故障不被吞成 nil。
//
// 失败的 UPDATE 必须返回错误：吞掉会让 handler 回 204，客户端据此把条目
// 标成已读并递减角标，而服务端仍是未读——下次刷新时数字回弹。
func TestSQLMarkNotificationReadDBFailure(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newNoticeRepoMust(t, db)

	mock.ExpectQuery(`SELECT id FROM identity_user_notifications`).
		WithArgs(uint64(501), uint64(42)).
		WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(uint64(501)))
	mock.ExpectExec(`UPDATE identity_user_notifications`).
		WithArgs(uint64(501), uint64(42)).
		WillReturnError(errors.New("deadlock"))

	if err := repo.MarkNotificationRead(context.Background(), 42, 501); err == nil {
		t.Fatal("DB 故障必须返回错误")
	}
	mustMet(t, mock)
}
