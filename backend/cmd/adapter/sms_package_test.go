package adapter

// sms 资源包仓储的 sqlmock 单测。
//
// # 为什么必须执行 SQL 而不是比对字符串
//
// 适配器把 sqlc 生成物的行转成领域模型，有多处「列集与扫描目标一一对应」
// 的映射，以及三类靠字符串断言抓不到的静默错乱：
//
//  1. **列序漂移**：生成物的 SELECT 列序改了而扫描/映射没跟上 →
//     `remaining_count` 被读进 `used_count`，条数全错但查询"成功"；
//  2. **参数顺序漂移**：`WHERE id = ? AND user_id = ?` 的参数写反 →
//     越权查询命中他人资源包（最坏情况：返回别人的包而不报错）；
//  3. **过滤条件丢失**：`WHERE user_id = ?` 漏写 → 列表退化成全表，
//     用户看到所有人的包。
//
// 用 sqlmock 的 `WithArgs` + `NewRows` 把「语句形状 + 参数顺序 + 扫描目标」
// 三者一起钉死。
//
// # 覆盖的重点
//
//   - 列集**不含** `unit_price_cents`（成本口径，会员端不得下发）
//   - 列表与计数**不带** `status` / `remaining_count` 过滤（0 条数/过期的包仍可见）
//   - 归属校验参数顺序 (id, userID)
//   - 无行时返回 `sms.ErrResourcePackNotFound`（不是 nil、不是 sql.ErrNoRows）
//   - 零值适配器返回具名错误而不是 panic
//   - 货架查询带 `status = 1` 且 `count` 列用反引号
//
// # 与生成物的关系
//
// SQL 文本由 sqlc 从 `db/queries/sms/sms_package.sql` 生成。这里的 ExpectQuery
// 用**片段匹配**（见 sqlmock_test.go 的 fragmentMatcher）：钉的是列集与
// WHERE/ORDER BY/LIMIT 的形状，而不是缩进与注释。若生成物换了列序，
// AddRow 的位置断言会失败，而不是「看起来对但其实是邻居的值」。

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"

	"caiwu/reconstruction/internal/sms"
)

// ─────────────────────────────────────────────────────────────
// 夹具
// ─────────────────────────────────────────────────────────────

// newSmsPackageRepo 用惰性连接池构造适配器。
func newSmsPackageRepo(t *testing.T, db *sql.DB) *SmsPackageRepo {
	t.Helper()
	r, err := NewSmsPackageRepo(db)
	if err != nil {
		t.Fatalf("NewSmsPackageRepo: %v", err)
	}
	return r
}

// smsPackageRowColumns 返回资源包查询的列名（供 sqlmock 建结果集）。
//
// 列名只是给人看的标签（sqlmock 按**位置**匹配），但保持与 SQL 列集一致
// 能让失败信息直接指向出问题的那一列。
func smsPackageRowColumns() []string {
	return []string{
		"id", "user_id", "package_no", "sku_id", "source", "name_snapshot",
		"total_count", "used_count", "remaining_count",
		"status", "effective_at", "expires_at", "created_at",
	}
}

// smsPackageRowValues 返回一行资源包的列值（顺序与 SELECT 列集一致）。
//
// 刻意让三个条数列取值互不相同（1000/400/600）：列序漂移时断言会当场失败，
// 而不是「看起来对但其实是邻居的值」。
func smsPackageRowValues() []driver.Value {
	return []driver.Value{
		uint64(7001), uint64(508), "PK-7001", int64(31), "purchase", "1000 条包",
		uint32(1000), uint32(400), uint32(600),
		"active", testTime.Add(-24 * time.Hour), testTime.Add(360 * 24 * time.Hour), testTime,
	}
}

// smsPackTxRowColumns 返回流水查询的列名。
func smsPackTxRowColumns() []string {
	return []string{
		"id", "pack_id", "user_id", "type", "delta_count", "count_after",
		"message_id", "created_at",
	}
}

// smsPackTxRowValues 返回一行流水的列值。
func smsPackTxRowValues() []driver.Value {
	return []driver.Value{
		uint64(9002), uint64(7001), uint64(508), "consume", int32(-30), uint32(570),
		int64(12345), testTime,
	}
}

// ─────────────────────────────────────────────────────────────
// 构造与 fail-closed
// ─────────────────────────────────────────────────────────────

// TestSmsPackageRepoRejectsNilDB 构造函数必须拒绝 nil DB。
func TestSmsPackageRepoRejectsNilDB(t *testing.T) {
	if _, err := NewSmsPackageRepo(nil); err == nil {
		t.Fatal("nil DB 应拒绝构造资源包适配器")
	}
}

// TestSmsPackageRepoZeroValueReturnsError 零值适配器必须报错而不是 panic。
//
// panic 在 HTTP handler 里会变成 500，把「忘了注入」伪装成「服务端 bug」。
func TestSmsPackageRepoZeroValueReturnsError(t *testing.T) {
	ctx := context.Background()
	repo := &SmsPackageRepo{}

	if _, err := repo.ListByUser(ctx, 508, testTime, 10, 0); !errors.Is(err, errSmsPackageRepoNotReady) {
		t.Fatalf("ListByUser 应返回未初始化错误，实际 %v", err)
	}
	if _, err := repo.CountByUser(ctx, 508); !errors.Is(err, errSmsPackageRepoNotReady) {
		t.Fatalf("CountByUser 应返回未初始化错误，实际 %v", err)
	}
	if _, err := repo.GetOwned(ctx, 508, 7001); !errors.Is(err, errSmsPackageRepoNotReady) {
		t.Fatalf("GetOwned 应返回未初始化错误，实际 %v", err)
	}
	if _, err := repo.ListTransactions(ctx, 508, 7001, 10, 0); !errors.Is(err, errSmsPackageRepoNotReady) {
		t.Fatalf("ListTransactions 应返回未初始化错误，实际 %v", err)
	}
	if _, err := repo.CountTransactions(ctx, 508, 7001); !errors.Is(err, errSmsPackageRepoNotReady) {
		t.Fatalf("CountTransactions 应返回未初始化错误，实际 %v", err)
	}
	if _, err := repo.ListCatalog(ctx); !errors.Is(err, errSmsPackageRepoNotReady) {
		t.Fatalf("ListCatalog 应返回未初始化错误，实际 %v", err)
	}
}

// TestSmsPackageRepoRejectsZeroIDs 0 值 ID 必须报错（0 会命中「用户 0 的包」）。
func TestSmsPackageRepoRejectsZeroIDs(t *testing.T) {
	db, _ := newMockDB(t)
	repo := newSmsPackageRepo(t, db)
	ctx := context.Background()

	if _, err := repo.ListByUser(ctx, 0, testTime, 10, 0); err == nil {
		t.Fatal("ListByUser userID=0 必须报错")
	}
	if _, err := repo.CountByUser(ctx, 0); err == nil {
		t.Fatal("CountByUser userID=0 必须报错")
	}
	if _, err := repo.GetOwned(ctx, 0, 7001); err == nil {
		t.Fatal("GetOwned userID=0 必须报错")
	}
	if _, err := repo.GetOwned(ctx, 508, 0); err == nil {
		t.Fatal("GetOwned packID=0 必须报错")
	}
	if _, err := repo.ListTransactions(ctx, 0, 7001, 10, 0); err == nil {
		t.Fatal("ListTransactions userID=0 必须报错")
	}
	// 这些用例都在触达 DB 之前返回，未设置期望的 mock 不会报未满足。
}

// ─────────────────────────────────────────────────────────────
// ListByUser
// ─────────────────────────────────────────────────────────────

// TestSQLListResourcePacksByUser 钉死列集、排序、参数顺序与扫描映射。
func TestSQLListResourcePacksByUser(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newSmsPackageRepo(t, db)

	mock.ExpectQuery("SELECT id, user_id, package_no, sku_id, source, name_snapshot, total_count, used_count, remaining_count, status, effective_at, expires_at, created_at FROM sms_resource_packs WHERE user_id = ? ORDER BY CASE WHEN expires_at > ? THEN 0 ELSE 1 END, expires_at, id LIMIT ? OFFSET ?").
		WithArgs(uint64(508), testTime, int32(20), int32(0)).
		WillReturnRows(sqlmock.NewRows(smsPackageRowColumns()).AddRow(smsPackageRowValues()...))

	packs, err := repo.ListByUser(context.Background(), 508, testTime, 20, 0)
	if err != nil {
		t.Fatalf("ListByUser: %v", err)
	}
	if len(packs) != 1 {
		t.Fatalf("期望 1 条，实际 %d", len(packs))
	}
	p := packs[0]
	if p.ID != 7001 || p.UserID != 508 || p.PackageNo != "PK-7001" {
		t.Fatalf("主键区映射错误: %+v", p)
	}
	// 三个条数列相邻：错位只会让条数「看起来对但其实是邻居的值」。
	if p.TotalCount != 1000 || p.UsedCount != 400 || p.RemainingCount != 600 {
		t.Fatalf("条数映射错误（列序漂移？）：total=%d used=%d remaining=%d",
			p.TotalCount, p.UsedCount, p.RemainingCount)
	}
	if p.SkuID == nil || *p.SkuID != 31 {
		t.Fatalf("sku_id 映射错误: %v", p.SkuID)
	}
	if p.Name != "1000 条包" || p.Source != "purchase" || p.Status != "active" {
		t.Fatalf("文本列映射错误: %+v", p)
	}
	if p.CreatedAt == nil || !p.CreatedAt.Equal(testTime) {
		t.Fatalf("created_at 映射错误: %v", p.CreatedAt)
	}
	mustMet(t, mock)
}

// TestSQLListResourcePacksByUserNoStatusFilter 列表**不得**过滤 status 或剩余条数。
//
// 契约：可用性以 expires_at 为准，不看状态（FEFO）。0 条数与过期的包
// 都是用户的历史资产，隐藏它们会让用户无法解释「买过的包去哪了」。
func TestSQLListResourcePacksByUserNoStatusFilter(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newSmsPackageRepo(t, db)

	// 只给一条「已用完且已过期」的包，断言它仍被返回。
	mock.ExpectQuery("SELECT id, user_id, package_no, sku_id, source, name_snapshot, total_count, used_count, remaining_count, status, effective_at, expires_at, created_at FROM sms_resource_packs WHERE user_id = ?").
		WithArgs(uint64(508), testTime, int32(20), int32(0)).
		WillReturnRows(sqlmock.NewRows(smsPackageRowColumns()).AddRow(
			uint64(7003), uint64(508), "PK-7003", nil, "admin_grant", "赠予包",
			uint32(100), uint32(100), uint32(0),
			"expired", testTime.Add(-48*time.Hour), testTime.Add(-24*time.Hour), nil,
		))

	packs, err := repo.ListByUser(context.Background(), 508, testTime, 20, 0)
	if err != nil {
		t.Fatalf("ListByUser: %v", err)
	}
	if len(packs) != 1 {
		t.Fatalf("0 条数/已过期的包必须仍被返回，实际 %d 条", len(packs))
	}
	if packs[0].RemainingCount != 0 {
		t.Fatalf("remaining_count 应为 0，实际 %d", packs[0].RemainingCount)
	}
	if packs[0].SkuID != nil {
		t.Fatalf("管理端发放的包 sku_id 应为 nil，实际 %v", *packs[0].SkuID)
	}
	if packs[0].CreatedAt != nil {
		t.Fatalf("NULL created_at 应映射为 nil，实际 %v", *packs[0].CreatedAt)
	}
	mustMet(t, mock)
}

// TestSQLListResourcePacksByUserEmpty 空结果返回空切片而不是 nil。
func TestSQLListResourcePacksByUserEmpty(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newSmsPackageRepo(t, db)

	mock.ExpectQuery("SELECT id, user_id, package_no").
		WithArgs(uint64(508), testTime, int32(20), int32(0)).
		WillReturnRows(sqlmock.NewRows(smsPackageRowColumns()))

	packs, err := repo.ListByUser(context.Background(), 508, testTime, 20, 0)
	if err != nil {
		t.Fatalf("ListByUser: %v", err)
	}
	if packs == nil {
		t.Fatal("空结果应返回空切片而不是 nil")
	}
	if len(packs) != 0 {
		t.Fatalf("期望 0 条，实际 %d", len(packs))
	}
	mustMet(t, mock)
}

// TestSQLListResourcePacksByUserScanError 扫描失败必须冒泡（不得吞成空列表）。
func TestSQLListResourcePacksByUserScanError(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newSmsPackageRepo(t, db)

	// 列数对但类型不可扫描（字符串塞进 uint64）→ rows.Scan 报错。
	mock.ExpectQuery("SELECT id, user_id").
		WithArgs(uint64(508), testTime, int32(20), int32(0)).
		WillReturnRows(sqlmock.NewRows(smsPackageRowColumns()).AddRow(
			"not-a-number", uint64(508), "PK", nil, "purchase", "x",
			uint32(1), uint32(0), uint32(1),
			"active", testTime, testTime, nil,
		))

	if _, err := repo.ListByUser(context.Background(), 508, testTime, 20, 0); err == nil {
		t.Fatal("扫描失败必须返回错误")
	}
	mustMet(t, mock)
}

// ─────────────────────────────────────────────────────────────
// CountByUser
// ─────────────────────────────────────────────────────────────

// TestSQLCountResourcePacksByUser 计数与列表同 WHERE（只有 user_id）。
func TestSQLCountResourcePacksByUser(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newSmsPackageRepo(t, db)

	mock.ExpectQuery("SELECT COUNT(*) FROM sms_resource_packs WHERE user_id = ?").
		WithArgs(uint64(508)).
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(int64(3)))

	total, err := repo.CountByUser(context.Background(), 508)
	if err != nil {
		t.Fatalf("CountByUser: %v", err)
	}
	if total != 3 {
		t.Fatalf("期望 3，实际 %d", total)
	}
	mustMet(t, mock)
}

// TestSQLCountResourcePacksByUserError DB 故障不得返回零值。
func TestSQLCountResourcePacksByUserError(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newSmsPackageRepo(t, db)

	mock.ExpectQuery("SELECT COUNT(*) FROM sms_resource_packs").
		WithArgs(uint64(508)).
		WillReturnError(errors.New("db down"))

	if _, err := repo.CountByUser(context.Background(), 508); err == nil {
		t.Fatal("DB 故障必须返回错误")
	}
	mustMet(t, mock)
}

// ─────────────────────────────────────────────────────────────
// GetOwned
// ─────────────────────────────────────────────────────────────

// TestSQLGetResourcePackOwned 归属校验的参数顺序是 (id, userID)。
//
// 写反会让「查他人的包」命中自己的行或反之；参数顺序错位不会报错，
// 只会静默返回错误的行——必须用 WithArgs 钉死。
func TestSQLGetResourcePackOwned(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newSmsPackageRepo(t, db)

	mock.ExpectQuery("SELECT id, user_id, package_no, sku_id, source, name_snapshot, total_count, used_count, remaining_count, status, effective_at, expires_at, created_at FROM sms_resource_packs WHERE id = ? AND user_id = ?").
		WithArgs(uint64(7001), uint64(508)).
		WillReturnRows(sqlmock.NewRows(smsPackageRowColumns()).AddRow(smsPackageRowValues()...))

	pack, err := repo.GetOwned(context.Background(), 508, 7001)
	if err != nil {
		t.Fatalf("GetOwned: %v", err)
	}
	if pack.ID != 7001 || pack.UserID != 508 {
		t.Fatalf("归属校验结果错误: %+v", pack)
	}
	if pack.RemainingCount != 600 || pack.TotalCount != 1000 {
		t.Fatalf("条数映射错误: %+v", pack)
	}
	mustMet(t, mock)
}

// TestSQLGetResourcePackOwnedNotFound 无行时返回领域哨兵，不是 sql.ErrNoRows。
//
// 上层用 errors.Is(err, sms.ErrResourcePackNotFound) 映射 404；
// 直接透出 sql.ErrNoRows 会让 handler 走 500 分支（把「不存在」报成故障）。
func TestSQLGetResourcePackOwnedNotFound(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newSmsPackageRepo(t, db)

	mock.ExpectQuery("SELECT id, user_id").
		WithArgs(uint64(9999), uint64(508)).
		WillReturnRows(sqlmock.NewRows(smsPackageRowColumns()))

	pack, err := repo.GetOwned(context.Background(), 508, 9999)
	if !errors.Is(err, sms.ErrResourcePackNotFound) {
		t.Fatalf("应返回 ErrResourcePackNotFound，实际 %v", err)
	}
	if pack != nil {
		t.Fatalf("不存在时应返回 nil，实际 %+v", pack)
	}
	mustMet(t, mock)
}

// TestSQLGetResourcePackOwnedError DB 故障必须冒泡（不得伪装成 NotFound）。
//
// 把故障当成 404 会让用户以为包被删了，而实际只是查询失败。
func TestSQLGetResourcePackOwnedError(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newSmsPackageRepo(t, db)

	mock.ExpectQuery("SELECT id, user_id").
		WithArgs(uint64(7001), uint64(508)).
		WillReturnError(errors.New("db down"))

	_, err := repo.GetOwned(context.Background(), 508, 7001)
	if err == nil {
		t.Fatal("DB 故障必须返回错误")
	}
	if errors.Is(err, sms.ErrResourcePackNotFound) {
		t.Fatal("DB 故障不得伪装成「资源包不存在」")
	}
	mustMet(t, mock)
}

// ─────────────────────────────────────────────────────────────
// 流水
// ─────────────────────────────────────────────────────────────

// TestSQLListPackTransactions 钉死列集、倒序、参数顺序 (packID, userID) 与符号保留。
func TestSQLListPackTransactions(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newSmsPackageRepo(t, db)

	mock.ExpectQuery("SELECT id, pack_id, user_id, type, delta_count, count_after, message_id, created_at FROM sms_pack_transactions WHERE pack_id = ? AND user_id = ? ORDER BY id DESC LIMIT ? OFFSET ?").
		WithArgs(uint64(7001), uint64(508), int32(20), int32(0)).
		WillReturnRows(sqlmock.NewRows(smsPackTxRowColumns()).AddRow(smsPackTxRowValues()...))

	txs, err := repo.ListTransactions(context.Background(), 508, 7001, 20, 0)
	if err != nil {
		t.Fatalf("ListTransactions: %v", err)
	}
	if len(txs) != 1 {
		t.Fatalf("期望 1 条，实际 %d", len(txs))
	}
	tx := txs[0]
	if tx.DeltaCount != -30 {
		t.Fatalf("负向流水必须保留符号，实际 %d", tx.DeltaCount)
	}
	if tx.BalanceAfter != 570 {
		t.Fatalf("count_after 应映射为 balance_after，实际 %d", tx.BalanceAfter)
	}
	if tx.SourceID == nil || *tx.SourceID != 12345 {
		t.Fatalf("message_id 应映射为 source_id，实际 %v", tx.SourceID)
	}
	mustMet(t, mock)
}

// TestSQLListPackTransactionsNullMessageID 非发送类流水的 message_id 为 NULL。
func TestSQLListPackTransactionsNullMessageID(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newSmsPackageRepo(t, db)

	mock.ExpectQuery("SELECT id, pack_id").
		WithArgs(uint64(7001), uint64(508), int32(20), int32(0)).
		WillReturnRows(sqlmock.NewRows(smsPackTxRowColumns()).AddRow(
			uint64(9001), uint64(7001), uint64(508), "grant", int32(100), uint32(100),
			nil, testTime,
		))

	txs, err := repo.ListTransactions(context.Background(), 508, 7001, 20, 0)
	if err != nil {
		t.Fatalf("ListTransactions: %v", err)
	}
	if len(txs) != 1 || txs[0].SourceID != nil {
		t.Fatalf("NULL message_id 应映射为 nil source_id，实际 %+v", txs)
	}
	mustMet(t, mock)
}

// TestSQLCountPackTransactions 计数与列表同 WHERE (pack_id, user_id)。
func TestSQLCountPackTransactions(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newSmsPackageRepo(t, db)

	mock.ExpectQuery("SELECT COUNT(*) FROM sms_pack_transactions WHERE pack_id = ? AND user_id = ?").
		WithArgs(uint64(7001), uint64(508)).
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(int64(7)))

	total, err := repo.CountTransactions(context.Background(), 508, 7001)
	if err != nil {
		t.Fatalf("CountTransactions: %v", err)
	}
	if total != 7 {
		t.Fatalf("期望 7，实际 %d", total)
	}
	mustMet(t, mock)
}

// ─────────────────────────────────────────────────────────────
// 货架
// ─────────────────────────────────────────────────────────────

// TestSQLListSmsPackageSkusOnSale 只查上架（status = 1），`count` 用反引号。
func TestSQLListSmsPackageSkusOnSale(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newSmsPackageRepo(t, db)

	mock.ExpectQuery("SELECT id, code, name, `count`, valid_days, price_cents, status, sort_order FROM sms_package_skus WHERE status = 1 ORDER BY sort_order, id").
		WillReturnRows(sqlmock.NewRows([]string{
			"id", "code", "name", "count", "valid_days", "price_cents", "status", "sort_order",
		}).AddRow(
			uint64(31), "sms_1k", "1000 条包", uint32(1000), uint32(365), int64(5000), true, uint32(1),
		))

	skus, err := repo.ListCatalog(context.Background())
	if err != nil {
		t.Fatalf("ListCatalog: %v", err)
	}
	if len(skus) != 1 {
		t.Fatalf("期望 1 个，实际 %d", len(skus))
	}
	sku := skus[0]
	if sku.ID != 31 || sku.Code != "sms_1k" || sku.Name != "1000 条包" {
		t.Fatalf("主键区映射错误: %+v", sku)
	}
	// 条数与售价比邻：错位会把「条数」当「售价」显示。
	if sku.Messages != 1000 || sku.PriceCents != 5000 {
		t.Fatalf("条数/售价映射错误（列序漂移？）：messages=%d price_cents=%d",
			sku.Messages, sku.PriceCents)
	}
	if sku.ValidityDays != 365 || !sku.Enabled || sku.SortOrder != 1 {
		t.Fatalf("其它列映射错误: %+v", sku)
	}
	mustMet(t, mock)
}

// TestSQLListSmsPackageSkusOnSaleEmpty 空货架返回空切片。
func TestSQLListSmsPackageSkusOnSaleEmpty(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newSmsPackageRepo(t, db)

	mock.ExpectQuery("SELECT id, code, name").
		WillReturnRows(sqlmock.NewRows([]string{
			"id", "code", "name", "count", "valid_days", "price_cents", "status", "sort_order",
		}))

	skus, err := repo.ListCatalog(context.Background())
	if err != nil {
		t.Fatalf("ListCatalog: %v", err)
	}
	if skus == nil || len(skus) != 0 {
		t.Fatalf("空货架应返回空切片，实际 %v", skus)
	}
	mustMet(t, mock)
}

// ─────────────────────────────────────────────────────────────
// SQL 真源的静态断言
// ─────────────────────────────────────────────────────────────

// TestSmsPackageQueryFileHasNoCostColumns 查询真源不得 SELECT 出成本列。
//
// 断言对象是 `db/queries/sms/sms_package.sql`（sqlc 的输入），因为生成物的
// 常量未导出、无法在包外检查。守卫的是「有人为排障顺手把 unit_price_cents
// 加进列集」——它是购买时折算单价，可由售价与条数反推平台毛利，
// 一旦进了列集就会顺着映射流到 DTO 附近。
func TestSmsPackageQueryFileHasNoCostColumns(t *testing.T) {
	const path = "../../db/queries/sms/sms_package.sql"
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("读取查询真源失败（路径或文件名变了？）: %v", err)
	}
	sql := string(raw)

	// 注释里可以提到这些列名（本文件的说明性注释就提到了），
	// 因此只检查**非注释行**。
	for i, line := range strings.Split(sql, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "--") {
			continue
		}
		for _, bad := range []string{"unit_price_cents", "invoice_id", "remark"} {
			if strings.Contains(trimmed, bad) {
				t.Fatalf("第 %d 行的 SQL 不得引用内部/成本列 %q：%s", i+1, bad, trimmed)
			}
		}
	}
}

// TestSmsPackageQueryFileIsReadOnly 查询真源只有 SELECT。
//
// append-only 的 sms_pack_transactions 由迁移层的权限撤销兜底；这里保证
// 本批新增的查询文件不会引入任何写语句（写路径属购包/履约批次）。
func TestSmsPackageQueryFileIsReadOnly(t *testing.T) {
	raw, err := os.ReadFile("../../db/queries/sms/sms_package.sql")
	if err != nil {
		t.Fatalf("读取查询真源失败: %v", err)
	}
	for i, line := range strings.Split(string(raw), "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "--") || trimmed == "" {
			continue
		}
		upper := strings.ToUpper(trimmed)
		for _, verb := range []string{"INSERT ", "UPDATE ", "DELETE ", "REPLACE "} {
			if strings.HasPrefix(upper, verb) {
				t.Fatalf("第 %d 行出现写语句 %q：%s", i+1, verb, trimmed)
			}
		}
	}
}

// TestNullInt64ToUint64Ptr 可空整数列到 *uint64 的转换边界。
func TestNullInt64ToUint64Ptr(t *testing.T) {
	if got := nullInt64ToUint64Ptr(sql.NullInt64{Valid: false}); got != nil {
		t.Fatalf("NULL 应转成 nil，实际 %v", *got)
	}
	if got := nullInt64ToUint64Ptr(sql.NullInt64{Int64: 0, Valid: true}); got != nil {
		t.Fatalf("0 应视为 NULL（0 不是合法主键），实际 %v", *got)
	}
	if got := nullInt64ToUint64Ptr(sql.NullInt64{Int64: -5, Valid: true}); got != nil {
		t.Fatalf("负数应视为 NULL，实际 %v", *got)
	}
	got := nullInt64ToUint64Ptr(sql.NullInt64{Int64: 42, Valid: true})
	if got == nil || *got != 42 {
		t.Fatalf("正常值应原样，实际 %v", got)
	}
}
