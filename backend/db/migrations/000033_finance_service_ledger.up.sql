-- Only ledger rows with a verifiable invoice link belong in a service statement.
-- A refund's source ID names the refund, not the invoice (IDs can collide).
CREATE SQL SECURITY INVOKER VIEW finance_service_ledger AS
SELECT e.id, e.entry_no, e.user_id, i.service_id, i.invoice_no,
       e.event_type, e.change_cents, e.remark, e.created_at,
       e.source_type
FROM finance_ledger_entries e
JOIN billing_invoices i ON i.id = e.source_id AND i.user_id = e.user_id
WHERE e.source_type IN ('billing_invoice_payment', 'billing_payment_restore')
  AND e.account_type = 'cash' AND e.currency = 'CNY' AND i.service_id IS NOT NULL
UNION ALL
SELECT e.id, e.entry_no, e.user_id, i.service_id, i.invoice_no,
       e.event_type, e.change_cents, e.remark, e.created_at,
       e.source_type
FROM finance_ledger_entries e
JOIN finance_refunds r ON r.id = e.source_id AND r.user_id = e.user_id
JOIN billing_invoices i ON i.id = r.invoice_id AND i.user_id = e.user_id
WHERE e.source_type = 'refund'
  AND e.account_type = 'cash' AND e.currency = 'CNY' AND i.service_id IS NOT NULL;
