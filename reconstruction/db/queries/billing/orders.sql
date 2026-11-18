-- billing 域：订单查询（只读）
--
-- 不变量 C-BIL-001：订单是购买契约，记录「买什么、多少钱、履约状态」。
-- **订单不是资金真源**——金额汇总以账单为准（C-BIL-002）。

-- name: GetOrderByID :one
SELECT id, order_no, user_id, product_id, type, status, currency,
       amount_cents, discount_cents, member_discount_cents,
       paid_cents, refund_cents, billing_cycle, quantity,
       service_id, paid_at, refunded_at, cancelled_at, created_at
FROM billing_orders
WHERE id = ?;

-- name: ListOrdersByUser :many
-- 按用户列出订单，主键倒序（最新在前）。
-- 分页用 LIMIT/OFFSET；总数由 CountOrdersByUser 单独查（避免 SQL_CALC_FOUND_ROWS）。
SELECT id, order_no, user_id, product_id, type, status, currency,
       amount_cents, discount_cents, member_discount_cents,
       paid_cents, refund_cents, billing_cycle, quantity,
       service_id, paid_at, created_at
FROM billing_orders
WHERE user_id = ?
ORDER BY id DESC
LIMIT ? OFFSET ?;

-- name: CountOrdersByUser :one
SELECT COUNT(*) FROM billing_orders
WHERE user_id = ?;
