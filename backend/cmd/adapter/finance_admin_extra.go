package adapter

// 管理端财务运营补充端点的持久化适配器。
//
// # 对应关系
//
//	FinanceAdminExtraRepo → finance.DiffLister
//	                      → finance.AckAdminRepository
//	                      → finance.ReportRepository
//
// 三个接口放在同一个类型上：方法名无冲突，且都只需要一个 `*sql.DB`。
// 拆成三个类型会逼装配层三次传入同一个连接池，却不能提供任何隔离收益
// （它们读的表互不相交，也没有共享的可变状态）。
//
// # 为什么手写 SQL 而不是直接调用 dbgen
//
// `db/queries/finance/admin_extra.sql` 已经登记了本文件使用的全部语句
// （供协调者执行 sqlc 生成同名函数），但**本批次不执行 `sqlc generate`**
// （那是协调者的串行收口动作，见 BATCH-PLAN.md 的并行硬约束）。
// 因此适配器先用参数化常量 SQL 落地，列清单与 `db/gen/models.go` 的
// `FinanceReconciliationDiff` / `FinanceOperation` 逐一对应。
//
// 协调者生成 sqlc 之后，本文件可以逐方法替换为 `r.q.<GeneratedFn>(...)`；
// 替换时**必须保持 WHERE / ORDER BY / 参数顺序逐字不变**，否则分页会错位。
//
// # 跨域读取（只读投影）
//
// 报表要读 billing（`billing_invoices`）、identity（`identity_users`）与
// catalog（`catalog_products` / `catalog_third_product_groups`）的表。
// 按域隔离硬规则，`internal/finance` 不得 import 这些域、也不得自己查它们的表，
// 因此由本装配层做**只读投影**（与 `identity_admin_ops.go` 读 catalog_services
// 同一先例）：只做形状转换与聚合，不做业务裁决，不写任何其它域的表。
//
// # 金额口径
//
// MySQL 的 `SUM(BIGINT)` 是 DECIMAL。所有聚合一律 `CAST(... AS CHAR)` 取回文本，
// 再由 Go 解析成 int64 并检查边界——**绝不**让 DECIMAL 经 float64 中转
// （`service_ledger.go` 的 `aggregateCents` 是同一防线）。超出 int64 时返回错误
// 而不是回绕：一个回绕后的收入合计比报错危险得多。

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"caiwu/reconstruction/internal/finance"
)

// FinanceAdminExtraRepo 实现管理端财务运营的三组只读/核销能力。
type FinanceAdminExtraRepo struct {
	db *sql.DB
}

// NewFinanceAdminExtraRepo 构造；nil DB 直接拒绝（fail-closed）。
func NewFinanceAdminExtraRepo(db *sql.DB) (*FinanceAdminExtraRepo, error) {
	if db == nil {
		return nil, errors.New("adapter: *sql.DB 不能为 nil")
	}
	return &FinanceAdminExtraRepo{db: db}, nil
}

// 编译期断言：接口签名漂移在编译期暴露。
var (
	_ finance.DiffLister          = (*FinanceAdminExtraRepo)(nil)
	_ finance.AckAdminRepository  = (*FinanceAdminExtraRepo)(nil)
	_ finance.ReportRepository    = (*FinanceAdminExtraRepo)(nil)
)

// errFinanceAdminExtraNotReady 是零值适配器被调用时的错误。
var errFinanceAdminExtraNotReady = errors.New(
	"adapter: 财务运营仓储未初始化（请用 NewFinanceAdminExtraRepo 构造）")

// ─────────────────────────────────────────────────────────────
// 1. 对账差异分页
// ─────────────────────────────────────────────────────────────

// listDiffsPageSQL 分页读对账差异。
//
// **不能用 `finance_reconcile_repo.go` 的 `listDiffsSQL`**：那条按状态取前 N 条
// 且不带总数，服务对象是对账任务；运营表格必须能翻页、能显示总数，
// 且需要「不限状态」的查询（回看已处理的历史）。
//
// ORDER BY `created_at DESC, id DESC`：最新发现的差异优先；id 兜住同毫秒并发，
// 保证翻页不重不漏（只按 created_at 排会在同一毫秒的多行间产生不确定顺序）。
// `(sqlc.narg('status') IS NULL OR ...)` 对应 adapter 侧的动态参数：
// nil 时不加状态条件。
const listDiffsPageSQL = `
SELECT id, object_type, object_id, expected_value, actual_value, status,
       details, created_at, resolved_at, resolved_by, resolution_note
FROM finance_reconciliation_diffs
WHERE (? IS NULL OR status = ?)
ORDER BY created_at DESC, id DESC
LIMIT ? OFFSET ?`

// countDiffsSQL 的 WHERE 必须与 listDiffsPageSQL **逐字一致**：
// 两边一旦漂移，就会表现成「最后一页之后仍显示有数据」这类只能靠翻页发现的错乱。
const countDiffsSQL = `
SELECT COUNT(*) FROM finance_reconciliation_diffs WHERE (? IS NULL OR status = ?)`

// ListDiffsPage 返回一页对账差异与总数。
func (r *FinanceAdminExtraRepo) ListDiffsPage(ctx context.Context, q *finance.DiffListQuery) ([]finance.ReconciliationDiff, int64, error) {
	if r == nil || r.db == nil {
		return nil, 0, errFinanceAdminExtraNotReady
	}
	if q == nil {
		return nil, 0, errors.New("adapter: 差异查询条件不能为 nil")
	}
	limit, offset, err := adminExtraPageArgs(q.Limit, q.Offset)
	if err != nil {
		return nil, 0, err
	}
	// 空 status 表示不限：传 NULL 让 SQL 的 `? IS NULL` 分支生效。
	var statusArg any
	if q.Status != "" {
		statusArg = string(q.Status)
	}

	conn := billingConn(ctx, r.db)
	var total int64
	if err := conn.QueryRowContext(ctx, countDiffsSQL, statusArg, statusArg).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("adapter: 统计对账差异失败: %w", err)
	}

	rows, err := conn.QueryContext(ctx, listDiffsPageSQL, statusArg, statusArg, limit, offset)
	if err != nil {
		return nil, 0, fmt.Errorf("adapter: 查询对账差异失败: %w", err)
	}
	defer rows.Close()

	out := make([]finance.ReconciliationDiff, 0, limit)
	for rows.Next() {
		d, serr := scanReconciliationDiff(rows)
		if serr != nil {
			return nil, 0, serr
		}
		out = append(out, *d)
	}
	if rerr := rows.Err(); rerr != nil {
		return nil, 0, fmt.Errorf("adapter: 遍历对账差异失败: %w", rerr)
	}
	return out, total, nil
}

// scanReconciliationDiff 把一行差异扫描成域模型。
//
// 列序必须与 listDiffsPageSQL 的 SELECT 逐字对应；加列时必须同步这里，
// 否则会静默串列（`resolved_at` 被读进 `details` 这类错误不会报错）。
func scanReconciliationDiff(rows *sql.Rows) (*finance.ReconciliationDiff, error) {
	var d finance.ReconciliationDiff
	var status string
	var details []byte
	var resolvedAt sql.NullTime
	var resolvedBy sql.NullInt64
	var note sql.NullString
	if err := rows.Scan(&d.ID, &d.ObjectType, &d.ObjectID, &d.ExpectedValue, &d.ActualValue,
		&status, &details, &d.CreatedAt, &resolvedAt, &resolvedBy, &note); err != nil {
		return nil, fmt.Errorf("adapter: 解析对账差异行失败: %w", err)
	}
	d.Status = finance.DiffStatus(status)
	d.Details = details
	if resolvedAt.Valid {
		t := resolvedAt.Time
		d.ResolvedAt = &t
	}
	if resolvedBy.Valid {
		id, cErr := nullUint64(resolvedBy)
		if cErr != nil {
			return nil, fmt.Errorf("adapter: 差异 %d 的 resolved_by 非法: %w", d.ID, cErr)
		}
		d.ResolvedBy = id
	}
	d.ResolutionNote = note.String
	return &d, nil
}

// ─────────────────────────────────────────────────────────────
// 2. ack_pending 分页 + 核销
// ─────────────────────────────────────────────────────────────

// listAckPendingPageSQL 分页读待核销记录。
//
// 先进先出（created_at ASC）：越早卡住的资金越先处理。
// 只取 status='ack_pending'——processing 仍在进行，succeeded/failed 已终态，
// 三者都不该出现在人工核销队列里。
const listAckPendingPageSQL = `
SELECT id, scope, actor_type, actor_id, request_key, request_hash,
       status, result_json, error_message, trace_id, created_at, finished_at
FROM finance_operations
WHERE status = 'ack_pending'
ORDER BY created_at ASC, id ASC
LIMIT ? OFFSET ?`

// countAckPendingSQL 的 WHERE 必须与 listAckPendingPageSQL 逐字一致。
const countAckPendingSQL = `SELECT COUNT(*) FROM finance_operations WHERE status = 'ack_pending'`

// ListAckPendingPage 返回一页待核销记录与总数。
func (r *FinanceAdminExtraRepo) ListAckPendingPage(ctx context.Context, limit, offset int) ([]finance.Operation, int64, error) {
	if r == nil || r.db == nil {
		return nil, 0, errFinanceAdminExtraNotReady
	}
	lim, off, err := adminExtraPageArgs(limit, offset)
	if err != nil {
		return nil, 0, err
	}
	conn := billingConn(ctx, r.db)

	var total int64
	if err := conn.QueryRowContext(ctx, countAckPendingSQL).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("adapter: 统计 ack_pending 失败: %w", err)
	}

	rows, err := conn.QueryContext(ctx, listAckPendingPageSQL, lim, off)
	if err != nil {
		return nil, 0, fmt.Errorf("adapter: 查询 ack_pending 列表失败: %w", err)
	}
	defer rows.Close()

	out := make([]finance.Operation, 0, lim)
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
			return nil, 0, fmt.Errorf("adapter: 解析 ack_pending 行失败: %w", serr)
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
		return nil, 0, fmt.Errorf("adapter: 遍历 ack_pending 结果集失败: %w", rerr)
	}
	return out, total, nil
}

// resolveAckPendingAdminSQL 人工核销：ack_pending → 终态。
//
// 与 `finance_operation_repo.go` 的 `resolveAckPendingSQL` 的**关键区别**：
// 那条只把 ack_pending 推到 failed（幂等服务内部的「允许同键重试」语义）。
// 运营核销必须按结论决定终态——若确认成功的也写 failed，
// `OperationService.Begin` 会把 failed 当成可重新占用，**同一幂等键的下一次
// 请求会真的执行第二笔扣款**。终态由 Go 侧白名单映射后作为参数传入。
//
// 前缀（`[ack_pending 人工核销 by <operator>]`）在 Go 侧用
// `finance.AckResolvePrefixFormat` 拼装，**不放进 SQL 的 CONCAT**：
// 前缀长度必须与域层的列宽预留来自同一份常量，否则「校验通过但落库超长」
// 会从 422 退化成 500。
//
// **条件 `status='ack_pending'` 是核心**：返回 0 行意味着已被别人核销（或状态
// 已被推进），服务层据此返回 409。若去掉该条件，两个管理员并发核销会互相覆盖
// 对方的处理意见，且第二次调用会「成功」掩盖第一份结论。
const resolveAckPendingAdminSQL = `
UPDATE finance_operations
SET status = ?,
    error_message = ?,
    finished_at = UTC_TIMESTAMP(3)
WHERE id = ? AND status = 'ack_pending'`

// ackResolveStatus 把核对结论映射为操作的**终态**。
//
//	confirmed_success → succeeded：钱确已生效。succeeded 让 Begin 走重放分支
//	                              （返回首次结果），绝不会再执行一次资金操作。
//	confirmed_failure → failed   ：钱未生效，同键重试是安全的（也是期望的）。
//	compensated       → failed   ：已通过线下/其它方式补偿，原操作不再重试。
//
// 未登记的结论一律报错（fail-closed）：默认落到 failed 会让一个拼错的结论
// 意外打开「同键重试」的闸门。
func ackResolveStatus(outcome finance.AckOutcome) (finance.OperationStatus, error) {
	switch outcome {
	case finance.AckConfirmedSuccess:
		return finance.OpSucceeded, nil
	case finance.AckConfirmedFailure, finance.AckCompensated:
		return finance.OpFailed, nil
	default:
		return "", fmt.Errorf("adapter: 未登记的核销结论 %q", outcome)
	}
}

// ResolveAckPending 按核对结论推进终态，返回受影响行数。
//
// note 是服务层给出的「结论 + 依据 + 复核人」；这里前面补上追责用的操作人。
func (r *FinanceAdminExtraRepo) ResolveAckPending(
	ctx context.Context, id, operatorID uint64, outcome finance.AckOutcome, note string,
) (int64, error) {
	if r == nil || r.db == nil {
		return 0, errFinanceAdminExtraNotReady
	}
	if id == 0 {
		return 0, errors.New("adapter: 核销记录 ID 不能为 0")
	}
	if operatorID == 0 {
		return 0, errors.New("adapter: 核销 ack_pending 必须记录操作人")
	}
	if note == "" {
		return 0, errors.New("adapter: 核销 ack_pending 必须写明依据")
	}
	status, err := ackResolveStatus(outcome)
	if err != nil {
		return 0, err
	}
	message := fmt.Sprintf(finance.AckResolvePrefixFormat, operatorID) + note
	res, err := billingConn(ctx, r.db).ExecContext(ctx, resolveAckPendingAdminSQL,
		string(status), message, id)
	if err != nil {
		return 0, fmt.Errorf("adapter: 核销 ack_pending %d 失败: %w", id, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("adapter: 读取核销行数失败: %w", err)
	}
	return n, nil
}

// ─────────────────────────────────────────────────────────────
// 3. 报表
// ─────────────────────────────────────────────────────────────

// 商品销售类账单类型（收入口径的唯一白名单）。
//
// 参数化进 SQL（`type IN (?,?,?)`）而不是硬编码字面量：白名单的唯一来源是
// 这里，改口径只改一处；也让 sqlc 在生成时能把它识别为参数而非自由文本。
var incomeInvoiceTypes = []string{"new", "renew", "upgrade"}

// incomeAggregateSQL 按 `groupBy` 返回对应的「收入 + 订单数」语句与参数。
//
// 三套 SQL 分开写而不是拼 GROUP BY 片段：聚合列必须出现在 GROUP BY 里，
// 而 groupBy 决定的分组键同时决定 JOIN（商品/分组需要 JOIN catalog_products），
// 拼接会让「忘了同步 JOIN」变成静默的全表分组。返回的 SQL 是固定常量，
// **不含任何用户输入**（groupBy 已由服务层白名单校验并与常量一一对应）。
func incomeAggregateSQL(groupBy finance.ReportGroupBy) (string, error) {
	switch groupBy {
	case finance.ReportGroupByProduct:
		return sumProductIncomeByProductSQL, nil
	case finance.ReportGroupByProductGroup:
		return sumProductIncomeByGroupSQL, nil
	case finance.ReportGroupByDay:
		return sumProductIncomeByDaySQL, nil
	default:
		return "", fmt.Errorf("adapter: 不支持的报表分组维度 %q", groupBy)
	}
}

// sumProductIncomeByProductSQL 按商品汇总。
//
//   - 只算 new/renew/upgrade：充值不是商品收入，手工/返利/红字也不是
//   - 金额取 `paid_cents`（实收），不是 `amount_cents`（目录价）
//   - `COUNT(DISTINCT order_id)`：无订单号的账单仍计入收入但不计订单数
//   - `ORDER BY SUM(...)` 用聚合表达式而非别名：MySQL 会对 CAST 成字符串的
//     别名做字典序排序（'9' > '10'），金额排序必须走数值
const sumProductIncomeByProductSQL = `
SELECT i.product_id,
       COALESCE(p.name, '') AS label,
       CAST(COALESCE(SUM(i.paid_cents), 0) AS CHAR) AS income_cents,
       COUNT(DISTINCT i.order_id) AS order_count
FROM billing_invoices i
LEFT JOIN catalog_products p ON p.id = i.product_id
WHERE i.status = 'paid'
  AND i.type IN (?, ?, ?)
  AND i.paid_at IS NOT NULL
  AND i.paid_at >= ?
  AND i.paid_at < ?
GROUP BY i.product_id, p.name
ORDER BY SUM(i.paid_cents) DESC, i.product_id ASC`

// sumProductIncomeByGroupSQL 按三级商品分组汇总。
//
// **不用 marketing 的 `catalog_product_groups`**：那是营销组（多对多），
// 一个商品可属多组，按它汇总会把同一笔收入计入多行。
// 商品表上的 `product_group_id` 是唯一的三级分组归属。
const sumProductIncomeByGroupSQL = `
SELECT p.product_group_id AS group_id,
       COALESCE(g.name, '') AS label,
       CAST(COALESCE(SUM(i.paid_cents), 0) AS CHAR) AS income_cents,
       COUNT(DISTINCT i.order_id) AS order_count
FROM billing_invoices i
LEFT JOIN catalog_products p ON p.id = i.product_id
LEFT JOIN catalog_third_product_groups g ON g.id = p.product_group_id
WHERE i.status = 'paid'
  AND i.type IN (?, ?, ?)
  AND i.paid_at IS NOT NULL
  AND i.paid_at >= ?
  AND i.paid_at < ?
GROUP BY p.product_group_id, g.name
ORDER BY SUM(i.paid_cents) DESC, p.product_group_id ASC`

// sumProductIncomeByDaySQL 按天汇总。
//
// 第一列显式写 `NULL`：三日套 SQL 的扫描目标统一为「可空 ID + label」，
// 让 readIncomeRows 不必按 groupBy 分支（分支正是串列与漏列的高发处）。
// 日期键 `DATE_FORMAT(paid_at, '%Y-%m-%d')`：DSN 是 `loc=UTC` 且会话 `time_zone`
// 为 UTC（platform/db），因此取出的就是 UTC 日期，与 `format: date` 契约一致。
const sumProductIncomeByDaySQL = `
SELECT NULL AS id,
       DATE_FORMAT(i.paid_at, '%Y-%m-%d') AS label,
       CAST(COALESCE(SUM(i.paid_cents), 0) AS CHAR) AS income_cents,
       COUNT(DISTINCT i.order_id) AS order_count
FROM billing_invoices i
WHERE i.status = 'paid'
  AND i.type IN (?, ?, ?)
  AND i.paid_at IS NOT NULL
  AND i.paid_at >= ?
  AND i.paid_at < ?
GROUP BY label
ORDER BY label ASC`

// refundsByProductSQL / refundsByGroupSQL / refundsByDaySQL 是退款侧的配对查询。
//
// **必须与收入分开聚合**：一张账单可对应多笔退款、一笔退款也可能跨多个账单，
// 与收入行 JOIN 会放大收入（fan-out），得到「收入 1000、退款 300、净收入 2100」
// 这类荒谬结果。
//
// 三列的列形与收入侧一致（可空 ID + label + 金额），合并时才能用同一个键；
// 退款侧的 label 也来自同一套 JOIN，因此同名商品/分组能对上。
const (
	refundsByProductSQL = `
SELECT i.product_id,
       COALESCE(p.name, '') AS label,
       CAST(COALESCE(SUM(r.amount_cents), 0) AS CHAR) AS refund_cents
FROM finance_refunds r
JOIN billing_invoices i ON i.id = r.invoice_id
LEFT JOIN catalog_products p ON p.id = i.product_id
WHERE r.status = 'completed'
  AND r.created_at >= ?
  AND r.created_at < ?
GROUP BY i.product_id, p.name`

	refundsByGroupSQL = `
SELECT p.product_group_id AS group_id,
       COALESCE(g.name, '') AS label,
       CAST(COALESCE(SUM(r.amount_cents), 0) AS CHAR) AS refund_cents
FROM finance_refunds r
JOIN billing_invoices i ON i.id = r.invoice_id
LEFT JOIN catalog_products p ON p.id = i.product_id
LEFT JOIN catalog_third_product_groups g ON g.id = p.product_group_id
WHERE r.status = 'completed'
  AND r.created_at >= ?
  AND r.created_at < ?
GROUP BY p.product_group_id, g.name`

	refundsByDaySQL = `
SELECT NULL AS id,
       DATE_FORMAT(r.created_at, '%Y-%m-%d') AS label,
       CAST(COALESCE(SUM(r.amount_cents), 0) AS CHAR) AS refund_cents
FROM finance_refunds r
WHERE r.status = 'completed'
  AND r.created_at >= ?
  AND r.created_at < ?
GROUP BY label`
)

// ProductIncome 按分组维度汇总已付账单与已完成退款。
//
// 实现步骤：
//  1. 取收入侧行（label + income + order_count）
//  2. 取退款侧 map（键与分组维度一致）
//  3. 按收入侧的键合并；**只出现在退款侧的行**（本期无收入但有退款的商品）
//     也要补一行，否则退款会从报表里消失
func (r *FinanceAdminExtraRepo) ProductIncome(
	ctx context.Context, groupBy finance.ReportGroupBy, from, toExclusive time.Time,
) ([]finance.IncomeReportRow, error) {
	if r == nil || r.db == nil {
		return nil, errFinanceAdminExtraNotReady
	}
	incomeSQL, err := incomeAggregateSQL(groupBy)
	if err != nil {
		return nil, err
	}
	conn := billingConn(ctx, r.db)

	income, err := r.readIncomeRows(ctx, conn, incomeSQL, from, toExclusive)
	if err != nil {
		return nil, err
	}
	refunds, err := r.readRefundRows(ctx, conn, groupBy, from, toExclusive)
	if err != nil {
		return nil, err
	}

	rows := make([]finance.IncomeReportRow, 0, len(income)+len(refunds))
	index := make(map[string]int, len(income))
	for i := range income {
		index[groupKey(groupBy, &income[i])] = len(rows)
		rows = append(rows, income[i])
	}
	// 退款并入同一行；**只有退款、没有收入的行**单独成行（本期退款了上期订单
	// 是常态，丢掉它会让运营以为没有退款）。
	for i := range refunds {
		key := groupKey(groupBy, &refunds[i])
		if pos, ok := index[key]; ok {
			// 用加法而不是赋值：同一键理论上只有一行，但若上游 GROUP BY
			// 因数据异常产出重复行，累加至少不会丢掉其中一笔。
			rows[pos].RefundCents += refunds[i].RefundCents
			continue
		}
		index[key] = len(rows)
		rows = append(rows, refunds[i])
	}
	return rows, nil
}

// reportLabel 为分组键列生成稳定的展示名。
//
// 三种情况（**收入侧与退款侧必须调用同一个函数**，否则两侧的键对不上，
// 同一实体在报表里会变成「收入一行、退款一行」）：
//   - 有名字（JOIN 命中商品/分组）→ 原样用名字；
//   - 有 ID 但名字缺失（商品被删、软删）→ `#<id>`，避免多行合并成一行空名称；
//   - 既无名字也无 ID（账单没有 product_id）→ 「未归因」，
//     这是真实事实（如手工账单），不能丢弃也不能显示成空白。
func reportLabel(id sql.NullInt64, label string) string {
	if label != "" {
		return label
	}
	if id.Valid {
		return "#" + strconv.FormatInt(id.Int64, 10)
	}
	return "未归因"
}

// groupKey 返回一行在合并退款时的键（收入与退款两侧必须用同一构造）。
//
// 用 `\x00` 分隔各段防撞键；按天分组时 ProductID 为 nil，id 段为空串。
// 把分组维度也编进键：同一 ID 在「按商品」与「按分组」下是不同实体，
// 混在一个 map 里会互相覆盖。
func groupKey(groupBy finance.ReportGroupBy, row *finance.IncomeReportRow) string {
	id := ""
	if row.ProductID != nil {
		id = strconv.FormatUint(*row.ProductID, 10)
	}
	return string(groupBy) + "\x00" + id + "\x00" + row.Label
}

// readIncomeRows 读收入侧并解析金额。
func (r *FinanceAdminExtraRepo) readIncomeRows(
	ctx context.Context, conn billingQuerier, query string, from, toExclusive time.Time,
) ([]finance.IncomeReportRow, error) {
	args := make([]any, 0, 5)
	for _, t := range incomeInvoiceTypes {
		args = append(args, t)
	}
	args = append(args, from, toExclusive)

	rows, err := conn.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("adapter: 查询商品收入失败: %w", err)
	}
	defer rows.Close()

	var out []finance.IncomeReportRow
	for rows.Next() {
		var id sql.NullInt64
		var label string
		var incomeText string
		var orderCount int64
		if serr := rows.Scan(&id, &label, &incomeText, &orderCount); serr != nil {
			return nil, fmt.Errorf("adapter: 解析商品收入行失败: %w", serr)
		}
		income, cerr := parseCentsText(incomeText)
		if cerr != nil {
			return nil, fmt.Errorf("adapter: 商品收入合计非法: %w", cerr)
		}
		row := finance.IncomeReportRow{
			Label:       reportLabel(id, label),
			IncomeCents: income,
			OrderCount:  orderCount,
		}
		if id.Valid {
			pid, perr := nullUint64(id)
			if perr != nil {
				return nil, fmt.Errorf("adapter: 商品 ID 非法: %w", perr)
			}
			row.ProductID = pid
		}
		out = append(out, row)
	}
	if rerr := rows.Err(); rerr != nil {
		return nil, fmt.Errorf("adapter: 遍历商品收入失败: %w", rerr)
	}
	return out, nil
}

// readRefundRows 读退款侧并按分组维度建行（与收入侧列形一致，便于按键合并）。
//
// 键的构造必须与 readIncomeRows 产出的行一致——否则合并时对不上，
// 表现为「收入与退款各自成为两行」，运营看到的净额永远是错的。
// 三套退款 SQL 的列形统一为「可空 ID + label + 金额」，因此这里不需要按
// groupBy 分支扫描（分支正是串列与漏列的高发处）。
func (r *FinanceAdminExtraRepo) readRefundRows(
	ctx context.Context, conn billingQuerier, groupBy finance.ReportGroupBy, from, toExclusive time.Time,
) ([]finance.IncomeReportRow, error) {
	var query string
	switch groupBy {
	case finance.ReportGroupByProduct:
		query = refundsByProductSQL
	case finance.ReportGroupByProductGroup:
		query = refundsByGroupSQL
	case finance.ReportGroupByDay:
		query = refundsByDaySQL
	default:
		return nil, fmt.Errorf("adapter: 不支持的报表分组维度 %q", groupBy)
	}

	rows, err := conn.QueryContext(ctx, query, from, toExclusive)
	if err != nil {
		return nil, fmt.Errorf("adapter: 查询商品退款失败: %w", err)
	}
	defer rows.Close()

	var out []finance.IncomeReportRow
	for rows.Next() {
		var id sql.NullInt64
		var label string
		var centsText string
		if serr := rows.Scan(&id, &label, &centsText); serr != nil {
			return nil, fmt.Errorf("adapter: 解析退款行失败: %w", serr)
		}
		cents, cerr := parseCentsText(centsText)
		if cerr != nil {
			return nil, fmt.Errorf("adapter: 退款合计非法: %w", cerr)
		}
		row := finance.IncomeReportRow{Label: reportLabel(id, label), RefundCents: cents}
		if id.Valid {
			pid, perr := nullUint64(id)
			if perr != nil {
				return nil, fmt.Errorf("adapter: 退款行商品 ID 非法: %w", perr)
			}
			row.ProductID = pid
		}
		out = append(out, row)
	}
	if rerr := rows.Err(); rerr != nil {
		return nil, fmt.Errorf("adapter: 遍历退款行失败: %w", rerr)
	}
	return out, nil
}

// newUsersByDaySQL 统计每天的新增会员数。
//
// **不按 deleted_at 过滤**：注销不改变「该会员是那天注册的」这一事实；
// 过滤会让历史日报在用户注销后悄悄变小，对不上已发出的报表。
const newUsersByDaySQL = `
SELECT DATE_FORMAT(created_at, '%Y-%m-%d') AS day_key,
       COUNT(*) AS new_users
FROM identity_users
WHERE created_at >= ?
  AND created_at < ?
GROUP BY day_key
ORDER BY day_key ASC`

// paidByDaySQL 统计每天的付费会员数（去重）与实收。
//
// 口径与商品收入报表一致（new/renew/upgrade + paid_cents）。
// `COUNT(DISTINCT user_id)`：同一天付两张账单的会员只算一个「付费会员」。
const paidByDaySQL = `
SELECT DATE_FORMAT(paid_at, '%Y-%m-%d') AS day_key,
       COUNT(DISTINCT user_id) AS paid_users,
       CAST(COALESCE(SUM(paid_cents), 0) AS CHAR) AS income_cents
FROM billing_invoices
WHERE status = 'paid'
  AND type IN (?, ?, ?)
  AND paid_at IS NOT NULL
  AND paid_at >= ?
  AND paid_at < ?
GROUP BY day_key
ORDER BY day_key ASC`

// NewUsersByDay 返回区间内每天的新增会员数（无数据的日期不返回）。
func (r *FinanceAdminExtraRepo) NewUsersByDay(ctx context.Context, from, toExclusive time.Time) ([]finance.DayNewUsers, error) {
	if r == nil || r.db == nil {
		return nil, errFinanceAdminExtraNotReady
	}
	rows, err := billingConn(ctx, r.db).QueryContext(ctx, newUsersByDaySQL, from, toExclusive)
	if err != nil {
		return nil, fmt.Errorf("adapter: 统计新增会员失败: %w", err)
	}
	defer rows.Close()

	var out []finance.DayNewUsers
	for rows.Next() {
		var item finance.DayNewUsers
		if serr := rows.Scan(&item.Day, &item.Count); serr != nil {
			return nil, fmt.Errorf("adapter: 解析新增会员行失败: %w", serr)
		}
		out = append(out, item)
	}
	if rerr := rows.Err(); rerr != nil {
		return nil, fmt.Errorf("adapter: 遍历新增会员失败: %w", rerr)
	}
	return out, nil
}

// PaidByDay 返回区间内每天的付费会员数与实收（无数据的日期不返回）。
func (r *FinanceAdminExtraRepo) PaidByDay(ctx context.Context, from, toExclusive time.Time) ([]finance.DayPaidStat, error) {
	if r == nil || r.db == nil {
		return nil, errFinanceAdminExtraNotReady
	}
	args := make([]any, 0, 5)
	for _, t := range incomeInvoiceTypes {
		args = append(args, t)
	}
	args = append(args, from, toExclusive)

	rows, err := billingConn(ctx, r.db).QueryContext(ctx, paidByDaySQL, args...)
	if err != nil {
		return nil, fmt.Errorf("adapter: 统计付费会员失败: %w", err)
	}
	defer rows.Close()

	var out []finance.DayPaidStat
	for rows.Next() {
		var item finance.DayPaidStat
		var incomeText string
		if serr := rows.Scan(&item.Day, &item.PaidUsers, &incomeText); serr != nil {
			return nil, fmt.Errorf("adapter: 解析付费会员行失败: %w", serr)
		}
		cents, cerr := parseCentsText(incomeText)
		if cerr != nil {
			return nil, fmt.Errorf("adapter: 付费收入合计非法: %w", cerr)
		}
		item.IncomeCents = cents
		out = append(out, item)
	}
	if rerr := rows.Err(); rerr != nil {
		return nil, fmt.Errorf("adapter: 遍历付费会员失败: %w", rerr)
	}
	return out, nil
}

// ─────────────────────────────────────────────────────────────
// 小工具
// ─────────────────────────────────────────────────────────────

// adminExtraPageArgs 归一化分页参数为 int32（SQL 驱动对 LIMIT/OFFSET 的入参类型敏感）。
//
// 负值归零而不是报错：服务层已经归一过一次，能走到这里说明调用方绕过了服务层，
// 此时「尽量给出合理结果」比「整页 500」更安全；上界由 MaxQueryLimit 兜住。
func adminExtraPageArgs(limit, offset int) (int32, int32, error) {
	if limit <= 0 {
		limit = finance.DefaultQueryLimit
	}
	if limit > finance.MaxQueryLimit {
		limit = finance.MaxQueryLimit
	}
	if offset < 0 {
		offset = 0
	}
	// 上界已保证落在 int32 内（MaxQueryLimit=100；offset 的上界由
	// 服务层的 page 夹取保证，这里再挡一次防御性检查）。
	const maxInt32 = int(^uint32(0) >> 1)
	if offset > maxInt32 {
		return 0, 0, fmt.Errorf("adapter: 分页偏移超出范围（%d）", offset)
	}
	return int32(limit), int32(offset), nil //nolint:gosec // G109 误报：两者均已限定在上界内
}

// parseCentsText 把 `CAST(... AS CHAR)` 取回的金额文本解析为 int64 分。
//
// **必须显式检查边界**：`strconv.ParseInt` 在溢出时返回 MaxInt64 + ErrRange，
// 若忽略错误就会静默得到一个「看起来合理」的上限值。聚合金额一旦回绕，
// 报表会给出一个完全错误却不会报错的数字——这是资金系统里最危险的一类失败。
func parseCentsText(text string) (int64, error) {
	text = strings.TrimSpace(text)
	if text == "" {
		return 0, errors.New("金额文本为空")
	}
	// COALESCE(...,0) 保证不会为空，但 SUM 后的 DECIMAL 可能带小数点（理论上不会，
	// 因为列是 BIGINT；防御性拒绝而不是截断）。
	if strings.ContainsAny(text, ".eE") {
		return 0, fmt.Errorf("金额不是整数分：%q", text)
	}
	cents, err := strconv.ParseInt(text, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("金额超出 int64 范围：%q", text)
	}
	return cents, nil
}
