-- name: ListPendingRestores :many
-- 为什么需要：管理端「滞留支付」列表（admin/finance/stuck_payments）+ 回补重放枚举。
--
-- 调用方要注意：
--   · 只返回**未闭环**记录（replayed_at IS NULL）——已闭环的不是「滞留」；
--   · 按 created_at 升序（先进先出）：运营应优先处理积压最久的钱；
--   · **选中 ref**：回补重放（MixPaymentService.ReplayPending）必须用 ref 调
--     Restore，缺了它每条都会被判「数据非法」而永远无法重放（C-8）。
--     ref 是回补凭据，**不得出现在对外 DTO**——finance 侧的「滞留支付」投影
--     （PendingRestore）本就无 ref 字段，扫描后丢弃；只有 billing 侧重放消费它。
SELECT id, invoice_id, user_id, amount_cents, ref, last_error, created_at
FROM finance_pending_restores
WHERE replayed_at IS NULL
ORDER BY created_at ASC, id ASC
LIMIT ? OFFSET ?;

-- name: CountPendingRestores :one
-- 与 ListPendingRestores 使用**同一** WHERE 条件，否则分页元数据会漂移。
SELECT COUNT(*) FROM finance_pending_restores WHERE replayed_at IS NULL;

-- name: GetPendingRestore :one
-- 重放前按 id 读一条；无行返回 sql.ErrNoRows，由调用方映射为「不存在」。
SELECT id, invoice_id, user_id, amount_cents, ref, last_error, replayed_at, created_at
FROM finance_pending_restores
WHERE id = ?;

-- name: MarkPendingRestoreReplayed :execresult
-- 闭环：只有**尚未闭环**的记录才能被标记，CAS 语义防止并发重放重复确认。
UPDATE finance_pending_restores
SET replayed_at = CURRENT_TIMESTAMP(3), last_error = ''
WHERE id = ? AND replayed_at IS NULL;

-- name: RecordPendingRestoreError :execresult
-- 记录最近一次重放失败原因；不影响 replayed_at。
UPDATE finance_pending_restores
SET last_error = ?
WHERE id = ? AND replayed_at IS NULL;

-- name: InsertPendingRestore :execresult
-- 回补失败时落库。ref 唯一键兜底：同一笔扣款只会有一条滞留记录。
INSERT INTO finance_pending_restores (invoice_id, user_id, amount_cents, ref, last_error)
VALUES (?, ?, ?, ?, ?);

-- name: CountNewCustomersDaily :many
-- 为什么需要：管理端「新客户日报」（admin/finance/reports/new_customer_daily）。
--
-- 口径：按**注册时间**（identity_users.created_at）落在 [from, to) 的自然日分组。
--
-- 调用方要注意：
--   · 日期区间由调用方按**本地时区**换算成 UTC 边界后传入，SQL 不做时区转换——
--     时区规则变更时只改 Go 侧一处；
--   · 不统计软删会员（deleted_at IS NULL）：注销账号不计入新增；
--   · 返回的 date 是 DATE 类型，无时区歧义。
SELECT DATE(created_at) AS day, COUNT(*) AS total
FROM identity_users
WHERE created_at >= ? AND created_at < ?
  AND deleted_at IS NULL
GROUP BY DATE(created_at)
ORDER BY day ASC;

-- name: GetPendingRestoreForUpdate :one
-- 重放时**行锁**读一条滞留记录（写路径专用，`cmd/adapter/finance_stuck_replay.go`）。
--
-- 调用方要注意：
--   · 必须在**事务内**调用：FOR UPDATE 的行锁在自动提交下语句结束即释放，
--     「锁 → 判定 → 闭环 → 回补」的互斥就是空的；
--   · 无行返回 sql.ErrNoRows，由适配器映射为「记录不存在」（域层据此给 404）；
--   · 与 GetPendingRestore 列集相同，但**不过滤** replayed_at——
--     「已闭环」要由锁内判定并返回 409，而不是伪装成 404。
SELECT id, invoice_id, user_id, amount_cents, ref, last_error, replayed_at, created_at
FROM finance_pending_restores
WHERE id = ?
FOR UPDATE;
