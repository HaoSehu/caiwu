package adapter

// 管理端仪表盘摘要（adminGetDashboardSummary）的只读聚合适配器。
//
// # 对应关系
//
//	DashboardRepo → dashboard.Repository（Snapshot）
//
// # SQL 来源
//
// 语句登记在 `db/queries/platform/dashboard.sql`（供协调者统一跑
// sqlc generate）。本文件用**逐字等价**的手写参数化 SQL——与本批其它
// 适配器一致，这样在 `db/gen` 重新生成之前代码也能编译与测试。
//
// # 八条查询，逐条独立失败
//
// 契约 `DashboardSummary` 的八个字段都是**非可空**整数，因此单个计数器
// 失败不能变成整页 500，也不能静默变成 0——后者会让「表不存在」看起来像
// 「今天没收入」。本实现对每条查询单独处理：
//
//	成功            → 值
//	表不存在（1146）→ 0 + 记一条 warn（降级，不算错误）
//	其它 DB 故障    → 0 + 记一条 warn（降级）
//
// 降级的字段名由域层（`dashboard.Service`）汇总进 `degraded`，
// 前端据此把该数字标成「不可信」。
//
// **只有**八条全部失败才返回 error —— 那意味着连接池不可用或权限全错，
// 输出一整页 0 会是一张「一切看起来都正常」的假仪表盘。
//
// # 为什么表不存在不算失败
//
// 迁移是分步执行的：某个部署可能已有 `platform_alerts` 但还没有
// `finance_operations`。仪表盘在迁移过程中仍应可用（这也正是运维最需要
// 看它的时候）。
//
// # 时间参数
//
// 全部由域层按服务端时区切好并以 UTC 传入（见 `dashboard.Service.Summary`）。
// 本文件**不**调用 `NOW()` / `CURDATE()`：数据库会话时区是 UTC，
// 与业务口径（Asia/Shanghai）差 8 小时。
//
// # 金额
//
// int64 分。`SUM()` 在空集上返回 NULL，因此每条都用 `COALESCE(..., 0)`；
// 扫描目标用 `sql.NullInt64` 兜底（历史脏数据可能让 SUM 溢出为 NULL）。

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"caiwu/reconstruction/internal/platform/dashboard"
)

// errDashboardRepoNotReady 是零值适配器被调用时的错误。
var errDashboardRepoNotReady = errors.New(
	"adapter: 仪表盘仓储未初始化（请用 NewDashboardRepo 构造）")

// 计数器字段名（`degraded` 里输出的键，与契约字段名一致）。
const (
	dashboardFieldOpenAlerts           = "open_alerts"
	dashboardFieldPendingTickets       = "pending_tickets"
	dashboardFieldPendingWithdrawals   = "pending_withdrawals"
	dashboardFieldAckPendingOperations = "ack_pending_operations"
	dashboardFieldReconDiffsOpen       = "reconciliation_diffs_open"
	dashboardFieldRequiresRefund       = "requires_refund_count"
	dashboardFieldTodayIncome          = "today_income_cents"
	dashboardFieldTodayRecharge        = "today_recharge_cents"
)

// dashboardCounters 是 8 条计数查询（逐条独立执行）。
//
// 用切片而不是 8 次重复代码：新增计数器只改表；同时保证「每条查询
// 各自失败、各自记 degraded」这条规则对所有字段一致。
//
// 顺序只影响日志与 degraded 的收集顺序（域层会排序），不影响结果。
type dashboardCounter struct {
	field string
	// count 不参与金额口径（COUNT(*)）。
	count bool
	// query 是语句；带占位符时使用 dayStart / dayEnd。
	query string
	// arg 非 nil 时作为唯一参数（金额查询的两条用不上，见下）。
	arg func(dayStart, dayEnd time.Time) []any
}

// dashboardCounters 是计数器的唯一清单。
var dashboardCounters = []dashboardCounter{
	{
		field: dashboardFieldOpenAlerts,
		count: true,
		query: `SELECT COUNT(*) FROM platform_alerts WHERE status = 'open'`,
	},
	{
		field: dashboardFieldPendingTickets,
		count: true,
		query: `SELECT COUNT(*) FROM tickets WHERE status IN (0, 1, 2)`,
	},
	{
		field: dashboardFieldPendingWithdrawals,
		count: true,
		query: `SELECT COUNT(*) FROM referral_referral_withdrawals WHERE status = 0`,
	},
	{
		field: dashboardFieldAckPendingOperations,
		count: true,
		query: `SELECT COUNT(*) FROM finance_operations WHERE status = 'ack_pending'`,
	},
	{
		field: dashboardFieldReconDiffsOpen,
		count: true,
		query: `SELECT COUNT(*) FROM finance_reconciliation_diffs WHERE status = 'open'`,
	},
	{
		field: dashboardFieldRequiresRefund,
		count: true,
		query: `SELECT COUNT(*) FROM billing_invoices WHERE requires_refund_state = 'flagged'`,
	},
	{
		field: dashboardFieldTodayIncome,
		query: `SELECT COALESCE(SUM(
         GREATEST(COALESCE(payable_cents, 0) - COALESCE(refund_cents, 0), 0)
       ), 0)
FROM billing_invoices
WHERE status = 'paid'
  AND paid_at >= ?
  AND paid_at < ?
  AND type NOT IN ('recharge', 'deduction', 'referral_credit', 'refund')`,
		arg: func(dayStart, dayEnd time.Time) []any { return []any{dayStart, dayEnd} },
	},
	{
		field: dashboardFieldTodayRecharge,
		query: `SELECT COALESCE(SUM(amount_cents), 0)
FROM billing_recharge_records
WHERE direction = 'in'
  AND created_at >= ?
  AND created_at < ?`,
		arg: func(dayStart, dayEnd time.Time) []any { return []any{dayStart, dayEnd} },
	},
}

// DashboardRepo 实现 `dashboard.Repository`。
type DashboardRepo struct {
	db *sql.DB
}

// NewDashboardRepo 构造仓储；nil DB 直接拒绝（fail-closed）。
func NewDashboardRepo(db *sql.DB) (*DashboardRepo, error) {
	if db == nil {
		return nil, errors.New("adapter: *sql.DB 不能为 nil（DashboardRepo）")
	}
	return &DashboardRepo{db: db}, nil
}

// 编译期断言。
var _ dashboard.Repository = (*DashboardRepo)(nil)

// ready 报告适配器是否已构造。
func (r *DashboardRepo) ready() error {
	if r == nil || r.db == nil {
		return errDashboardRepoNotReady
	}
	return nil
}

// Snapshot 读取八个计数器。
//
// `dayStart` / `dayEnd` 由域层按服务端时区切好并转 UTC；本方法直接用。
func (r *DashboardRepo) Snapshot(
	ctx context.Context, dayStart, dayEnd time.Time,
) (dashboard.Counts, map[string]error, error) {
	if err := r.ready(); err != nil {
		return dashboard.Counts{}, nil, err
	}
	if dayStart.IsZero() || dayEnd.IsZero() {
		return dashboard.Counts{}, nil, errors.New(
			"adapter: Snapshot 的 dayStart/dayEnd 不能为零值（否则今日口径会退化成全表）")
	}
	// 统一 UTC：驱动按 DSN 的 loc=UTC 解释时间参数，传本地时区会被当成
	// UTC 字面值（表现为整体偏移 8 小时）。
	start, end := dayStart.UTC(), dayEnd.UTC()

	var (
		counts    dashboard.Counts
		failures  = make(map[string]error, 2)
		succeeded int
	)
	for _, c := range dashboardCounters {
		var args []any
		if c.arg != nil {
			args = c.arg(start, end)
		}
		value, err := r.scanCounter(ctx, c, args...)
		if err != nil {
			failures[c.field] = err
			slog.WarnContext(ctx, "仪表盘计数器读取失败，降级为 0",
				slog.String("field", c.field), slog.String("error", err.Error()))
			continue
		}
		succeeded++
		r.assign(&counts, c.field, value)
	}
	if succeeded == 0 {
		// 全部失败：返回错误，由域层归一为 500。这里把 failures 一并带出，
		// 便于调用方记日志（**不要**进响应体）。
		return dashboard.Counts{}, failures, fmt.Errorf(
			"adapter: 仪表盘全部 %d 个计数器读取失败（数据库不可用或表结构缺失）",
			len(dashboardCounters))
	}
	return counts, failures, nil
}

// scanCounter 执行一条计数查询并返回值（金额可能为负？不会——口径有
// GREATEST 保护，但扫描仍用 int64）。
func (r *DashboardRepo) scanCounter(
	ctx context.Context, c dashboardCounter, args ...any,
) (int64, error) {
	if c.count {
		var n uint64
		if err := r.db.QueryRowContext(ctx, c.query, args...).Scan(&n); err != nil {
			if isMissingTable(err) {
				// 表尚未迁移：0 是真实答案（这张表里没有任何行）。
				return 0, nil
			}
			return 0, err
		}
		return int64(n), nil
	}
	var v sql.NullInt64
	if err := r.db.QueryRowContext(ctx, c.query, args...).Scan(&v); err != nil {
		if isMissingTable(err) {
			return 0, nil
		}
		return 0, err
	}
	if !v.Valid {
		// SUM 在空集上返回 NULL；COALESCE 已兜住，这里是防御性判断。
		return 0, nil
	}
	return v.Int64, nil
}

// assign 把值写进对应字段。
//
// 用 switch 而不是反射：反射写错字段名只会在运行期返回零值，
// 而 switch 少一个分支会被 `exhaustive` linter 拦下。
func (r *DashboardRepo) assign(c *dashboard.Counts, field string, v int64) {
	switch field {
	case dashboardFieldOpenAlerts:
		c.OpenAlerts = uint64(maxInt64(v, 0))
	case dashboardFieldPendingTickets:
		c.PendingTickets = uint64(maxInt64(v, 0))
	case dashboardFieldPendingWithdrawals:
		c.PendingWithdrawals = uint64(maxInt64(v, 0))
	case dashboardFieldAckPendingOperations:
		c.AckPendingOperations = uint64(maxInt64(v, 0))
	case dashboardFieldReconDiffsOpen:
		c.ReconciliationDiffsOpen = uint64(maxInt64(v, 0))
	case dashboardFieldRequiresRefund:
		c.RequiresRefund = uint64(maxInt64(v, 0))
	case dashboardFieldTodayIncome:
		c.TodayIncomeCents = v
	case dashboardFieldTodayRecharge:
		c.TodayRechargeCents = v
	}
}

// maxInt64 返回 a 与 b 的较大值。
//
// COUNT 永远非负，但 uint64(v) 在 v 为负时会得到一个巨大的正数。
// 用一个本地判断而不是引入 math：调用点只有 6 处，且语义更直白。
func maxInt64(a, b int64) int64 {
	if a > b {
		return a
	}
	return b
}
