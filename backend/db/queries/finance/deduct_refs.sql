-- name: GetDeductRef :one
-- 读取一条扣款凭据。Deduct 幂等命中要求 committed=1；CommitDeduct/Restore
-- 需要读它判断存在性与归属；DiscardDeduct 需要它判断是否已确认。
SELECT ref, invoice_id, user_id, amount_cents, committed, created_at
FROM finance_deduct_refs
WHERE ref = ?;

-- name: InsertDeductRef :exec
-- 写入一条未确认（committed=0）的扣款凭据。
--
-- **只用于 Deduct 路径、且必须与扣款在同一事务内**：若扣款事务回滚，
-- 这条凭据随事务一起回滚，不会留下「凭据在、钱没扣」的假记录。
INSERT INTO finance_deduct_refs (ref, invoice_id, user_id, amount_cents, committed)
VALUES (?, ?, ?, ?, 0);

-- name: InsertCommittedDeductRef :exec
-- 写入一条**已确认**（committed=1）的扣款凭据。
--
-- Restore 认领（删除）后若后续步骤失败需把凭据「放回」以允许重试；
-- 放回时它本已是已确认的扣款，必须保持 committed=1，否则重试会被
-- 「尚未确认提交，拒绝回补」挡住，钱永远补不回来。
INSERT INTO finance_deduct_refs (ref, invoice_id, user_id, amount_cents, committed)
VALUES (?, ?, ?, ?, 1);

-- name: CommitDeductRef :execrows
-- 把凭据标记为已确认提交（committed=1）。0 行 = 凭据不存在（调用方报错，不凭空造）。
UPDATE finance_deduct_refs
SET committed = 1
WHERE ref = ?;

-- name: DeleteDeductRef :execrows
-- 删除一条凭据（事务回滚时丢弃、或回补认领后删除）。
--
-- **只删未确认条目用于 DiscardDeduct**；Restore 认领后的删除不看 committed
-- （已确认的扣款回补完成后就该删除，否则重复回补）。0 行 = 不存在（视为已清理）。
DELETE FROM finance_deduct_refs
WHERE ref = ?;

-- name: DeleteUncommittedDeductRef :execrows
-- 只删除**未确认**的凭据（DiscardDeduct 专用）。
--
-- 已确认（committed=1）的扣款是真实资金变动，删掉会让回补失去依据——
-- 0 行说明凭据已确认或不存在，调用方据此区分「已清理」与「调用方误用」。
DELETE FROM finance_deduct_refs
WHERE ref = ? AND committed = 0;
