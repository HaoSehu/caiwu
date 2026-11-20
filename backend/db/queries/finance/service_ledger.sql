-- name: ServiceLedgerTotals :one
-- SUM(BIGINT) is DECIMAL in MySQL. Preserve it until Go checks the int64 boundary.
--
-- refund 按 **source_type='refund'** 统计，不按 event_type='refund_credit'：
-- 混付失败回补（source_type='billing_payment_restore'）也写 refund_credit 事件，
-- 若按事件类型统计，一次预扣+回补会被显示成「退款 400」。
SELECT COUNT(*) AS total,
       CAST(COALESCE(SUM(GREATEST(change_cents, 0)), 0) AS CHAR) AS income,
       CAST(-COALESCE(SUM(LEAST(change_cents, 0)), 0) AS CHAR) AS expense,
       CAST(COALESCE(SUM(CASE WHEN source_type = 'refund' AND change_cents > 0 THEN change_cents ELSE 0 END), 0) AS CHAR) AS refund
FROM finance_service_ledger
WHERE user_id = ? AND service_id = CAST(sqlc.arg('service_id_text') AS DECIMAL(20,0));

-- name: ListServiceLedger :many
SELECT id, entry_no, invoice_no, event_type, change_cents, remark, created_at
FROM finance_service_ledger
WHERE user_id = ? AND service_id = CAST(sqlc.arg('service_id_text') AS DECIMAL(20,0))
ORDER BY id DESC LIMIT ? OFFSET ?;
