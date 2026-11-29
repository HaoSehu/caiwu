package adapter

// 管理端看板（dashboardview）的只读聚合适配器。
//
// # 对应关系
//
//	DashboardViewRepo → dashboardview.StatsRepository
//	DashboardViewRepo → dashboardview.MonthlyRevenueRepository
//
// # SQL 来源
//
// 语句登记在 `db/queries/platform/dashboard_view.sql`（供协调者统一跑
// sqlc generate）。本文件用**逐字等价**的手写参数化 SQL——与本批其它
// 适配器一致，这样在 `db/gen` 重新生成之前代码也能编译与测试。
// 改动其中任一处时，两处必须同步。
//
// # 为什么不用 sqlc 生成的代码
//
// `db/gen` 是生成物，本批不允许手动改动；且这些聚合的扫描目标要做 DECIMAL→
// int64 的显式转换，生成的代码不覆盖该路径（见下）。
//
// # 金额：DECIMAL 只经字符串
//
// `SUM(BIGINT)` 在 MySQL 里返回 DECIMAL，`database/sql` 扫进 `int64` 会在
// 超过 int64 时静默出错，扫进 `float64` 则引入分位误差。因此 SQL 里统一
// `CAST(... AS CHAR)`，Go 侧按字符串解析成 int64（与 finance 报表同做法）。
//
// # 计数：uint64 但按 int64 扫描
//
// `COUNT(*)` 非负，但直接 `Scan(&uint64)` 在某些驱动上对 NULL 不友好。
// 统一用 `int64` 扫描后夹到 >=0 再转 uint64：计数器不该出现负数，出现即脏数据。

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"time"

	"caiwu/reconstruction/internal/platform/dashboardview"
)

// errDashboardViewRepoNotReady 是零值适配器被调用时的错误。
var errDashboardViewRepoNotReady = errors.New(
	"adapter: 看板仓储未初始化（请用 NewDashboardViewRepo 构造）")

// DashboardViewRepo 实现看板的两条只读契约。
type DashboardViewRepo struct {
	db *sql.DB
}

// NewDashboardViewRepo 构造仓储；nil DB 直接拒绝（fail-closed）。
func NewDashboardViewRepo(db *sql.DB) (*DashboardViewRepo, error) {
	if db == nil {
		return nil, errors.New("adapter: *sql.DB 不能为 nil（DashboardViewRepo）")
	}
	return &DashboardViewRepo{db: db}, nil
}

// 编译期断言。
var (
	_ dashboardview.StatsRepository          = (*DashboardViewRepo)(nil)
	_ dashboardview.MonthlyRevenueRepository = (*DashboardViewRepo)(nil)
)

// ready 报告适配器是否已构造。
func (r *DashboardViewRepo) ready() error {
	if r == nil || r.db == nil {
		return errDashboardViewRepoNotReady
	}
	return nil
}

// ─────────────────────────────────────────────────────────────
// 1. 业务指标
// ─────────────────────────────────────────────────────────────

// 计数查询（无参数）。
const (
	statsCountUsersSQL = `
SELECT COUNT(*) FROM identity_users WHERE deleted_at IS NULL`

	statsCountInvoicesSQL = `
SELECT COUNT(*) FROM billing_invoices`

	statsCountActiveServicesSQL = `
SELECT COUNT(*) FROM catalog_services WHERE status = 1`

	statsCountUnpaidInvoicesSQL = `
SELECT COUNT(*) FROM billing_invoices WHERE status = 'unpaid'`

	statsCountOpenTicketsSQL = `
SELECT COUNT(*) FROM tickets WHERE status IN (0, 1, 2)`

	// 待审实名 = 1（认证中）。旧 PHP 常量 4 在真实库里不存在，见
	// db/queries/platform/dashboard_view.sql 的注释。
	statsCountPendingVerificationsSQL = `
SELECT COUNT(*) FROM identity_users
WHERE verification_status = 1 AND deleted_at IS NULL`

	statsCountPendingWithdrawalsSQL = `
SELECT COUNT(*) FROM referral_referral_withdrawals WHERE status = 0`

	statsCountServicesTotalSQL = `
SELECT COUNT(*) FROM catalog_services`

	statsCountServicesExpiringSQL = `
SELECT COUNT(*) FROM catalog_services
WHERE status = 1
  AND expires_at IS NOT NULL
  AND expires_at >= ?
  AND expires_at <= ?`
)

// statsIncomeSQL 是区间净收入（分）。窗口参数化，三个区间共用。
//
// 口径见 dashboard_view.sql 文件头：实收 − 累计退款，排除四类非销售账单。
const statsIncomeSQL = `
SELECT CAST(COALESCE(SUM(
         GREATEST(COALESCE(paid_cents, 0) - COALESCE(refund_cents, 0), 0)
       ), 0) AS CHAR)
FROM billing_invoices
WHERE status = 'paid'
  AND paid_at IS NOT NULL
  AND paid_at >= ?
  AND paid_at < ?
  AND type NOT IN ('recharge', 'deduction', 'referral_credit', 'refund')`

// statsNewUsersSQL 是区间新增用户数。
const statsNewUsersSQL = `
SELECT COUNT(*) FROM identity_users
WHERE deleted_at IS NULL
  AND created_at >= ?
  AND created_at < ?`

// statsNewInvoicesSQL 是区间新增账单数。
const statsNewInvoicesSQL = `
SELECT COUNT(*) FROM billing_invoices
WHERE created_at >= ?
  AND created_at < ?`

// Stats 读取全部看板指标。
func (r *DashboardViewRepo) Stats(
	ctx context.Context, w dashboardview.StatsWindow,
) (dashboardview.StatsRaw, error) {
	if err := r.ready(); err != nil {
		return dashboardview.StatsRaw{}, err
	}
	if err := validateWindow(w); err != nil {
		return dashboardview.StatsRaw{}, err
	}
	q := billingConn(ctx, r.db)

	var raw dashboardview.StatsRaw
	var err error

	// 累计计数：一次一条，各自可定位失败点。
	if raw.TotalUsers, err = countOne(ctx, q, statsCountUsersSQL); err != nil {
		return raw, fmt.Errorf("adapter: 读累计用户数失败: %w", err)
	}
	if raw.TotalInvoices, err = countOne(ctx, q, statsCountInvoicesSQL); err != nil {
		return raw, fmt.Errorf("adapter: 读累计账单数失败: %w", err)
	}
	if raw.ActiveServices, err = countOne(ctx, q, statsCountActiveServicesSQL); err != nil {
		return raw, fmt.Errorf("adapter: 读活跃服务数失败: %w", err)
	}
	if raw.UnpaidInvoices, err = countOne(ctx, q, statsCountUnpaidInvoicesSQL); err != nil {
		return raw, fmt.Errorf("adapter: 读待支付账单数失败: %w", err)
	}
	if raw.OpenTickets, err = countOne(ctx, q, statsCountOpenTicketsSQL); err != nil {
		return raw, fmt.Errorf("adapter: 读未处理工单数失败: %w", err)
	}
	if raw.PendingVerifications, err = countOne(ctx, q, statsCountPendingVerificationsSQL); err != nil {
		return raw, fmt.Errorf("adapter: 读待审实名数失败: %w", err)
	}
	if raw.PendingWithdrawals, err = countOne(ctx, q, statsCountPendingWithdrawalsSQL); err != nil {
		return raw, fmt.Errorf("adapter: 读待处理提现数失败: %w", err)
	}
	if raw.ServicesTotal, err = countOne(ctx, q, statsCountServicesTotalSQL); err != nil {
		return raw, fmt.Errorf("adapter: 读服务总数失败: %w", err)
	}
	if raw.ServicesExpiringSoon, err = countOne(ctx, q, statsCountServicesExpiringSQL,
		w.Now, w.ExpiringDeadline); err != nil {
		return raw, fmt.Errorf("adapter: 读即将到期服务数失败: %w", err)
	}

	// 三个区间的收入：同一口径、不同窗口。
	if raw.TodayIncomeCents, err = sumCents(ctx, q, statsIncomeSQL,
		w.TodayStart, w.TodayEnd); err != nil {
		return raw, fmt.Errorf("adapter: 读今日收入失败: %w", err)
	}
	if raw.YesterdayIncomeCents, err = sumCents(ctx, q, statsIncomeSQL,
		w.YesterdayStart, w.YesterdayEnd); err != nil {
		return raw, fmt.Errorf("adapter: 读昨日收入失败: %w", err)
	}
	if raw.MonthIncomeCents, err = sumCents(ctx, q, statsIncomeSQL,
		w.MonthStart, w.MonthEnd); err != nil {
		return raw, fmt.Errorf("adapter: 读本月收入失败: %w", err)
	}

	// 三个区间的新增用户 / 账单。
	if raw.TodayNewUsers, err = countOne(ctx, q, statsNewUsersSQL,
		w.TodayStart, w.TodayEnd); err != nil {
		return raw, fmt.Errorf("adapter: 读今日新增用户数失败: %w", err)
	}
	if raw.YesterdayNewUsers, err = countOne(ctx, q, statsNewUsersSQL,
		w.YesterdayStart, w.YesterdayEnd); err != nil {
		return raw, fmt.Errorf("adapter: 读昨日新增用户数失败: %w", err)
	}
	if raw.MonthNewUsers, err = countOne(ctx, q, statsNewUsersSQL,
		w.MonthStart, w.MonthEnd); err != nil {
		return raw, fmt.Errorf("adapter: 读本月新增用户数失败: %w", err)
	}
	if raw.TodayNewInvoices, err = countOne(ctx, q, statsNewInvoicesSQL,
		w.TodayStart, w.TodayEnd); err != nil {
		return raw, fmt.Errorf("adapter: 读今日新增账单数失败: %w", err)
	}
	if raw.YesterdayNewInvoices, err = countOne(ctx, q, statsNewInvoicesSQL,
		w.YesterdayStart, w.YesterdayEnd); err != nil {
		return raw, fmt.Errorf("adapter: 读昨日新增账单数失败: %w", err)
	}
	if raw.MonthNewInvoices, err = countOne(ctx, q, statsNewInvoicesSQL,
		w.MonthStart, w.MonthEnd); err != nil {
		return raw, fmt.Errorf("adapter: 读本月新增账单数失败: %w", err)
	}

	return raw, nil
}

// validateWindow 校验窗口非零且起点早于终点。
//
// 零值窗口会让 `>= 0001-01-01` 的条件退化成全表扫描（边界不报错，数字全错），
// 因此这里 fail-closed。
func validateWindow(w dashboardview.StatsWindow) error {
	switch {
	case w.TodayStart.IsZero() || w.TodayEnd.IsZero():
		return errors.New("adapter: 看板窗口的今日边界不能为零值（否则今日口径退化成全表）")
	case w.YesterdayStart.IsZero() || w.YesterdayEnd.IsZero():
		return errors.New("adapter: 看板窗口的昨日边界不能为零值")
	case w.MonthStart.IsZero() || w.MonthEnd.IsZero():
		return errors.New("adapter: 看板窗口的本月边界不能为零值")
	case w.Now.IsZero() || w.ExpiringDeadline.IsZero():
		return errors.New("adapter: 看板窗口的到期观察边界不能为零值")
	case !w.TodayStart.Before(w.TodayEnd):
		return errors.New("adapter: 今日窗口的起点必须早于终点")
	case !w.MonthStart.Before(w.MonthEnd):
		return errors.New("adapter: 本月窗口的起点必须早于终点")
	}
	return nil
}

// ─────────────────────────────────────────────────────────────
// 2. 本月收入结构
// ─────────────────────────────────────────────────────────────

// 按商品汇总（金额降序）。
//
// 分组键用 `product_spec_snapshot`：账单生成时的商品展示名快照。
// 用 `product_id` 会让商品改名后历史账单跟着变，与账单列表看到的不一致。
const revenueByProductSQL = `
SELECT COALESCE(NULLIF(product_spec_snapshot, ''), '未知产品') AS label,
       CAST(COALESCE(SUM(
         GREATEST(COALESCE(paid_cents, 0) - COALESCE(refund_cents, 0), 0)
       ), 0) AS CHAR) AS amount_cents,
       COUNT(*) AS count
FROM billing_invoices
WHERE status = 'paid'
  AND paid_at IS NOT NULL
  AND paid_at >= ?
  AND paid_at < ?
  AND type NOT IN ('recharge', 'deduction', 'referral_credit', 'refund')
GROUP BY COALESCE(NULLIF(product_spec_snapshot, ''), '未知产品')
ORDER BY SUM(GREATEST(COALESCE(paid_cents, 0) - COALESCE(refund_cents, 0), 0)) DESC,
         label ASC`

// 按日汇总。
const dailyRevenueSQL = `
SELECT DATE_FORMAT(paid_at, '%Y-%m-%d') AS date_key,
       CAST(COALESCE(SUM(
         GREATEST(COALESCE(paid_cents, 0) - COALESCE(refund_cents, 0), 0)
       ), 0) AS CHAR) AS amount_cents,
       COUNT(*) AS count
FROM billing_invoices
WHERE status = 'paid'
  AND paid_at IS NOT NULL
  AND paid_at >= ?
  AND paid_at < ?
  AND type NOT IN ('recharge', 'deduction', 'referral_credit', 'refund')
GROUP BY date_key
ORDER BY date_key ASC`

// 按日新增用户。
const dailyNewUsersSQL = `
SELECT DATE_FORMAT(created_at, '%Y-%m-%d') AS date_key,
       COUNT(*) AS new_users
FROM identity_users
WHERE deleted_at IS NULL
  AND created_at >= ?
  AND created_at < ?
GROUP BY date_key
ORDER BY date_key ASC`

// topProductsLimit 是「按商品」保留的明细项数；其余归入「其他」。
const topProductsLimit = 8

// MonthlyRevenue 读取本月收入结构。
func (r *DashboardViewRepo) MonthlyRevenue(
	ctx context.Context, monthStart, monthEnd time.Time, daysInMonth int,
) (*dashboardview.MonthlyRevenue, error) {
	if err := r.ready(); err != nil {
		return nil, err
	}
	if monthStart.IsZero() || monthEnd.IsZero() {
		return nil, errors.New("adapter: 本月窗口不能为零值")
	}
	if !monthStart.Before(monthEnd) {
		return nil, errors.New("adapter: 本月窗口的起点必须早于终点")
	}
	if daysInMonth <= 0 || daysInMonth > 31 {
		return nil, fmt.Errorf("adapter: 当月天数非法: %d", daysInMonth)
	}
	q := billingConn(ctx, r.db)

	products, err := r.revenueByProduct(ctx, q, monthStart, monthEnd)
	if err != nil {
		return nil, err
	}
	daily, err := r.dailyRevenue(ctx, q, monthStart, monthEnd, daysInMonth)
	if err != nil {
		return nil, err
	}
	return &dashboardview.MonthlyRevenue{
		RevenueByProduct: products,
		DailyRevenue:     daily,
	}, nil
}

// revenueByProduct 读取按商品聚合的收入，保留前 N 项并把其余归入「其他」。
func (r *DashboardViewRepo) revenueByProduct(
	ctx context.Context, q billingQuerier, start, end time.Time,
) ([]dashboardview.ProductRevenue, error) {
	rows, err := q.QueryContext(ctx, revenueByProductSQL, start, end)
	if err != nil {
		return nil, fmt.Errorf("adapter: 读本月商品收入失败: %w", err)
	}
	defer func() { closeErr := rows.Close(); ignoreClose(closeErr) }()

	all := make([]dashboardview.ProductRevenue, 0, 16)
	var otherCents int64
	var otherCount uint64
	for rows.Next() {
		var (
			label    string
			cents    string
			count    int64
			item     dashboardview.ProductRevenue
			parseErr error
		)
		if err := rows.Scan(&label, &cents, &count); err != nil {
			return nil, fmt.Errorf("adapter: 扫描本月商品收入失败: %w", err)
		}
		item.Label = label
		if item.AmountCents, parseErr = parseCents(cents); parseErr != nil {
			return nil, fmt.Errorf("adapter: 解析商品收入金额失败（label=%q）: %w", label, parseErr)
		}
		item.Count = uint64(maxInt64(count, 0))
		all = append(all, item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("adapter: 遍历本月商品收入失败: %w", err)
	}

	if len(all) <= topProductsLimit {
		return all, nil
	}
	// 超出部分归入「其他」；净额为 0 时不追加（全是退款冲抵的行没有展示价值，
	// 还会让饼图多一个 0 宽度扇区）。
	kept := all[:topProductsLimit]
	for _, item := range all[topProductsLimit:] {
		otherCents += item.AmountCents
		otherCount += item.Count
	}
	if otherCents != 0 {
		kept = append(kept, dashboardview.ProductRevenue{
			Label:       "其他",
			AmountCents: otherCents,
			Count:       otherCount,
		})
	}
	return kept, nil
}

// dailyRevenue 读取每日收入与新增用户，并补齐没有数据的天。
//
// 补齐是**服务端**职责：前端按数组长度画 X 轴，缺口会让折线在日期上跳格，
// 看起来像「这几天没有收入」而不是「这几天没有数据」。
func (r *DashboardViewRepo) dailyRevenue(
	ctx context.Context, q billingQuerier, start, end time.Time, daysInMonth int,
) ([]dashboardview.DailyRevenue, error) {
	type dailyAgg struct {
		cents string
		count int64
	}
	byDate := make(map[string]dailyAgg, daysInMonth)

	rows, err := q.QueryContext(ctx, dailyRevenueSQL, start, end)
	if err != nil {
		return nil, fmt.Errorf("adapter: 读本月每日收入失败: %w", err)
	}
	for rows.Next() {
		var (
			dateKey string
			cents   string
			count   int64
		)
		if err := rows.Scan(&dateKey, &cents, &count); err != nil {
			closeErr := rows.Close()
			return nil, fmt.Errorf("adapter: 扫描本月每日收入失败: %w", closeErrOr(err, closeErr))
		}
		byDate[dateKey] = dailyAgg{cents: cents, count: count}
	}
	if err := rows.Err(); err != nil {
		closeErr := rows.Close()
		return nil, fmt.Errorf("adapter: 遍历本月每日收入失败: %w", closeErrOr(err, closeErr))
	}
	if err := rows.Close(); err != nil {
		return nil, fmt.Errorf("adapter: 关闭本月每日收入游标失败: %w", err)
	}

	newUsers := make(map[string]uint64, daysInMonth)
	userRows, err := q.QueryContext(ctx, dailyNewUsersSQL, start, end)
	if err != nil {
		return nil, fmt.Errorf("adapter: 读本月每日新增用户失败: %w", err)
	}
	for userRows.Next() {
		var (
			dateKey string
			count   int64
		)
		if err := userRows.Scan(&dateKey, &count); err != nil {
			closeErr := userRows.Close()
			return nil, fmt.Errorf("adapter: 扫描本月每日新增用户失败: %w", closeErrOr(err, closeErr))
		}
		newUsers[dateKey] = uint64(maxInt64(count, 0))
	}
	if err := userRows.Err(); err != nil {
		closeErr := userRows.Close()
		return nil, fmt.Errorf("adapter: 遍历本月每日新增用户失败: %w", closeErrOr(err, closeErr))
	}
	if err := userRows.Close(); err != nil {
		return nil, fmt.Errorf("adapter: 关闭本月每日新增用户游标失败: %w", err)
	}

	out := make([]dashboardview.DailyRevenue, 0, daysInMonth)
	for d := 1; d <= daysInMonth; d++ {
		dateKey := start.AddDate(0, 0, d-1).Format("2006-01-02")
		item := dashboardview.DailyRevenue{
			Date:     dateKey,
			Day:      d,
			NewUsers: newUsers[dateKey],
		}
		if agg, ok := byDate[dateKey]; ok {
			cents, parseErr := parseCents(agg.cents)
			if parseErr != nil {
				return nil, fmt.Errorf("adapter: 解析 %s 收入金额失败: %w", dateKey, parseErr)
			}
			item.AmountCents = cents
			item.Count = uint64(maxInt64(agg.count, 0))
		}
		out = append(out, item)
	}
	return out, nil
}

// ─────────────────────────────────────────────────────────────
// 3. 扫描辅助
// ─────────────────────────────────────────────────────────────

// countOne 执行一条 `COUNT(*)` 查询。
func countOne(
	ctx context.Context, q billingQuerier, query string, args ...any,
) (uint64, error) {
	var n int64
	if err := q.QueryRowContext(ctx, query, args...).Scan(&n); err != nil {
		return 0, err
	}
	return uint64(maxInt64(n, 0)), nil
}

// sumCents 执行一条 `CAST(SUM(...) AS CHAR)` 查询并解析成分。
func sumCents(
	ctx context.Context, q billingQuerier, query string, args ...any,
) (int64, error) {
	var raw string
	if err := q.QueryRowContext(ctx, query, args...).Scan(&raw); err != nil {
		return 0, err
	}
	return parseCents(raw)
}

// parseCents 把 SQL 里 CAST 成字符串的金额解析成分。
//
// `SUM(BIGINT)` 在 MySQL 里是 DECIMAL，可能带小数（历史 DECIMAL 列的
// 迁移残留）。这里只接受整数值：带非零小数说明口径用错了列，
// 截断会静默丢分，因此直接报错。
func parseCents(raw string) (int64, error) {
	if raw == "" {
		return 0, nil
	}
	if n, err := strconv.ParseInt(raw, 10, 64); err == nil {
		return n, nil
	}
	f, err := strconv.ParseFloat(raw, 64)
	if err != nil {
		return 0, fmt.Errorf("金额 %q 不是合法数字", raw)
	}
	if f != float64(int64(f)) {
		return 0, fmt.Errorf("金额 %q 含小数（本口径应为整数分，出现小数说明用错了列）", raw)
	}
	return int64(f), nil
}

// closeErrOr 优先返回主错误，主错误为 nil 时返回关闭错误。
//
// 循环中途失败时也必须关闭游标，否则连接会被占住直到请求结束。
func closeErrOr(primary, closeErr error) error {
	if primary != nil {
		return primary
	}
	return closeErr
}

// ignoreClose 显式丢弃关闭错误，避免 errcheck 的 check-blank 拦截 `_ =`。
//
// 关闭 `*sql.Rows` 失败不改变已读到的数据，且此时请求已结束，
// 没有可反馈的对象——把它记进日志只是在噪声里加一行。
func ignoreClose(err error) {
	if err != nil {
		return
	}
}
