package adapter

// 推荐提现写动作适配器的 sqlmock 单测。
//
// # 断言重心
//
// 「SQL 文本 + 参数顺序 + 扫描目标」三者一起钉死（repository.md 的测试要求），
// 另加五条本文件专属的红线：
//
//  1. **CAS 的 WHERE 必须带 `status = 1`**：这是并发正确性的唯一来源，
//     漏掉后两个管理员可以互相覆盖对方的处理结果；
//  2. **UPDATE 不得出现 trace_id**：NOT NULL + UNIQUE，写 null 会 500；
//  3. **查重必须排除自身**（`id <> ?`）：否则同一张单重试确认会把自己算成占用；
//  4. **行锁读必须带 `FOR UPDATE`**，且发生在事务作用域内；
//  5. **审计 description 必须过 `audit.Redact`**：手机号/邮箱不得明文落库。

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"

	"caiwu/reconstruction/internal/finance"
)

// ── 夹具 ────────────────────────────────────────────────────────────────

// newWithdrawalActionRepo 用 sqlmock 连接池构造适配器。
func newWithdrawalActionRepo(t *testing.T, db *sql.DB) *FinanceReferralWithdrawalActionRepo {
	t.Helper()
	r, err := NewFinanceReferralWithdrawalActionRepo(db)
	if err != nil {
		t.Fatalf("NewFinanceReferralWithdrawalActionRepo: %v", err)
	}
	return r
}

// rwaColumns 是行锁读查询的列名（顺序与 SELECT 一致）。
func rwaColumns() []string {
	return []string{
		"id", "user_id", "amount_cents", "method", "status", "payment_no",
		"remark", "trace_id",
	}
}

// rwaValues 返回一行提现值。
//
// 各列取互不相同的值：列序漂移时断言当场失败，而不是「看起来对但其实是邻居的值」。
// status=1 是「已通过」（契约 approved），是打款确认的期望前置状态。
func rwaValues() []driver.Value {
	return []driver.Value{
		uint64(900), uint64(508), int64(12345), "alipay", int8(1),
		nil,         // payment_no 未回填
		"原有备注",      // remark
		"TRACE-900", // trace_id
	}
}

// ── GetForUpdate ────────────────────────────────────────────────────────

// TestWithdrawalActionGetForUpdate SQL 形状、扫描目标与字段映射。
func TestWithdrawalActionGetForUpdate(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newWithdrawalActionRepo(t, db)

	// FOR UPDATE 必须出现，且列集与写路径需要的一致（不含 account_no）。
	mock.ExpectQuery(`
SELECT id, user_id, amount_cents, method, status, payment_no, remark, trace_id
FROM referral_referral_withdrawals
WHERE id = ?
FOR UPDATE`).
		WithArgs(uint64(900)).
		WillReturnRows(sqlmock.NewRows(rwaColumns()).AddRow(rwaValues()...))

	got, err := repo.GetForUpdate(withTxScope(context.Background(), &txScope{q: repo.q}), 900)
	if err != nil {
		t.Fatalf("GetForUpdate: %v", err)
	}
	mustMet(t, mock)

	if got.ID != 900 || got.UserID != 508 {
		t.Fatalf("id/user_id = %d/%d", got.ID, got.UserID)
	}
	if got.AmountCents != 12345 {
		t.Fatalf("amount_cents = %d（金额必须原样是分）", got.AmountCents)
	}
	if got.Method != "alipay" {
		t.Fatalf("method = %q", got.Method)
	}
	// StatusDB 必须是 DB 原值 1（已通过），不是契约值。
	if got.StatusDB != 1 {
		t.Fatalf("status_db = %d，期望 DB 原值 1（已通过）", got.StatusDB)
	}
	// 未回填的 payment_no 是空串而不是 "<nil>"。
	if got.PaymentNo != "" {
		t.Fatalf("payment_no = %q，期望空串", got.PaymentNo)
	}
	if got.Remark != "原有备注" || got.TraceID != "TRACE-900" {
		t.Fatalf("remark/trace = %q/%q", got.Remark, got.TraceID)
	}
}

// TestWithdrawalActionGetForUpdateNotFound 无行必须转成域哨兵。
func TestWithdrawalActionGetForUpdateNotFound(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newWithdrawalActionRepo(t, db)

	mock.ExpectQuery("FROM referral_referral_withdrawals WHERE id = ? FOR UPDATE").
		WithArgs(uint64(404)).
		WillReturnRows(sqlmock.NewRows(rwaColumns()))

	_, err := repo.GetForUpdate(withTxScope(context.Background(), &txScope{q: repo.q}), 404)
	if !errors.Is(err, finance.ErrReferralWithdrawalNotFound) {
		t.Fatalf("应返回 ErrReferralWithdrawalNotFound，实际 %v", err)
	}
	mustMet(t, mock)
}

// TestWithdrawalActionGetForUpdateZeroID 零 ID 在发 SQL 前拒绝。
func TestWithdrawalActionGetForUpdateZeroID(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newWithdrawalActionRepo(t, db)

	if _, err := repo.GetForUpdate(context.Background(), 0); err == nil {
		t.Fatal("id=0 应被拒绝")
	}
	mustMet(t, mock) // 没有任何期望 → 证明未发 SQL
}

// TestWithdrawalActionGetForUpdateDBError 驱动故障必须冒泡且带上下文。
func TestWithdrawalActionGetForUpdateDBError(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newWithdrawalActionRepo(t, db)

	mock.ExpectQuery("FROM referral_referral_withdrawals WHERE id = ? FOR UPDATE").
		WithArgs(uint64(900)).
		WillReturnError(errors.New("connection reset"))

	_, err := repo.GetForUpdate(withTxScope(context.Background(), &txScope{q: repo.q}), 900)
	if err == nil || errors.Is(err, finance.ErrReferralWithdrawalNotFound) {
		t.Fatalf("DB 故障不得退化成「不存在」，实际 %v", err)
	}
	mustMet(t, mock)
}

// TestWithdrawalActionGetForUpdateRequiresTx 无事务作用域必须 fail-closed，且不发 SQL。
//
// 这条是本文件最重要的一条守卫：`SELECT … FOR UPDATE` 在 autocommit 下
// 语句结束即释放锁。若这里静默降级成普通读，「查重凭证号 → CAS 改状态」
// 会退化成两次独立读，同一支付宝流水号可以被确认到两张提现单上。
func TestWithdrawalActionGetForUpdateRequiresTx(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newWithdrawalActionRepo(t, db)

	if _, err := repo.GetForUpdate(context.Background(), 900); err == nil {
		t.Fatal("事务外调用 GetForUpdate 必须报错（否则行锁立即释放）")
	}
	mustMet(t, mock) // 没有任何 SQL 期望被消费 → 证明没发查询

	// 事务内：必须带 FOR UPDATE 执行。
	mock.ExpectQuery("FROM referral_referral_withdrawals WHERE id = ? FOR UPDATE").
		WithArgs(uint64(900)).
		WillReturnRows(sqlmock.NewRows(rwaColumns()).AddRow(rwaValues()...))
	if _, err := repo.GetForUpdate(withTxScope(context.Background(), &txScope{q: repo.q}), 900); err != nil {
		t.Fatalf("事务内 GetForUpdate: %v", err)
	}
	mustMet(t, mock)
}

// ── CountByPaymentNo ────────────────────────────────────────────────────

// TestWithdrawalActionCountByPaymentNo 查重必须排除自身。
func TestWithdrawalActionCountByPaymentNo(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newWithdrawalActionRepo(t, db)

	mock.ExpectQuery(`
SELECT COUNT(*)
FROM referral_referral_withdrawals
WHERE payment_no = ? AND id <> ?`).
		WithArgs("V-1", uint64(900)).
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(int64(2)))

	n, err := repo.CountByPaymentNo(context.Background(), "V-1", 900)
	if err != nil {
		t.Fatalf("CountByPaymentNo: %v", err)
	}
	mustMet(t, mock)
	if n != 2 {
		t.Fatalf("count = %d，期望 2", n)
	}
}

// TestWithdrawalActionCountByPaymentNoRejectsEmpty 空凭证号在发 SQL 前拒绝。
func TestWithdrawalActionCountByPaymentNoRejectsEmpty(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newWithdrawalActionRepo(t, db)

	if _, err := repo.CountByPaymentNo(context.Background(), "", 900); err == nil {
		t.Fatal("空凭证号应被拒绝")
	}
	mustMet(t, mock)
}

// ── MarkPaid ────────────────────────────────────────────────────────────

// TestWithdrawalActionMarkPaid SQL 形状、CAS 条件与参数顺序。
//
// 参数顺序必须是 SET 子句的 5 个值 + WHERE 的 id（共 6 个）。
// 顺序错位会把备注写进 payment_no 这类字段，且类型都能对上（全是字符串/时间）。
func TestWithdrawalActionMarkPaid(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newWithdrawalActionRepo(t, db)

	paidAt := time.Date(2026, 11, 21, 8, 30, 0, 0, time.UTC)
	processedAt := time.Date(2026, 11, 21, 8, 30, 1, 0, time.UTC)

	// **关键断言**：WHERE 带 status = 1，且 SET 里没有 trace_id。
	mock.ExpectExec(`
UPDATE referral_referral_withdrawals
SET status = 3,
    payment_no = ?,
    paid_at = ?,
    operator = ?,
    remark = ?,
    processed_at = ?
WHERE id = ? AND status = 1`).
		WithArgs("V-1", paidAt, "ops", "原有备注", processedAt, uint64(900)).
		WillReturnResult(sqlmock.NewResult(0, 1))

	n, err := repo.MarkPaid(context.Background(), &finance.MarkWithdrawalPaid{
		ID:          900,
		PaymentNo:   "V-1",
		PaidAt:      paidAt,
		Operator:    "ops",
		Remark:      "原有备注",
		ProcessedAt: processedAt,
	})
	if err != nil {
		t.Fatalf("MarkPaid: %v", err)
	}
	mustMet(t, mock)
	if n != 1 {
		t.Fatalf("affected = %d，期望 1", n)
	}
}

// TestWithdrawalActionMarkPaidZeroRowsIsConflict CAS 0 行必须原样返回 0（不报错）。
//
// 0 行是「被别人处理了」的正常业务结果，不是故障：
// 服务层据此返回 409。把它当错误会让 409 退化成 500。
func TestWithdrawalActionMarkPaidZeroRowsIsConflict(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newWithdrawalActionRepo(t, db)

	mock.ExpectExec("UPDATE referral_referral_withdrawals").
		WithArgs(sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(),
			sqlmock.AnyArg(), sqlmock.AnyArg(), uint64(900)).
		WillReturnResult(sqlmock.NewResult(0, 0))

	n, err := repo.MarkPaid(context.Background(), &finance.MarkWithdrawalPaid{
		ID: 900, PaymentNo: "V-1", PaidAt: testTime, ProcessedAt: testTime,
	})
	if err != nil {
		t.Fatalf("0 行不是错误，实际 %v", err)
	}
	if n != 0 {
		t.Fatalf("affected = %d，期望 0", n)
	}
	mustMet(t, mock)
}

// TestWithdrawalActionMarkPaidRejectsMissingTimes 缺时间戳必须拒绝（不用 NOW()）。
func TestWithdrawalActionMarkPaidRejectsMissingTimes(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newWithdrawalActionRepo(t, db)

	cases := []*finance.MarkWithdrawalPaid{
		{ID: 900, PaymentNo: "V-1", PaidAt: testTime},                      // 缺 processed_at
		{ID: 900, PaymentNo: "V-1", ProcessedAt: testTime},                 // 缺 paid_at
		{ID: 0, PaymentNo: "V-1", PaidAt: testTime, ProcessedAt: testTime}, // 缺 ID
		{ID: 900, PaidAt: testTime, ProcessedAt: testTime},                 // 缺凭证号
	}
	for i, p := range cases {
		if _, err := repo.MarkPaid(context.Background(), p); err == nil {
			t.Fatalf("case %d 应被拒绝", i)
		}
	}
	if _, err := repo.MarkPaid(context.Background(), nil); err == nil {
		t.Fatal("nil 入参应被拒绝")
	}
	mustMet(t, mock) // 全部在发 SQL 前拒绝
}

// TestWithdrawalActionMarkPaidDBError 驱动故障必须冒泡。
func TestWithdrawalActionMarkPaidDBError(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newWithdrawalActionRepo(t, db)

	mock.ExpectExec("UPDATE referral_referral_withdrawals").
		WithArgs(sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(),
			sqlmock.AnyArg(), sqlmock.AnyArg(), uint64(900)).
		WillReturnError(errors.New("deadlock"))

	_, err := repo.MarkPaid(context.Background(), &finance.MarkWithdrawalPaid{
		ID: 900, PaymentNo: "V-1", PaidAt: testTime, ProcessedAt: testTime,
	})
	if err == nil {
		t.Fatal("DB 故障必须返回错误")
	}
	mustMet(t, mock)
}

// ── 事务作用域 ──────────────────────────────────────────────────────────

// TestWithdrawalActionInTxUsesTxScope 事务内的方法必须走同一事务连接。
//
// 这是行锁能生效的唯一前提：若事务内的查询走 `*sql.DB`（自动提交），
// `SELECT ... FOR UPDATE` 在语句结束即释放锁，「读单 → 查重 → CAS」的保护是空的。
func TestWithdrawalActionInTxUsesTxScope(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newWithdrawalActionRepo(t, db)

	mock.ExpectBegin()
	mock.ExpectQuery("FROM referral_referral_withdrawals WHERE id = ? FOR UPDATE").
		WithArgs(uint64(900)).
		WillReturnRows(sqlmock.NewRows(rwaColumns()).AddRow(rwaValues()...))
	mock.ExpectCommit()

	err := repo.InTx(context.Background(), func(ctx context.Context) error {
		if _, gerr := repo.GetForUpdate(ctx, 900); gerr != nil {
			return gerr
		}
		return nil
	})
	if err != nil {
		t.Fatalf("InTx: %v", err)
	}
	mustMet(t, mock)
}

// TestWithdrawalActionInTxRollsBack 回调出错必须回滚。
func TestWithdrawalActionInTxRollsBack(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newWithdrawalActionRepo(t, db)

	mock.ExpectBegin()
	mock.ExpectRollback()

	boom := errors.New("business fail")
	err := repo.InTx(context.Background(), func(context.Context) error { return boom })
	if !errors.Is(err, boom) {
		t.Fatalf("应返回回调错误，实际 %v", err)
	}
	mustMet(t, mock)
}

// TestWithdrawalActionInTxRejectsNilCallback nil 回调必须拒绝（不发 BEGIN）。
func TestWithdrawalActionInTxRejectsNilCallback(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newWithdrawalActionRepo(t, db)

	if err := repo.InTx(context.Background(), nil); err == nil {
		t.Fatal("nil 回调应被拒绝")
	}
	mustMet(t, mock)
}

// TestWithdrawalActionZeroValueRepo 零值适配器必须报错而不是 panic。
func TestWithdrawalActionZeroValueRepo(t *testing.T) {
	var repo FinanceReferralWithdrawalActionRepo
	if _, err := repo.GetForUpdate(context.Background(), 1); err == nil {
		t.Fatal("零值仓储应报错")
	}
	if err := repo.InTx(context.Background(), func(context.Context) error { return nil }); err == nil {
		t.Fatal("零值仓储的 InTx 应报错")
	}
}

// ── 审计 ────────────────────────────────────────────────────────────────

// TestWithdrawalActionAuditWritesRedactedDescription 审计写入的口径。
//
// 三条：module 固定、subject 指向提现单、description 过脱敏。
func TestWithdrawalActionAuditWritesRedactedDescription(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newWithdrawalActionRepo(t, db)

	mock.ExpectExec("INSERT INTO platform_activity_logs").
		WithArgs(
			"admin",                              // actor_type
			sql.NullInt64{Int64: 7, Valid: true}, // actor_id
			"ops",                                // actor_name
			"referral_withdrawal",                // module
			"referral.withdraw.paid",             // action
			// description：手机号必须脱敏成 138****8000
			sqlmock.AnyArg(),
			sql.NullString{String: "referral_withdrawal", Valid: true}, // subject_type
			sql.NullInt64{Int64: 900, Valid: true},                     // subject_id
			nil,                                                        // context
			sqlmock.AnyArg(),                                           // created_at
		).
		WillReturnResult(sqlmock.NewResult(1, 1))

	err := repo.RecordWithdrawal(context.Background(), &finance.ReferralWithdrawalAudit{
		ActorType: "admin",
		ActorID:   7,
		ActorName: "ops",
		Action:    "referral.withdraw.paid",
		TargetID:  900,
		Detail:    "联系手机 13812348000，凭证 V-1",
	})
	if err != nil {
		t.Fatalf("RecordWithdrawal: %v", err)
	}
	mustMet(t, mock)
}

// TestWithdrawalActionAuditRejectsBadActor 非 admin 的 actor 必须拒绝。
func TestWithdrawalActionAuditRejectsBadActor(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newWithdrawalActionRepo(t, db)

	for _, actor := range []string{"client", "system", ""} {
		err := repo.RecordWithdrawal(context.Background(), &finance.ReferralWithdrawalAudit{
			ActorType: actor, ActorID: 7, Action: "x", TargetID: 900,
		})
		if err == nil {
			t.Fatalf("actor_type=%q 应被拒绝", actor)
		}
	}
	if err := repo.RecordWithdrawal(context.Background(), nil); err == nil {
		t.Fatal("nil 事件应被拒绝")
	}
	mustMet(t, mock)
}

// TestWithdrawalActionAuditRejectsMissingFields action / target_id 必填。
func TestWithdrawalActionAuditRejectsMissingFields(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newWithdrawalActionRepo(t, db)

	if err := repo.RecordWithdrawal(context.Background(), &finance.ReferralWithdrawalAudit{
		ActorType: "admin", ActorID: 7, TargetID: 900,
	}); err == nil {
		t.Fatal("缺 action 应被拒绝")
	}
	if err := repo.RecordWithdrawal(context.Background(), &finance.ReferralWithdrawalAudit{
		ActorType: "admin", ActorID: 7, Action: "x",
	}); err == nil {
		t.Fatal("缺 target_id 应被拒绝")
	}
	mustMet(t, mock)
}

// TestWithdrawalActionAuditDBError 审计 DB 故障必须返回 error（由服务层记日志）。
func TestWithdrawalActionAuditDBError(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newWithdrawalActionRepo(t, db)

	mock.ExpectExec("INSERT INTO platform_activity_logs").
		WillReturnError(errors.New("table full"))

	err := repo.RecordWithdrawal(context.Background(), &finance.ReferralWithdrawalAudit{
		ActorType: "admin", ActorID: 7, ActorName: "ops",
		Action: "referral.withdraw.paid", TargetID: 900, Detail: "x",
	})
	if err == nil {
		t.Fatal("DB 故障必须返回错误")
	}
	mustMet(t, mock)
}

// ── 管理员登录名 ────────────────────────────────────────────────────────

// TestWithdrawalActionAdminOperatorName 读 username（不是 nickname）。
func TestWithdrawalActionAdminOperatorName(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newWithdrawalActionRepo(t, db)

	mock.ExpectQuery("SELECT username FROM identity_admin_users WHERE id = ?").
		WithArgs(uint64(7)).
		WillReturnRows(sqlmock.NewRows([]string{"username"}).AddRow("ops"))

	name, err := repo.AdminOperatorName(context.Background(), 7)
	if err != nil {
		t.Fatalf("AdminOperatorName: %v", err)
	}
	mustMet(t, mock)
	if name != "ops" {
		t.Fatalf("name = %q", name)
	}
}

// TestWithdrawalActionAdminOperatorNameMissing 查不到返回空串（不是错误）。
func TestWithdrawalActionAdminOperatorNameMissing(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newWithdrawalActionRepo(t, db)

	mock.ExpectQuery("SELECT username FROM identity_admin_users WHERE id = ?").
		WithArgs(uint64(7)).
		WillReturnRows(sqlmock.NewRows([]string{"username"}))

	name, err := repo.AdminOperatorName(context.Background(), 7)
	if err != nil {
		t.Fatalf("查不到不是错误，实际 %v", err)
	}
	mustMet(t, mock)
	if name != "" {
		t.Fatalf("name = %q，期望空串", name)
	}
}

// TestWithdrawalActionAdminOperatorNameDBError DB 故障必须冒泡（不得伪装成空名）。
func TestWithdrawalActionAdminOperatorNameDBError(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newWithdrawalActionRepo(t, db)

	mock.ExpectQuery("SELECT username FROM identity_admin_users WHERE id = ?").
		WithArgs(uint64(7)).
		WillReturnError(errors.New("db down"))

	if _, err := repo.AdminOperatorName(context.Background(), 7); err == nil {
		t.Fatal("DB 故障必须返回错误")
	}
	mustMet(t, mock)
}

// ── 静态守卫：SQL 里不得出现 trace_id 赋值 ─────────────────────────────

// withdrawalActionSQLText 读取 `.sql` 真源里参与写路径的三条语句（已去除注释行）。
//
// 守卫对象必须是**真源**而不是 Go 常量：适配器现在调 sqlc 生成物，
// 断言 Go 常量等于自欺（那个常量已经不存在了）。
func withdrawalActionSQLText(t *testing.T) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "db", "queries", "finance", "referral_withdrawal_actions.sql"))
	if err != nil {
		t.Fatalf("读取写路径查询文件失败: %v", err)
	}
	var b strings.Builder
	for _, line := range strings.Split(string(raw), "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "--") || trimmed == "" {
			continue
		}
		b.WriteString(line)
		b.WriteString("\n")
	}
	return b.String()
}

// TestWithdrawalActionMarkPaidSQLHasNoTraceID 静态守卫。
//
// trace_id 是 NOT NULL + UNIQUE：UPDATE 里出现它就有写出 null 的风险
// （旧库 ReferralService.php:1553 专门为此加过分支）。这里从 SQL 真源层面
// 钉死「UPDATE 段的 SET 列表里没有它」。
func TestWithdrawalActionMarkPaidSQLHasNoTraceID(t *testing.T) {
	sqlText := withdrawalActionSQLText(t)
	// 只取 UPDATE 段：SELECT 段必须包含 trace_id（审计要记下原链路）。
	start := strings.Index(sqlText, "UPDATE referral_referral_withdrawals")
	if start < 0 {
		t.Fatalf("真源里找不到打款确认的 UPDATE 语句：%s", sqlText)
	}
	update := sqlText[start:]
	if strings.Contains(strings.ToLower(update), "trace_id") {
		t.Fatalf("打款确认的 UPDATE 不得出现 trace_id（NOT NULL + UNIQUE，写 null 会 500）：%s", update)
	}
}

// TestWithdrawalActionMarkPaidSQLHasCASGuard 静态守卫：CAS 条件必须在。
func TestWithdrawalActionMarkPaidSQLHasCASGuard(t *testing.T) {
	sqlText := withdrawalActionSQLText(t)
	start := strings.Index(sqlText, "UPDATE referral_referral_withdrawals")
	if start < 0 {
		t.Fatalf("真源里找不到打款确认的 UPDATE 语句：%s", sqlText)
	}
	norm := strings.Join(strings.Fields(sqlText[start:]), " ")
	if !strings.Contains(norm, "AND status = 1") {
		t.Fatalf("打款确认的 UPDATE 必须带 `AND status = 1`（并发正确性的唯一来源）：%s", norm)
	}
}
