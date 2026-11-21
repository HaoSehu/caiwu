-- billing 域：客户端支付记录列表 / 详情（只读）
--
-- # 与 Go 实现的对应关系
--
-- `cmd/adapter/billing_client_payments.go` 实现本文件登记的全部语义
-- （适配器走参数化常量 SQL，原因同 `client_ops.sql` 的说明）。
--
-- # 生成说明（协调者执行）
--
-- `sqlc generate` 后应在 `db/gen/` 产出：
--
--   ListClientPaymentsByUser  → :many（userID, limit, offset）
--   CountClientPaymentsByUser → :one（userID）
--   GetClientPaymentOwned     → :one（paymentID, userID）
--
-- 适配器**不依赖**生成物（`db/gen/**` 只能由协调者串行重生成）。
--
-- # 两条不可放宽的条件
--
-- 1. 列表与详情都以 `user_id = ?` 为条件：归属判断在 SQL 层完成，
--    不存在与不属于该用户返回同一个结果，服务层无从分叉（也就不可能分叉错）。
-- 2. 列表固定 `ORDER BY id DESC`（与 `created_at` 同向）：分页必须有稳定全序，
--    否则同一 offset 在不同请求里可能命中不同的行。
--
-- 说明：`billing_payments` 只记**真实第三方资金流入**（C-BIL-003），
-- 余额支付不产生本表记录，因此客户端「支付记录」不含余额扣款——那不是缺陷，
-- 是支付边界的定义。余额流水在 finance 的 `GET /client/finance/ledger`。

-- name: ListClientPaymentsByUser :many
SELECT id, payment_no, user_id, invoice_id, gateway_key, payment_type, amount_cents, currency,
       status, gateway_trade_no, paid_at, created_at
FROM billing_payments
WHERE user_id = ?
ORDER BY id DESC
LIMIT ? OFFSET ?;

-- name: CountClientPaymentsByUser :one
SELECT COUNT(*) FROM billing_payments WHERE user_id = ?;

-- name: GetClientPaymentOwned :one
-- `user_id = ?` 是归属的唯一实现点：命中 0 行即「不存在或不是你的」，两者同形。
SELECT id, payment_no, user_id, invoice_id, gateway_key, payment_type, amount_cents, currency,
       status, gateway_trade_no, paid_at, created_at
FROM billing_payments
WHERE id = ? AND user_id = ?;
