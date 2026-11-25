package dashboardview

// 本文件是「管理端看板」的领域模型（两条端点）：
//
//	GET /api/v1/admin/dashboard/stats             业务指标（KPI + 待办 + 服务概览）
//	GET /api/v1/admin/dashboard/monthly-revenue   本月收入结构（按商品 / 按日）
//
// # 与 platform/dashboard 的分工
//
// `internal/platform/dashboard` 是**运维摘要**：告警、对账差异、待核销操作、
// 待退款账单——回答「系统有没有出问题」。本域是**经营看板**：营业额、用户、
// 账单、服务与待办——回答「生意怎么样」。两者字段没有交集，合并成一个域只会
// 让口径说明互相污染，因此各自独立。
//
// # 金额单位
//
// 一律 int64 **分**（字段名带 `_cents`），由前端负责按元展示。
// 旧 Laravel 接口返回元（float），迁移时改为分：`0.1 + 0.2` 在汇总里
// 会变成分位误差，而经营看板要的是与财务台账逐分对得上。
//
// # 时间口径
//
// 「今日 / 昨日 / 本月」全部按**注入的时区**切分（装配层用 Asia/Shanghai），
// 不依赖数据库会话时区（DSN 固定 `loc=UTC`，直接用 `CURDATE()` 会差 8 小时）。
// 边界由 `Service` 算好并以 UTC 传给仓储，SQL 里不出现 `NOW()`。
//
// # 净收入口径
//
// 净收入 = `paid_cents − refund_cents`（实收减去累计已退，下限 0）。
// 只统计**商品销售类**账单（`new` / `renew` / `upgrade`）：充值、扣款、
// 推荐奖励与红字账单都不是销售收入，计入会让营业额虚高。这条白名单与
// `internal/finance` 的 `ProductIncome` 报表同源（同一套类型），
// 看板与报表因此不会打架。

import (
	"context"
	"time"

	"caiwu/reconstruction/internal/platform/errs"
)

// Stats 是看板的业务指标分组。
//
// 每个分组对应前端一张卡片区：counts / todos / services 是「现在有多少」，
// today / yesterday / month 是「这段时间发生多少」。
type Stats struct {
	// Counts 是累计口径（不受时间窗口影响）。
	Counts StatsCounts
	// Todos 是待办中心：需人工介入的处理项。
	Todos StatsTodos
	// Services 是服务与资源概览。
	Services StatsServices
	// Today 是今日发生量（用于指标卡主值）。
	Today StatsPeriod
	// Yesterday 是昨日同口径数据（用于环比）。
	//
	// 与 today 分开查询而不是复用同一个聚合：口径若漂移，
	// 环比会出现「今天的口径减昨天的口径」这类无法解释的百分比。
	Yesterday StatsPeriod
	// Month 是本月累计。
	Month StatsPeriod
}

// StatsCounts 是累计计数。
type StatsCounts struct {
	TotalUsers     uint64
	TotalInvoices  uint64
	ActiveServices uint64
}

// StatsTodos 是待办中心。
type StatsTodos struct {
	UnpaidInvoices       uint64
	OpenTickets          uint64
	PendingVerifications uint64
	PendingWithdrawals   uint64
}

// StatsServices 是服务概览。
type StatsServices struct {
	Total        uint64
	ExpiringSoon uint64
}

// StatsPeriod 是某段时间内发生量。
//
// IncomeCents 为净收入（已付减去退款），其余为计数。
type StatsPeriod struct {
	IncomeCents int64
	NewUsers    uint64
	NewInvoices uint64
}

// MonthlyRevenue 是本月收入结构。
type MonthlyRevenue struct {
	// RevenueByProduct 按商品规格快照分组，金额降序，最多 8 项 + 「其他」。
	RevenueByProduct []ProductRevenue
	// DailyRevenue 是本月每一天（1 号到月末，含无数据的天）。
	DailyRevenue []DailyRevenue
	// MonthLabel 是展示用月份标签（如「2026年11月」）。
	MonthLabel string
}

// ProductRevenue 是单个商品的收入贡献。
type ProductRevenue struct {
	Label       string
	AmountCents int64
	Count       uint64
}

// DailyRevenue 是单日收入与新增用户。
type DailyRevenue struct {
	Date        string // YYYY-MM-DD
	Day         int    // 当月第几天
	AmountCents int64
	Count       uint64
	NewUsers    uint64
}

// StatsView 是 `adminGetDashboardStats` 的对外形状。
//
// 字段与 OpenAPI 逐字对齐；金额字段统一 `_cents`。
type StatsView struct {
	Counts    StatsCountsView    `json:"counts"`
	Todos     StatsTodosView     `json:"todos"`
	Services  StatsServicesView  `json:"services"`
	Today     StatsPeriodView    `json:"today"`
	Yesterday StatsPeriodView    `json:"yesterday"`
	Month     StatsPeriodView    `json:"month"`
}

// StatsCountsView 是累计计数的对外形状。
type StatsCountsView struct {
	TotalUsers     uint64 `json:"total_users"`
	TotalInvoices  uint64 `json:"total_invoices"`
	ActiveServices uint64 `json:"active_services"`
}

// StatsTodosView 是待办中心的对外形状。
type StatsTodosView struct {
	UnpaidInvoices       uint64 `json:"unpaid_invoices"`
	OpenTickets          uint64 `json:"open_tickets"`
	PendingVerifications uint64 `json:"pending_verifications"`
	PendingWithdrawals   uint64 `json:"pending_withdrawals"`
}

// StatsServicesView 是服务概览的对外形状。
type StatsServicesView struct {
	Total        uint64 `json:"total"`
	ExpiringSoon uint64 `json:"expiring_soon"`
}

// StatsPeriodView 是区间指标的对外形状（金额为分）。
type StatsPeriodView struct {
	IncomeCents int64  `json:"income_cents"`
	NewUsers    uint64 `json:"new_users"`
	NewInvoices uint64 `json:"new_invoices"`
}

// MonthlyRevenueView 是 `adminGetDashboardMonthlyRevenue` 的对外形状。
type MonthlyRevenueView struct {
	RevenueByProduct []ProductRevenueView `json:"revenue_by_product"`
	DailyRevenue     []DailyRevenueView   `json:"daily_revenue"`
	MonthLabel       string               `json:"month_label"`
}

// ProductRevenueView 是商品收入行的对外形状。
type ProductRevenueView struct {
	Label       string `json:"label"`
	AmountCents int64  `json:"amount_cents"`
	Count       uint64 `json:"count"`
}

// DailyRevenueView 是每日收入的对外形状。
type DailyRevenueView struct {
	Date        string `json:"date"`
	Day         int    `json:"day"`
	AmountCents int64  `json:"amount_cents"`
	Count       uint64 `json:"count"`
	NewUsers    uint64 `json:"new_users"`
}

// View 把 Stats 映射为对外 DTO。
func (s *Stats) View() StatsView {
	if s == nil {
		return StatsView{}
	}
	return StatsView{
		Counts: StatsCountsView{
			TotalUsers:     s.Counts.TotalUsers,
			TotalInvoices:  s.Counts.TotalInvoices,
			ActiveServices: s.Counts.ActiveServices,
		},
		Todos: StatsTodosView{
			UnpaidInvoices:       s.Todos.UnpaidInvoices,
			OpenTickets:          s.Todos.OpenTickets,
			PendingVerifications: s.Todos.PendingVerifications,
			PendingWithdrawals:   s.Todos.PendingWithdrawals,
		},
		Services: StatsServicesView{
			Total:        s.Services.Total,
			ExpiringSoon: s.Services.ExpiringSoon,
		},
		Today:     s.Today.view(),
		Yesterday: s.Yesterday.view(),
		Month:     s.Month.view(),
	}
}

// view 把区间指标映射为对外 DTO。
func (p StatsPeriod) view() StatsPeriodView {
	return StatsPeriodView{
		IncomeCents: p.IncomeCents,
		NewUsers:    p.NewUsers,
		NewInvoices: p.NewInvoices,
	}
}

// View 把 MonthlyRevenue 映射为对外 DTO。
//
// 切片在 nil 时输出 `[]` 而不是 `null`：前端直接 `.length` / `v-for`，
// `null` 会让图表渲染分支抛错。
func (m *MonthlyRevenue) View() MonthlyRevenueView {
	if m == nil {
		return MonthlyRevenueView{
			RevenueByProduct: []ProductRevenueView{},
			DailyRevenue:     []DailyRevenueView{},
		}
	}
	products := make([]ProductRevenueView, 0, len(m.RevenueByProduct))
	for _, p := range m.RevenueByProduct {
		products = append(products, ProductRevenueView{
			Label:       p.Label,
			AmountCents: p.AmountCents,
			Count:       p.Count,
		})
	}
	daily := make([]DailyRevenueView, 0, len(m.DailyRevenue))
	for _, d := range m.DailyRevenue {
		daily = append(daily, DailyRevenueView{
			Date:        d.Date,
			Day:         d.Day,
			AmountCents: d.AmountCents,
			Count:       d.Count,
			NewUsers:    d.NewUsers,
		})
	}
	return MonthlyRevenueView{
		RevenueByProduct: products,
		DailyRevenue:     daily,
		MonthLabel:       m.MonthLabel,
	}
}

// StatsWindow 是一次指标查询的时间窗口（全部为 UTC 时刻）。
//
// 由 `Service` 按注入时区切好：数据库会话时区是 UTC，传本地时区进去
// 会被当成 UTC 字面值（表现为整体偏移 8 小时）。
type StatsWindow struct {
	// TodayStart / TodayEnd 是今日 [00:00, 次日 00:00)。
	TodayStart time.Time
	TodayEnd   time.Time
	// YesterdayStart / YesterdayEnd 是昨日同口径窗口。
	YesterdayStart time.Time
	YesterdayEnd   time.Time
	// MonthStart / MonthEnd 是本月 [1 号 00:00, 下月 1 号 00:00)。
	MonthStart time.Time
	MonthEnd   time.Time
	// ExpiringDeadline 是「即将到期」的观察上限（now + N 天），
	// 只与 `expires_at >= now` 组合使用，因此还需要 Now。
	ExpiringDeadline time.Time
	Now              time.Time
}

// StatsRaw 是仓储一次性返回的原始计数。
//
// 用结构体而不是十几个返回值：新增指标只改结构体与 SQL，不改签名。
// 所有字段都是「查不到就是 0」的非负计数，金额用 int64 分。
type StatsRaw struct {
	TotalUsers     uint64
	TotalInvoices  uint64
	ActiveServices uint64

	UnpaidInvoices       uint64
	OpenTickets          uint64
	PendingVerifications uint64
	PendingWithdrawals   uint64

	ServicesTotal        uint64
	ServicesExpiringSoon uint64

	TodayIncomeCents      int64
	TodayNewUsers         uint64
	TodayNewInvoices      uint64
	YesterdayIncomeCents  int64
	YesterdayNewUsers     uint64
	YesterdayNewInvoices  uint64
	MonthIncomeCents      int64
	MonthNewUsers         uint64
	MonthNewInvoices      uint64
}

// StatsRepository 读取 `Stats` 所需的全部计数。
//
// # 为什么是一个方法
//
// 一次调用返回同一快照下的全部数字。拆成十几个方法会让「今日」与「昨日」
// 跨过一次日切，环比出现无法解释的跳变。
//
// # 失败语义
//
// 返回 error 即整体失败（→ 500）。本域的查询全是 `COUNT(*)` / `SUM()`
// 且表都在迁移里建好了，没有「某张表可能还没迁」的运维期场景；
// 静默降级成 0 会让「今天真的没收入」与「查询挂了」看起来一样。
type StatsRepository interface {
	Stats(ctx context.Context, w StatsWindow) (StatsRaw, error)
}

// MonthlyRevenueRepository 读取本月收入结构。
type MonthlyRevenueRepository interface {
	// MonthlyRevenue 返回按商品聚合的收入与逐日趋势。
	//
	// monthStart / monthEnd 是本月边界（UTC），daysInMonth 由服务层给出，
	// 仓储负责补全没有数据的天。
	MonthlyRevenue(
		ctx context.Context, monthStart, monthEnd time.Time, daysInMonth int,
	) (*MonthlyRevenue, error)
}

// 构造失败的统一文案前缀（便于测试断言）。
const serviceName = "dashboardview"

// missingDep 是构造期缺依赖的错误。
func missingDep(detail string) error {
	return errs.New(errs.CodePLTInternal, serviceName+": "+detail)
}
