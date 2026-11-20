package adapter

// 财务幂等表的 SQL 执行测试（`finance_operation_repo.go` 此前全部 0%）。
//
// # 为什么这条链路值得单独测
//
// 幂等外壳是**资金写操作防重复的唯一应用层闸门**。它的 SQL 有三处
// 一旦写错就只会「静默多退一次钱」的地方：
//   - `Begin` 的查找键必须是 `(scope, actor_type, actor_id, request_key)` 四列——
//     少一列会让 A 的幂等键挡住 B 的合法请求；
//   - `reclaimFailedOperationSQL` 的 `AND status='failed'`——放宽会把
//     succeeded/processing 的记录改回 processing，幂等语义崩塌；
//   - `resolveAckPendingSQL` 的 `AND status='ack_pending'` 与
//     `status='failed'`——允许改成 succeeded 就等于「人工伪造终态」。
//
// 12 列的扫描顺序也在这里被钉死（含 4 个可空列）。

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/go-sql-driver/mysql"

	"caiwu/reconstruction/internal/finance"
)

func newFinanceOperationRepoMust(t *testing.T, db *sql.DB) *FinanceOperationRepo {
	t.Helper()
	r, err := NewFinanceOperationRepo(db)
	if err != nil {
		t.Fatalf("NewFinanceOperationRepo: %v", err)
	}
	return r
}

// operationColumns 是 financeOperationColumns 的列名（与扫描顺序一致）。
var operationColumns = []string{
	"id", "scope", "actor_type", "actor_id", "request_key", "request_hash",
	"status", "result_json", "error_message", "trace_id", "created_at", "finished_at",
}

// operationRow 构造一行**未结束**的 operations 记录
// （ID 固定为 21：本文件所有用例共用同一幂等键；finished_at 为 NULL）。
func operationRow(status string) *sqlmock.Rows {
	return sqlmock.NewRows(operationColumns).AddRow(
		uint64(21), "refund", "admin", uint64(7), "rk-1", "hash-1",
		status, nil, nil, nil, testTime, nil,
	)
}

// TestSQLOperationBeginInsertsThenReadsBack 首次占用：INSERT processing 后回读 ID。
func TestSQLOperationBeginInsertsThenReadsBack(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newFinanceOperationRepoMust(t, db)

	mock.ExpectExec("INSERT INTO finance_operations (scope, actor_type, actor_id, request_key, request_hash, status) VALUES (?, ?, ?, ?, ?, 'processing')").
		WithArgs("refund", "admin", uint64(7), "rk-1", "hash-1").
		WillReturnResult(sqlmock.NewResult(21, 1))
	mock.ExpectQuery("SELECT id, scope, actor_type, actor_id, request_key, request_hash, status, result_json, error_message, trace_id, created_at, finished_at FROM finance_operations WHERE scope = ? AND actor_type = ? AND actor_id = ? AND request_key = ?").
		WithArgs("refund", "admin", uint64(7), "rk-1").
		WillReturnRows(operationRow("processing"))

	op, proceed, err := repo.Begin(context.Background(), &finance.Operation{
		Scope: "refund", ActorType: "admin", ActorID: 7,
		RequestKey: "rk-1", RequestHash: "hash-1",
	})
	if err != nil {
		t.Fatalf("Begin: %v", err)
	}
	if !proceed {
		t.Fatal("首次占用应 Proceed=true")
	}
	if op.ID != 21 || op.Status != finance.OpProcessing {
		t.Fatalf("回读记录错误: %+v", op)
	}
	mustMet(t, mock)
}

// TestSQLOperationBeginReclaimsFailed **failed 可重占**：CAS 带 status='failed'。
func TestSQLOperationBeginReclaimsFailed(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newFinanceOperationRepoMust(t, db)

	mock.ExpectExec("INSERT INTO finance_operations").
		WillReturnError(&mysql.MySQLError{Number: 1062, Message: "Duplicate entry 'x' for key 'uk_scope_actor_key'"})
	mock.ExpectQuery("FROM finance_operations WHERE scope = ? AND actor_type = ? AND actor_id = ? AND request_key = ?").
		WithArgs("refund", "admin", uint64(7), "rk-1").
		WillReturnRows(operationRow("failed"))
	mock.ExpectExec("UPDATE finance_operations SET status = 'processing', request_hash = ?, error_message = NULL, finished_at = NULL, trace_id = NULL WHERE id = ? AND status = 'failed'").
		WithArgs("hash-2", uint64(21)).
		WillReturnResult(sqlmock.NewResult(0, 1))

	op, proceed, err := repo.Begin(context.Background(), &finance.Operation{
		Scope: "refund", ActorType: "admin", ActorID: 7,
		RequestKey: "rk-1", RequestHash: "hash-2",
	})
	if err != nil {
		t.Fatalf("Begin: %v", err)
	}
	if !proceed {
		t.Fatal("failed 记录应允许同键重试")
	}
	if op.ID != 21 {
		t.Fatalf("回占记录 ID = %d，期望 21", op.ID)
	}
	mustMet(t, mock)
}

// TestSQLOperationBeginFailedReclaimLostToConcurrent 重占 0 行 = 并发抢占 → Proceed=false。
func TestSQLOperationBeginFailedReclaimLostToConcurrent(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newFinanceOperationRepoMust(t, db)

	mock.ExpectExec("INSERT INTO finance_operations").
		WillReturnError(&mysql.MySQLError{Number: 1062, Message: "uk_scope_actor_key"})
	mock.ExpectQuery("FROM finance_operations").
		WillReturnRows(operationRow("failed"))
	mock.ExpectExec("UPDATE finance_operations SET status = 'processing'").
		WillReturnResult(sqlmock.NewResult(0, 0)) // 被并发抢先

	_, proceed, err := repo.Begin(context.Background(), &finance.Operation{
		Scope: "refund", ActorType: "admin", ActorID: 7,
		RequestKey: "rk-1", RequestHash: "hash-2",
	})
	if err != nil {
		t.Fatalf("Begin: %v", err)
	}
	if proceed {
		t.Fatal("并发重占失败时必须 Proceed=false（服务层据此返回 409）")
	}
	mustMet(t, mock)
}

// TestSQLOperationBeginRejectsNonRetryableStates processing/succeeded/ack_pending
// 一律不占用（服务层据此返回 409 / 重放 / ack_pending）。
func TestSQLOperationBeginRejectsNonRetryableStates(t *testing.T) {
	for _, st := range []string{"processing", "succeeded", "ack_pending"} {
		t.Run(st, func(t *testing.T) {
			db, mock := newMockDB(t)
			repo := newFinanceOperationRepoMust(t, db)

			mock.ExpectExec("INSERT INTO finance_operations").
				WillReturnError(&mysql.MySQLError{Number: 1062, Message: "uk"})
			mock.ExpectQuery("FROM finance_operations").
				WillReturnRows(operationRow(st))

			op, proceed, err := repo.Begin(context.Background(), &finance.Operation{
				Scope: "refund", ActorType: "admin", ActorID: 7, RequestKey: "rk-1",
			})
			if err != nil {
				t.Fatalf("Begin: %v", err)
			}
			if proceed {
				t.Fatalf("%s 状态不得被重占", st)
			}
			if op == nil || string(op.Status) != st {
				t.Fatalf("应返回原记录供服务层判断，实际 %+v", op)
			}
			mustMet(t, mock)
		})
	}
}

// TestSQLOperationBeginCorruptedStatusFailsClosed 未知状态必须报错（不得当成可重试）。
func TestSQLOperationBeginCorruptedStatusFailsClosed(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newFinanceOperationRepoMust(t, db)

	mock.ExpectExec("INSERT INTO finance_operations").
		WillReturnError(&mysql.MySQLError{Number: 1062, Message: "uk"})
	mock.ExpectQuery("FROM finance_operations").
		WillReturnRows(operationRow("weird"))

	if _, _, err := repo.Begin(context.Background(), &finance.Operation{
		Scope: "refund", ActorType: "admin", ActorID: 7, RequestKey: "rk-1",
	}); err == nil {
		t.Fatal("状态被外部写坏时必须 fail-closed")
	}
	mustMet(t, mock)
}

// TestSQLOperationFinishArgs 终态写入的参数顺序与 JSON NULL 语义。
func TestSQLOperationFinishArgs(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newFinanceOperationRepoMust(t, db)

	mock.ExpectExec("UPDATE finance_operations SET status = ?, result_json = ?, error_message = ?, finished_at = UTC_TIMESTAMP(3) WHERE id = ? AND status = 'processing'").
		WithArgs("succeeded", []byte(`{"ok":true}`), nil, uint64(21)).
		WillReturnResult(sqlmock.NewResult(0, 1))

	n, err := repo.Finish(context.Background(), 21, finance.OpSucceeded, []byte(`{"ok":true}`), "")
	if err != nil || n != 1 {
		t.Fatalf("Finish = (%d, %v)，期望 (1, nil)", n, err)
	}
	mustMet(t, mock)
}

// TestSQLOperationFinishRejectsAckPending ack_pending 必须走 MarkAckPending（需 trace_id）。
func TestSQLOperationFinishRejectsAckPending(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newFinanceOperationRepoMust(t, db)

	if _, err := repo.Finish(context.Background(), 21, finance.OpAckPending, nil, ""); err == nil {
		t.Fatal("ack_pending 不得经 Finish 写入（缺少 trace_id 会违反迁移 CHECK）")
	}
	mustMet(t, mock) // 不得发 SQL
}

// TestSQLOperationMarkAckPendingRequiresTraceID trace_id 是 CHECK 的硬要求。
func TestSQLOperationMarkAckPendingRequiresTraceID(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newFinanceOperationRepoMust(t, db)

	if _, err := repo.MarkAckPending(context.Background(), 21, ""); err == nil {
		t.Fatal("空 trace_id 必须拒绝")
	}
	mustMet(t, mock)

	mock.ExpectExec("UPDATE finance_operations SET status = 'ack_pending', trace_id = ?, finished_at = UTC_TIMESTAMP(3) WHERE id = ? AND status = 'processing'").
		WithArgs("trace-1", uint64(21)).
		WillReturnResult(sqlmock.NewResult(0, 1))
	if n, err := repo.MarkAckPending(context.Background(), 21, "trace-1"); err != nil || n != 1 {
		t.Fatalf("MarkAckPending = (%d, %v)，期望 (1, nil)", n, err)
	}
	mustMet(t, mock)
}

// TestSQLOperationResolveAckPendingGuards 人工核销必须：操作人 + 依据 + 前置状态。
func TestSQLOperationResolveAckPendingGuards(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newFinanceOperationRepoMust(t, db)

	if _, err := repo.ResolveAckPending(context.Background(), 21, 0, "已核对"); err == nil {
		t.Fatal("必须记录操作人")
	}
	if _, err := repo.ResolveAckPending(context.Background(), 21, 7, ""); err == nil {
		t.Fatal("必须写明依据")
	}
	mustMet(t, mock) // 两条都不得发 SQL

	mock.ExpectExec("UPDATE finance_operations SET status = 'failed', error_message = CONCAT('[ack_pending 人工核销 by ', ?, '] ', ?), finished_at = UTC_TIMESTAMP(3) WHERE id = ? AND status = 'ack_pending'").
		WithArgs(uint64(7), "已核对银行流水", uint64(21)).
		WillReturnResult(sqlmock.NewResult(0, 1))
	if n, err := repo.ResolveAckPending(context.Background(), 21, 7, "已核对银行流水"); err != nil || n != 1 {
		t.Fatalf("ResolveAckPending = (%d, %v)，期望 (1, nil)", n, err)
	}
	mustMet(t, mock)
}

// TestSQLOperationListAckPendingScan 12 列扫描（含 result_json/error/trace/finished_at）。
func TestSQLOperationListAckPendingScan(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newFinanceOperationRepoMust(t, db)

	finished := time.Date(2026, 11, 18, 13, 0, 0, 0, time.UTC)
	mock.ExpectQuery("FROM finance_operations WHERE status = 'ack_pending' ORDER BY created_at ASC LIMIT ?").
		WithArgs(50). // limit<=0 → 默认 50
		WillReturnRows(sqlmock.NewRows(operationColumns).AddRow(
			uint64(21), "refund", "admin", uint64(7), "rk-1", "hash-1",
			"ack_pending", []byte(`{"trace":"t"}`), "上游超时", "trace-1", testTime, finished,
		))

	list, err := repo.ListAckPending(context.Background(), 0)
	if err != nil {
		t.Fatalf("ListAckPending: %v", err)
	}
	if len(list) != 1 {
		t.Fatalf("条数 = %d，期望 1", len(list))
	}
	op := list[0]
	if op.ID != 21 || op.Scope != "refund" || op.ActorID != 7 || op.RequestHash != "hash-1" {
		t.Fatalf("主键/键区映射错误: %+v", op)
	}
	if op.Status != finance.OpAckPending || op.ErrorMessage != "上游超时" || op.TraceID != "trace-1" {
		t.Fatalf("状态/错误/trace 映射错误: %+v", op)
	}
	if string(op.ResultJSON) != `{"trace":"t"}` {
		t.Fatalf("result_json 映射错误: %s", op.ResultJSON)
	}
	if op.FinishedAt == nil || !op.FinishedAt.Equal(finished) {
		t.Fatalf("finished_at 映射错误: %v", op.FinishedAt)
	}
	mustMet(t, mock)
}

// TestSQLOperationBeginNilRejected nil 入参必须报错且不发 SQL。
func TestSQLOperationBeginNilRejected(t *testing.T) {
	db, mock := newMockDB(t)
	repo := newFinanceOperationRepoMust(t, db)

	if _, _, err := repo.Begin(context.Background(), nil); err == nil {
		t.Fatal("nil operation 必须拒绝")
	}
	mustMet(t, mock)
}

// TestSQLOperationNotReadyZeroValue 零值适配器必须报普通错误（不得 panic）。
func TestSQLOperationNotReadyZeroValue(t *testing.T) {
	var repo FinanceOperationRepo
	_, _, err := repo.Begin(context.Background(), &finance.Operation{})
	if err == nil {
		t.Fatal("零值适配器必须报错而不是 panic（panic 会被 handler 归一成 500）")
	}
	// 必须是「未初始化」哨兵，而不是空指针 panic 被 recover 出来的泛化错误。
	if !errors.Is(err, errOperationRepoNotReady) {
		t.Fatalf("错误应为 errOperationRepoNotReady，实际 %v", err)
	}
}
