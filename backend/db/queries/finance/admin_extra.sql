-- 管理端财务运营补充端点（internal/finance/admin_extra.go）的查询声明。
--
-- 覆盖六条端点：
--   GET  /api/v1/admin/finance/reconciliation_diffs
--   GET  /api/v1/admin/finance/ack_pending_operations
--   GET  /api/v1/admin/finance/reports/product_income
--   GET  /api/v1/admin/finance/reports/new_customer_daily
--
-- 写操作里**只有 ack_pending 核销**放在这里：
-- 它按结论决定终态（succeeded / failed），与 `finance_operation_repo.go` 里
-- 「一律 failed」的幂等服务内部核销语义不同，必须单独声明。
-- 对账差异的 Resolve 仍复用 `finance_reconcile_repo.go` 的条件更新（同一口径，
-- 不重复声明，避免两个写口漂移）。
--
-- 约束：
--   - 金额一律 BIGINT 分；`SUM(BIGINT)` 在 MySQL 里是 DECIMAL，必须先
--     `CAST(... AS CHAR)` 再在 Go 侧做 int64 边界检查（与 service_ledger.sql 同做法，
--     禁止把 DECIMAL 经 float64 转换）。
--   - 报表口径见 `internal/finance/admin_extra.go` 的 `ReportService.ProductIncome`：
--     **只统计商品销售类账单**（new/renew/upgrade）与**已完成退款**（status='completed'）。
--   - 退款按 `finance_refunds.created_at` 落入窗口，再按 `invoice_id` 归因到商品；
--     没有 invoice_id 的退款无法归因，不计入任何行（INNER JOIN 自然排除）。
--   - 日期键一律 `DATE_FORMAT(..., '%Y-%m-%d')`：DATETIME(3) 列按 UTC 存储，
--     因此取出的日期就是 UTC 日期，与 OpenAPI 的 `format: date` 一致。
--   - 分页必须 `LIMIT ? OFFSET ?`，总数由配对的 Count 查询单独给出；
--     两者 WHERE 必须逐字一致。
--   - 收入与退款**分开聚合**：一张账单可对应多笔退款、一笔退款也可能跨多个账单，
--     与收入行 JOIN 会放大收入（fan-out）。合并（求和）在 Go 侧按同一个键完成。

-- ---------------------------------------------------------------------------
-- 对账差异（finance_reconciliation_diffs，000001 §6）
-- ---------------------------------------------------------------------------

-- name: ListReconciliationDiffsPage :many
-- 运营查询：`status` 为 NULL 表示不限状态（同时看 open 与已处理的历史）。
-- 排序 `created_at DESC, id DESC`：最新发现的差异优先处理；id 兜住同毫秒并发。
-- `(narg IS NULL OR col = narg)` 与 accounts.sql:ListLedgerEntries 同一写法：
-- 让 sqlc 生成 `sql.NullString` 而不是让它猜 COALESCE 的类型。
SELECT id, object_type, object_id, expected_value, actual_value, status,
       details, created_at, resolved_at, resolved_by, resolution_note
FROM finance_reconciliation_diffs
WHERE (sqlc.narg('status') IS NULL OR status = sqlc.narg('status'))
ORDER BY created_at DESC, id DESC
LIMIT ? OFFSET ?;

-- name: CountReconciliationDiffs :one
-- ListReconciliationDiffsPage 的配对数；WHERE 必须与列表逐字一致。
SELECT COUNT(*)
FROM finance_reconciliation_diffs
WHERE (sqlc.narg('status') IS NULL OR status = sqlc.narg('status'));

-- ---------------------------------------------------------------------------
-- ack_pending（finance_operations，000001 §5）
-- ---------------------------------------------------------------------------

-- name: ListAckPendingOperationsPage :many
-- 待人工核销队列：先进先出（created_at ASC），越早卡住的越先处理。
-- 只取 status='ack_pending'——这是「资金已提交但终态未确认」的唯一可运营状态；
-- processing 属于进行中，succeeded/failed 已终态，都不该出现在核销队列里。
SELECT id, scope, actor_type, actor_id, request_key, request_hash,
       status, result_json, error_message, trace_id, created_at, finished_at
FROM finance_operations
WHERE status = 'ack_pending'
ORDER BY created_at ASC, id ASC
LIMIT ? OFFSET ?;

-- name: CountAckPendingOperations :one
SELECT COUNT(*) FROM finance_operations WHERE status = 'ack_pending';

-- name: ResolveAckPendingByOutcome :execrows
-- 运营核销：ack_pending → 由结论决定的终态。
--
-- **终态由 `sqlc.arg('status')` 传入，不在 SQL 里写死 failed**：
--   confirmed_success → succeeded（钱确已生效；同键重试必须走重放，不能再扣一次）
--   confirmed_failure → failed   （钱未生效，允许同键重试）
--   compensated       → failed   （已线下补偿，原操作不再重试）
-- 若一律写 failed，`OperationService.Begin` 会把 failed 当成可重新占用，
-- 同一幂等键的下一次请求会真的执行第二笔资金操作。
--
-- `error_message` 承载「操作人 + 结论 + 依据 + 复核人」的整段审计文字，
-- 由 Go 侧拼装（`finance.AckResolvePrefixFormat`），前缀长度与域层列宽预留同源。
--
-- **条件 `status='ack_pending'`**：返回 0 行 = 已被别人核销，服务层据此 409。
-- 去掉该条件会让两个管理员并发核销互相覆盖对方的处理意见。
UPDATE finance_operations
SET status = sqlc.arg('status'),
    error_message = sqlc.arg('note'),
    finished_at = CURRENT_TIMESTAMP(3)
WHERE id = sqlc.arg('id') AND status = 'ack_pending';

-- ---------------------------------------------------------------------------
-- 商品收入报表
-- ---------------------------------------------------------------------------

-- name: SumProductIncomeByProduct :many
-- 按商品汇总已付账单的实收与订单数。
--   - 只算 new/renew/upgrade：充值、手工、返利、红字都不是商品销售收入
--   - 金额取 paid_cents（实收），不是 amount_cents（目录价）
--   - order_count 用 COUNT(DISTINCT order_id)：无订单号的账单仍计入收入但不计订单数
-- 排序按**数值**而非 CAST 后的字符串：`ORDER BY income_cents` 会变成字典序
-- （'9' > '10'），因此重复写聚合表达式。
SELECT i.product_id,
       COALESCE(p.name, '') AS label,
       CAST(COALESCE(SUM(i.paid_cents), 0) AS CHAR) AS income_cents,
       COUNT(DISTINCT i.order_id) AS order_count
FROM billing_invoices i
LEFT JOIN catalog_products p ON p.id = i.product_id
WHERE i.status = 'paid'
  AND i.type IN ('new', 'renew', 'upgrade')
  AND i.paid_at IS NOT NULL
  AND i.paid_at >= ?
  AND i.paid_at < ?
GROUP BY i.product_id, p.name
ORDER BY SUM(i.paid_cents) DESC, i.product_id ASC;

-- name: SumProductRefundsByProduct :many
-- 按商品汇总窗口内**已完成**的退款金额。
-- 退款与收入分开聚合：一张账单可能对应多笔退款、一笔退款也可能跨多个账单，
-- 与收入行 JOIN 会放大收入（fan-out）。
-- label 必须与收入侧同源（同一个 LEFT JOIN），否则两侧合并时键对不上。
SELECT i.product_id,
       COALESCE(p.name, '') AS label,
       CAST(COALESCE(SUM(r.amount_cents), 0) AS CHAR) AS refund_cents
FROM finance_refunds r
JOIN billing_invoices i ON i.id = r.invoice_id
LEFT JOIN catalog_products p ON p.id = i.product_id
WHERE r.status = 'completed'
  AND r.created_at >= ?
  AND r.created_at < ?
GROUP BY i.product_id, p.name;

-- name: SumProductIncomeByGroup :many
-- 按三级商品分组汇总（`catalog_products.product_group_id` 的直接归属）。
-- 不使用 marketing 的 `catalog_product_groups`：那是营销组（多对多），
-- 一个商品可属于多个营销组，按它汇总会把同一笔收入计入多行。
SELECT p.product_group_id AS group_id,
       COALESCE(g.name, '') AS label,
       CAST(COALESCE(SUM(i.paid_cents), 0) AS CHAR) AS income_cents,
       COUNT(DISTINCT i.order_id) AS order_count
FROM billing_invoices i
LEFT JOIN catalog_products p ON p.id = i.product_id
LEFT JOIN catalog_third_product_groups g ON g.id = p.product_group_id
WHERE i.status = 'paid'
  AND i.type IN ('new', 'renew', 'upgrade')
  AND i.paid_at IS NOT NULL
  AND i.paid_at >= ?
  AND i.paid_at < ?
GROUP BY p.product_group_id, g.name
ORDER BY SUM(i.paid_cents) DESC, p.product_group_id ASC;

-- name: SumProductRefundsByGroup :many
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
GROUP BY p.product_group_id, g.name;

-- name: SumProductIncomeByDay :many
-- 第一列显式 `NULL`：三套收入查询的列形统一为「可空 ID + label + 金额」，
-- Go 侧不必按分组维度分支扫描（分支正是串列与漏列的高发处）。
SELECT NULL AS id,
       DATE_FORMAT(i.paid_at, '%Y-%m-%d') AS label,
       CAST(COALESCE(SUM(i.paid_cents), 0) AS CHAR) AS income_cents,
       COUNT(DISTINCT i.order_id) AS order_count
FROM billing_invoices i
WHERE i.status = 'paid'
  AND i.type IN ('new', 'renew', 'upgrade')
  AND i.paid_at IS NOT NULL
  AND i.paid_at >= ?
  AND i.paid_at < ?
GROUP BY label
ORDER BY label ASC;

-- name: SumProductRefundsByDay :many
SELECT NULL AS id,
       DATE_FORMAT(r.created_at, '%Y-%m-%d') AS label,
       CAST(COALESCE(SUM(r.amount_cents), 0) AS CHAR) AS refund_cents
FROM finance_refunds r
WHERE r.status = 'completed'
  AND r.created_at >= ?
  AND r.created_at < ?
GROUP BY label;

-- ---------------------------------------------------------------------------
-- 新客日报
-- ---------------------------------------------------------------------------

-- name: CountNewUsersByDay :many
-- 当日新增会员数。
-- **不按 deleted_at 过滤**：注销不改变「该会员是那天注册的」这一事实，
-- 过滤掉会让历史日报在用户注销后悄悄变小（对不上已发出的报表）。
SELECT DATE_FORMAT(created_at, '%Y-%m-%d') AS day_key,
       COUNT(*) AS new_users
FROM identity_users
WHERE created_at >= ?
  AND created_at < ?
GROUP BY day_key
ORDER BY day_key ASC;

-- name: SumPaidInvoicesByDay :many
-- 当日付费会员数（去重）与实收。口径与商品收入报表一致（new/renew/upgrade）。
-- `COUNT(DISTINCT user_id)`：同一天付两张账单的会员只算一个「付费会员」。
SELECT DATE_FORMAT(paid_at, '%Y-%m-%d') AS day_key,
       COUNT(DISTINCT user_id) AS paid_users,
       CAST(COALESCE(SUM(paid_cents), 0) AS CHAR) AS income_cents
FROM billing_invoices
WHERE status = 'paid'
  AND type IN ('new', 'renew', 'upgrade')
  AND paid_at IS NOT NULL
  AND paid_at >= ?
  AND paid_at < ?
GROUP BY day_key
ORDER BY day_key ASC;
