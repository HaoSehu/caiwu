-- 管理端看板（adminGetDashboardStats / adminGetDashboardMonthlyRevenue）的只读聚合。
--
-- 与 `platform/dashboard.sql` 的区别：那份是**运维摘要**（告警 / 对账差异 /
-- 待核销 / 待退款），本文件是**经营看板**（营业额 / 用户 / 账单 / 服务 / 待办）。
-- 两者字段无交集，故分文件维护，避免口径说明互相污染。
--
-- # 时间参数一律由 Go 侧传入
--
-- **不要**写 `CURDATE()` / `NOW()`：数据库会话时区由 DSN 决定（`loc=UTC`），
-- 会得到 UTC 的「今日」「本月」，而业务口径是 Asia/Shanghai，差 8 小时且不报错。
-- 所有边界都是 `Service` 按注入时区切好并转成 UTC 的 `DATETIME(3)` 参数。
--
-- # 净收入口径（today / yesterday / month 的 income_cents）
--
--   net_income = GREATEST(paid_cents - refund_cents, 0)
--
--   - `paid_cents` 是实收投影（旧库 `paid_amount`，见 000010 的 ETL 对照）。
--     用实收而不是目录价 `amount_cents`：折扣、会员价、部分支付都已体现在实收里。
--   - `refund_cents` 是累计已退款（旧库 `refund_amount`）。用它而不是
--     `finance_refunds` 的明细求和：两个来源应当相等，但 `refund_cents` 是
--     账单上的投影，与 `paid_cents` 同一快照，避免「收入按一个时刻、退款按
--     另一个时刻」的跨表不一致。
--   - `GREATEST(...,0)` 兜住历史脏数据（退款大于实收）导致的负数。
--   - 排除 `recharge` / `deduction` / `referral_credit` / `refund` 四类：
--     充值不是销售收入、扣款是内部冲抵、推荐奖励是营销成本、红字账单是退款的
--     另一种表达（与净额扣减同时计入会双计）。
--     这与 `internal/finance` 的 `ProductIncome` 报表的白名单同源。
--
-- # 退款时间口径
--
-- 按 `paid_at` 归期（收入归属实际收款的账期），退款从该账期的实收里扣掉。
-- 不使用 `refunded_at` 归期：运营看的是「这批收款最后净留下多少」，
-- 而不是「这个月发生了多少退款动作」。
--
-- # 金额单位
--
-- 全部整数分。`SUM(BIGINT)` 在 MySQL 里是 DECIMAL，统一 `CAST(... AS CHAR)`
-- 后在 Go 侧转 int64（与 finance 报表同做法，禁止 DECIMAL 经 float64）。

-- ── 1. 累计计数 ──
-- 用户只算未软删的行（`deleted_at IS NULL`）：旧模型带 SoftDeletes，
-- 默认作用域会过滤软删行，不加上会让累计用户数比旧后台大。
-- name: CountDashboardViewUsers :one
SELECT COUNT(*) FROM identity_users WHERE deleted_at IS NULL;

-- name: CountDashboardViewInvoices :one
SELECT COUNT(*) FROM billing_invoices;

-- 活跃服务 = status=1（运行中）。0 开通中 / 2 已暂停 / 3 已删除 / 4 异常。
-- name: CountDashboardViewActiveServices :one
SELECT COUNT(*) FROM catalog_services WHERE status = 1;

-- ── 2. 待办中心 ──
-- 待支付账单 = status='unpaid'。旧库的整数状态 0 在新库是字符串 'unpaid'。
-- name: CountDashboardViewUnpaidInvoices :one
SELECT COUNT(*) FROM billing_invoices WHERE status = 'unpaid';

-- 未处理工单 = status IN (0,1,2)：0 开启 / 1 客户回复 / 2 员工回复；3 已关闭。
-- name: CountDashboardViewOpenTickets :one
SELECT COUNT(*) FROM tickets WHERE status IN (0, 1, 2);

-- 待审实名 = verification_status=1（认证中）。
--
-- 注意：旧 PHP 模型的 `VERIFICATION_STATUS_PENDING_REVIEW = 4` **在数据库里
-- 不存在** —— 真实库 `verification_status` 是 0..3 的闭集（000014 的
-- `ck_user_verification_status BETWEEN 0 AND 3`），旧库列注释同样是
-- 「0未认证 1认证中 2已认证 3认证失败」。因此「等待审核」在本库只有
-- 「认证中（1）」这一种表达；按 4 查会恒为 0，把一个真实的待办永远藏起来。
-- 该差异已登记在 docs/architecture/api-index.md。
-- name: CountDashboardViewPendingVerifications :one
SELECT COUNT(*) FROM identity_users
WHERE verification_status = 1 AND deleted_at IS NULL;

-- 待处理提现 = status=0（000021 的 ck_withdrawal_status）。
-- name: CountDashboardViewPendingWithdrawals :one
SELECT COUNT(*) FROM referral_referral_withdrawals WHERE status = 0;

-- ── 3. 服务概览 ──
-- name: CountDashboardViewServicesTotal :one
SELECT COUNT(*) FROM catalog_services;

-- 即将到期 = 运行中且到期时间落在 [now, now+N 天]。
-- 已过期（expires_at < now）**不计入**：那不是「即将到期」，是已经失效，
-- 混在一起会让运营以为还有 N 天可以处理。
-- name: CountDashboardViewServicesExpiringSoon :one
SELECT COUNT(*) FROM catalog_services
WHERE status = 1
  AND expires_at IS NOT NULL
  AND expires_at >= sqlc.arg(now)
  AND expires_at <= sqlc.arg(deadline);

-- ── 4. 区间收入（净额，分） ──
-- 三个区间各一条，而不是一条 SQL 用 CASE 拆三个窗口：
-- 分开后每个窗口都能独立走 `idx_status_paid_at` 的范围扫描，
-- 且某个窗口的边界写错时只影响该窗口，不会静默串到别的窗口。
-- name: SumDashboardViewIncomeCents :one
SELECT CAST(COALESCE(SUM(
         GREATEST(COALESCE(paid_cents, 0) - COALESCE(refund_cents, 0), 0)
       ), 0) AS CHAR)
FROM billing_invoices
WHERE status = 'paid'
  AND paid_at IS NOT NULL
  AND paid_at >= sqlc.arg(window_start)
  AND paid_at < sqlc.arg(window_end)
  AND type NOT IN ('recharge', 'deduction', 'referral_credit', 'refund');

-- ── 5. 区间新增用户 / 新增账单 ──
-- name: CountDashboardViewNewUsers :one
SELECT COUNT(*) FROM identity_users
WHERE deleted_at IS NULL
  AND created_at >= sqlc.arg(window_start)
  AND created_at < sqlc.arg(window_end);

-- name: CountDashboardViewNewInvoices :one
SELECT COUNT(*) FROM billing_invoices
WHERE created_at >= sqlc.arg(window_start)
  AND created_at < sqlc.arg(window_end);

-- ── 6. 本月收入按商品（分） ──
-- 分组键用 `product_spec_snapshot`（旧库同名快照列）：它记录的是账单生成时的
-- 商品规格展示名，正是运营在账单列表里看到的那个名字。用 product_id + JOIN
-- 商品表会让「商品改名后历史账单跟着变」，与账单快照口径不一致。
--
-- 空快照归入「未知产品」（与旧系统 `COALESCE(NULLIF(...,''), '未知产品')` 一致）。
-- name: SumDashboardViewRevenueByProduct :many
SELECT COALESCE(NULLIF(product_spec_snapshot, ''), '未知产品') AS label,
       CAST(COALESCE(SUM(
         GREATEST(COALESCE(paid_cents, 0) - COALESCE(refund_cents, 0), 0)
       ), 0) AS CHAR) AS amount_cents,
       COUNT(*) AS count
FROM billing_invoices
WHERE status = 'paid'
  AND paid_at IS NOT NULL
  AND paid_at >= sqlc.arg(window_start)
  AND paid_at < sqlc.arg(window_end)
  AND type NOT IN ('recharge', 'deduction', 'referral_credit', 'refund')
GROUP BY COALESCE(NULLIF(product_spec_snapshot, ''), '未知产品')
ORDER BY SUM(GREATEST(COALESCE(paid_cents, 0) - COALESCE(refund_cents, 0), 0)) DESC,
         label ASC;

-- ── 7. 本月每日收入（分） ──
-- 日期键 `DATE_FORMAT(paid_at, '%Y-%m-%d')`：DSN 是 `loc=UTC`，取出即 UTC 日期。
-- 本月内的「日」是按服务端时区切的，因此调用方传入的窗口已是时区正确的
-- UTC 边界；这里只负责按同样的日期粒度分组。
-- name: SumDashboardViewDailyRevenue :many
SELECT DATE_FORMAT(paid_at, '%Y-%m-%d') AS date_key,
       CAST(COALESCE(SUM(
         GREATEST(COALESCE(paid_cents, 0) - COALESCE(refund_cents, 0), 0)
       ), 0) AS CHAR) AS amount_cents,
       COUNT(*) AS count
FROM billing_invoices
WHERE status = 'paid'
  AND paid_at IS NOT NULL
  AND paid_at >= sqlc.arg(window_start)
  AND paid_at < sqlc.arg(window_end)
  AND type NOT IN ('recharge', 'deduction', 'referral_credit', 'refund')
GROUP BY date_key
ORDER BY date_key ASC;

-- ── 8. 本月每日新增用户 ──
-- name: CountDashboardViewDailyNewUsers :many
SELECT DATE_FORMAT(created_at, '%Y-%m-%d') AS date_key,
       COUNT(*) AS new_users
FROM identity_users
WHERE deleted_at IS NULL
  AND created_at >= sqlc.arg(window_start)
  AND created_at < sqlc.arg(window_end)
GROUP BY date_key
ORDER BY date_key ASC;
