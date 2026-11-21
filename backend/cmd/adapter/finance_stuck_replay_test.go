package adapter

// 滞留回补重放适配器的 sqlmock 测试。
//
// # 断言对象
//
// 本文件用 sqlmock **真正执行** SQL（不是比对字符串），钉死四类接缝：
//
//  1. **行锁语句必须含 FOR UPDATE**：少了它，「读 → 判定 → 闭环 → 回补」
//     全部暴露在并发下（第二个管理员看到 `replayed_at IS NULL` 就再补一次）。
//  2. **参数顺序与扫描目标一致**：`Row.Scan` 的目标顺序必须与 SELECT 的列序
//     完全对应，否则 `amount_cents` 会被读进 `user_id`——一条「金额正确、
//     归属错误」的回补，比直接报错危险得多。
//  3. **事务边界**：闭环（UPDATE）与回补必须落在同一个 `BEGIN`/`COMMIT` 之间；
//     fn 返回错误时必须有 `ROLLBACK`（钱没补，闭环也不能留）。
//  4. **审计脱敏**：`platform_activity_logs.description` 落库前必须过
//     `audit.Redact`（手机号不得明文进库）。

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"

	"caiwu/reconstruction/internal/billing"
	"caiwu/reconstruction/internal/finance"
)

// pendingRestoreColumns 是 `GetPendingRestoreForUpdate` 的列顺序
// （`db/queries/finance/stuck_payment.sql`，sqlc 生成到 `db/gen`）。
//
// **顺序即契约**：与 SQL 的 SELECT 列表和 `lockPendingRestore` 的 Scan 目标
// 三方必须一致，改任何一处都要同步改这里（否则本文件不是失败，而是
// 「测了一个假的对象」）。
func pendingRestoreColumns() []string {
	return []string{
		"id", "invoice_id", "user_id", "amount_cents",
		"ref", "last_error", "replayed_at", "created_at",
	}
}

// newStuckReplayRepoWithMock 构造一个挂在 sqlmock 上的仓储。
func newStuckReplayRepoWithMock(t *testing.T) (*FinanceStuckReplayRepo, sqlmock.Sqlmock) {
	t.Helper()
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(fragmentMatcher{}))
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	repo, err := NewFinanceStuckReplayRepo(db)
	if err != nil {
		t.Fatalf("NewFinanceStuckReplayRepo: %v", err)
	}
	return repo, mock
}

// replaySQLSampleRow 是一条未闭环的滞留记录（列顺序与 pendingRestoreColumns 一致）。
func replaySQLSampleRow(created time.Time) []driver.Value {
	return []driver.Value{
		uint64(41), uint64(9007199254740), uint64(508), int64(4200),
		"bal-abc123", "网关超时", nil, created,
	}
}

// ── 成功路径 ────────────────────────────────────────────────────────────

// TestReplayLockedSuccessClosesThenReplays 成功路径：锁读 → 闭环 → 回补 → 提交。
func TestReplayLockedSuccessClosesThenReplays(t *testing.T) {
	repo, mock := newStuckReplayRepoWithMock(t)
	created := time.Date(2026, 11, 20, 3, 0, 0, 0, time.UTC)

	mock.ExpectBegin()
	// 行锁读：必须含 FOR UPDATE，且参数是记录 ID。
	mock.ExpectQuery("SELECT id, invoice_id, user_id, amount_cents, ref, last_error, replayed_at, created_at FROM finance_pending_restores WHERE id = ? FOR UPDATE").
		WithArgs(uint64(41)).
		WillReturnRows(sqlmock.NewRows(pendingRestoreColumns()).AddRow(replaySQLSampleRow(created)...))
	// 闭环：CAS 条件必须带 replayed_at IS NULL，参数只有 ID。
	mock.ExpectExec("UPDATE finance_pending_restores SET replayed_at = CURRENT_TIMESTAMP(3), last_error = '' WHERE id = ? AND replayed_at IS NULL").
		WithArgs(uint64(41)).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()

	var seen *finance.PendingRestoreDetail
	var sawTxContext bool
	err := repo.ReplayLocked(context.Background(), 41,
		func(txCtx context.Context, locked *finance.PendingRestoreDetail) error {
			seen = locked
			// 回调拿到的 ctx 必须带事务作用域：回补写入才会落进同一事务。
			sawTxContext = scopeFrom(txCtx) != nil
			return nil
		})
	if err != nil {
		t.Fatalf("ReplayLocked: %v", err)
	}
	if !sawTxContext {
		t.Fatal("回调的 ctx 必须带事务作用域（否则回补写入走自动提交）")
	}
	if seen == nil {
		t.Fatal("回调必须收到锁内快照")
	}
	if seen.ID != 41 || seen.UserID != 508 || seen.AmountCents != 4200 || seen.Ref != "bal-abc123" {
		t.Fatalf("锁内快照字段有误: %+v", seen)
	}
	if seen.ReplayedAt != nil {
		t.Fatal("未闭环记录的快照 ReplayedAt 必须为 nil")
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("SQL 期望未满足: %v", err)
	}
}

// ── 失败路径：回补失败必须回滚 ──────────────────────────────────────────

// TestReplayLockedRollsBackWhenCallbackFails 回调失败 → ROLLBACK，且不提交。
func TestReplayLockedRollsBackWhenCallbackFails(t *testing.T) {
	repo, mock := newStuckReplayRepoWithMock(t)
	created := time.Date(2026, 11, 20, 3, 0, 0, 0, time.UTC)
	boom := errors.New("余额回补失败")

	mock.ExpectBegin()
	mock.ExpectQuery("FROM finance_pending_restores WHERE id = ? FOR UPDATE").
		WithArgs(uint64(41)).
		WillReturnRows(sqlmock.NewRows(pendingRestoreColumns()).AddRow(replaySQLSampleRow(created)...))
	mock.ExpectExec("UPDATE finance_pending_restores SET replayed_at").
		WithArgs(uint64(41)).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectRollback()

	err := repo.ReplayLocked(context.Background(), 41,
		func(context.Context, *finance.PendingRestoreDetail) error { return boom })
	if !errors.Is(err, boom) {
		t.Fatalf("应原样返回回调错误，实际 %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("SQL 期望未满足（可能漏了 ROLLBACK）: %v", err)
	}
}

// ── 失败路径：不存在 / 已闭环 ───────────────────────────────────────────

// TestReplayLockedNotFound 无行 → 域哨兵，且不执行 UPDATE、不提交。
func TestReplayLockedNotFound(t *testing.T) {
	repo, mock := newStuckReplayRepoWithMock(t)
	mock.ExpectBegin()
	mock.ExpectQuery("FROM finance_pending_restores WHERE id = ? FOR UPDATE").
		WithArgs(uint64(999)).
		WillReturnRows(sqlmock.NewRows(pendingRestoreColumns()))
	mock.ExpectRollback()
	// 不设 UPDATE / COMMIT 的期望：一旦发出即为 unexpected call。

	called := false
	err := repo.ReplayLocked(context.Background(), 999,
		func(context.Context, *finance.PendingRestoreDetail) error {
			called = true
			return nil
		})
	if !errors.Is(err, finance.ErrPendingRestoreNotFound) {
		t.Fatalf("应返回 ErrPendingRestoreNotFound，实际 %v", err)
	}
	if called {
		t.Fatal("记录不存在时不得调用回调")
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("SQL 期望未满足: %v", err)
	}
}

// TestReplayLockedAlreadyReplayed 已闭环 → 哨兵，且不执行 UPDATE、不调用回调。
func TestReplayLockedAlreadyReplayed(t *testing.T) {
	repo, mock := newStuckReplayRepoWithMock(t)
	created := time.Date(2026, 11, 20, 3, 0, 0, 0, time.UTC)
	replayed := time.Date(2026, 11, 21, 8, 0, 0, 0, time.UTC)

	row := replaySQLSampleRow(created)
	row[6] = replayed // replayed_at 非 NULL

	mock.ExpectBegin()
	mock.ExpectQuery("FROM finance_pending_restores WHERE id = ? FOR UPDATE").
		WithArgs(uint64(41)).
		WillReturnRows(sqlmock.NewRows(pendingRestoreColumns()).AddRow(row...))
	mock.ExpectRollback()

	called := false
	err := repo.ReplayLocked(context.Background(), 41,
		func(context.Context, *finance.PendingRestoreDetail) error {
			called = true
			return nil
		})
	if !errors.Is(err, finance.ErrPendingRestoreAlreadyReplayed) {
		t.Fatalf("应返回 ErrPendingRestoreAlreadyReplayed，实际 %v", err)
	}
	if called {
		t.Fatal("已闭环记录不得调用回调（否则会再补一次钱）")
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("SQL 期望未满足: %v", err)
	}
}

// TestReplayLockedCASZeroRowsFailsBeforeCallback 闭环 CAS 打 0 行时
// **必须在回补之前失败**：这是「锁被绕过」的唯一信号，继续回补就是白送钱。
func TestReplayLockedCASZeroRowsFailsBeforeCallback(t *testing.T) {
	repo, mock := newStuckReplayRepoWithMock(t)
	created := time.Date(2026, 11, 20, 3, 0, 0, 0, time.UTC)

	mock.ExpectBegin()
	mock.ExpectQuery("FROM finance_pending_restores WHERE id = ? FOR UPDATE").
		WithArgs(uint64(41)).
		WillReturnRows(sqlmock.NewRows(pendingRestoreColumns()).AddRow(replaySQLSampleRow(created)...))
	mock.ExpectExec("UPDATE finance_pending_restores SET replayed_at").
		WithArgs(uint64(41)).
		WillReturnResult(sqlmock.NewResult(0, 0)) // CAS 打 0 行
	mock.ExpectRollback()

	called := false
	err := repo.ReplayLocked(context.Background(), 41,
		func(context.Context, *finance.PendingRestoreDetail) error {
			called = true
			return nil
		})
	if !errors.Is(err, finance.ErrPendingRestoreAlreadyReplayed) {
		t.Fatalf("CAS 0 行应返回已闭环哨兵，实际 %v", err)
	}
	if called {
		t.Fatal("CAS 失败时绝不得调用回补（会凭空加钱）")
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("SQL 期望未满足: %v", err)
	}
}

// ── 参数与零值防御 ──────────────────────────────────────────────────────

// TestReplayLockedRejectsBadArgs 零 ID / nil 回调在发 SQL 前拒绝。
func TestReplayLockedRejectsBadArgs(t *testing.T) {
	repo, mock := newStuckReplayRepoWithMock(t)
	ctx := context.Background()
	if err := repo.ReplayLocked(ctx, 0, func(context.Context, *finance.PendingRestoreDetail) error { return nil }); err == nil {
		t.Error("ID=0 应拒绝")
	}
	if err := repo.ReplayLocked(ctx, 41, nil); err == nil {
		t.Error("nil 回调应拒绝")
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Errorf("不应发生任何 DB 调用: %v", err)
	}
}

// TestStuckReplayRepoZeroValueFailsClosed 零值适配器必须返回明确错误而不是 panic。
func TestStuckReplayRepoZeroValueFailsClosed(t *testing.T) {
	var repo FinanceStuckReplayRepo
	ctx := context.Background()
	if err := repo.ReplayLocked(ctx, 41, func(context.Context, *finance.PendingRestoreDetail) error { return nil }); err == nil {
		t.Error("零值 ReplayLocked 应报错")
	}
	if err := repo.RecordError(ctx, 41, "x"); err == nil {
		t.Error("零值 RecordError 应报错")
	}
	if err := repo.RecordOps(ctx, &finance.OpsAudit{}); err == nil {
		t.Error("零值 RecordOps 应报错")
	}
}

// TestStuckReplayRepoRejectsNilDB 构造期拒绝 nil DB。
func TestStuckReplayRepoRejectsNilDB(t *testing.T) {
	if _, err := NewFinanceStuckReplayRepo(nil); err == nil {
		t.Fatal("nil DB 必须拒绝构造")
	}
}

// TestRecordErrorUsesCASGuard 回写原因必须带 `replayed_at IS NULL` 守卫。
//
// 少了它，一次迟到的重放失败会改写已闭环记录的历史，运营看到
// 「已补 + 报错」的自相矛盾行。
func TestRecordErrorUsesCASGuard(t *testing.T) {
	repo, mock := newStuckReplayRepoWithMock(t)
	mock.ExpectExec("UPDATE finance_pending_restores SET last_error = ? WHERE id = ? AND replayed_at IS NULL").
		WithArgs("回补失败: 余额服务不可用", uint64(41)).
		WillReturnResult(sqlmock.NewResult(0, 1))
	if err := repo.RecordError(context.Background(), 41, "回补失败: 余额服务不可用"); err != nil {
		t.Fatalf("RecordError: %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("SQL 期望未满足: %v", err)
	}
}

// ── 审计 ────────────────────────────────────────────────────────────────

// TestRecordOpsWritesRedactedAudit 审计必须落 `platform_activity_logs`，
// 且描述经过 PII 脱敏。
func TestRecordOpsWritesRedactedAudit(t *testing.T) {
	repo, mock := newStuckReplayRepoWithMock(t)
	mock.ExpectExec("INSERT INTO platform_activity_logs").
		WithArgs(
			"admin",
			sql.NullInt64{Int64: 1, Valid: true},
			"",
			"finance",
			finance.StuckReplayAction,
			// 手机号必须被脱敏成 138****5678。
			"重放滞留回补：记录 41，用户 508，联系电话 138****5678",
			sql.NullString{String: "finance_pending_restore", Valid: true},
			sql.NullInt64{Int64: 41, Valid: true},
			nil,
			sqlmock.AnyArg(), // created_at
		).
		WillReturnResult(sqlmock.NewResult(1, 1))

	err := repo.RecordOps(context.Background(), &finance.OpsAudit{
		ActorType:   "admin",
		ActorID:     1,
		Action:      finance.StuckReplayAction,
		SubjectType: "finance_pending_restore",
		SubjectID:   41,
		Detail:      "重放滞留回补：记录 41，用户 508，联系电话 13812345678",
	})
	if err != nil {
		t.Fatalf("RecordOps: %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("SQL 期望未满足: %v", err)
	}
}

// TestRecordOpsRejectsBadActor 非 admin actor 必须显式失败（不落错误归属的行）。
func TestRecordOpsRejectsBadActor(t *testing.T) {
	repo, mock := newStuckReplayRepoWithMock(t)
	err := repo.RecordOps(context.Background(), &finance.OpsAudit{
		ActorType: "client", ActorID: 508, Action: "x", SubjectID: 41,
	})
	if err == nil {
		t.Fatal("client actor 必须拒绝")
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Errorf("不应发生任何 DB 调用: %v", err)
	}
}

// ── 回补桥接 ────────────────────────────────────────────────────────────

// recordingBalance 是 billing.BalanceOperator 的替身（记录 Restore 入参）。
type recordingBalance struct {
	userIDs []uint64
	amounts []int64
	refs    []string
	err     error
}

func (b *recordingBalance) Deduct(context.Context, uint64, uint64, int64, string) (string, error) {
	return "", errors.New("不应调用 Deduct")
}

func (b *recordingBalance) Restore(_ context.Context, userID uint64, amountCents int64, ref string) error {
	b.userIDs = append(b.userIDs, userID)
	b.amounts = append(b.amounts, amountCents)
	b.refs = append(b.refs, ref)
	return b.err
}

var _ billing.BalanceOperator = (*recordingBalance)(nil)

// TestFinanceBalanceReplayerForwards 桥接必须原样转发 user/amount/ref。
func TestFinanceBalanceReplayerForwards(t *testing.T) {
	bal := &recordingBalance{}
	r, err := NewFinanceBalanceReplayer(bal)
	if err != nil {
		t.Fatalf("NewFinanceBalanceReplayer: %v", err)
	}
	if err := r.ReplayByRef(context.Background(), 508, 4200, "bal-abc123"); err != nil {
		t.Fatalf("ReplayByRef: %v", err)
	}
	if len(bal.refs) != 1 {
		t.Fatalf("应调用 Restore 1 次，实际 %d", len(bal.refs))
	}
	if bal.userIDs[0] != 508 || bal.amounts[0] != 4200 || bal.refs[0] != "bal-abc123" {
		t.Fatalf("转发参数有误: user=%d amount=%d ref=%q", bal.userIDs[0], bal.amounts[0], bal.refs[0])
	}
}

// TestFinanceBalanceReplayerPropagatesError 回补错误必须原样上抛（不得吞）。
func TestFinanceBalanceReplayerPropagatesError(t *testing.T) {
	boom := errors.New("余额服务不可用")
	bal := &recordingBalance{err: boom}
	r, err := NewFinanceBalanceReplayer(bal)
	if err != nil {
		t.Fatalf("NewFinanceBalanceReplayer: %v", err)
	}
	if err := r.ReplayByRef(context.Background(), 508, 4200, "bal-abc123"); !errors.Is(err, boom) {
		t.Fatalf("应原样返回回补错误，实际 %v", err)
	}
}

// TestFinanceBalanceReplayerRejectsInvalidArgs 非法入参在调用 Restore 之前拒绝。
func TestFinanceBalanceReplayerRejectsInvalidArgs(t *testing.T) {
	bal := &recordingBalance{}
	r, err := NewFinanceBalanceReplayer(bal)
	if err != nil {
		t.Fatalf("NewFinanceBalanceReplayer: %v", err)
	}
	for name, c := range map[string]struct {
		user   uint64
		amount int64
		ref    string
	}{
		"用户为 0":   {user: 0, amount: 4200, ref: "bal"},
		"金额为 0":   {user: 508, amount: 0, ref: "bal"},
		"金额为负":    {user: 508, amount: -1, ref: "bal"},
		"ref 全空白": {user: 508, amount: 4200, ref: "   "},
	} {
		t.Run(name, func(t *testing.T) {
			if err := r.ReplayByRef(context.Background(), c.user, c.amount, c.ref); err == nil {
				t.Fatal("非法入参应拒绝")
			}
		})
	}
	if len(bal.refs) != 0 {
		t.Fatalf("非法入参不得调用 Restore，实际 %d 次", len(bal.refs))
	}
}

// TestFinanceBalanceReplayerRejectsNil 构造期拒绝 nil 通道。
func TestFinanceBalanceReplayerRejectsNil(t *testing.T) {
	if _, err := NewFinanceBalanceReplayer(nil); err == nil {
		t.Fatal("nil BalanceOperator 必须拒绝构造")
	}
}

// TestFinanceBalanceReplayerZeroValueFailsClosed 零值桥接不得 panic。
func TestFinanceBalanceReplayerZeroValueFailsClosed(t *testing.T) {
	var r FinanceBalanceReplayer
	if err := r.ReplayByRef(context.Background(), 508, 4200, "bal-abc123"); err == nil {
		t.Fatal("零值桥接应报错")
	}
}
