-- 管理端仪表盘摘要（adminGetDashboardSummary）的八个计数器。
--
-- 本文件是**只读聚合**：八条 SQL 各读一张表，无 JOIN、无写操作。
--
-- # 为什么八条独立的 COUNT / SUM 而不是一条大 JOIN
--
-- 八张表之间没有可用的关联键（告警指向任意资源、提现与工单无关）。
-- 强行 JOIN 只能得到笛卡尔积再 DISTINCT，代价远高于八次索引扫描。
-- 每次 COUNT 都走「状态前缀索引」，行数在万级以内。
--
-- # 时间参数一律由 Go 侧传入
--
-- **不要**在 SQL 里写 `CURDATE()` / `NOW()`：数据库会话时区由 DSN 决定
-- （`loc=UTC`），会得到 UTC 的「今日」；而业务口径是 Asia/Shanghai。
-- `:day_start` / `:day_end` 是服务层按服务端时区切好的 UTC 时刻。
--
-- # 金额口径（today_income / today_recharge）
--
--   today_income   = 已付账单的实收 − 已退款，按 paid_at 落在今日切分。
--                    `type` 排除 recharge / deduction / referral_credit /
--                    refund 四类「非销售」账单——与旧系统
--                    `DashboardService::salesIncomeInvoices()` 逐条对齐。
--                    用 `payable_cents - refund_cents` 而不是 `paid_cents`：
--                    `paid_cents` 是投影（部分支付场景），而 payable 是
--                    应偿额、refund_cents 是累计已退，两者相减即净收入。
--                    GREATEST(..., 0) 防止历史脏数据（refund > payable）出现负数。
--
--   today_recharge = 充值记录的入账方向汇总（direction='in'），
--                    按 created_at 落在今日切分。刻意**不**减退款：
--                    退款的冲正记录是 direction='out'，把它减进来会让
--                    「今日充值」对不上支付渠道的流水（渠道方看到的是
--                    收款额，退款记在另一个账期）。这是与旧系统的有意差异，
--                    已在回执里登记。

-- ── 1. 未处理告警 ──
-- name: CountDashboardOpenAlerts :one
SELECT COUNT(*) FROM platform_alerts WHERE status = 'open';

-- ── 2. 待处理工单 ──
-- status: 0=开启 1=客户回复 2=员工回复 3=已关闭（000016 的 ck_ticket_status）。
-- name: CountDashboardPendingTickets :one
SELECT COUNT(*) FROM tickets WHERE status IN (0, 1, 2);

-- ── 3. 待审提现 ──
-- status=0 是「待处理」（000021 的 ck_withdrawal_status）。
-- name: CountDashboardPendingWithdrawals :one
SELECT COUNT(*) FROM referral_referral_withdrawals WHERE status = 0;

-- ── 4. 待人工核销的幂等操作 ──
-- ack_pending = 「资金已提交但终态记录失败」，必须人工核销（000001）。
-- name: CountDashboardAckPendingOperations :one
SELECT COUNT(*) FROM finance_operations WHERE status = 'ack_pending';

-- ── 5. 未处理对账差异 ──
-- name: CountDashboardOpenReconciliationDiffs :one
SELECT COUNT(*) FROM finance_reconciliation_diffs WHERE status = 'open';

-- ── 6. 待退款账单 ──
-- 用 requires_refund_state='flagged' 而不是 requires_refund：后者是
-- 「曾被打标」的审计痕迹，置 1 后不复位（000010 的列注释）。
-- name: CountDashboardRequiringRefundInvoices :one
SELECT COUNT(*) FROM billing_invoices WHERE requires_refund_state = 'flagged';

-- ── 7. 今日收入（分） ──
-- 见文件头「金额口径」。`type` 的四个排除值：recharge / deduction /
-- referral_credit / refund。
-- name: SumDashboardTodayIncomeCents :one
SELECT COALESCE(SUM(
         GREATEST(COALESCE(payable_cents, 0) - COALESCE(refund_cents, 0), 0)
       ), 0)
FROM billing_invoices
WHERE status = 'paid'
  AND paid_at >= sqlc.arg(day_start)
  AND paid_at < sqlc.arg(day_end)
  AND type NOT IN ('recharge', 'deduction', 'referral_credit', 'refund');

-- ── 8. 今日充值（分） ──
-- 只算 direction='in'（见文件头）。amount_cents 在 000010 里是 BIGINT，
-- 非负（出账由 direction 表达，不靠负数）。
-- name: SumDashboardTodayRechargeCents :one
SELECT COALESCE(SUM(amount_cents), 0)
FROM billing_recharge_records
WHERE direction = 'in'
  AND created_at >= sqlc.arg(day_start)
  AND created_at < sqlc.arg(day_end);
