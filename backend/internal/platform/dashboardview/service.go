package dashboardview

// 本文件是「管理端看板」的用例层（两条端点）。
//
// # 两条用例
//
//	Service.Stats            业务指标
//	Service.MonthlyRevenue   本月收入结构
//
// # 时区边界由本层算
//
// 数据库会话时区是 UTC（DSN 固定 `loc=UTC`），SQL 里写 `CURDATE()` 得到的是
// UTC 的「今天」，在 Asia/Shanghai 下差 8 小时——表现为「昨天 16:00 之后的收入
// 算进今天、今天 00:00-08:00 算进昨天」，且不会报错。因此边界一律在这里按
// 注入时区切好、转 UTC 后交给仓储。
//
// # 为什么昨日单独算窗口
//
// 昨日的结束必须**等于**今日的开始。若用 `now - 24h` 之类的相对量，
// 两次调用之间跨过零点时，今日窗口与昨日窗口会重叠或留缝，环比出现
// 无法解释的跳变。

import (
	"context"
	"fmt"
	"time"
)

// ServiceDeps 是用例层的依赖。
type ServiceDeps struct {
	// Stats 读取业务指标（必填）。
	Stats StatsRepository
	// Revenue 读取本月收入结构（必填）。
	Revenue MonthlyRevenueRepository
	// Location 是「今日 / 本月」的时区（必填，装配层用 Asia/Shanghai）。
	Location *time.Location
	// Clock 可为 nil（回落 time.Now）。
	Clock func() time.Time
	// ExpiringSoonDays 是「即将到期」的观察窗口（天）；<=0 时取 7。
	ExpiringSoonDays int
}

// 默认的到期观察窗口（与旧系统一致）。
const defaultExpiringSoonDays = 7

// Service 是看板的用例集。
type Service struct {
	stats        StatsRepository
	revenue      MonthlyRevenueRepository
	loc          *time.Location
	clock        func() time.Time
	expiringDays int
}

// NewService 构造用例集；任一必需依赖为 nil 即拒绝（fail-closed）。
func NewService(deps ServiceDeps) (*Service, error) {
	switch {
	case deps.Stats == nil:
		return nil, missingDep("Stats 不能为 nil（否则指标只能编造 0）")
	case deps.Revenue == nil:
		return nil, missingDep("Revenue 不能为 nil（否则趋势图只能编造空）")
	case deps.Location == nil:
		return nil, missingDep(
			"Location 不能为 nil（缺它会静默按 UTC 切「今日」「本月」，与财务口径差一个时区且不报错）")
	}
	clock := deps.Clock
	if clock == nil {
		clock = time.Now
	}
	days := deps.ExpiringSoonDays
	if days <= 0 {
		days = defaultExpiringSoonDays
	}
	return &Service{
		stats:        deps.Stats,
		revenue:      deps.Revenue,
		loc:          deps.Location,
		clock:        clock,
		expiringDays: days,
	}, nil
}

// Clock 返回服务使用的时钟（测试用）。
func (s *Service) Clock() time.Time { return s.clock() }

// window 按注入时区算出今日 / 昨日 / 本月边界（UTC）。
func (s *Service) window(now time.Time) StatsWindow {
	local := now.In(s.loc)
	todayStart := time.Date(local.Year(), local.Month(), local.Day(), 0, 0, 0, 0, s.loc)
	todayEnd := todayStart.AddDate(0, 0, 1)
	yesterdayStart := todayStart.AddDate(0, 0, -1)
	monthStart := time.Date(local.Year(), local.Month(), 1, 0, 0, 0, 0, s.loc)
	monthEnd := monthStart.AddDate(0, 1, 0)
	return StatsWindow{
		TodayStart:     todayStart.UTC(),
		TodayEnd:       todayEnd.UTC(),
		YesterdayStart: yesterdayStart.UTC(),
		YesterdayEnd:   todayStart.UTC(), // 与 TodayStart 同一时刻，不留缝
		MonthStart:     monthStart.UTC(),
		MonthEnd:       monthEnd.UTC(),
		Now:            now.UTC(),
	}
}

// Stats 生成本次看板指标。
func (s *Service) Stats(ctx context.Context) (*Stats, error) {
	w := s.window(s.clock())
	// 到期观察上限：now + N 天（与 `expires_at >= now` 组合使用）。
	w.ExpiringDeadline = w.Now.AddDate(0, 0, s.expiringDays)

	raw, err := s.stats.Stats(ctx, w)
	if err != nil {
		return nil, fmt.Errorf("dashboardview: 读取看板指标失败: %w", err)
	}
	return &Stats{
		Counts: StatsCounts{
			TotalUsers:     raw.TotalUsers,
			TotalInvoices:  raw.TotalInvoices,
			ActiveServices: raw.ActiveServices,
		},
		Todos: StatsTodos{
			UnpaidInvoices:       raw.UnpaidInvoices,
			OpenTickets:          raw.OpenTickets,
			PendingVerifications: raw.PendingVerifications,
			PendingWithdrawals:   raw.PendingWithdrawals,
		},
		Services: StatsServices{
			Total:        raw.ServicesTotal,
			ExpiringSoon: raw.ServicesExpiringSoon,
		},
		Today: StatsPeriod{
			IncomeCents: raw.TodayIncomeCents,
			NewUsers:    raw.TodayNewUsers,
			NewInvoices: raw.TodayNewInvoices,
		},
		Yesterday: StatsPeriod{
			IncomeCents: raw.YesterdayIncomeCents,
			NewUsers:    raw.YesterdayNewUsers,
			NewInvoices: raw.YesterdayNewInvoices,
		},
		Month: StatsPeriod{
			IncomeCents: raw.MonthIncomeCents,
			NewUsers:    raw.MonthNewUsers,
			NewInvoices: raw.MonthNewInvoices,
		},
	}, nil
}

// MonthlyRevenue 生成本月收入结构。
func (s *Service) MonthlyRevenue(ctx context.Context) (*MonthlyRevenue, error) {
	now := s.clock().In(s.loc)
	monthStart := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, s.loc)
	monthEnd := monthStart.AddDate(0, 1, 0)
	// 当月天数：下月 1 号减去本月 1 号的天数。
	daysInMonth := monthStart.AddDate(0, 1, 0).AddDate(0, 0, -1).Day()

	rev, err := s.revenue.MonthlyRevenue(ctx, monthStart.UTC(), monthEnd.UTC(), daysInMonth)
	if err != nil {
		return nil, fmt.Errorf("dashboardview: 读取本月收入失败: %w", err)
	}
	if rev == nil {
		rev = &MonthlyRevenue{}
	}
	rev.MonthLabel = fmt.Sprintf("%d年%d月", monthStart.Year(), int(monthStart.Month()))
	return rev, nil
}
