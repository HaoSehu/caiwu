-- billing 域：账单查询（只读）
--
-- 不变量 C-BIL-002：**账单是结算凭证与资金域唯一真源**。
-- 所有购买/续费/充值/扣款/退款都以账单为入口。
--
-- 注意：`partially_paid` 是**派生状态**，不落库——
-- 若 paid_cents > 0 且 < payable_cents，前端自行判定为部分支付。

-- name: GetInvoiceByID :one
SELECT id, invoice_no, user_id, order_id, origin_invoice_id, product_id,
       type, status, currency, billing_cycle, quantity,
       amount_cents, discount_cents, member_discount_cents,
       payable_cents, paid_cents, refund_cents,
       due_at, paid_at, cancelled_at,
       fulfillment_pending, requires_refund, requires_refund_state,
       created_at, updated_at
FROM billing_invoices
WHERE id = ?;

-- name: ListInvoicesByUser :many
-- 账单列表：主键倒序。分页 LIMIT/OFFSET。
SELECT id, invoice_no, user_id, order_id, type, status, currency,
       amount_cents, payable_cents, paid_cents, refund_cents,
       due_at, paid_at, created_at
FROM billing_invoices
WHERE user_id = ?
ORDER BY id DESC
LIMIT ? OFFSET ?;

-- name: CountInvoicesByUser :one
SELECT COUNT(*) FROM billing_invoices WHERE user_id = ?;

-- name: ListInvoicesByOrder :many
-- 一个订单可能产生多张账单（例如首付 + 补差）。
SELECT id, invoice_no, type, status, amount_cents, payable_cents, paid_cents,
       created_at
FROM billing_invoices
WHERE order_id = ?
ORDER BY id;

-- name: ListInvoicesRequiringRefund :many
-- 管理端：待处理的退款标记（BILLING-LIFECYCLE §2.3）。
-- **必须按 state 筛选而非 flag**：flag 是「曾被打标」的审计痕迹，置 1 后不复位。
SELECT id, invoice_no, user_id, order_id, type, status,
       payable_cents, paid_cents, refund_cents,
       requires_refund_at, requires_refund_note, created_at
FROM billing_invoices
WHERE requires_refund_state = 'flagged'
ORDER BY requires_refund_at ASC
LIMIT ?;

-- name: CancelPendingPayment :execrows
-- 把一张**仍为 pending** 的付款单作废为 cancelled（预下单失败时用）。
--
-- 库内 status 闭集是 pending/succeeded/cancelled/refunded（无 failed）：
-- 预下单失败 = 这张网关单从未建成功，语义上就是「取消」，不是「失败」。
-- WHERE 带 status='pending' 是 CAS：已经 succeeded/cancelled 的行不动，
-- 避免把已完成的支付误作废。返回受影响行数，调用方据此判断是否真的作废。
UPDATE billing_payments
SET status = 'cancelled'
WHERE id = ? AND status = 'pending';
