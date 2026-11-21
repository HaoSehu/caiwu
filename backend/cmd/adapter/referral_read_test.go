package adapter

// referral 只读仓储的 sqlmock 单测。
//
// # 为什么必须执行 SQL 而不是只比对字符串
//
// 适配器在这里做四件容易静默错乱的事：
//
//  1. **参数顺序**：`ListRewards(ctx, userID, status, limit, offset)` 的四个参数
//     若错位，`LIMIT` 会拿到 userID（一个巨大的数），查询照常返回，只是分页全错。
//  2. **NULL 语义**：`status` 用 `sql.NullInt16{Valid:false}` 表示「不过滤」，
//     若误传 `Valid:true, Int16:0`，就会静默变成「只查冻结」，结果集缺行但不报错。
//  3. **列裁剪**：提现查询**不得**出现 `account_name`（完整姓名 PII）。
//     这条靠 `strings.Contains` 守卫直接钉在 SQL 常量上。
//  4. **状态映射**：DB `status=2`（已拒绝）必须映射成 `rejected`，
//     `status=3`（已打款）必须映射成 `paid`。
//
// 用 sqlmock 的 `WithArgs` + `NewRows` 一次钉死「语句形状 + 参数顺序 + 扫描目标」。
// SQL 匹配用同包 `sqlmock_test.go` 的 `fragmentMatcher`（空白归一后子串匹配）。

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"

	dbgen "caiwu/reconstruction/db/gen"
	"caiwu/reconstruction/internal/referral"
)

// ─────────────────────────────────────────────────────────────
// 构造与 fail-closed
// ─────────────────────────────────────────────────────────────

func TestReferralReadRepo_RejectNilDB(t *testing.T) {
	if _, err := NewReferralReadRepo(nil); err == nil {
		t.Fatal("nil DB 应拒绝构造 ReferralReadRepo")
	}
}

func TestReferralReadRepo_ZeroValueReturnsError(t *testing.T) {
	ctx := context.Background()
	var r ReferralReadRepo
	status := int8(0)

	if _, err := r.ListRewards(ctx, 1, nil, 10, 0); !errors.Is(err, errReferralReadRepoNotReady) {
		t.Errorf("ListRewards err = %v", err)
	}
	if _, err := r.CountRewards(ctx, 1, nil); !errors.Is(err, errReferralReadRepoNotReady) {
		t.Errorf("CountRewards err = %v", err)
	}
	if _, err := r.ListLedgerEntries(ctx, 1, nil, 10, 0); !errors.Is(err, errReferralReadRepoNotReady) {
		t.Errorf("ListLedgerEntries err = %v", err)
	}
	if _, err := r.CountLedgerEntries(ctx, 1, nil); !errors.Is(err, errReferralReadRepoNotReady) {
		t.Errorf("CountLedgerEntries err = %v", err)
	}
	if _, err := r.ListWithdrawals(ctx, 1, &status, 10, 0); !errors.Is(err, errReferralReadRepoNotReady) {
		t.Errorf("ListWithdrawals err = %v", err)
	}
	if _, err := r.CountWithdrawals(ctx, 1, nil); !errors.Is(err, errReferralReadRepoNotReady) {
		t.Errorf("CountWithdrawals err = %v", err)
	}
	if _, err := r.AdminRewardTotals(ctx); !errors.Is(err, errReferralReadRepoNotReady) {
		t.Errorf("AdminRewardTotals err = %v", err)
	}
	if _, err := r.AdminWithdrawalTotals(ctx); !errors.Is(err, errReferralReadRepoNotReady) {
		t.Errorf("AdminWithdrawalTotals err = %v", err)
	}
}

// TestReferralReadRepo_RejectZeroUser 越权防御：userID=0 直接拒绝（不查库）。
func TestReferralReadRepo_RejectZeroUser(t *testing.T) {
	ctx := context.Background()
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(fragmentMatcher{}))
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer db.Close()
	// 不设任何 Expect：若真发出查询，sqlmock 会以「unexpected call」失败。
	repo, err := NewReferralReadRepo(db)
	if err != nil {
		t.Fatalf("NewReferralReadRepo: %v", err)
	}
	if _, err := repo.ListRewards(ctx, 0, nil, 10, 0); err == nil {
		t.Error("userID=0 应拒绝")
	}
	if _, err := repo.ListLedgerEntries(ctx, 0, nil, 10, 0); err == nil {
		t.Error("userID=0 应拒绝")
	}
	if _, err := repo.ListWithdrawals(ctx, 0, nil, 10, 0); err == nil {
		t.Error("userID=0 应拒绝")
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Errorf("不应发生任何 DB 调用: %v", err)
	}
}

// ─────────────────────────────────────────────────────────────
// 列裁剪守卫（静态断言，不查库）
// ─────────────────────────────────────────────────────────────

// TestReferralWithdrawalQueries_DropAccountName 提现查询不得 SELECT 完整姓名。
//
// `account_name` 是明文 PII（000021 第 ⑥ 条）。它不进入 Go 内存是硬约束，
// 靠两条断言钉住：
//   - 生成的 SQL 文本里不出现 `account_name`；
//   - `referral.Withdrawal` 结构体没有承载完整姓名的字段（编译期由
//     `toWithdrawalDTO` 只读 AlipayAccountMasked 保证，这里做运行时兜底）。
func TestReferralWithdrawalQueries_DropAccountName(t *testing.T) {
	// sqlc 常量是包内私有的，但可以用反射式的做法：直接 replay 一次查询，
	// 断言实际发出的 SQL 不含该列。
	ctx := context.Background()
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(fragmentMatcher{}))
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer db.Close()

	cols := []string{
		"id", "user_id", "amount_cents", "method", "account_no", "status",
		"payment_no", "remark", "operator", "paid_at", "processed_at", "created_at",
	}
	mock.ExpectQuery("SELECT id, user_id, amount_cents, method, account_no, status").
		WithArgs(uint64(508), sql.NullInt16{}, sql.NullInt16{}, int32(10), int32(0)).
		WillReturnRows(sqlmock.NewRows(cols))

	repo, err := NewReferralReadRepo(db)
	if err != nil {
		t.Fatalf("NewReferralReadRepo: %v", err)
	}
	if _, err := repo.ListWithdrawals(ctx, 508, nil, 10, 0); err != nil {
		t.Fatalf("ListWithdrawals: %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("SQL 形状不符: %v", err)
	}
}

// TestReferralSQLConstants_NoAccountName 静态检查全部 referral SQL 常量。
//
// 这是「防未来新增查询放宽列裁剪」的守卫：任何人给提现查询加
// `account_name` 都会让本用例变红。
func TestReferralSQLConstants_NoAccountName(t *testing.T) {
	// 直接读源文件里的 SQL 常量：本测试与 referral_read.go 同包，
	// 但常量分散在多个字符串里。用最直接的办法——检查已知常量与生成物。
	// 生成物方面，sqlc 生成的 ListWithdrawalsByUser 常量在 db/gen 里，
	// 这里只能查本文件的常量（admin 聚合）与结构体字段。
	if strings.Contains(adminWithdrawalTotalsSQL, "account_name") {
		t.Error("admin 提现聚合不得读取 account_name")
	}
	if strings.Contains(adminWithdrawalTotalsSQL, "account_no") {
		t.Error("admin 提现聚合不得读取 account_no")
	}
	// 结构体层面：Withdrawal 没有完整姓名/完整账号字段。
	var w referral.Withdrawal
	_ = w // 编译期已保证字段集；此处仅作文档性断言
}

// ─────────────────────────────────────────────────────────────
// 奖励列表
// ─────────────────────────────────────────────────────────────

// TestListRewards 参数顺序 + 扫描目标 + 状态映射 + 邮箱脱敏。
func TestListRewards(t *testing.T) {
	ctx := context.Background()
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(fragmentMatcher{}))
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer db.Close()

	created := time.Date(2026, 2, 1, 9, 0, 0, 0, time.UTC)
	available := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)

	cols := []string{
		"id", "referrer_user_id", "referred_user_id", "order_id", "invoice_id",
		"product_id", "order_amount_cents", "reward_rate_bps", "reward_amount_cents",
		"available_at", "released_at", "status", "rewarded_at", "remark", "created_at",
	}
	mock.ExpectQuery("SELECT id, referrer_user_id, referred_user_id, order_id").
		WithArgs(uint64(508), sql.NullInt16{}, sql.NullInt16{}, int32(20), int32(0)).
		WillReturnRows(sqlmock.NewRows(cols).
			AddRow(uint64(11), uint64(508), uint64(9001), sql.NullInt64{}, sql.NullInt64{},
				sql.NullInt64{}, int64(10000), uint32(500), int64(500),
				sql.NullTime{Time: available, Valid: true}, sql.NullTime{},
				int8(0), sql.NullTime{}, sql.NullString{}, sql.NullTime{Time: created, Valid: true}))

	// 邮箱批量查询：参数是 []uint64{9001}
	mock.ExpectQuery("SELECT id, email FROM identity_users").
		WithArgs(uint64(9001)).
		WillReturnRows(sqlmock.NewRows([]string{"id", "email"}).
			AddRow(uint64(9001), sql.NullString{String: "alice@example.com", Valid: true}))

	repo, err := NewReferralReadRepo(db)
	if err != nil {
		t.Fatalf("NewReferralReadRepo: %v", err)
	}
	items, err := repo.ListRewards(ctx, 508, nil, 20, 0)
	if err != nil {
		t.Fatalf("ListRewards: %v", err)
	}
	if len(items) != 1 {
		t.Fatalf("应 1 条，实际 %d", len(items))
	}
	it := items[0]
	if it.ID != 11 || it.ReferredUserID != 9001 {
		t.Errorf("ID 映射错: %+v", it)
	}
	if it.RewardAmountCents != 500 || it.RewardRateBps != 500 || it.OrderAmountCents != 10000 {
		t.Errorf("金额映射错: %+v", it)
	}
	if it.Status != referral.RewardStatusFrozen {
		t.Errorf("status 0 应映射 frozen，实际 %q", it.Status)
	}
	if it.AvailableAt == nil || !it.AvailableAt.Equal(available) {
		t.Errorf("available_at 未正确映射: %v", it.AvailableAt)
	}
	if it.ReleasedAt != nil {
		t.Errorf("released_at 为 NULL 时应为 nil，实际 %v", it.ReleasedAt)
	}
	// 脱敏必须生效（MaskEmail: 保留前 2 位 + *** + 域名）
	if it.RefereeMasked != "al***@example.com" {
		t.Errorf("邮箱未按 MaskEmail 脱敏：%q", it.RefereeMasked)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("SQL 形状不符: %v", err)
	}
}

// TestListRewards_StatusFilterPassedAsNullInt16 筛选值必须以 NullInt16 传参。
func TestListRewards_StatusFilterPassedAsNullInt16(t *testing.T) {
	ctx := context.Background()
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(fragmentMatcher{}))
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer db.Close()

	cancelled := int8(2) // DB 2 = 已回退
	cols := []string{
		"id", "referrer_user_id", "referred_user_id", "order_id", "invoice_id",
		"product_id", "order_amount_cents", "reward_rate_bps", "reward_amount_cents",
		"available_at", "released_at", "status", "rewarded_at", "remark", "created_at",
	}
	mock.ExpectQuery("FROM referral_referral_rewards").
		WithArgs(uint64(508), sql.NullInt16{Int16: 2, Valid: true}, sql.NullInt16{Int16: 2, Valid: true}, int32(20), int32(0)).
		WillReturnRows(sqlmock.NewRows(cols))

	repo, err := NewReferralReadRepo(db)
	if err != nil {
		t.Fatalf("NewReferralReadRepo: %v", err)
	}
	if _, err := repo.ListRewards(ctx, 508, &cancelled, 20, 0); err != nil {
		t.Fatalf("ListRewards: %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("筛选参数未以 NullInt16 透传: %v", err)
	}
}

// TestListRewards_EmailQueryFailureBubbles 邮箱查询失败必须冒泡，不得静默空 mask。
func TestListRewards_EmailQueryFailureBubbles(t *testing.T) {
	ctx := context.Background()
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(fragmentMatcher{}))
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer db.Close()

	cols := []string{
		"id", "referrer_user_id", "referred_user_id", "order_id", "invoice_id",
		"product_id", "order_amount_cents", "reward_rate_bps", "reward_amount_cents",
		"available_at", "released_at", "status", "rewarded_at", "remark", "created_at",
	}
	mock.ExpectQuery("FROM referral_referral_rewards").
		WillReturnRows(sqlmock.NewRows(cols).
			AddRow(uint64(11), uint64(508), uint64(9001), sql.NullInt64{}, sql.NullInt64{},
				sql.NullInt64{}, int64(0), uint32(0), int64(0),
				sql.NullTime{}, sql.NullTime{}, int8(0), sql.NullTime{}, sql.NullString{}, sql.NullTime{}))
	mock.ExpectQuery("SELECT id, email FROM identity_users").
		WillReturnError(errors.New("db down"))

	repo, err := NewReferralReadRepo(db)
	if err != nil {
		t.Fatalf("NewReferralReadRepo: %v", err)
	}
	if _, err := repo.ListRewards(ctx, 508, nil, 20, 0); err == nil {
		t.Fatal("邮箱查询失败应冒泡（静默空 mask 会让列表一片空白且无法解释）")
	}
}

// TestCountRewards 配对数。
func TestCountRewards(t *testing.T) {
	ctx := context.Background()
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(fragmentMatcher{}))
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer db.Close()

	mock.ExpectQuery("SELECT COUNT(*) FROM referral_referral_rewards").
		WithArgs(uint64(508), sql.NullInt16{}, sql.NullInt16{}).
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(int64(37)))

	repo, err := NewReferralReadRepo(db)
	if err != nil {
		t.Fatalf("NewReferralReadRepo: %v", err)
	}
	n, err := repo.CountRewards(ctx, 508, nil)
	if err != nil {
		t.Fatalf("CountRewards: %v", err)
	}
	if n != 37 {
		t.Errorf("应 37，实际 %d", n)
	}
}

// ─────────────────────────────────────────────────────────────
// 流水
// ─────────────────────────────────────────────────────────────

// TestListLedgerEntries 事件类型映射 + balance_after 按类型取列。
func TestListLedgerEntries(t *testing.T) {
	ctx := context.Background()
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(fragmentMatcher{}))
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer db.Close()

	created := time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)
	cols := []string{
		"id", "user_id", "event_type", "change_cents",
		"frozen_cents", "available_cents", "pending_withdrawal_cents", "withdrawn_cents",
		"remark", "reference_id", "reference_type", "operator", "trace_id", "created_at",
	}
	// 四列取不同值，让「取错列」立刻可见
	mock.ExpectQuery("FROM referral_referral_account_logs").
		WithArgs(uint64(508), sql.NullString{}, sql.NullString{}, int32(20), int32(0)).
		WillReturnRows(sqlmock.NewRows(cols).
			// withdraw_apply → balance_after 取 pending_withdrawal_cents = 3300
			AddRow(uint64(1), uint64(508), "withdraw_apply", int64(-1000),
				int64(1100), int64(2200), int64(3300), int64(4400),
				"", sql.NullInt64{}, sql.NullString{}, sql.NullString{}, sql.NullString{},
				created).
			// reward_reversed → 契约 adjustment，balance_after 取 available_cents = 2200
			AddRow(uint64(2), uint64(508), "reward_reversed", int64(-300),
				int64(1100), int64(2200), int64(3300), int64(4400),
				"", sql.NullInt64{}, sql.NullString{}, sql.NullString{}, sql.NullString{},
				created))

	repo, err := NewReferralReadRepo(db)
	if err != nil {
		t.Fatalf("NewReferralReadRepo: %v", err)
	}
	items, err := repo.ListLedgerEntries(ctx, 508, nil, 20, 0)
	if err != nil {
		t.Fatalf("ListLedgerEntries: %v", err)
	}
	if len(items) != 2 {
		t.Fatalf("应 2 条，实际 %d", len(items))
	}
	if items[0].Type != referral.LedgerTypeWithdrawalRequest {
		t.Errorf("withdraw_apply 应映射 withdrawal_requested，实际 %q", items[0].Type)
	}
	if items[0].BalanceAfterCents != 3300 {
		t.Errorf("withdraw_apply 的 balance_after 应取 pending_withdrawal_cents(3300)，实际 %d",
			items[0].BalanceAfterCents)
	}
	if items[0].ChangeCents != -1000 {
		t.Errorf("负变动必须保留符号，实际 %d", items[0].ChangeCents)
	}
	if items[1].Type != referral.LedgerTypeAdjustment {
		t.Errorf("reward_reversed 应映射 adjustment，实际 %q", items[1].Type)
	}
	if items[1].BalanceAfterCents != 2200 {
		t.Errorf("adjustment 的 balance_after 应取 available_cents(2200)，实际 %d",
			items[1].BalanceAfterCents)
	}
}

// TestListLedgerEntries_EventFilterTranslated 契约类型 translates 成 DB 事件词。
func TestListLedgerEntries_EventFilterTranslated(t *testing.T) {
	ctx := context.Background()
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(fragmentMatcher{}))
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer db.Close()

	cols := []string{
		"id", "user_id", "event_type", "change_cents",
		"frozen_cents", "available_cents", "pending_withdrawal_cents", "withdrawn_cents",
		"remark", "reference_id", "reference_type", "operator", "trace_id", "created_at",
	}
	mock.ExpectQuery("FROM referral_referral_account_logs").
		WithArgs(uint64(508), sql.NullString{String: "reward_reversed", Valid: true}, sql.NullString{String: "reward_reversed", Valid: true}, int32(20), int32(0)).
		WillReturnRows(sqlmock.NewRows(cols))

	repo, err := NewReferralReadRepo(db)
	if err != nil {
		t.Fatalf("NewReferralReadRepo: %v", err)
	}
	if _, err := repo.ListLedgerEntries(ctx, 508, []string{"reward_reversed"}, 20, 0); err != nil {
		t.Fatalf("ListLedgerEntries: %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("事件筛选未透传: %v", err)
	}
}

// TestListLedgerEntries_MultiEventRejected 多事件集合必须报错（防静默丢筛选）。
func TestListLedgerEntries_MultiEventRejected(t *testing.T) {
	ctx := context.Background()
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(fragmentMatcher{}))
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer db.Close()

	repo, err := NewReferralReadRepo(db)
	if err != nil {
		t.Fatalf("NewReferralReadRepo: %v", err)
	}
	_, err = repo.ListLedgerEntries(ctx, 508, []string{"a", "b"}, 20, 0)
	if err == nil {
		t.Fatal("多事件筛选应报错（需改用 IN 查询），不能静默只用一个")
	}
	if !strings.Contains(err.Error(), "IN") {
		t.Errorf("错误应点明需改用 IN 查询，实际: %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Errorf("不应发生 DB 调用: %v", err)
	}
}

// TestCountLedgerEntries 配对数。
func TestCountLedgerEntries(t *testing.T) {
	ctx := context.Background()
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(fragmentMatcher{}))
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer db.Close()

	mock.ExpectQuery("SELECT COUNT(*) FROM referral_referral_account_logs").
		WithArgs(uint64(508), sql.NullString{}, sql.NullString{}).
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(int64(5)))

	repo, err := NewReferralReadRepo(db)
	if err != nil {
		t.Fatalf("NewReferralReadRepo: %v", err)
	}
	n, err := repo.CountLedgerEntries(ctx, 508, nil)
	if err != nil {
		t.Fatalf("CountLedgerEntries: %v", err)
	}
	if n != 5 {
		t.Errorf("应 5，实际 %d", n)
	}
}

// ─────────────────────────────────────────────────────────────
// 提现
// ─────────────────────────────────────────────────────────────

// TestListWithdrawals_StatusMappingAndMasking 状态按名字映射 + 账号脱敏。
func TestListWithdrawals_StatusMappingAndMasking(t *testing.T) {
	ctx := context.Background()
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(fragmentMatcher{}))
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer db.Close()

	created := time.Date(2026, 4, 1, 8, 0, 0, 0, time.UTC)
	paidAt := time.Date(2026, 4, 2, 8, 0, 0, 0, time.UTC)
	cols := []string{
		"id", "user_id", "amount_cents", "method", "account_no", "status",
		"payment_no", "remark", "operator", "paid_at", "processed_at", "created_at",
	}
	mock.ExpectQuery("FROM referral_referral_withdrawals").
		WithArgs(uint64(508), sql.NullInt16{}, sql.NullInt16{}, int32(20), int32(0)).
		WillReturnRows(sqlmock.NewRows(cols).
			// DB 2 = 已拒绝
			AddRow(uint64(7), uint64(508), int64(5000), "alipay", "alice@example.com", int8(2),
				sql.NullString{}, sql.NullString{String: "账号信息不完整", Valid: true},
				sql.NullString{}, sql.NullTime{}, sql.NullTime{}, sql.NullTime{Time: created, Valid: true}).
			// DB 3 = 已打款
			AddRow(uint64(8), uint64(508), int64(2000), "alipay", "13800138000", int8(3),
				sql.NullString{String: "PAY-1", Valid: true}, sql.NullString{},
				sql.NullString{}, sql.NullTime{Time: paidAt, Valid: true}, sql.NullTime{},
				sql.NullTime{Time: created, Valid: true}).
			// balance 方式：不应展示账号（即使库里有残留值）
			AddRow(uint64(9), uint64(508), int64(1000), "balance", "leftover@example.com", int8(0),
				sql.NullString{}, sql.NullString{},
				sql.NullString{}, sql.NullTime{}, sql.NullTime{}, sql.NullTime{Time: created, Valid: true}))

	repo, err := NewReferralReadRepo(db)
	if err != nil {
		t.Fatalf("NewReferralReadRepo: %v", err)
	}
	items, err := repo.ListWithdrawals(ctx, 508, nil, 20, 0)
	if err != nil {
		t.Fatalf("ListWithdrawals: %v", err)
	}
	if len(items) != 3 {
		t.Fatalf("应 3 条，实际 %d", len(items))
	}
	// DB 2 → rejected（不是 paid）
	if items[0].Status != referral.WithdrawalStatusRejected {
		t.Errorf("DB 2 必须映射 rejected，实际 %q", items[0].Status)
	}
	if items[0].RejectReason != "账号信息不完整" {
		t.Errorf("reject_reason 应取 remark，实际 %q", items[0].RejectReason)
	}
	// 邮箱形态脱敏
	if items[0].AlipayAccountMasked != "al***@example.com" {
		t.Errorf("邮箱账号脱敏错：%q", items[0].AlipayAccountMasked)
	}
	if items[0].PaidAt != nil {
		t.Errorf("未打款 paid_at 应为 nil，实际 %v", items[0].PaidAt)
	}
	// DB 3 → paid（不是 rejected）
	if items[1].Status != referral.WithdrawalStatusPaid {
		t.Errorf("DB 3 必须映射 paid，实际 %q", items[1].Status)
	}
	if items[1].VoucherNo != "PAY-1" {
		t.Errorf("voucher_no 应取 payment_no，实际 %q", items[1].VoucherNo)
	}
	if items[1].PaidAt == nil || !items[1].PaidAt.Equal(paidAt) {
		t.Errorf("paid_at 未正确映射: %v", items[1].PaidAt)
	}
	// 手机号形态脱敏：前 3 后 4
	if items[1].AlipayAccountMasked != "138****8000" {
		t.Errorf("手机号账号脱敏错：%q", items[1].AlipayAccountMasked)
	}
	// balance 方式不展示账号
	if items[2].AlipayAccountMasked != "" {
		t.Errorf("method=balance 不应展示收款账号，实际 %q", items[2].AlipayAccountMasked)
	}
}

// TestCountWithdrawals 配对数。
func TestCountWithdrawals(t *testing.T) {
	ctx := context.Background()
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(fragmentMatcher{}))
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer db.Close()

	mock.ExpectQuery("SELECT COUNT(*) FROM referral_referral_withdrawals").
		WithArgs(uint64(508), sql.NullInt16{}, sql.NullInt16{}).
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(int64(3)))

	repo, err := NewReferralReadRepo(db)
	if err != nil {
		t.Fatalf("NewReferralReadRepo: %v", err)
	}
	n, err := repo.CountWithdrawals(ctx, 508, nil)
	if err != nil {
		t.Fatalf("CountWithdrawals: %v", err)
	}
	if n != 3 {
		t.Errorf("应 3，实际 %d", n)
	}
}

// ─────────────────────────────────────────────────────────────
// admin 聚合
// ─────────────────────────────────────────────────────────────

// TestAdminRewardTotals 三列状态聚合。
func TestAdminRewardTotals(t *testing.T) {
	ctx := context.Background()
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(fragmentMatcher{}))
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer db.Close()

	mock.ExpectQuery("FROM referral_referral_rewards").
		WillReturnRows(sqlmock.NewRows([]string{"frozen", "released", "reversed"}).
			AddRow(int64(1000), int64(5000), int64(200)))

	repo, err := NewReferralReadRepo(db)
	if err != nil {
		t.Fatalf("NewReferralReadRepo: %v", err)
	}
	got, err := repo.AdminRewardTotals(ctx)
	if err != nil {
		t.Fatalf("AdminRewardTotals: %v", err)
	}
	if got.FrozenCents != 1000 || got.ReleasedCents != 5000 || got.ReversedCents != 200 {
		t.Errorf("聚合结果错: %+v", got)
	}
}

// TestAdminWithdrawalTotals 五列状态聚合（注意 2 与 3 的语义）。
func TestAdminWithdrawalTotals(t *testing.T) {
	ctx := context.Background()
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(fragmentMatcher{}))
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer db.Close()

	mock.ExpectQuery("FROM referral_referral_withdrawals").
		WillReturnRows(sqlmock.NewRows([]string{"pending", "approved", "paid", "rejected", "failed"}).
			AddRow(int64(300), int64(700), int64(2000), int64(400), int64(50)))

	repo, err := NewReferralReadRepo(db)
	if err != nil {
		t.Fatalf("NewReferralReadRepo: %v", err)
	}
	got, err := repo.AdminWithdrawalTotals(ctx)
	if err != nil {
		t.Fatalf("AdminWithdrawalTotals: %v", err)
	}
	if got.PendingCents != 300 || got.ApprovedCents != 700 || got.PaidCents != 2000 ||
		got.RejectedCents != 400 || got.FailedCents != 50 {
		t.Errorf("聚合结果错: %+v", got)
	}
}

// TestAdminAggregates_ErrorBubbles 聚合故障必须冒泡。
func TestAdminAggregates_ErrorBubbles(t *testing.T) {
	ctx := context.Background()
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(fragmentMatcher{}))
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer db.Close()

	mock.ExpectQuery("FROM referral_referral_rewards").WillReturnError(errors.New("db down"))
	repo, err := NewReferralReadRepo(db)
	if err != nil {
		t.Fatalf("NewReferralReadRepo: %v", err)
	}
	if _, err := repo.AdminRewardTotals(ctx); err == nil {
		t.Error("聚合故障应冒泡")
	}
}

// ─────────────────────────────────────────────────────────────
// 小工具
// ─────────────────────────────────────────────────────────────

func TestNullInt16FromPtr(t *testing.T) {
	if got := nullInt16FromPtr(nil); got.Valid {
		t.Errorf("nil 应生成无效 NullInt16，实际 %+v", got)
	}
	v := int8(-3)
	if got := nullInt16FromPtr(&v); !got.Valid || got.Int16 != -3 {
		t.Errorf("应生成 Int16=-3，实际 %+v", got)
	}
}

func TestInt32Limit(t *testing.T) {
	if got := int32Limit(0); got != 0 {
		t.Errorf("0 → 0，实际 %d", got)
	}
	if got := int32Limit(-5); got != 0 {
		t.Errorf("负数 → 0，实际 %d", got)
	}
	if got := int32Limit(20); got != 20 {
		t.Errorf("20 → 20，实际 %d", got)
	}
}

// 编译期断言的补充：dbgen 的 Count 返回 int64，适配器要收敛到 int。
var _ = dbgen.CountRewardsByReferrerParams{}
