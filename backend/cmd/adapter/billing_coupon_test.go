package adapter

// billing 优惠券仓储的 sqlmock 单测。
//
// # 为什么必须执行 SQL 而不是比对字符串
//
// 适配器把 sqlc 生成物的行转成领域模型，有多处「列集与扫描目标一一对应」
// 的映射，以及三类靠字符串断言抓不到的静默错乱：
//
//  1. **列序漂移**：`claimed_count` 与 `used_count` 挨着且都是 int64，
//     换序后查询"成功"但计数全错；
//  2. **参数顺序漂移**：`WHERE id = ? AND user_id = ?` 写反 → 越权读到
//     他人持券（最坏情况：不报错，返回别人的券）；
//  3. **过滤条件丢失**：漏掉 `deleted_at IS NULL` → 已删券重新出现在会员端；
//     漏掉 `uk_coupon_user` 的 user_id 条件 → 重复领取判定失效。
//
// 用 sqlmock 的 `WithArgs` + `NewRows` 把「语句形状 + 参数顺序 + 扫描目标」
// 三者一起钉死。
//
// # 覆盖的重点
//
//   - 所有读取都带 `deleted_at IS NULL`（唯一例外：券码查重，物理唯一键）
//   - `LockByID` 必须含 `FOR UPDATE`（否则行锁不生效，总量上限会被并发击穿）
//   - 领取写入口带 `receive_type='claim'`、`status=1`
//   - 1062 → `billing.ErrCouponAlreadyClaimed` / `ErrCouponCodeTaken`
//   - 无行时返回领域哨兵错误，而不是 sql.ErrNoRows
//   - 零值适配器返回具名错误而不是 panic

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/go-sql-driver/mysql"

	"caiwu/reconstruction/internal/billing"
)

// couponJSON 把 ID 列表编码成数据库列的形态（nil → SQL NULL）。
func couponJSON(ids ...uint64) any {
	if len(ids) == 0 {
		return nil
	}
	b, err := json.Marshal(ids)
	if err != nil {
		panic(err)
	}
	return json.RawMessage(b)
}

// couponRowColumns 是券模板读列集（含两个聚合计数）。
//
// 两个计数刻意取不同值（7 / 3）：列序漂移时断言当场失败，
// 而不是「看起来对但其实是邻居的值」。
func couponRowColumns() []string {
	return []string{
		"id", "name", "code", "distribution_type", "discount_type",
		"discount_value_cents", "discount_percent_bp",
		"min_amount_cents", "max_discount_amount_cents",
		"product_ids", "total_usage_limit", "per_user_limit",
		"status", "starts_at", "expires_at", "created_at",
		"claimed_count", "used_count",
	}
}

// couponRowValues 返回一行券模板。
func couponRowValues() []driver.Value {
	return []driver.Value{
		uint64(42), "立减 5 元", "CPNABCDEFGHJK", "public", "fixed",
		int64(500), nil,
		int64(1000), nil,
		couponJSON(9, 12), int32(100), nil,
		int8(1), testTime.Add(-24 * time.Hour), testTime.Add(24 * time.Hour), testTime,
		int64(7), int64(3),
	}
}

// ownedRowColumns 是持券读列集。
func ownedRowColumns() []string {
	return []string{
		"id", "coupon_id", "user_id", "user_status", "claimed_at", "used_at",
		"name", "discount_type", "discount_value_cents", "discount_percent_bp",
		"coupon_status", "starts_at", "expires_at",
	}
}

// ownedRowValues 返回一行持券。
func ownedRowValues() []driver.Value {
	return []driver.Value{
		uint64(99), uint64(42), uint64(508), int8(1), testTime, nil,
		"立减 5 元", "fixed", int64(500), nil,
		int8(1), testTime.Add(-24 * time.Hour), testTime.Add(24 * time.Hour),
	}
}

// newCouponMockRepo 用 sqlmock 池构造适配器。
func newCouponMockRepo(t *testing.T, db *sql.DB) *BillingCouponRepo {
	t.Helper()
	repo, err := NewBillingCouponRepo(db)
	if err != nil {
		t.Fatalf("NewBillingCouponRepo: %v", err)
	}
	return repo
}

// ─────────────────────────────────────────────────────────────
// 构造与 fail-closed
// ─────────────────────────────────────────────────────────────

// TestCouponRepoRejectsNilDB 构造函数必须拒绝 nil DB。
func TestCouponRepoRejectsNilDB(t *testing.T) {
	if _, err := NewBillingCouponRepo(nil); err == nil {
		t.Fatal("nil DB 应拒绝构造优惠券仓储")
	}
}

// TestCouponRepoZeroValueReturnsError 零值适配器报错而不是 panic。
func TestCouponRepoZeroValueReturnsError(t *testing.T) {
	ctx := context.Background()
	repo := &BillingCouponRepo{}
	if _, err := repo.Get(ctx, 1); !errors.Is(err, errCouponRepoNotReady) {
		t.Fatalf("Get 应返回未初始化错误，实际 %v", err)
	}
	if _, _, err := repo.List(ctx, billing.CouponFilter{}, 10, 0); !errors.Is(err, errCouponRepoNotReady) {
		t.Fatalf("List 应返回未初始化错误，实际 %v", err)
	}
	if _, err := repo.LockByID(ctx, 1); !errors.Is(err, errCouponRepoNotReady) {
		t.Fatalf("LockByID 应返回未初始化错误，实际 %v", err)
	}
	if _, err := repo.ListPublicClaimable(ctx, 508, time.Time{}, 10); !errors.Is(err, errCouponRepoNotReady) {
		t.Fatalf("ListPublicClaimable 应返回未初始化错误，实际 %v", err)
	}
}

// ─────────────────────────────────────────────────────────────
// Get
// ─────────────────────────────────────────────────────────────

// TestSQLCouponGet 钉死列序、软删过滤与 scope 反推。
func TestSQLCouponGet(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newCouponMockRepo(t, db)

	mock.ExpectQuery("SELECT c.id, c.name, c.code, c.distribution_type, c.discount_type, c.discount_value_cents, c.discount_percent_bp, c.min_amount_cents, c.max_discount_amount_cents, c.product_ids, c.total_usage_limit, c.per_user_limit, c.status, c.starts_at, c.expires_at, c.created_at, CAST((SELECT COUNT(*) FROM billing_user_coupons AS uc WHERE uc.coupon_id = c.id) AS SIGNED) AS claimed_count, CAST((SELECT COUNT(*) FROM billing_user_coupons AS uc WHERE uc.coupon_id = c.id AND uc.status = 2) AS SIGNED) AS used_count FROM billing_coupons AS c WHERE c.id = ? AND c.deleted_at IS NULL").
		WithArgs(uint64(42)).
		WillReturnRows(sqlmock.NewRows(couponRowColumns()).AddRow(couponRowValues()...))

	tpl, err := repo.Get(context.Background(), 42)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if tpl.ID != 42 || tpl.Code != "CPNABCDEFGHJK" || tpl.DiscountValueCents != 500 {
		t.Fatalf("字段映射错误：%+v", tpl)
	}
	// 两个计数必须来自各自的列（7 = 领取总数，3 = 已使用）。
	if tpl.ClaimedCount != 7 || tpl.UsedCount != 3 {
		t.Fatalf("聚合计数错位：claimed=%d used=%d（期望 7/3）", tpl.ClaimedCount, tpl.UsedCount)
	}
	// product_ids 非空 → scope=product。
	if tpl.Scope != billing.CouponScopeProduct || len(tpl.ProductIDs) != 2 {
		t.Fatalf("scope 反推错误：scope=%q ids=%v", tpl.Scope, tpl.ProductIDs)
	}
	mustMet(t, mock)
}

// TestSQLCouponGetNotFound 无行 → 领域哨兵。
func TestSQLCouponGetNotFound(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newCouponMockRepo(t, db)

	mock.ExpectQuery("FROM billing_coupons AS c WHERE c.id = ? AND c.deleted_at IS NULL").
		WithArgs(uint64(404)).
		WillReturnRows(sqlmock.NewRows(couponRowColumns()))

	if _, err := repo.Get(context.Background(), 404); !errors.Is(err, billing.ErrCouponNotFound) {
		t.Fatalf("期望 ErrCouponNotFound，实际 %v", err)
	}
	mustMet(t, mock)
}

// ─────────────────────────────────────────────────────────────
// List
// ─────────────────────────────────────────────────────────────

// TestSQLCouponListCountOnly limit=0 时只查计数、不取行。
func TestSQLCouponListCountOnly(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newCouponMockRepo(t, db)

	// 14 个参数：kw、pattern×3、mode×5、now×5。
	mock.ExpectQuery("SELECT COUNT(*) FROM billing_coupons AS c WHERE c.deleted_at IS NULL").
		WithArgs("", "", "", "", "", "", "", sqlmock.AnyArg(), "", sqlmock.AnyArg(), sqlmock.AnyArg(), "", sqlmock.AnyArg(), sqlmock.AnyArg()).
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(int64(12)))

	items, total, err := repo.List(context.Background(), billing.CouponFilter{}, 0, 0)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if total != 12 || items != nil {
		t.Fatalf("期望 total=12 且无行，实际 total=%d items=%v", total, items)
	}
	mustMet(t, mock)
}

// TestSQLCouponListWithRows 列表与计数两次查询，WHERE 必须逐字一致（参数顺序钉死）。
func TestSQLCouponListWithRows(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newCouponMockRepo(t, db)

	paused := billing.CouponStatusPaused
	f := billing.CouponFilter{Keyword: "立减", Status: &paused}

	// 参数形状：kw、pattern×3、mode×5、now×5（共 14 个）。
	args := func() []driver.Value {
		return []driver.Value{
			"立减", "%立减%", "%立减%", "%立减%",
			"paused", "paused", "paused", sqlmock.AnyArg(),
			"paused", sqlmock.AnyArg(), sqlmock.AnyArg(),
			"paused", sqlmock.AnyArg(), sqlmock.AnyArg(),
		}
	}
	mock.ExpectQuery("SELECT COUNT(*) FROM billing_coupons AS c WHERE c.deleted_at IS NULL AND (? = '' OR c.name LIKE ? ESCAPE '!' OR c.description LIKE CAST(? AS CHAR) ESCAPE '!' OR c.code LIKE ? ESCAPE '!') AND (? = '' OR (? = 'paused' AND c.status = 0)").
		WithArgs(args()...).
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(int64(1)))

	listArgs := append(args(), int32(20), int32(0))
	mock.ExpectQuery("SELECT c.id, c.name, c.code, c.distribution_type, c.discount_type, c.discount_value_cents, c.discount_percent_bp, c.min_amount_cents, c.max_discount_amount_cents, c.product_ids, c.total_usage_limit, c.per_user_limit, c.status, c.starts_at, c.expires_at, c.created_at, CAST((SELECT COUNT(*) FROM billing_user_coupons AS uc WHERE uc.coupon_id = c.id) AS SIGNED) AS claimed_count, CAST((SELECT COUNT(*) FROM billing_user_coupons AS uc WHERE uc.coupon_id = c.id AND uc.status = 2) AS SIGNED) AS used_count FROM billing_coupons AS c WHERE c.deleted_at IS NULL").
		WithArgs(listArgs...).
		WillReturnRows(sqlmock.NewRows(couponRowColumns()).AddRow(couponRowValues()...))

	items, total, err := repo.List(context.Background(), f, 20, 0)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if total != 1 || len(items) != 1 || items[0].ID != 42 {
		t.Fatalf("结果错误：total=%d items=%+v", total, items)
	}
	mustMet(t, mock)
}

// ─────────────────────────────────────────────────────────────
// 写入
// ─────────────────────────────────────────────────────────────

// TestSQLCouponInsert 新建：列集、默认值（public / status=1 / per_user_limit NULL）
// 与参数顺序。
func TestSQLCouponInsert(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newCouponMockRepo(t, db)

	d := billing.CouponDraft{
		Name:         "九折券",
		Scope:        billing.CouponScopeProduct,
		ScopeIDs:     []uint64{9},
		DiscountType: "percentage",
		ValuePercentBp: func() *int32 {
			v := int32(9000)
			return &v
		}(),
		MinAmountCents: 1000,
	}

	mock.ExpectExec("INSERT INTO billing_coupons (name, code, distribution_type, discount_type, discount_value_cents, discount_percent_bp, min_amount_cents, max_discount_amount_cents, product_ids, total_usage_limit, per_user_limit, status, starts_at, expires_at, operator_name, trace_id) VALUES (?, ?, 'public', ?, ?, ?, ?, ?, ?, ?, NULL, 1, ?, ?, ?, ?)").
		WithArgs("九折券", "CPNTEST0001", "percentage", int64(0), int32(9000),
			int64(1000), nil, couponJSON(9), nil, nil, nil, "admin", nil).
		WillReturnResult(sqlmock.NewResult(7, 1))

	id, err := repo.InsertCoupon(context.Background(), d, "CPNTEST0001", "admin", "")
	if err != nil {
		t.Fatalf("InsertCoupon: %v", err)
	}
	if id != 7 {
		t.Fatalf("期望新 ID 7，实际 %d", id)
	}
	mustMet(t, mock)
}

// TestSQLCouponInsertDuplicateCode 1062 → ErrCouponCodeTaken（不带驱动原文）。
func TestSQLCouponInsertDuplicateCode(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newCouponMockRepo(t, db)

	mock.ExpectExec("INSERT INTO billing_coupons").
		WillReturnError(&mysql.MySQLError{Number: 1062, Message: "Duplicate entry 'CPNXXX' for key 'uk_code'"})

	d := billing.CouponDraft{Name: "券", Scope: billing.CouponScopeAll, DiscountType: "fixed", ValueCents: 100}
	_, err := repo.InsertCoupon(context.Background(), d, "CPNXXX", "admin", "")
	if !errors.Is(err, billing.ErrCouponCodeTaken) {
		t.Fatalf("期望 ErrCouponCodeTaken，实际 %v", err)
	}
	// 错误文本不得携带驱动原文（含券码/用户输入）。
	if strings.Contains(err.Error(), "Duplicate entry") {
		t.Fatalf("错误文本泄露了驱动原文：%v", err)
	}
	mustMet(t, mock)
}

// TestSQLCouponUpdateNotFound 0 行受影响且回读确认不存在 → 404 哨兵。
func TestSQLCouponUpdateNotFound(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newCouponMockRepo(t, db)

	d := billing.CouponDraft{Name: "券", Scope: billing.CouponScopeAll, DiscountType: "fixed", ValueCents: 100}
	mock.ExpectExec("UPDATE billing_coupons SET name = ?").
		WillReturnResult(sqlmock.NewResult(0, 0))
	// 回读确认存在性
	mock.ExpectQuery("FROM billing_coupons AS c WHERE c.id = ? AND c.deleted_at IS NULL").
		WithArgs(uint64(404)).
		WillReturnRows(sqlmock.NewRows(couponRowColumns()))

	if err := repo.Update(context.Background(), 404, d, "admin", ""); !errors.Is(err, billing.ErrCouponNotFound) {
		t.Fatalf("期望 ErrCouponNotFound，实际 %v", err)
	}
	mustMet(t, mock)
}

// TestSQLCouponUpdateStatusKeepsExpiry 启用/停用传 nil 时不得清空有效期。
func TestSQLCouponUpdateStatusKeepsExpiry(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newCouponMockRepo(t, db)

	mock.ExpectExec("UPDATE billing_coupons SET status = ?, expires_at = COALESCE(?, expires_at), operator_name = ?, trace_id = ?, updated_at = CURRENT_TIMESTAMP(3) WHERE id = ? AND deleted_at IS NULL").
		WithArgs(int8(0), nil, "admin", nil, uint64(7)).
		WillReturnResult(sqlmock.NewResult(0, 1))

	if err := repo.UpdateStatus(context.Background(), 7, 0, nil, "admin", ""); err != nil {
		t.Fatalf("UpdateStatus: %v", err)
	}
	mustMet(t, mock)
}

// ─────────────────────────────────────────────────────────────
// 领取链路
// ─────────────────────────────────────────────────────────────

// TestSQLLockCouponHasForUpdate 行锁语句必须含 FOR UPDATE 与资格列。
func TestSQLLockCouponHasForUpdate(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newCouponMockRepo(t, db)

	cols := []string{
		"id", "name", "code", "distribution_type", "discount_type",
		"discount_value_cents", "discount_percent_bp",
		"min_amount_cents", "max_discount_amount_cents",
		"product_ids", "requires_product_ids", "only_old_client",
		"total_usage_limit", "per_user_limit",
		"status", "starts_at", "expires_at", "created_at",
	}
	row := []driver.Value{
		uint64(42), "立减 5 元", "CPNABCDEFGHJK", "public", "fixed",
		int64(500), nil,
		int64(0), nil,
		nil, couponJSON(5, 6), uint8(1),
		int32(100), nil,
		int8(1), nil, nil, testTime,
	}
	mock.ExpectQuery("SELECT c.id, c.name, c.code, c.distribution_type, c.discount_type, c.discount_value_cents, c.discount_percent_bp, c.min_amount_cents, c.max_discount_amount_cents, c.product_ids, c.requires_product_ids, c.only_old_client, c.total_usage_limit, c.per_user_limit, c.status, c.starts_at, c.expires_at, c.created_at FROM billing_coupons AS c WHERE c.id = ? AND c.deleted_at IS NULL FOR UPDATE").
		WithArgs(uint64(42)).
		WillReturnRows(sqlmock.NewRows(cols).AddRow(row...))

	tpl, err := repo.LockByID(context.Background(), 42)
	if err != nil {
		t.Fatalf("LockByID: %v", err)
	}
	if !tpl.OnlyOldClient {
		t.Fatal("only_old_client=1 应映射为 true")
	}
	if len(tpl.RequiresProductIDs) != 2 || tpl.RequiresProductIDs[0] != 5 {
		t.Fatalf("requires_product_ids 映射错误：%v", tpl.RequiresProductIDs)
	}
	if tpl.DistributionType != "public" {
		t.Fatalf("distribution_type 未映射：%q", tpl.DistributionType)
	}
	mustMet(t, mock)
}

// TestSQLInsertUserCoupon 领取写入：receive_type='claim'、status=1、参数顺序。
func TestSQLInsertUserCoupon(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newCouponMockRepo(t, db)

	mock.ExpectExec("INSERT INTO billing_user_coupons (coupon_id, user_id, receive_type, status, claimed_at, created_at, updated_at) VALUES (?, ?, 'claim', 1, ?, CURRENT_TIMESTAMP(3), CURRENT_TIMESTAMP(3))").
		WithArgs(uint64(42), uint64(508), testTime).
		WillReturnResult(sqlmock.NewResult(99, 1))

	id, err := repo.InsertUserCoupon(context.Background(), 42, 508, testTime)
	if err != nil {
		t.Fatalf("InsertUserCoupon: %v", err)
	}
	if id != 99 {
		t.Fatalf("期望持券 ID 99，实际 %d", id)
	}
	mustMet(t, mock)
}

// TestSQLInsertUserCouponDuplicate 1062 → ErrCouponAlreadyClaimed。
func TestSQLInsertUserCouponDuplicate(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newCouponMockRepo(t, db)

	mock.ExpectExec("INSERT INTO billing_user_coupons").
		WillReturnError(&mysql.MySQLError{Number: 1062, Message: "Duplicate entry '42-508' for key 'uk_coupon_user'"})

	_, err := repo.InsertUserCoupon(context.Background(), 42, 508, testTime)
	if !errors.Is(err, billing.ErrCouponAlreadyClaimed) {
		t.Fatalf("期望 ErrCouponAlreadyClaimed，实际 %v", err)
	}
	if strings.Contains(err.Error(), "Duplicate entry") {
		t.Fatalf("错误文本泄露了驱动原文：%v", err)
	}
	mustMet(t, mock)
}

// TestSQLUserHasPaidInvoice 老客判定的状态与类型集合必须与旧系统一致。
func TestSQLUserHasPaidInvoice(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newCouponMockRepo(t, db)

	mock.ExpectQuery("SELECT EXISTS ( SELECT 1 FROM billing_invoices WHERE user_id = ? AND type IN ('new', 'renew') AND status IN ('paid', 'refunded') )").
		WithArgs(uint64(508)).
		WillReturnRows(sqlmock.NewRows([]string{"placed"}).AddRow(true))

	placed, err := repo.UserHasPaidInvoice(context.Background(), 508)
	if err != nil || !placed {
		t.Fatalf("期望 placed=true，实际 %v / %v", placed, err)
	}
	mustMet(t, mock)
}

// TestSQLUserHoldsAnyProduct IN 列表按数量展开占位符、值全走参数。
func TestSQLUserHoldsAnyProduct(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newCouponMockRepo(t, db)

	mock.ExpectQuery("SELECT EXISTS ( SELECT 1 FROM catalog_services WHERE user_id = ? AND product_id IN (?,?) AND status = 1 )").
		WithArgs(uint64(508), uint64(5), uint64(6)).
		WillReturnRows(sqlmock.NewRows([]string{"holds"}).AddRow(true))

	holds, err := repo.UserHoldsAnyProduct(context.Background(), 508, []uint64{5, 6})
	if err != nil || !holds {
		t.Fatalf("期望 holds=true，实际 %v / %v", holds, err)
	}
	mustMet(t, mock)
}

// TestSQLUserHoldsAnyProductEmptyList 空列表直接 false，不查库。
func TestSQLUserHoldsAnyProductEmptyList(t *testing.T) {
	db, _ := newMockDB(t)
	repo := newCouponMockRepo(t, db)
	holds, err := repo.UserHoldsAnyProduct(context.Background(), 508, nil)
	if err != nil || holds {
		t.Fatalf("空列表应直接 false，实际 %v / %v", holds, err)
	}
}

// ─────────────────────────────────────────────────────────────
// 客户端读取
// ─────────────────────────────────────────────────────────────

// TestSQLListOwnedCoupons 持券列表：JOIN 软删过滤、参数顺序、列序与状态映射。
func TestSQLListOwnedCoupons(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newCouponMockRepo(t, db)

	available := billing.UserCouponAvailable
	f := billing.OwnedCouponFilter{Status: &available}

	mock.ExpectQuery("SELECT COUNT(*) FROM billing_user_coupons AS uc JOIN billing_coupons AS c ON c.id = uc.coupon_id AND c.deleted_at IS NULL WHERE uc.user_id = ? AND (? = '' OR (? = 'used' AND uc.status = 2)").
		WithArgs(uint64(508), "available", "available", "available", sqlmock.AnyArg(), sqlmock.AnyArg(), "available", sqlmock.AnyArg(), sqlmock.AnyArg()).
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(int64(1)))

	mock.ExpectQuery("SELECT uc.id, uc.coupon_id, uc.user_id, uc.status AS user_status, uc.claimed_at, uc.used_at, c.name, c.discount_type, c.discount_value_cents, c.discount_percent_bp, c.status AS coupon_status, c.starts_at, c.expires_at FROM billing_user_coupons AS uc JOIN billing_coupons AS c ON c.id = uc.coupon_id AND c.deleted_at IS NULL").
		WithArgs(uint64(508), "available", "available", "available", sqlmock.AnyArg(), sqlmock.AnyArg(), "available", sqlmock.AnyArg(), sqlmock.AnyArg(), int32(20), int32(0)).
		WillReturnRows(sqlmock.NewRows(ownedRowColumns()).AddRow(ownedRowValues()...))

	items, total, err := repo.ListOwned(context.Background(), 508, f, 20, 0)
	if err != nil {
		t.Fatalf("ListOwned: %v", err)
	}
	if total != 1 || len(items) != 1 {
		t.Fatalf("结果错误：total=%d items=%+v", total, items)
	}
	it := items[0]
	if it.ID != 99 || it.CouponID != 42 || it.UserID != 508 || it.Name != "立减 5 元" {
		t.Fatalf("字段映射错误：%+v", it)
	}
	if it.ClaimedAt == nil || !it.ClaimedAt.Equal(testTime) {
		t.Fatalf("claimed_at 未映射：%v", it.ClaimedAt)
	}
	mustMet(t, mock)
}

// TestSQLGetOwnedCoupon 单条持券必须带 user_id（越权行不可见）。
func TestSQLGetOwnedCoupon(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newCouponMockRepo(t, db)

	mock.ExpectQuery("SELECT uc.id, uc.coupon_id, uc.user_id, uc.status AS user_status, uc.claimed_at, uc.used_at, c.name, c.discount_type, c.discount_value_cents, c.discount_percent_bp, c.status AS coupon_status, c.starts_at, c.expires_at FROM billing_user_coupons AS uc JOIN billing_coupons AS c ON c.id = uc.coupon_id WHERE uc.id = ? AND uc.user_id = ?").
		WithArgs(uint64(99), uint64(508)).
		WillReturnRows(sqlmock.NewRows(ownedRowColumns()).AddRow(ownedRowValues()...))

	uc, err := repo.GetOwned(context.Background(), 99, 508)
	if err != nil {
		t.Fatalf("GetOwned: %v", err)
	}
	if uc.ID != 99 {
		t.Fatalf("期望 99，实际 %d", uc.ID)
	}
	mustMet(t, mock)
}

// TestSQLGetOwnedCouponNotFound 无行 → ErrUserCouponNotFound。
func TestSQLGetOwnedCouponNotFound(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newCouponMockRepo(t, db)

	mock.ExpectQuery("WHERE uc.id = ? AND uc.user_id = ?").
		WithArgs(uint64(99), uint64(999)).
		WillReturnRows(sqlmock.NewRows(ownedRowColumns()))

	if _, err := repo.GetOwned(context.Background(), 99, 999); !errors.Is(err, billing.ErrUserCouponNotFound) {
		t.Fatalf("期望 ErrUserCouponNotFound，实际 %v", err)
	}
	mustMet(t, mock)
}

// TestSQLListPublicClaimable 公开可领：只取启用 + 窗口内 + 未领过 + 未超总量。
func TestSQLListPublicClaimable(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newCouponMockRepo(t, db)

	mock.ExpectQuery("FROM billing_coupons AS c WHERE c.deleted_at IS NULL AND c.distribution_type = 'public' AND c.status = 1 AND (c.starts_at IS NULL OR c.starts_at <= ?) AND (c.expires_at IS NULL OR c.expires_at >= ?) AND (c.total_usage_limit IS NULL OR c.total_usage_limit = 0 OR (SELECT COUNT(*) FROM billing_user_coupons AS uc WHERE uc.coupon_id = c.id) < c.total_usage_limit) AND NOT EXISTS (SELECT 1 FROM billing_user_coupons AS uc WHERE uc.coupon_id = c.id AND uc.user_id = ?) ORDER BY c.sort_order DESC, c.id DESC LIMIT ?").
		WithArgs(sqlmock.AnyArg(), sqlmock.AnyArg(), uint64(508), int32(200)).
		WillReturnRows(sqlmock.NewRows(couponRowColumns()).AddRow(couponRowValues()...))

	items, err := repo.ListPublicClaimable(context.Background(), 508, time.Time{}, 200)
	if err != nil {
		t.Fatalf("ListPublicClaimable: %v", err)
	}
	if len(items) != 1 || items[0].ID != 42 {
		t.Fatalf("结果错误：%+v", items)
	}
	mustMet(t, mock)
}

// TestCouponDecodeIDJSONRejectsGarbage 非法 JSON 必须报错（不得静默当空）。
//
// 静默当空会让「需持有指定产品」的券对所有人开放，是**多发优惠**级别的错误。
func TestCouponDecodeIDJSONRejectsGarbage(t *testing.T) {
	raw := json.RawMessage(`{"not":"an array"}`)
	if _, err := decodeIDJSON(&raw, "requires_product_ids"); err == nil {
		t.Fatal("非法 JSON 应报错")
	}
	var nilRaw *json.RawMessage
	ids, err := decodeIDJSON(nilRaw, "product_ids")
	if err != nil || ids != nil {
		t.Fatalf("NULL 列应返回 nil 且无错，实际 %v / %v", ids, err)
	}
}

// TestCouponEscapeLike 关键字里的通配符必须被转义（防 LIKE 注入式放大匹配）。
func TestCouponEscapeLike(t *testing.T) {
	got := escapeLike("50%_off!")
	want := "50!%!_off!!"
	if got != want {
		t.Fatalf("escapeLike = %q，期望 %q", got, want)
	}
	// couponAdminArgs 必须把关键字包成 %...%（并已转义）。
	args := couponAdminArgs(billing.CouponFilter{Keyword: "50%_off!"})
	if len(args) < 2 {
		t.Fatalf("couponAdminArgs 参数过少：%v", args)
	}
	if args[1] != "%50!%!_off!!%" {
		t.Fatalf("pattern = %q", args[1])
	}
}

// TestCouponWherePlaceholderCount 占位符个数必须与参数个数一致。
//
// **这是本文件最重要的一条**：MySQL 在参数个数不符时会**拒绝执行整条语句**
// （`expected 14 arguments, got 13`），端点整体 500。而这恰好是最容易
// 在重构时漏掉、且 sqlmock 只要期望值也写错就完全测不出来的错误
// （本批就真实发生过一次：管理端列表少传一个 `now`）。
//
// 断言方式是「数 SQL 里的 `?`」对「数参数切片长度」，两侧独立计算。
func TestCouponWherePlaceholderCount(t *testing.T) {
	countPlaceholders := func(s string) int {
		n := 0
		inQuote := false
		for _, c := range s {
			switch {
			case c == '\'':
				inQuote = !inQuote
			case c == '?' && !inQuote:
				n++
			}
		}
		return n
	}

	cases := []struct {
		name string
		sql  string
		args []any
	}{
		{
			name: "couponAdminWhere",
			sql:  couponAdminWhere,
			args: couponAdminArgs(billing.CouponFilter{}),
		},
		{
			name: "couponAdminWhere 带关键字与状态",
			sql:  couponAdminWhere,
			args: couponAdminArgs(billing.CouponFilter{
				Keyword: "立减",
				Status:  func() *billing.CouponStatus { s := billing.CouponStatusPaused; return &s }(),
				Now:     testTime,
			}),
		},
		{
			name: "ownedCouponWhere",
			sql:  ownedCouponWhere,
			args: ownedCouponArgs(508, billing.OwnedCouponFilter{}),
		},
		{
			name: "ownedCouponWhere 带状态",
			sql:  ownedCouponWhere,
			args: ownedCouponArgs(508, billing.OwnedCouponFilter{
				Status: func() *billing.UserCouponStatus { s := billing.UserCouponAvailable; return &s }(),
				Now:    testTime,
			}),
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			want := countPlaceholders(tc.sql)
			if got := len(tc.args); got != want {
				t.Fatalf("占位符 %d 个，参数 %d 个（漏传会让 MySQL 拒绝整条语句）", want, got)
			}
		})
	}
}

// 确保 time 被使用（testTime 来自 sqlmock_test.go）。
var _ = time.Now
