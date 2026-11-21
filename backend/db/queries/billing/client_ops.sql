-- billing 域：客户端取消 / 支付查询 / 下单明细 / 下单幂等（只读 + 写路径声明）
--
-- # 与 Go 实现的对应关系
--
-- `cmd/adapter/billing_client_ops.go` 与 `cmd/adapter/billing_create_bridges.go`
-- 实现本文件登记的全部语义。适配器当前走**参数化常量 SQL**（与
-- `billing.go` / `billing_admin_extra.go` 同一口径：生成查询的列集与这里不一致，
-- 且 CAS/条件更新的形状用 sqlc 表达会丢掉「必须同时满足多个前置条件」的可读性）。
--
-- # 生成说明（协调者执行）
--
-- `sqlc generate` 后应在 `db/gen/` 产出以下符号：
--
--   CancelUnpaidInvoice            → :execrows（invoiceID, at）
--   CancelPendingOrderOfInvoice    → :execrows（invoiceID, at）
--   CancelUnpaidInvoicesOfOrder    → :execrows（orderID, at）
--   CancelPendingOrder             → :execrows（orderID, at）
--   CountPendingPaymentsByInvoice  → :one
--   CountPendingPaymentsByOrder    → :one
--   InsertBillingInvoiceItem       → :exec
--   GetCouponForOrder              → :one
--   CountPaidOrdersByUser          → :one
--   GetOrderForUpdate              → :one
--
-- **适配器不依赖**这些生成物：`db/gen/querier.go` 与 `db/gen/models.go` 是
-- 全局聚合文件，只能由协调者串行重生成（见 BATCH-PLAN.md「并行硬约束」）。
--
-- # 三条不可放宽的条件
--
-- 1. 取消账单的 `paid_cents = 0`：已收款不取消（服务层已判，SQL 是第二道）。
-- 2. 取消订单前的 `NOT EXISTS (… status IN ('paid','refunded'))`：
--    一单多账单时，取消一张未付账单不得毁掉已付款的购买契约。
-- 3. 待支付单存在时**不取消**（业务层 fail-closed）：关闭网关单会让混付预扣的
--    余额失去回补凭据（`finance_deduct_refs` 缺失，见 docs/planning/risks.md）。

-- ─────────────────────────────────────────────────────────────
-- 账单取消
-- ─────────────────────────────────────────────────────────────

-- name: CancelUnpaidInvoice :execrows
-- 只改状态与时间戳，**不动金额列**：取消是状态事实，不是金额调整。
UPDATE billing_invoices
SET status = 'cancelled', cancelled_at = ?, updated_at = ?
WHERE id = ? AND status = 'unpaid' AND paid_cents = 0 AND cancelled_at IS NULL;

-- name: CancelPendingOrderOfInvoice :execrows
-- 取消账单所属的 pending 订单；任一其他账单已付/已退则不取消。
UPDATE billing_orders o
JOIN billing_invoices i ON i.order_id = o.id
SET o.status = 'cancelled', o.cancelled_at = ?, o.updated_at = ?
WHERE i.id = ?
  AND o.status = 'pending'
  AND NOT EXISTS (
    SELECT 1 FROM billing_invoices i2
    WHERE i2.order_id = o.id AND i2.id <> ? AND i2.status IN ('paid','refunded')
  );

-- ─────────────────────────────────────────────────────────────
-- 订单取消
-- ─────────────────────────────────────────────────────────────

-- name: GetOrderForUpdate :one
SELECT id, order_no, user_id, product_id, type, status, currency,
       amount_cents, discount_cents, member_discount_cents,
       paid_cents, refund_cents, billing_cycle, quantity,
       product_snapshot,
       service_id, paid_at, refunded_at, cancelled_at, created_at
FROM billing_orders
WHERE id = ?
FOR UPDATE;

-- name: CancelPendingOrder :execrows
UPDATE billing_orders o
SET o.status = 'cancelled', o.cancelled_at = ?, o.updated_at = ?
WHERE o.id = ? AND o.status = 'pending'
  AND NOT EXISTS (
    SELECT 1 FROM billing_invoices i
    WHERE i.order_id = o.id AND i.status IN ('paid','refunded')
  );

-- name: CancelUnpaidInvoicesOfOrder :execrows
UPDATE billing_invoices
SET status = 'cancelled', cancelled_at = ?, updated_at = ?
WHERE order_id = ? AND status = 'unpaid' AND paid_cents = 0;

-- ─────────────────────────────────────────────────────────────
-- 待支付单计数（取消前置检查）
-- ─────────────────────────────────────────────────────────────

-- name: CountPendingPaymentsByInvoice :one
SELECT COUNT(*) FROM billing_payments
WHERE invoice_id = ? AND status = 'pending';

-- name: CountPendingPaymentsByOrder :one
-- 经账单关联：`billing_payments.order_id` 是可空冗余列（旧数据可能没写）。
SELECT COUNT(*) FROM billing_payments p
JOIN billing_invoices i ON i.id = p.invoice_id
WHERE i.order_id = ? AND p.status = 'pending';

-- ─────────────────────────────────────────────────────────────
-- 账单明细（下单）
-- ─────────────────────────────────────────────────────────────

-- name: InsertBillingInvoiceItem :exec
INSERT INTO billing_invoice_items (
  invoice_id, item_name, item_type, quantity,
  unit_price_cents, discount_amount_cents, line_amount_cents, meta_json
) VALUES (?, ?, ?, ?, ?, ?, ?, ?);

-- ─────────────────────────────────────────────────────────────
-- 优惠券（下单校验）
-- ─────────────────────────────────────────────────────────────

-- name: GetCouponForOrder :one
-- 一次读齐「持券 + 模板」：两次读会留下「持券可用、模板同时被停用」的窗口。
SELECT uc.status, uc.reserved_until, c.id,
       c.name, c.code, c.discount_type, c.discount_value_cents, c.discount_percent_bp,
       c.min_amount_cents, c.max_discount_amount_cents, c.first_order_only,
       c.status, c.deleted_at, c.starts_at, c.expires_at
FROM billing_user_coupons uc
JOIN billing_coupons c ON c.id = uc.coupon_id
WHERE uc.id = ? AND uc.user_id = ?;

-- name: CountPaidOrdersByUser :one
-- 首单券判据：只要有过已支付订单就不是首单（cancelled/refunded 不改变购买事实）。
SELECT COUNT(*) FROM billing_orders WHERE user_id = ? AND status = 'paid';
