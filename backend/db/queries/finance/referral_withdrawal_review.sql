-- 推荐提现的审核三态（通过 / 拒绝 / 打款失败）。
--
-- # 与 referral_withdrawal_actions.sql 的分工
--
-- 那个文件管「打款确认」（approved → paid，只改单据）；
-- 本文件管审核动作，其中 reject / fail **还要退回余额**。
--
-- # 为什么退余额不在这里
--
-- 退余额改的是 `referral_accounts`（四列余额真源），属于另一个仓储
-- （`finance.ReferralRepository`）。SQL 分文件对应仓储分类型，
-- 装配层才好在服务层把它们放进同一个事务。

-- name: MarkAdminReferralWithdrawalStatus :execrows
-- 状态推进的 CAS 更新（审核通过 / 拒绝 / 打款失败）。
--
-- **WHERE 同时比对 `status = sqlc.arg('from_status')`**：
--   · 返回 0 行 = 单据已被别人处理 → 调用方 409；
--   · 去掉它会让并发审核互相覆盖，第二次调用还会「成功」掩盖第一次的结论。
--
-- `from_status` 由调用方在**行锁内**读到后传入，不是调用方的入参——
-- 这样 CAS 条件与「刚看到的那个状态」严格一致。
--
-- **不更新 trace_id**（NOT NULL + UNIQUE，写 null 会 500）。
-- `processed_at` 由调用方显式传入（UTC），不用 NOW()：一次写操作的多个
-- 时间戳必须来自同一个时钟。
--
-- `remark` 的取值口径由服务层决定（拒绝/失败写原因；通过时保留原值），
-- 本语句只搬运。
UPDATE referral_referral_withdrawals
SET status = sqlc.arg('to_status'),
    operator = sqlc.arg('operator'),
    remark = sqlc.arg('remark'),
    processed_at = sqlc.arg('processed_at')
WHERE id = sqlc.arg('id') AND status = sqlc.arg('from_status');

-- name: ReturnPendingToAvailable :execrows
-- 把提现处理中的余额退回可提现（拒绝 / 打款失败时）。
--
-- # 为什么是单条原子 UPDATE
--
-- 「读余额 → 判够 → 写回」在并发下会丢更新；单条 UPDATE 把判定放进
-- WHERE 子句，由数据库保证原子性。
--
-- **WHERE 里的 `pending_withdrawal_cents >= sqlc.arg('cents')` 是核心**：
-- 返回 0 行说明单据金额与账户余额已经漂移（不该发生），
-- 调用方必须报错而不是静默通过——资金表上「扣不动但也不报错」
-- 是最危险的一种失败。
--
-- `version = version + 1`：与别的写路径共用同一把乐观锁，
-- 任何并发读者都会看到版本前进。
UPDATE referral_accounts
SET pending_withdrawal_cents = pending_withdrawal_cents - sqlc.arg('cents'),
    available_cents = available_cents + sqlc.arg('cents'),
    version = version + 1
WHERE user_id = sqlc.arg('user_id')
  AND pending_withdrawal_cents >= sqlc.arg('cents');

-- name: SettlePendingToWithdrawn :execrows
-- 审核通过时把提现处理中的余额结转为已提现（pending_withdrawal → withdrawn）。
--
-- 与 ReturnPendingToAvailable 同为单条原子 UPDATE：一次性从
-- pending_withdrawal_cents 扣除、累加进 withdrawn_cents。WHERE 里的
-- `pending_withdrawal_cents >= cents` 保证扣得动，返回 0 行说明单据金额与
-- 账户余额已漂移，调用方必须报错（资金表「扣不动但不报错」最危险）。
--
-- **本条是「审核通过」与「钱真正变成已提现」之间的唯一桥梁**：缺了它，
-- 钱会永远停在 pending_withdrawal，withdrawn 恒 0（含 approve → 打款确认）。
UPDATE referral_accounts
SET pending_withdrawal_cents = pending_withdrawal_cents - sqlc.arg('cents'),
    withdrawn_cents = withdrawn_cents + sqlc.arg('cents'),
    version = version + 1
WHERE user_id = sqlc.arg('user_id')
  AND pending_withdrawal_cents >= sqlc.arg('cents');

-- name: ReturnWithdrawnToAvailable :execrows
-- 把已提现的余额退回可提现（对**已 approve 结算过**的单做 reject / fail 时）。
--
-- approve 已把 pending_withdrawal 结转进 withdrawn，此时退回必须从 withdrawn 扣，
-- 否则扣错列会让 withdrawn 变负或 pending 凭空多钱。
-- 单条原子 UPDATE，WHERE 保证扣得动；0 行 = 账户与单据漂移，调用方必须报错。
UPDATE referral_accounts
SET withdrawn_cents = withdrawn_cents - sqlc.arg('cents'),
    available_cents = available_cents + sqlc.arg('cents'),
    version = version + 1
WHERE user_id = sqlc.arg('user_id')
  AND withdrawn_cents >= sqlc.arg('cents');

-- name: EnsureReferralAccount :exec
-- 幂等开户：不存在即建（四列余额全 0），存在则**什么都不做**。
--
-- 用 `INSERT IGNORE` 依赖 `uk_user`：并发开户时后到者静默跳过，
-- 不抛 1062 让调用方去处理——「开户」在业务上是幂等的
-- （见 000045 迁移注释：「不存在即建、存在即读」）。
--
-- **为什么必须有它**：`referral_accounts` 此前只有提现三态的三个 UPDATE，
-- 全仓没有任何 INSERT。`ReferralService.AddReward/Unfreeze` 都走
-- `mutate` → `GetForUpdate`，账户不存在时直接返回
-- `ErrReferralAccountNotFound`，于是返利佣金永远无法入账——
-- 钱没有入口，提现链路是空中楼阁。
--
-- 注意：`INSERT IGNORE` 也会忽略其它约束错误（如 CHECK 失败）。
-- 这里四列都是字面量 0，不会触发非负 CHECK；version 也是 0。
INSERT IGNORE INTO referral_accounts (user_id, version) VALUES (?, 0);
