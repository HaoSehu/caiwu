package adapter

// 推荐提现（管理端审批队列）只读适配器的 sqlmock 单测。
//
// # 断言重心
//
// 「SQL 文本 + 参数顺序 + 扫描目标」三者一起钉死（repository.md 的测试要求），
// 另加三条本文件专属的红线：
//
//  1. **status 参数是 DB 序号**：契约 rejected 必须变成 SQL 参数 2（不是 1）；
//  2. **列表与计数的过滤条件一致**：两边的 status 参数必须相同，否则
//     「列表 1 页、总数 5 页」；
//  3. **脱敏只有一份实现**：method=balance 不展示账号，alipay 走
//     identity.MaskAccount；原始账号字符串不得出现在任何字段里。
//
// # 与生成物的关系
//
// 本适配器调用 `db/gen/referral_withdrawals.sql.go` 的生成函数。
// ExpectQuery 用 fragmentMatcher（见 sqlmock_test.go）做空白归一后的子串匹配：
// 钉的是列集与 WHERE/ORDER BY 形状，而不是缩进与注释。

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"

	"caiwu/reconstruction/internal/finance"
)

// ─────────────────────────────────────────────────────────────
// 夹具
// ─────────────────────────────────────────────────────────────

// newReferralWithdrawalRepo 用 sqlmock 连接池构造适配器。
func newReferralWithdrawalRepo(t *testing.T, db *sql.DB) *FinanceReferralWithdrawalRepo {
	t.Helper()
	r, err := NewFinanceReferralWithdrawalRepo(db)
	if err != nil {
		t.Fatalf("NewFinanceReferralWithdrawalRepo: %v", err)
	}
	return r
}

// rwRowColumns 是提现列表查询的列名（顺序与 SELECT 一致）。
func rwRowColumns() []string {
	return []string{
		"id", "user_id", "amount_cents", "method", "account_no", "status",
		"payment_no", "remark", "operator", "paid_at", "processed_at", "created_at",
	}
}

// rwRowValues 返回一行提现值。
//
// 各列刻意取互不相同的值（id=901、user_id=508、amount=12345、
// status=3 已打款、payment_no!=remark!=operator）：列序漂移时断言当场失败，
// 而不是「看起来对但其实是邻居的值」。
func rwRowValues() []driver.Value {
	return []driver.Value{
		uint64(901), uint64(508), int64(12345), "alipay", "alice@example.com", int8(3),
		"202611200001", "打款备注", "ops",
		testTime, testTime, testTime,
	}
}

// ─────────────────────────────────────────────────────────────
// List
// ─────────────────────────────────────────────────────────────

// TestReferralWithdrawalRepoListWithStatus 带状态过滤的分页查询。
func TestReferralWithdrawalRepoListWithStatus(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newReferralWithdrawalRepo(t, db)

	// 列集 + ORDER BY（待审优先 + 时间倒序 + id 兜底）必须逐字出现在语句里。
	mock.ExpectQuery(`
SELECT id, user_id, amount_cents, method, account_no, status,
       payment_no, remark, operator, paid_at, processed_at, created_at
FROM referral_referral_withdrawals
WHERE status = COALESCE(?, status)
ORDER BY CASE WHEN status = 0 THEN 0 ELSE 1 END, created_at DESC, id DESC
LIMIT ? OFFSET ?`).
		WithArgs(int16(2), int32(20), int32(40)).
		WillReturnRows(sqlmock.NewRows(rwRowColumns()).AddRow(rwRowValues()...))

	// 计数：WHERE 必须与列表一致（同样的 COALESCE + status 参数）。
	mock.ExpectQuery(`
SELECT COUNT(*)
FROM referral_referral_withdrawals
WHERE status = COALESCE(?, status)`).
		WithArgs(int16(2)).
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(int64(77)))

	statusDB := int8(2) // = rejected
	items, total, err := repo.List(context.Background(), &statusDB, 20, 40)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	mustMet(t, mock)

	if total != 77 {
		t.Fatalf("total = %d，期望 77", total)
	}
	if len(items) != 1 {
		t.Fatalf("items 长度 = %d", len(items))
	}
	got := items[0]
	if got.ID != 901 || got.UserID != 508 {
		t.Fatalf("id/user_id = %d/%d", got.ID, got.UserID)
	}
	if got.AmountCents != 12345 {
		t.Fatalf("amount_cents = %d（金额必须原样是分）", got.AmountCents)
	}
	if got.Method != "alipay" {
		t.Fatalf("method = %q", got.Method)
	}
	// 状态：DB 3 → 契约 paid（不是 rejected！）
	if got.Status != finance.WithdrawalStatusPaid {
		t.Fatalf("status = %q，期望 %q（DB 3 = 已打款）", got.Status, finance.WithdrawalStatusPaid)
	}
	if got.VoucherNo != "202611200001" {
		t.Fatalf("voucher_no = %q", got.VoucherNo)
	}
	if got.RejectReason != "打款备注" {
		t.Fatalf("reject_reason = %q（应来自 remark）", got.RejectReason)
	}
	if got.ReviewerName != "ops" {
		t.Fatalf("reviewer_name = %q（应来自 operator）", got.ReviewerName)
	}
	if got.PaidAt == nil || !got.PaidAt.Equal(testTime) {
		t.Fatalf("paid_at = %v", got.PaidAt)
	}
	// 脱敏：邮箱形态 → identity.MaskAccount；原始账号不得出现。
	if got.AlipayAccountMasked != "al***@example.com" {
		t.Fatalf("alipay_account_masked = %q", got.AlipayAccountMasked)
	}
}

// TestReferralWithdrawalRepoListNoStatus 不带状态过滤时传 NULL（不是 0）。
func TestReferralWithdrawalRepoListNoStatus(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newReferralWithdrawalRepo(t, db)

	// 期望 nil：sqlmock 用 nil 匹配 SQL NULL。
	mock.ExpectQuery(`WHERE status = COALESCE(?, status)`).
		WithArgs(nil, int32(15), int32(0)).
		WillReturnRows(sqlmock.NewRows(rwRowColumns()))
	mock.ExpectQuery(`SELECT COUNT(*)`).
		WithArgs(nil).
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(int64(0)))

	items, total, err := repo.List(context.Background(), nil, 15, 0)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	mustMet(t, mock)
	if total != 0 || len(items) != 0 {
		t.Fatalf("total/len = %d/%d", total, len(items))
	}
}

// TestReferralWithdrawalRepoListStatusParamIsDBValue 契约 rejected 必须传 DB 2。
//
// 这条是**契约序号 vs DB 序号**互换的守护：若有人把契约枚举的序号
// （rejected 在枚举里排第 4、DB 是 2）直接传下来，这里会失败。
func TestReferralWithdrawalRepoListStatusParamIsDBValue(t *testing.T) {
	for _, c := range []struct {
		api    string
		wantDB int8
	}{
		{finance.WithdrawalStatusPending, 0},
		{finance.WithdrawalStatusApproved, 1},
		{finance.WithdrawalStatusRejected, 2},
		{finance.WithdrawalStatusPaid, 3},
		{finance.WithdrawalStatusFailed, 4},
	} {
		db, mock := newMockDB(t)
		repo := newReferralWithdrawalRepo(t, db)

		v, ok := finance.ReferralWithdrawalStatusDBValue(c.api)
		if !ok {
			t.Fatalf("%q 应能映射", c.api)
		}
		if v != c.wantDB {
			t.Fatalf("%q → %d，期望 %d", c.api, v, c.wantDB)
		}

		mock.ExpectQuery(`WHERE status = COALESCE(?, status)`).
			WithArgs(int16(c.wantDB), int32(20), int32(0)).
			WillReturnRows(sqlmock.NewRows(rwRowColumns()))
		mock.ExpectQuery(`SELECT COUNT(*)`).
			WithArgs(int16(c.wantDB)).
			WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(int64(0)))

		statusDB := v
		if _, _, err := repo.List(context.Background(), &statusDB, 20, 0); err != nil {
			t.Fatalf("%s: List: %v", c.api, err)
		}
		mustMet(t, mock)
	}
}

// TestReferralWithdrawalRepoListBalanceMethodHasNoAccount balance 方式不展示账号。
func TestReferralWithdrawalRepoListBalanceMethodHasNoAccount(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newReferralWithdrawalRepo(t, db)

	row := rwRowValues()
	row[3] = "balance"           // method
	row[4] = "alice@example.com" // 历史残留的账号
	row[5] = int8(0)             // pending
	row[6] = nil                 // payment_no NULL
	row[8] = nil                 // operator NULL
	row[9] = nil                 // paid_at NULL
	mock.ExpectQuery(`FROM referral_referral_withdrawals`).
		WithArgs(nil, int32(20), int32(0)).
		WillReturnRows(sqlmock.NewRows(rwRowColumns()).AddRow(row...))
	mock.ExpectQuery(`SELECT COUNT(*)`).
		WithArgs(nil).
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(int64(1)))

	items, _, err := repo.List(context.Background(), nil, 20, 0)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	mustMet(t, mock)

	if items[0].AlipayAccountMasked != "" {
		t.Fatalf("balance 方式不应展示账号，实际 %q", items[0].AlipayAccountMasked)
	}
	if items[0].Status != finance.WithdrawalStatusPending {
		t.Fatalf("status = %q，期望 pending", items[0].Status)
	}
	if items[0].PaidAt != nil {
		t.Fatalf("未打款时 paid_at 应为 nil，实际 %v", items[0].PaidAt)
	}
	if items[0].VoucherNo != "" || items[0].ReviewerName != "" {
		t.Fatalf("NULL 应映射为空串: voucher=%q reviewer=%q", items[0].VoucherNo, items[0].ReviewerName)
	}
}

// TestReferralWithdrawalRepoListPhoneMask 纯数字账号走 MaskPhoneNumber。
func TestReferralWithdrawalRepoListPhoneMask(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newReferralWithdrawalRepo(t, db)

	row := rwRowValues()
	row[4] = "13800138000"
	mock.ExpectQuery(`FROM referral_referral_withdrawals`).
		WithArgs(nil, int32(20), int32(0)).
		WillReturnRows(sqlmock.NewRows(rwRowColumns()).AddRow(row...))
	mock.ExpectQuery(`SELECT COUNT(*)`).
		WithArgs(nil).
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(int64(1)))

	items, _, err := repo.List(context.Background(), nil, 20, 0)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	mustMet(t, mock)
	if items[0].AlipayAccountMasked != "138****8000" {
		t.Fatalf("alipay_account_masked = %q", items[0].AlipayAccountMasked)
	}
	if items[0].AlipayAccountMasked == "13800138000" {
		t.Fatal("原始手机号泄露到领域模型")
	}
}

// TestReferralWithdrawalRepoListQueryError 列表查询故障必须冒泡。
func TestReferralWithdrawalRepoListQueryError(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newReferralWithdrawalRepo(t, db)

	boom := errors.New("boom")
	mock.ExpectQuery(`FROM referral_referral_withdrawals`).
		WithArgs(nil, int32(20), int32(0)).
		WillReturnError(boom)

	items, total, err := repo.List(context.Background(), nil, 20, 0)
	if err == nil || !errors.Is(err, boom) {
		t.Fatalf("应返回包装后的查询错误，实际 %v", err)
	}
	if items != nil || total != 0 {
		t.Fatalf("故障时不得返回零值: items=%v total=%d", items, total)
	}
	mustMet(t, mock)
}

// TestReferralWithdrawalRepoCountError 计数故障必须冒泡（不能返回「列表对了、总数 0」）。
func TestReferralWithdrawalRepoCountError(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newReferralWithdrawalRepo(t, db)

	mock.ExpectQuery(`FROM referral_referral_withdrawals`).
		WithArgs(nil, int32(20), int32(0)).
		WillReturnRows(sqlmock.NewRows(rwRowColumns()).AddRow(rwRowValues()...))
	boom := errors.New("count boom")
	mock.ExpectQuery(`SELECT COUNT(*)`).WithArgs(nil).WillReturnError(boom)

	items, total, err := repo.List(context.Background(), nil, 20, 0)
	if err == nil || !errors.Is(err, boom) {
		t.Fatalf("应返回包装后的计数错误，实际 %v", err)
	}
	if items != nil || total != 0 {
		t.Fatalf("故障时不得返回零值: items=%v total=%d", items, total)
	}
	mustMet(t, mock)
}

// TestReferralWithdrawalRepoListRejectsBadLimit 零/负 limit 在发 SQL 前拒绝。
func TestReferralWithdrawalRepoListRejectsBadLimit(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newReferralWithdrawalRepo(t, db)

	for _, limit := range []int{0, -5} {
		if _, _, err := repo.List(context.Background(), nil, limit, 0); err == nil {
			t.Fatalf("limit=%d 应被拒", limit)
		}
	}
	// 没有任何 SQL 被发出。
	mustMet(t, mock)
}

// TestReferralWithdrawalRepoZeroValueFailsClosed 零值适配器不得 panic。
func TestReferralWithdrawalRepoZeroValueFailsClosed(t *testing.T) {
	var repo FinanceReferralWithdrawalRepo
	if _, _, err := repo.List(context.Background(), nil, 20, 0); err == nil {
		t.Fatal("零值适配器应返回错误而不是 panic 或零值结果")
	}
}

// TestReferralWithdrawalRepoConstructorRejectsNil nil DB 必须拒绝。
func TestReferralWithdrawalRepoConstructorRejectsNil(t *testing.T) {
	if _, err := NewFinanceReferralWithdrawalRepo(nil); err == nil {
		t.Fatal("nil DB 应被拒绝")
	}
}

// TestReferralWithdrawalQueryFileNeverSelectsAccountName 列裁剪守卫（静态）。
//
// `account_name` 是完整收款人姓名（PII），契约也没有该字段；
// `account_no` 允许进入 Go 内存但**只用于脱敏**。查询文件里一旦出现
// `account_name`，本条立即变红——这条比执行期断言更强，因为它不依赖
// 「有没有人真去调用那条语句」。
func TestReferralWithdrawalQueryFileNeverSelectsAccountName(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "db", "queries", "finance", "referral_withdrawals.sql"))
	if err != nil {
		t.Fatalf("读取查询文件失败: %v", err)
	}
	// 只检查 SELECT 段（注释里提到 account_name 是允许的，且注释说明了为什么裁掉它）。
	var selects strings.Builder
	for _, line := range strings.Split(string(raw), "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "--") || trimmed == "" {
			continue
		}
		selects.WriteString(line)
		selects.WriteString("\n")
	}
	sqlText := selects.String()

	if strings.Contains(sqlText, "account_name") {
		t.Fatal("提现查询不得 SELECT account_name（完整姓名是 PII，契约无该字段）")
	}
	// 必须取 account_no（脱敏来源），否则 alipay_account_masked 会恒为 null。
	if !strings.Contains(sqlText, "account_no") {
		t.Fatal("提现查询必须取 account_no（脱敏后作为 alipay_account_masked 输出）")
	}
	if !strings.Contains(sqlText, "CASE WHEN status = 0 THEN 0 ELSE 1 END") {
		t.Fatal("列表必须待审优先（与旧库 ReferralService::adminWithdrawalList 对齐）")
	}
}
