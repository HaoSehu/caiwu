package catalog

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

// memServices 是服务实例仓储的内存替身。
//
// 刻意不复刻 SQL：只按接口契约返回数据，用来验证用例层的归一化、
// 状态过滤与边界判断；SQL 侧的条件由适配器单测/集成测试覆盖。
type memServices struct {
	items map[uint64]*Service
	// lastLimit / lastOffset 记录上次分页参数，供断言归一化结果。
	lastLimit  int32
	lastOffset int32
	// expiringErr 可用于模拟仓储失败。
	expiringErr error
}

func (m *memServices) Get(_ context.Context, id uint64) (*Service, error) {
	s, ok := m.items[id]
	if !ok {
		return nil, ErrServiceNotFound
	}
	c := *s
	return &c, nil
}

func (m *memServices) ListByUser(_ context.Context, userID uint64, limit, offset int32) ([]Service, error) {
	m.lastLimit, m.lastOffset = limit, offset
	var all []Service
	for id := uint64(1); id <= uint64(len(m.items))+100; id++ {
		if s, ok := m.items[id]; ok && s.UserID == userID {
			all = append(all, *s)
		}
	}
	start := int(offset)
	if start >= len(all) {
		return []Service{}, nil
	}
	end := start + int(limit)
	if end > len(all) {
		end = len(all)
	}
	return all[start:end], nil
}

func (m *memServices) CountByUser(_ context.Context, userID uint64) (int64, error) {
	var n int64
	for _, s := range m.items {
		if s.UserID == userID {
			n++
		}
	}
	return n, nil
}

// ListByUserFiltered 是带筛选的列表（内存实现）。
//
// 与生产 SQL 同口径：keyword 匹配 name/domain，status/scope/auto_renew 为 AND。
func (m *memServices) ListByUserFiltered(_ context.Context, f ServiceListFilter) ([]Service, error) {
	matched := m.filterServices(f)
	start := int(f.Offset)
	if start >= len(matched) {
		return []Service{}, nil
	}
	end := start + int(f.Limit)
	if end > len(matched) {
		end = len(matched)
	}
	return matched[start:end], nil
}

// CountByUserFiltered 统计筛选后的服务数（与 ListByUserFiltered 同条件）。
func (m *memServices) CountByUserFiltered(_ context.Context, f ServiceListFilter) (int64, error) {
	return int64(len(m.filterServices(f))), nil
}

// filterServices 是两条筛选方法的共用条件（保证列表与计数不会漂移）。
func (m *memServices) filterServices(f ServiceListFilter) []Service {
	out := make([]Service, 0, len(m.items))
	kw := strings.ToLower(strings.TrimSpace(f.Keyword))
	for id := uint64(1); id <= uint64(len(m.items))+100; id++ {
		s, ok := m.items[id]
		if !ok || s.UserID != f.UserID {
			continue
		}
		if kw != "" &&
			!strings.Contains(strings.ToLower(s.Name), kw) &&
			!strings.Contains(strings.ToLower(s.Domain), kw) {
			continue
		}
		if f.Status != nil && s.Status != *f.Status {
			continue
		}
		switch f.StatusScope {
		case ServiceScopeActive:
			if s.Status != ServiceActive {
				continue
			}
		case ServiceScopeExpiring:
			if s.Status != ServiceActive || s.ExpiresAt == nil ||
				s.ExpiresAt.Before(f.Now) || !s.ExpiresAt.Before(f.ExpiringBefore) {
				continue
			}
		case ServiceScopeExpired:
			if s.Status != ServiceActive || s.ExpiresAt == nil || !s.ExpiresAt.Before(f.Now) {
				continue
			}
		}
		if f.AutoRenew != nil && s.AutoRenew != *f.AutoRenew {
			continue
		}
		out = append(out, *s)
	}
	return out
}

// CountByProductType 按 ProductTypeCode 分组统计（内存实现）。
//
// 与生产 SQL 同口径：只统计未终止的服务，expiring 只算 expires_at <= 阈值的。
func (m *memServices) CountByProductType(_ context.Context, userID uint64, expiringBefore time.Time) ([]ProductTypeCount, error) {
	agg := map[string]*ProductTypeCount{}
	for _, s := range m.items {
		if s.UserID != userID || s.Status == ServiceTerminated {
			continue
		}
		// Service 上没有 product_type（它在 catalog_products）；内存实现按
		// ProductID 分组即可验证 handler 的「前 N + 兜底」逻辑。
		code := fmt.Sprintf("type-%d", s.ProductID)
		c, ok := agg[code]
		if !ok {
			c = &ProductTypeCount{Code: code}
			agg[code] = c
		}
		c.Total++
		if s.ExpiresAt != nil && !s.ExpiresAt.After(expiringBefore) {
			c.Expiring++
		}
	}
	out := make([]ProductTypeCount, 0, len(agg))
	for _, c := range agg {
		out = append(out, *c)
	}
	return out, nil
}

func (m *memServices) ListExpiring(_ context.Context, _ time.Time, _ time.Time, limit int32) ([]Service, error) {
	m.lastLimit = limit
	if m.expiringErr != nil {
		return nil, m.expiringErr
	}
	// 内存替身不做窗口过滤：这里正是为了验证服务层自己会兜底。
	var all []Service
	for id := uint64(1); id <= uint64(len(m.items))+100; id++ {
		if s, ok := m.items[id]; ok {
			all = append(all, *s)
		}
	}
	if int(limit) < len(all) {
		all = all[:limit]
	}
	return all, nil
}

func ptrTime(t time.Time) *time.Time { return &t }

func testService(id, userID uint64, status ServiceStatus, expires *time.Time) *Service {
	return &Service{
		ID:           id,
		UserID:       userID,
		ProductID:    1,
		Name:         "云主机",
		BillingCycle: CycleMonthly,
		AmountCents:  9900,
		Status:       status,
		ExpiresAt:    expires,
	}
}

func newTestServiceService(t *testing.T, items ...*Service) (*ServiceService, *memServices) {
	t.Helper()
	m := &memServices{items: map[uint64]*Service{}}
	for _, s := range items {
		m.items[s.ID] = s
	}
	svc, err := NewServiceService(m)
	if err != nil {
		t.Fatalf("构造服务失败: %v", err)
	}
	return svc, m
}

// ── 构造器 ──

// TestNewServiceServiceRejectsNil nil 仓储必须拒绝构造（fail-closed）。
func TestNewServiceServiceRejectsNil(t *testing.T) {
	if _, err := NewServiceService(nil); err == nil {
		t.Fatal("nil 仓储应报错")
	}
}

// ── Get ──

// TestServiceGetNotFilteredByStatus 过期/终止服务仍可查（续费引导与历史凭证）。
//
// 这是 C-CAT-020 的核心语义：按状态过滤会让用户的既有服务「凭空消失」。
func TestServiceGetNotFilteredByStatus(t *testing.T) {
	past := time.Now().Add(-48 * time.Hour)
	svc, _ := newTestServiceService(t,
		testService(1, 7, ServiceActive, &past),
		testService(2, 7, ServiceTerminated, &past),
		testService(3, 7, ServiceFailed, nil),
	)
	for _, id := range []uint64{1, 2, 3} {
		got, err := svc.Get(context.Background(), id)
		if err != nil {
			t.Fatalf("服务 %d 应可查: %v", id, err)
		}
		if got == nil || got.ID != id {
			t.Fatalf("服务 %d 返回错误: %+v", id, got)
		}
	}
}

// TestServiceGetRejectsZeroID ID 为 0 不是合法主键。
func TestServiceGetRejectsZeroID(t *testing.T) {
	s, _ := newTestServiceService(t)
	if _, err := s.Get(context.Background(), 0); err == nil {
		t.Fatal("ID 为 0 应报错")
	}
}

// TestServiceGetNotFound 不存在返回哨兵。
func TestServiceGetNotFound(t *testing.T) {
	s, _ := newTestServiceService(t)
	if _, err := s.Get(context.Background(), 999); !errors.Is(err, ErrServiceNotFound) {
		t.Fatalf("应为 ErrServiceNotFound，实际 %v", err)
	}
}

// nilRepoGet 模拟适配器违约返回 (nil, nil)：服务层必须兜成哨兵。
type nilRepoGet struct{ memServices }

func (n *nilRepoGet) Get(context.Context, uint64) (*Service, error) { return nil, nil }

// TestServiceGetNilResultBecomesNotFound 适配器返回 nil 不得漏成 nil 服务。
func TestServiceGetNilResultBecomesNotFound(t *testing.T) {
	s, err := NewServiceService(&nilRepoGet{memServices{items: map[uint64]*Service{}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, gerr := s.Get(context.Background(), 1); !errors.Is(gerr, ErrServiceNotFound) {
		t.Fatalf("应为 ErrServiceNotFound，实际 %v", gerr)
	}
}

// ── ListByUser ──

// TestServiceListByUserPaging 分页与总数。
func TestServiceListByUserPaging(t *testing.T) {
	var items []*Service
	for i := uint64(1); i <= 5; i++ {
		items = append(items, testService(i, 7, ServiceActive, nil))
	}
	items = append(items, testService(6, 8, ServiceActive, nil)) // 别人的服务
	s, _ := newTestServiceService(t, items...)

	page, err := s.ListByUser(context.Background(), 7, 1, 2)
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Items) != 2 {
		t.Fatalf("应有 2 条，实际 %d", len(page.Items))
	}
	if page.Total != 5 || page.TotalPages != 3 {
		t.Errorf("总数/页数 = %d/%d，期望 5/3", page.Total, page.TotalPages)
	}
	for _, it := range page.Items {
		if it.UserID != 7 {
			t.Fatalf("混入其他用户的服务: %+v", it)
		}
	}
}

// ── 筛选列表 ──────────────────────────────────────────────────────────

// TestServiceListFilteredByKeyword 关键词匹配服务名或域名，且不区分大小写。
func TestServiceListFilteredByKeyword(t *testing.T) {
	web := testService(1, 7, ServiceActive, nil)
	web.Name, web.Domain = "Web Server", "web.example.com"
	db := testService(2, 7, ServiceActive, nil)
	db.Name, db.Domain = "Database", "db.example.com"
	other := testService(3, 8, ServiceActive, nil)
	other.Name = "Web Other"
	s, _ := newTestServiceService(t, web, db, other)

	page, err := s.ListByUserFiltered(context.Background(), ServiceListFilter{
		UserID: 7, Keyword: "web", Limit: 20,
	})
	if err != nil {
		t.Fatal(err)
	}
	if page.Total != 1 || len(page.Items) != 1 {
		t.Fatalf("关键词 web 应命中 1 条（且不含他人服务），实际 total=%d len=%d",
			page.Total, len(page.Items))
	}
	if page.Items[0].Name != "Web Server" {
		t.Errorf("命中的应是 Web Server，实际 %q", page.Items[0].Name)
	}
}

// TestServiceListFilteredByStatus 精确状态筛选。
func TestServiceListFilteredByStatus(t *testing.T) {
	a := testService(1, 7, ServiceActive, nil)
	b := testService(2, 7, ServiceSuspended, nil)
	s, _ := newTestServiceService(t, a, b)

	st := ServiceSuspended
	page, err := s.ListByUserFiltered(context.Background(), ServiceListFilter{
		UserID: 7, Status: &st, Limit: 20,
	})
	if err != nil {
		t.Fatal(err)
	}
	if page.Total != 1 || page.Items[0].Status != ServiceSuspended {
		t.Fatalf("按 suspended 筛选应只剩 1 条，实际 total=%d", page.Total)
	}
}

// TestServiceListFilteredByScope 三种状态范围：active / expiring / expired。
func TestServiceListFilteredByScope(t *testing.T) {
	now := time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)
	soon := now.Add(5 * 24 * time.Hour)   // 5 天后到期 → expiring
	past := now.Add(-24 * time.Hour)      // 已过期 → expired
	far := now.Add(200 * 24 * time.Hour)  // 远期 → 都不属于

	running := testService(1, 7, ServiceActive, &soon)
	expired := testService(2, 7, ServiceActive, &past)
	longTerm := testService(3, 7, ServiceActive, &far)
	stopped := testService(4, 7, ServiceSuspended, &soon)
	s, _ := newTestServiceService(t, running, expired, longTerm, stopped)

	base := ServiceListFilter{
		UserID: 7, Limit: 20, Now: now,
		ExpiringBefore: now.Add(30 * 24 * time.Hour),
	}

	cases := []struct {
		scope string
		want  int
	}{
		// active 不看到期时间：三条 status=active 全部命中（suspended 的那条不算）。
		{ServiceScopeActive, 3},
		// expiring 只要「运行中且 30 天内到期」：只有 soon 那条。
		{ServiceScopeExpiring, 1},
		// expired 只要「运行中且已过期」：只有 past 那条。
		{ServiceScopeExpired, 1},
	}
	for _, c := range cases {
		f := base
		f.StatusScope = c.scope
		page, err := s.ListByUserFiltered(context.Background(), f)
		if err != nil {
			t.Fatalf("%s: %v", c.scope, err)
		}
		if len(page.Items) != c.want {
			t.Errorf("%s 应命中 %d 条，实际 %d", c.scope, c.want, len(page.Items))
		}
	}
}

// TestServiceListFilteredByAutoRenew 自动续费开关筛选。
func TestServiceListFilteredByAutoRenew(t *testing.T) {
	on := testService(1, 7, ServiceActive, nil)
	on.AutoRenew = true
	off := testService(2, 7, ServiceActive, nil)
	off.AutoRenew = false
	s, _ := newTestServiceService(t, on, off)

	v := true
	page, err := s.ListByUserFiltered(context.Background(), ServiceListFilter{
		UserID: 7, AutoRenew: &v, Limit: 20,
	})
	if err != nil {
		t.Fatal(err)
	}
	if page.Total != 1 || !page.Items[0].AutoRenew {
		t.Fatalf("只开自动续费应剩 1 条，实际 total=%d", page.Total)
	}
}

// TestServiceListFilteredRejectsUnknownScope 未知 scope 必须 422，不能静默忽略。
func TestServiceListFilteredRejectsUnknownScope(t *testing.T) {
	s, _ := newTestServiceService(t, testService(1, 7, ServiceActive, nil))

	if _, err := s.ListByUserFiltered(context.Background(), ServiceListFilter{
		UserID: 7, StatusScope: "bogus", Limit: 20,
	}); err == nil {
		t.Fatal("未知 status_scope 必须报错")
	}
}

// TestServiceListFilteredDefaultsAllEmpty 全空条件等价于无筛选。
func TestServiceListFilteredDefaultsAllEmpty(t *testing.T) {
	var items []*Service
	for i := uint64(1); i <= 3; i++ {
		items = append(items, testService(i, 7, ServiceActive, nil))
	}
	s, _ := newTestServiceService(t, items...)

	page, err := s.ListByUserFiltered(context.Background(), ServiceListFilter{UserID: 7, Limit: 20})
	if err != nil {
		t.Fatal(err)
	}
	if page.Total != 3 || len(page.Items) != 3 {
		t.Fatalf("空条件应返回全部 3 条，实际 total=%d len=%d", page.Total, len(page.Items))
	}
}

// TestServiceListByUserNormalizesPaging 非法分页按归一化处理，不报错。
func TestServiceListByUserNormalizesPaging(t *testing.T) {
	s, repo := newTestServiceService(t, testService(1, 7, ServiceActive, nil))

	// page<1、pageSize<=0 → 1/20
	if _, err := s.ListByUser(context.Background(), 7, 0, 0); err != nil {
		t.Fatal(err)
	}
	if repo.lastLimit != 20 || repo.lastOffset != 0 {
		t.Errorf("默认分页应为 20/0，实际 %d/%d", repo.lastLimit, repo.lastOffset)
	}

	// 上限 100
	if _, err := s.ListByUser(context.Background(), 7, 1, 1000); err != nil {
		t.Fatal(err)
	}
	if repo.lastLimit != 100 {
		t.Errorf("上限应为 100，实际 %d", repo.lastLimit)
	}
}

// TestServiceListByUserOutOfRangeReturnsEmptyPage 越界页返回空列表但保留总数。
func TestServiceListByUserOutOfRangeReturnsEmptyPage(t *testing.T) {
	s, _ := newTestServiceService(t, testService(1, 7, ServiceActive, nil))

	page, err := s.ListByUser(context.Background(), 7, 99, 20)
	if err != nil {
		t.Fatal(err)
	}
	if page.Items == nil {
		t.Fatal("Items 应为非 nil 空切片（JSON 里 null 会让前端崩）")
	}
	if len(page.Items) != 0 {
		t.Errorf("越界页应为空，实际 %d 条", len(page.Items))
	}
	if page.Total != 1 {
		t.Errorf("总数应为 1，实际 %d", page.Total)
	}
}

// TestServiceListByUserRejectsZeroUser 用户 ID 为 0 必须拒绝。
func TestServiceListByUserRejectsZeroUser(t *testing.T) {
	s, _ := newTestServiceService(t)
	if _, err := s.ListByUser(context.Background(), 0, 1, 20); err == nil {
		t.Fatal("用户 ID 为 0 应报错")
	}
}

// TestServiceListByUserEmptyUser 无服务时返回空页而非错误。
func TestServiceListByUserEmptyUser(t *testing.T) {
	s, _ := newTestServiceService(t)
	page, err := s.ListByUser(context.Background(), 7, 1, 20)
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Items) != 0 || page.Total != 0 || page.TotalPages != 0 {
		t.Fatalf("应返回空页，实际 %+v", page)
	}
}

// ── ListExpiring ──

// TestServiceListExpiringExcludesOldAndTerminated 续费提醒的排除规则。
//
// 四种必须被排除的行：
//   - 已过期超过 30 天（历史数据，不该反复提醒）
//   - 终止态（终态，提醒续费毫无意义）
//   - ExpiresAt 为 nil（永久有效）
//   - 到期时间在 before 之后（还没进入提醒窗口）
func TestServiceListExpiringExcludesOldAndTerminated(t *testing.T) {
	now := time.Date(2026, 11, 17, 12, 0, 0, 0, time.UTC)
	svc, _ := newTestServiceService(t,
		testService(1, 7, ServiceActive, ptrTime(now.Add(-24*time.Hour))),     // 保留：过期 1 天
		testService(2, 7, ServiceActive, ptrTime(now.Add(-29*24*time.Hour))),  // 保留：过期 29 天
		testService(3, 7, ServiceActive, ptrTime(now.Add(-31*24*time.Hour))),  // 排除：过期 31 天
		testService(4, 7, ServiceTerminated, ptrTime(now.Add(-24*time.Hour))), // 排除：已终止
		testService(5, 7, ServiceActive, nil),                                 // 排除：永久有效
		testService(6, 7, ServiceActive, ptrTime(now.Add(48*time.Hour))),      // 排除：晚于扫描截止
	)

	got, err := svc.ListExpiring(context.Background(), now, 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Fatalf("应保留 2 条，实际 %d：%+v", len(got), got)
	}
	ids := map[uint64]bool{}
	for _, s := range got {
		ids[s.ID] = true
	}
	if !ids[1] || !ids[2] {
		t.Fatalf("应保留 1、2，实际 %v", ids)
	}
}

// TestServiceListExpiringBoundary 过期恰好 30 天属于「超过窗口」，不提醒。
//
// 边界与 SQL 契约保持一致：`expires_at > before - 30d`（严格大于）。
func TestServiceListExpiringBoundary(t *testing.T) {
	now := time.Date(2026, 11, 17, 12, 0, 0, 0, time.UTC)
	svc, _ := newTestServiceService(t,
		testService(1, 7, ServiceActive, ptrTime(now.Add(-maxExpiredLookback))),
		testService(2, 7, ServiceActive, ptrTime(now.Add(-maxExpiredLookback+time.Millisecond))),
	)
	got, err := svc.ListExpiring(context.Background(), now, 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].ID != 2 {
		t.Fatalf("只应保留窗口内的 2，实际 %+v", got)
	}
}

// TestServiceListExpiringLimitNormalized 单次扫描条数必须被夹住，避免拉全表。
func TestServiceListExpiringLimitNormalized(t *testing.T) {
	now := time.Now().UTC()
	s, repo := newTestServiceService(t)

	if _, err := s.ListExpiring(context.Background(), now, 0); err != nil {
		t.Fatal(err)
	}
	if repo.lastLimit != 20 {
		t.Errorf("limit=0 应归一为 20，实际 %d", repo.lastLimit)
	}
	if _, err := s.ListExpiring(context.Background(), now, 5000); err != nil {
		t.Fatal(err)
	}
	if repo.lastLimit != 100 {
		t.Errorf("limit 上限应为 100，实际 %d", repo.lastLimit)
	}
}

// TestServiceListExpiringRejectsZeroTime 零值截止时间必须拒绝。
//
// 零值会派生出 1970 附近的窗口，等于「什么都不提醒」却静默成功，
// 让调度方以为跑过了——必须报错而不是空结果。
func TestServiceListExpiringRejectsZeroTime(t *testing.T) {
	s, _ := newTestServiceService(t)
	if _, err := s.ListExpiring(context.Background(), time.Time{}, 100); err == nil {
		t.Fatal("零值时间应报错")
	}
}

// TestServiceListExpiringRepoError 仓储错误必须上抛，不能被吞成空列表。
func TestServiceListExpiringRepoError(t *testing.T) {
	now := time.Now().UTC()
	m := &memServices{items: map[uint64]*Service{}, expiringErr: errors.New("db down")}
	s, err := NewServiceService(m)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.ListExpiring(context.Background(), now, 100); err == nil {
		t.Fatal("仓储错误应上抛")
	}
}
