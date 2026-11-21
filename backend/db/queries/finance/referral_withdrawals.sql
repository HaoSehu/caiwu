-- 推荐提现（管理端审批队列）查询
--
-- # 对应端点与 Go 实现
--
--   GET /api/v1/admin/referral_withdrawals  → ListAdminReferralWithdrawals
--                                           + CountAdminReferralWithdrawals
--                                             实现：internal/finance/referral_withdrawal.go
--                                             适配器：cmd/adapter/finance_referral_withdrawal.go
--
-- 同契约下的 4 个写端点（approve / reject / payment_confirmations /
-- payment_failures）**本文件不提供**：它们的资金动作要改
-- `referral_referral_accounts` 的四列，而该表在 db/migrations 全目录
-- grep "CREATE TABLE referral" 零命中（000021_referral.up.sql:38-42 已记录缺口）。
-- 没有真源表就没有行锁与 version，写端点会退化成「提现单状态变了、余额没动」，
-- 比不实现危险得多。缺口已随任务报告登记（needsMigration）。
--
-- # 为什么这里只管「管理端全站」，不管会员端
--
-- 会员端 `GET /client/referral/withdrawals` 已在 `db/queries/referral/referral.sql`
-- （ListWithdrawalsByUser）落地，按 user_id 过滤且不取 operator/paid_at。
-- 两个端点的列集与排序**不同**（管理端要「待审优先 + 全站」），
-- 合并成一条查询会让「会员端看不到他人单据」这条归属约束只能靠调用方自觉，
-- 因此保持两条独立语句，各自的 WHERE 把自己需要的那条约束写死。
--
-- # 口径
--
--   1. **amount_cents 是分**（BIGINT），不做任何换算。
--   2. **status 是 TINYINT 0..4**：0 待处理 / 1 已通过 / 2 已拒绝 / 3 已打款 /
--      4 打款失败（app/Models/ReferralWithdrawal.php:10-28）。
--      契约枚举（pending/approved/paid/rejected/failed）**顺序不同**，
--      0/1 一致，2/3 互换 —— 契约值只能在 Go 侧按名字映射后传 DB 序号，
--      禁止把契约枚举的序号当 DB 值用（见 internal/finance/referral_withdrawal.go）。
--   3. **不取 account_name**：完整收款人姓名是 PII，契约也无该字段
--      （ReferralWithdrawal 只有 alipay_account_masked）。与会员端查询同一裁剪口径。
--   4. **不取 user_id 以外的归属列**：契约无 user 对象，不做 identity 桥接。
--   5. 表无 deleted_at，不加软删条件。
--
-- # sqlc 约束（实测）
--
-- MySQL 引擎的 sqlc 支持 `status = COALESCE(sqlc.narg('status'), status)`
-- （`sms_signatures` 的先例，见 db/queries/sms/sms.sql 文件头），但前提是
-- **语句里不出现同名表的别名**。本文件因此不写 `FROM ... AS w` 之类的别名，
-- 一旦引入别名，裸列名会被判成 `column reference is ambiguous`，
-- 而 sqlc 的失败是**整个仓库**级的（不只本文件）。

-- name: ListAdminReferralWithdrawals :many
-- 管理端提现分页。status 传 NULL 表示不过滤。
--
-- 排序与旧库 `ReferralService::adminWithdrawalList`（ReferralService.php:895-898）
-- 逐字对齐：**待审（status=0）优先**，其余按创建时间倒序。
-- 「待审优先」不是审美选择：运营的日常动作是清空待审队列，按纯时间倒序会让
-- 积压的老单据沉到第二页之后。
--
-- 追加 id DESC 作为二级键：同一毫秒创建的两行若只按 created_at 排序，
-- 翻页时顺序不稳定，会出现「同一条记录在两页都出现 / 都不出现」。
SELECT id, user_id, amount_cents, method, account_no, status,
       payment_no, remark, operator, paid_at, processed_at, created_at
FROM referral_referral_withdrawals
WHERE status = COALESCE(sqlc.narg('status'), status)
ORDER BY CASE WHEN status = 0 THEN 0 ELSE 1 END, created_at DESC, id DESC
LIMIT ? OFFSET ?;

-- name: CountAdminReferralWithdrawals :one
-- ListAdminReferralWithdrawals 的配对数。
--
-- WHERE 必须与列表**逐字一致**（同样包含 COALESCE 那一段），
-- 否则一边过滤、一边不滤，会产出「列表只有 1 页、总数说有 5 页」的分页错位。
SELECT COUNT(*)
FROM referral_referral_withdrawals
WHERE status = COALESCE(sqlc.narg('status'), status);
