package adapter

// 财务幂等表（`finance_operations`）的持久化适配器。
//
// # 为什么必须有它
//
// `finance.OperationService` 的语义（Begin 原子占用 / failed 重占 /
// ack_pending 409 / 人工核销）此前只在本包外的内存替身上验证过——
// `grep OperationRepository cmd` 零命中（审计 FIN-OP-1）。
// 没有实现意味着生产里的退款、支付、充值都没有这层幂等外壳，
// 而 `ack_pending`（资金已提交但终态记录失败）这条人工核销闭环
// 既没有存储，也没有接口。
//
// # 事务：**故意不走 billingConn**
//
// 幂等外壳按设计位于业务事务**之外**（DOMAIN-MODEL §2.1.3）：
// 若把 `Begin`/`Finish` 包进调用方事务，业务回滚会连幂等事实一起带走，
// 幂等退化成「没有幂等」——重试时既看不到上次的失败记录，也看不到
// 「资金已提交但终态未确认」的 ack_pending。
//
// 因此本适配器**直接用 `r.db`（连接池/自动提交）**，即使 ctx 上挂着
// `txScope` 也不加入。这是全仓唯一一处刻意绕过事务作用域的地方，
// 原因就是上面这条不变量；其它适配器一律走 billingConn。
//
// # 关键实现点
//
//  1. `Begin` 必须是**单条原子语句**（`INSERT ... ON DUPLICATE KEY` + 条件
//     更新），不能用「先查后插」——并发下两个请求都会查空。
//  2. `Finish`/`MarkAckPending`/`ResolveAckPending` 都是**条件更新**：
//     只有当前状态匹配才写入，返回受影响行数。迟到的 worker 不能把
//     `ack_pending` 覆写回 `failed`。

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"caiwu/reconstruction/internal/finance"
)

// FinanceOperationRepo 实现 `finance.OperationRepository`。
type FinanceOperationRepo struct {
	db *sql.DB
}

// NewFinanceOperationRepo 构造；nil DB 直接拒绝（fail-closed）。
func NewFinanceOperationRepo(db *sql.DB) (*FinanceOperationRepo, error) {
	if db == nil {
		return nil, errors.New("adapter: *sql.DB 不能为 nil")
	}
	return &FinanceOperationRepo{db: db}, nil
}

// 编译期断言：接口签名漂移会在编译期暴露。
var _ finance.OperationRepository = (*FinanceOperationRepo)(nil)

// conn 返回幂等表使用的连接：**永远是连接池，不加入业务事务**（见包注释）。
//
// 单独抽成方法而不是内联 r.db，是为了让「绕过事务」这件事在一处可见、
// 有注释，而不是散落在每个方法里让人以为是疏忽。
func (r *FinanceOperationRepo) conn(_ context.Context) billingQuerier { return r.db }

// errOperationRepoNotReady 是零值适配器被调用时的错误。
var errOperationRepoNotReady = errors.New(
	"adapter: 财务幂等仓储未初始化（请用 NewFinanceOperationRepo 构造）")

// financeOperationColumns 是 operations 表的列集，读取顺序与 scan 一致。
const financeOperationColumns = `
  id, scope, actor_type, actor_id, request_key, request_hash,
  status, result_json, error_message, trace_id, created_at, finished_at`

// getOperationByKeySQL 读取既有记录（不加锁）。
//
// **$：`uk_scope_actor_key` 的四列**——与 repo.Begin 的查找键完全一致。
// 少一列会跨 actor 串键（A 的幂等键挡住 B 的合法请求）。
const getOperationByKeySQL = `
SELECT ` + financeOperationColumns + `
FROM finance_operations
WHERE scope = ? AND actor_type = ? AND actor_id = ? AND request_key = ?`

// insertOperationSQL 首次占用：写入 processing 状态。
//
// 不写 created_at（DB 默认值），finished_at 为 NULL。
const insertOperationSQL = `
INSERT INTO finance_operations
  (scope, actor_type, actor_id, request_key, request_hash, status)
VALUES (?, ?, ?, ?, ?, 'processing')`

// reclaimFailedOperationSQL 重新占用一条 failed 记录。
//
// **条件 `status='failed'` 是核心**：只有失败的操作允许同键重试。
// 若允许覆写 succeeded/ack_pending/processing，幂等语义全部崩塌。
// 重置 request_hash：调用方会在 Begin 里比对旧摘要（repo 返回原记录），
// 这里先把记录占成 processing，摘要差异由服务层负责回退。
const reclaimFailedOperationSQL = `
UPDATE finance_operations
SET status = 'processing', request_hash = ?, error_message = NULL,
    finished_at = NULL, trace_id = NULL
WHERE id = ? AND status = 'failed'`

// finishOperationSQL 写终态（仅 processing → 终态）。
const finishOperationSQL = `
UPDATE finance_operations
SET status = ?, result_json = ?, error_message = ?, finished_at = UTC_TIMESTAMP(3)
WHERE id = ? AND status = 'processing'`

// markAckPendingSQL 把 processing 推进为 ack_pending，并写 trace_id。
//
// 迁移文件的 CHECK 要求 ack_pending 必须有 trace_id；
// 条件 `status='processing'` 防止迟到的失败回调把它改回 failed。
const markAckPendingSQL = `
UPDATE finance_operations
SET status = 'ack_pending', trace_id = ?, finished_at = UTC_TIMESTAMP(3)
WHERE id = ? AND status = 'processing'`

// resolveAckPendingSQL 人工核销：ack_pending → failed，并记录处理依据。
//
// **只允许 ack_pending → failed**：核销的含义是「资金已提交，人工确认后
// 允许同键重试或关闭」。若允许改成 succeeded，人工就成了伪造终态的通道。
// `error_message` 写核销依据（note 列不存在，复用 error_message，
// 前缀标明是人工核销），保留 operator_id 供追责。
const resolveAckPendingSQL = `
UPDATE finance_operations
SET status = 'failed',
    error_message = CONCAT('[ack_pending 人工核销 by ', ?, '] ', ?),
    finished_at = UTC_TIMESTAMP(3)
WHERE id = ? AND status = 'ack_pending'`

// listAckPendingSQL 列出待核销记录（运营查询入口）。
const listAckPendingSQL = `
SELECT ` + financeOperationColumns + `
FROM finance_operations
WHERE status = 'ack_pending'
ORDER BY created_at ASC
LIMIT ?`

// Begin 原子占用幂等键。
func (r *FinanceOperationRepo) Begin(ctx context.Context, op *finance.Operation) (*finance.Operation, bool, error) {
	if r == nil || r.db == nil {
		return nil, false, errOperationRepoNotReady
	}
	if op == nil {
		return nil, false, errors.New("adapter: operation 不能为 nil")
	}
	conn := r.conn(ctx)

	// 单条 INSERT：键不存在 → 写入 processing。
	_, err := conn.ExecContext(ctx, insertOperationSQL,
		op.Scope, op.ActorType, op.ActorID, op.RequestKey, op.RequestHash)
	if err == nil {
		// 新插入：回读拿自增 ID（caller 需要它去 Finish）。
		existing, gerr := r.getByKey(ctx, conn, op)
		if gerr != nil {
			return nil, false, fmt.Errorf("adapter: 占用后回读幂等记录失败: %w", gerr)
		}
		op.ID = existing.ID
		return existing, true, nil
	}
	if !isDuplicateKey(err) {
		return nil, false, fmt.Errorf("adapter: 占用幂等键失败: %w", err)
	}

	// 键已存在：读出原记录。
	//
	// **不需要 FOR UPDATE**：后续「failed 重占」是单条 CAS
	// （`WHERE id=? AND status='failed'`），原子性由它保证。
	// 加行锁反而要求调用方必须开事务，而幂等外壳按设计在业务事务之外。
	existing, gerr := r.getByKey(ctx, conn, op)
	if gerr != nil {
		return nil, false, fmt.Errorf("adapter: 读取既有幂等记录失败: %w", gerr)
	}

	switch existing.Status {
	case finance.OpFailed:
		// 失败记录允许同键重试：原子重占。affected 0 说明被别人抢先重占
		// （并发），按 processing 处理（让服务层返回 409 并发中）。
		res, uerr := conn.ExecContext(ctx, reclaimFailedOperationSQL,
			op.RequestHash, existing.ID)
		if uerr != nil {
			return nil, false, fmt.Errorf("adapter: 重占失败的幂等记录失败: %w", uerr)
		}
		n, rerr := res.RowsAffected()
		if rerr != nil {
			return nil, false, fmt.Errorf("adapter: 读取重占行数失败: %w", rerr)
		}
		if n == 0 {
			// 已被并发重占：返回原记录（服务层看到 processing → 409）
			return existing, false, nil
		}
		// 占用成功：回填摘要并回返回**原记录**（服务层要拿旧 hash 比对）
		op.ID = existing.ID
		return existing, true, nil
	case finance.OpProcessing, finance.OpSucceeded, finance.OpAckPending:
		// 不占用；返回原记录由服务层决定（409 / 重放 / ack_pending 409）
		return existing, false, nil
	default:
		// 状态被外部写坏：fail-closed
		return nil, false, fmt.Errorf("adapter: 幂等记录 %d 状态异常 %q", existing.ID, existing.Status)
	}
}

// Finish 写入终态（仅 processing → 终态）。
func (r *FinanceOperationRepo) Finish(ctx context.Context, id uint64, status finance.OperationStatus, result []byte, errMsg string) (int64, error) {
	if r == nil || r.db == nil {
		return 0, errOperationRepoNotReady
	}
	if !status.Valid() {
		return 0, fmt.Errorf("adapter: 非法的幂等终态 %q", status)
	}
	if status == finance.OpAckPending {
		// ack_pending 必须走 MarkAckPending（需 trace_id，迁移 CHECK 强制）
		return 0, errors.New("adapter: ack_pending 必须用 MarkAckPending 写入（需 trace_id）")
	}
	// result_json 是 JSON 列，NULL 表示无结果；空切片会以「不是合法 JSON」被拒。
	var resultArg any
	if len(result) > 0 {
		resultArg = result
	}
	var errArg any
	if errMsg != "" {
		errArg = errMsg
	}
	res, err := r.conn(ctx).ExecContext(ctx, finishOperationSQL,
		string(status), resultArg, errArg, id)
	if err != nil {
		return 0, fmt.Errorf("adapter: 写入幂等终态失败（id=%d）: %w", id, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("adapter: 读取幂等终态行数失败: %w", err)
	}
	return n, nil
}

// MarkAckPending 把 processing 推进为 ack_pending。
func (r *FinanceOperationRepo) MarkAckPending(ctx context.Context, id uint64, traceID string) (int64, error) {
	if r == nil || r.db == nil {
		return 0, errOperationRepoNotReady
	}
	if traceID == "" {
		// 迁移 CHECK 会拒绝，提前给出可读错误
		return 0, errors.New("adapter: ack_pending 必须带 trace_id")
	}
	res, err := r.conn(ctx).ExecContext(ctx, markAckPendingSQL, traceID, id)
	if err != nil {
		return 0, fmt.Errorf("adapter: 标记 ack_pending 失败（id=%d）: %w", id, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("adapter: 读取 ack_pending 行数失败: %w", err)
	}
	return n, nil
}

// ResolveAckPending 人工核销（ack_pending → failed）。
func (r *FinanceOperationRepo) ResolveAckPending(ctx context.Context, id, operatorID uint64, note string) (int64, error) {
	if r == nil || r.db == nil {
		return 0, errOperationRepoNotReady
	}
	if operatorID == 0 {
		return 0, errors.New("adapter: 核销 ack_pending 必须记录操作人")
	}
	if note == "" {
		return 0, errors.New("adapter: 核销 ack_pending 必须写明依据")
	}
	res, err := r.conn(ctx).ExecContext(ctx, resolveAckPendingSQL,
		operatorID, note, id)
	if err != nil {
		return 0, fmt.Errorf("adapter: 核销 ack_pending 失败（id=%d）: %w", id, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("adapter: 读取核销行数失败: %w", err)
	}
	return n, nil
}

// ListAckPending 列出待核销记录。
func (r *FinanceOperationRepo) ListAckPending(ctx context.Context, limit int) ([]finance.Operation, error) {
	if r == nil || r.db == nil {
		return nil, errOperationRepoNotReady
	}
	if limit <= 0 {
		limit = 50
	}
	rows, err := r.conn(ctx).QueryContext(ctx, listAckPendingSQL, limit)
	if err != nil {
		return nil, fmt.Errorf("adapter: 查询 ack_pending 列表失败: %w", err)
	}
	defer rows.Close()

	var out []finance.Operation
	for rows.Next() {
		var o finance.Operation
		var status string
		var resultJSON []byte
		var errMsg, traceID sql.NullString
		var finishedAt sql.NullTime
		if serr := rows.Scan(
			&o.ID, &o.Scope, &o.ActorType, &o.ActorID, &o.RequestKey, &o.RequestHash,
			&status, &resultJSON, &errMsg, &traceID, &o.CreatedAt, &finishedAt,
		); serr != nil {
			return nil, fmt.Errorf("adapter: 解析 ack_pending 行失败: %w", serr)
		}
		o.Status = finance.OperationStatus(status)
		o.ResultJSON = resultJSON
		o.ErrorMessage = errMsg.String
		o.TraceID = traceID.String
		if finishedAt.Valid {
			t := finishedAt.Time
			o.FinishedAt = &t
		}
		out = append(out, o)
	}
	if rerr := rows.Err(); rerr != nil {
		return nil, fmt.Errorf("adapter: 遍历 ack_pending 结果集失败: %w", rerr)
	}
	return out, nil
}

// getByKey 按唯一键读记录。
func (r *FinanceOperationRepo) getByKey(ctx context.Context, conn billingQuerier, op *finance.Operation) (*finance.Operation, error) {
	return scanOperationRow(conn.QueryRowContext(ctx, getOperationByKeySQL,
		op.Scope, op.ActorType, op.ActorID, op.RequestKey))
}

// scanOperationRow 把一行扫描成域模型。
func scanOperationRow(row *sql.Row) (*finance.Operation, error) {
	var o finance.Operation
	var status string
	var resultJSON []byte
	var errMsg, traceID sql.NullString
	var finishedAt sql.NullTime
	err := row.Scan(
		&o.ID, &o.Scope, &o.ActorType, &o.ActorID, &o.RequestKey, &o.RequestHash,
		&status, &resultJSON, &errMsg, &traceID, &o.CreatedAt, &finishedAt,
	)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, errors.New("adapter: 幂等记录不存在")
		}
		return nil, err
	}
	o.Status = finance.OperationStatus(status)
	o.ResultJSON = resultJSON
	o.ErrorMessage = errMsg.String
	o.TraceID = traceID.String
	if finishedAt.Valid {
		t := finishedAt.Time
		o.FinishedAt = &t
	}
	return &o, nil
}
