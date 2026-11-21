-- 推荐提现（管理端审批队列）写路径查询
--
-- # 对应端点与 Go 实现
--
--   POST /api/v1/admin/referral_withdrawals/{id}/payment_confirmations
--     → GetAdminReferralWithdrawalForUpdate
--     → CountAdminReferralWithdrawalsByPaymentNo
--     → MarkAdminReferralWithdrawalPaid
--       实现：internal/finance/referral_withdrawal_action.go
--       适配器：cmd/adapter/finance_referral_withdrawal_action.go
--
-- # 同文件下另外三个写动作为什么不在本批
--
--   approve / reject / payment_failures 三者都要改 `referral_referral_accounts`
--   的四列余额（frozen / available / pending_withdrawal / withdrawn），
--   而该表在 db/migrations 全目录零命中（000021_referral.up.sql:38-42 已记录
--   缺口待裁决后单独补迁移）。没有真源表就没有行锁、没有 version 乐观锁、
--   没有四列非负 CHECK —— 此时实现写端点只能做到「单据状态变了、余额没动」，
--   是比 404 严重得多的资金事故。缺口按表与列逐项登记在任务报告 needsMigration。
--
--   payment_confirmations **不动任何余额**（审核通过时资金已从 pending_withdrawal
--   记入 withdrawn），因此它可以在缺表的情况下独立落地。
--
-- # 口径（与只读列表逐条对齐）
--
--   1. **status 是 TINYINT 0..4**：0 待处理 / 1 已通过 / 2 已拒绝 / 3 已打款 /
--      4 打款失败。契约枚举（pending/approved/paid/rejected/failed）**顺序不同**，
--      0/1 一致，2/3 互换。SQL 里的字面量是 DB 值，注释同时写出契约名。
--   2. **UPDATE 不含 trace_id**：该列 NOT NULL + UNIQUE。旧库专门处理过
--      「调用方不传就保留原值」（ReferralService.php:1553），否则写 null 会 500。
--      本语句根本不列出该列，从根上无法写出 null。
--   3. **payment_no 无唯一索引**（旧库刻意不加，需兼容历史重复）。查重只能用
--      「按 payment_no 统计其它单据数」，且必须与 UPDATE 在同一事务内。
--   4. **CAS 的 WHERE 带 status = 1（已通过）**：返回受影响行数 0 表示单据
--      已被别人处理，调用方据此返回 409。去掉该条件会让并发确认互相覆盖。
--   5. 表无 deleted_at，不加软删条件。
--
-- # sqlc 约束（实测）
--
--   与只读列表同一硬约束：语句里**不得出现表别名**，否则裸列名会被判成
--   `column reference is ambiguous`，而 sqlc 的失败是整个仓库级的。
--   本文件的 UPDATE **显式列出表名**（不带别名），依赖同一份 schema 推导。
--
--   本文件已由 `sqlc generate` 产出（`db/gen/referral_withdrawal_actions.sql.go`），
--   适配器 `cmd/adapter/finance_referral_withdrawal_action.go` 直接调用生成函数，
--   不再手写 SQL 常量。改语句**只能改本文件并重新生成**：Go 侧没有第二份副本，
--   因此不存在「适配器与 sql 文件漂移」的可能。

-- name: GetAdminReferralWithdrawalForUpdate :one
-- 写动作的行锁读（`SELECT ... FOR UPDATE`），**必须在事务内调用**。
--
-- 取的列比列表少：确认动作只需要「状态 + 方式 + 已有备注 + 审计要素」。
-- **account_name / account_no 不取**是刻意的：写路径不展示账号，多取一列 PII
-- 就多一份泄露面（与列表端「不取 account_name」同一口径）。
--
-- trace_id 必须取出：虽然 UPDATE 不改它，但审计要记下原链路，
-- 且它是 NOT NULL 的提醒（旧库因此有「不传就保留原值」的分支）。
-- user_id / amount_cents 供审计回答「谁的、多少钱」——必须用锁内读到的真值，
-- 不能改用调用方入参。
SELECT id, user_id, amount_cents, method, status, payment_no, remark, trace_id
FROM referral_referral_withdrawals
WHERE id = ?
FOR UPDATE;

-- name: CountAdminReferralWithdrawalsByPaymentNo :one
-- 打款凭证号占用统计（除自身外）。
--
-- **必须在持有目标单据行锁之后、同一事务内调用**：先查重再锁单会让两个
-- 并发确认各自查空、各自通过，最终两张单共用同一个支付宝流水号。
--
-- 为什么不是唯一索引：旧库刻意不加（注释「需兼容历史重复」），
-- 历史数据里同一 payment_no 可能已有多行；此时唯一索引会让整个迁移失败。
-- 新库是否补唯一索引待裁决（已登记 coordinatorTodo）。
SELECT COUNT(*)
FROM referral_referral_withdrawals
WHERE payment_no = ? AND id <> ?;

-- name: MarkAdminReferralWithdrawalPaid :execrows
-- 打款确认的 CAS 更新：已通过(1) → 已打款(3)。
--
-- **WHERE 里的 status = 1 是核心**：
--   · 返回 0 行 = 单据已被别人处理（或状态已不是「已通过」）→ 调用方 409；
--   · 去掉它会让并发确认互相覆盖，且第二次调用会「成功」掩盖第一次的结论。
--
-- **不更新 trace_id**（见文件头第 2 条）。
-- `processed_at` 与 `paid_at` 由调用方显式传入（UTC），不用 NOW()：
-- 一次写操作的两个时间戳必须来自同一个时钟，否则跨毫秒时会自相矛盾，
-- 而测试也无法钉住。
UPDATE referral_referral_withdrawals
SET status = 3,
    payment_no = ?,
    paid_at = ?,
    operator = ?,
    remark = ?,
    processed_at = ?
WHERE id = ? AND status = 1;
