package dashboardview

// 看板用例层的测试：时区边界 + 透传正确性 + 构造期 fail-closed。
//
// # 为什么时区边界要单独钉死
//
// 「今日」「本月」边界算错**不会报错**——只会让运营看到一个对不上的数字。
// 这里用固定时钟 + Asia/Shanghai 断言窗口的 UTC 字面值：
//
//	fixedNow = 2026-11-21 10:00 UTC = 上海 18:00
//	→ TodayStart     = 2026-11-20 16:00 UTC（上海 11-21 00:00）
//	→ TodayEnd       = 2026-11-21 16:00 UTC（上海 11-22 00:00）
//	→ YesterdayStart = 2026-11-19 16:00 UTC（上海 11-20 00:00）
//	→ MonthStart     = 2026-10-31 16:00 UTC（上海 11-01 00:00）
//
// 若实现误用 UTC 切分，全部断言会各差 8 小时。

import (
	"context"
	"errors"
	"testing"
	"time"
)

// fixedNow 是测试时钟（UTC 2026-11-21 10:00）。
var fixedNow = time.Date(2026, 11, 21, 10, 0, 0, 0, time.UTC)

// shanghai 是装配层的实际时区。
var shanghai = mustLocation("Asia/Shanghai")

func mustLocation(name string) *time.Location {
	loc, err := time.LoadLocation(name)
	if err != nil {
		panic("加载时区失败: " + name + ": " + err.Error())
	}
	return loc
}

// fakeStats 是 `StatsRepository` 的内存实现。
type fakeStats struct {
	raw  StatsRaw
	err  error
	last StatsWindow
}

func (f *fakeStats) Stats(_ context.Context, w StatsWindow) (StatsRaw, error) {
	f.last = w
	if f.err != nil {
		return StatsRaw{}, f.err
	}
	return f.raw, nil
}

// fakeRevenue 是 `MonthlyRevenueRepository` 的内存实现。
type fakeRevenue struct {
	rev  *MonthlyRevenue
	err  error
	days int
}

func (f *fakeRevenue) MonthlyRevenue(
	_ context.Context, _, _ time.Time, daysInMonth int,
) (*MonthlyRevenue, error) {
	f.days = daysInMonth
	if f.err != nil {
		return nil, f.err
	}
	return f.rev, nil
}

// newTestService 构造一个固定时钟的 Service。
func newTestService(t *testing.T, s StatsRepository, r MonthlyRevenueRepository) *Service {
	t.Helper()
	svc, err := NewService(ServiceDeps{
		Stats:    s,
		Revenue:  r,
		Location: shanghai,
		Clock:    func() time.Time { return fixedNow },
	})
	if err != nil {
		t.Fatalf("构造 Service 失败: %v", err)
	}
	return svc
}

// ── 构造期校验 ────────────────────────────────────────────────────

func TestNewServiceRejectsNilDeps(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		deps ServiceDeps
	}{
		{"缺 Stats", ServiceDeps{Revenue: &fakeRevenue{}, Location: shanghai}},
		{"缺 Revenue", ServiceDeps{Stats: &fakeStats{}, Location: shanghai}},
		{"缺 Location", ServiceDeps{Stats: &fakeStats{}, Revenue: &fakeRevenue{}}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			if _, err := NewService(c.deps); err == nil {
				t.Fatal("缺依赖必须拒绝构造，实际返回 nil error")
			}
		})
	}
}

// ── 时区窗口 ──────────────────────────────────────────────────────

func TestStatsComputesLocalDayBoundaries(t *testing.T) {
	t.Parallel()
	repo := &fakeStats{}
	svc := newTestService(t, repo, &fakeRevenue{})

	if _, err := svc.Stats(context.Background()); err != nil {
		t.Fatalf("Stats 失败: %v", err)
	}

	wantTodayStart := time.Date(2026, 11, 20, 16, 0, 0, 0, time.UTC)
	wantTodayEnd := time.Date(2026, 11, 21, 16, 0, 0, 0, time.UTC)
	wantYesterdayStart := time.Date(2026, 11, 19, 16, 0, 0, 0, time.UTC)
	wantMonthStart := time.Date(2026, 10, 31, 16, 0, 0, 0, time.UTC)
	wantMonthEnd := time.Date(2026, 11, 30, 16, 0, 0, 0, time.UTC)

	if !repo.last.TodayStart.Equal(wantTodayStart) {
		t.Errorf("TodayStart = %v，期望 %v", repo.last.TodayStart, wantTodayStart)
	}
	if !repo.last.TodayEnd.Equal(wantTodayEnd) {
		t.Errorf("TodayEnd = %v，期望 %v", repo.last.TodayEnd, wantTodayEnd)
	}
	if !repo.last.YesterdayStart.Equal(wantYesterdayStart) {
		t.Errorf("YesterdayStart = %v，期望 %v", repo.last.YesterdayStart, wantYesterdayStart)
	}
	// 昨日的结束必须等于今日的开始：否则两次查询之间会重叠或留缝，
	// 环比出现无法解释的跳变。
	if !repo.last.YesterdayEnd.Equal(repo.last.TodayStart) {
		t.Errorf("YesterdayEnd(%v) 必须等于 TodayStart(%v)", repo.last.YesterdayEnd, repo.last.TodayStart)
	}
	if !repo.last.MonthStart.Equal(wantMonthStart) {
		t.Errorf("MonthStart = %v，期望 %v", repo.last.MonthStart, wantMonthStart)
	}
	if !repo.last.MonthEnd.Equal(wantMonthEnd) {
		t.Errorf("MonthEnd = %v，期望 %v", repo.last.MonthEnd, wantMonthEnd)
	}
}

func TestStatsSetsExpiringDeadline(t *testing.T) {
	t.Parallel()
	repo := &fakeStats{}
	svc := newTestService(t, repo, &fakeRevenue{})

	if _, err := svc.Stats(context.Background()); err != nil {
		t.Fatalf("Stats 失败: %v", err)
	}
	want := fixedNow.AddDate(0, 0, 7)
	if !repo.last.ExpiringDeadline.Equal(want) {
		t.Errorf("ExpiringDeadline = %v，期望 %v（默认 7 天）", repo.last.ExpiringDeadline, want)
	}
}

func TestStatsPassesThroughRawValues(t *testing.T) {
	t.Parallel()
	repo := &fakeStats{raw: StatsRaw{
		TotalUsers: 100, TotalInvoices: 200, ActiveServices: 30,
		UnpaidInvoices: 4, OpenTickets: 5, PendingVerifications: 6, PendingWithdrawals: 7,
		ServicesTotal: 40, ServicesExpiringSoon: 3,
		TodayIncomeCents: 12345, TodayNewUsers: 8, TodayNewInvoices: 9,
		YesterdayIncomeCents: 10000, YesterdayNewUsers: 10, YesterdayNewInvoices: 11,
		MonthIncomeCents: 99999, MonthNewUsers: 12, MonthNewInvoices: 13,
	}}
	svc := newTestService(t, repo, &fakeRevenue{})

	got, err := svc.Stats(context.Background())
	if err != nil {
		t.Fatalf("Stats 失败: %v", err)
	}
	view := got.View()
	if view.Today.IncomeCents != 12345 {
		t.Errorf("今日收入 = %d，期望 12345", view.Today.IncomeCents)
	}
	if view.Month.IncomeCents != 99999 {
		t.Errorf("本月收入 = %d，期望 99999", view.Month.IncomeCents)
	}
	if view.Todos.PendingVerifications != 6 {
		t.Errorf("待审实名 = %d，期望 6", view.Todos.PendingVerifications)
	}
	if view.Services.ExpiringSoon != 3 {
		t.Errorf("即将到期服务 = %d，期望 3", view.Services.ExpiringSoon)
	}
}

func TestStatsPropagatesRepoError(t *testing.T) {
	t.Parallel()
	boom := errors.New("db down")
	svc := newTestService(t, &fakeStats{err: boom}, &fakeRevenue{})

	if _, err := svc.Stats(context.Background()); err == nil {
		t.Fatal("仓储错误必须向上传递，实际 nil")
	} else if !errors.Is(err, boom) {
		t.Errorf("错误链丢失: %v", err)
	}
}

// ── 本月收入 ──────────────────────────────────────────────────────

func TestMonthlyRevenueSetsLabelAndDays(t *testing.T) {
	t.Parallel()
	repo := &fakeRevenue{rev: &MonthlyRevenue{}}
	svc := newTestService(t, &fakeStats{}, repo)

	got, err := svc.MonthlyRevenue(context.Background())
	if err != nil {
		t.Fatalf("MonthlyRevenue 失败: %v", err)
	}
	if got.MonthLabel != "2026年11月" {
		t.Errorf("MonthLabel = %q，期望 %q", got.MonthLabel, "2026年11月")
	}
	if repo.days != 30 {
		t.Errorf("当月天数 = %d，期望 30（2026 年 11 月）", repo.days)
	}
}

func TestMonthlyRevenueHandlesNilFromRepo(t *testing.T) {
	t.Parallel()
	svc := newTestService(t, &fakeStats{}, &fakeRevenue{rev: nil})

	got, err := svc.MonthlyRevenue(context.Background())
	if err != nil {
		t.Fatalf("MonthlyRevenue 失败: %v", err)
	}
	view := got.View()
	// nil 切片必须序列化成 []，否则前端 v-for 会抛错。
	if view.RevenueByProduct == nil || view.DailyRevenue == nil {
		t.Error("切片必须是非 nil（否则 JSON 输出 null）")
	}
}

func TestMonthlyRevenuePropagatesRepoError(t *testing.T) {
	t.Parallel()
	boom := errors.New("db down")
	svc := newTestService(t, &fakeStats{}, &fakeRevenue{err: boom})

	if _, err := svc.MonthlyRevenue(context.Background()); err == nil {
		t.Fatal("仓储错误必须向上传递，实际 nil")
	}
}

// ── 视图映射 ──────────────────────────────────────────────────────

func TestNilViewIsSafe(t *testing.T) {
	t.Parallel()
	var s *Stats
	if got := s.View(); got.Today.IncomeCents != 0 {
		t.Error("nil Stats 的 View 必须是零值")
	}
	var m *MonthlyRevenue
	view := m.View()
	if view.DailyRevenue == nil || view.RevenueByProduct == nil {
		t.Error("nil MonthlyRevenue 的 View 必须返回非 nil 切片")
	}
}
