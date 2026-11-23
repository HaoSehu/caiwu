-- 手工调账审批单的读写。
--
-- 状态机全部用 CAS（`WHERE status='…'` + 返回受影响行数）：
-- 两个复核人同时点「通过」时，只有一个能让 status 从 pending 变成 approved，
-- 另一个拿到 0 行。若用「先查后写」，两者都会读到 pending 然后都写成功，
-- 一次调账被复核两次——审计上无法解释。

-- name: InsertAdjustmentRequest :execresult
INSERT INTO finance_adjustment_requests (
  user_id, amount_cents, reason, requested_by, status, created_at
) VALUES (?, ?, ?, ?, 'pending', ?);

-- name: GetAdjustmentRequest :one
SELECT id, user_id, amount_cents, reason, requested_by, approved_by, status,
       reject_reason, ledger_entry_id, created_at, approved_at, executed_at
FROM finance_adjustment_requests
WHERE id = ?;

-- name: ApproveAdjustmentRequest :execrows
-- CAS：只有 pending 能被复核通过。
UPDATE finance_adjustment_requests
SET status = 'approved', approved_by = ?, approved_at = ?
WHERE id = ? AND status = 'pending';

-- name: RejectAdjustmentRequest :execrows
-- CAS：只有 pending 能被驳回。
UPDATE finance_adjustment_requests
SET status = 'rejected', approved_by = ?, reject_reason = ?, approved_at = ?
WHERE id = ? AND status = 'pending';

-- name: MarkAdjustmentExecuted :execrows
-- CAS：只有 approved 能被标记为已执行（写台账之后）。
UPDATE finance_adjustment_requests
SET status = 'executed', ledger_entry_id = ?, executed_at = ?
WHERE id = ? AND status = 'approved';

-- name: ListAdjustmentRequests :many
-- 管理端列表：可按状态过滤（空状态串表示全部），按 id 倒序。
SELECT id, user_id, amount_cents, reason, requested_by, approved_by, status,
       reject_reason, ledger_entry_id, created_at, approved_at, executed_at
FROM finance_adjustment_requests
WHERE (sqlc.arg('status') = '' OR status = sqlc.arg('status'))
ORDER BY id DESC
LIMIT ? OFFSET ?;

-- name: CountAdjustmentRequests :one
-- 与 ListAdjustmentRequests 逐字一致的 WHERE，否则分页会「最后一页为空」。
SELECT COUNT(*)
FROM finance_adjustment_requests
WHERE (sqlc.arg('status') = '' OR status = sqlc.arg('status'));
