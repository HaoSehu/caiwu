package dashboardview

// HTTP 层测试：身份边界 + 响应形状 + 错误映射。
//
// # 为什么身份边界必须测
//
// 两个端点都含经营数据（营业额、用户数、待办）。装配层若漏套中间件，
// 会员端令牌就能读到这些数字——而端点「只读」不会让任何人察觉。
// 三个状态码把它钉死：无 claims 401、会员令牌 403、管理端 200。

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"caiwu/reconstruction/internal/platform/authz"
)

// claimsCtx 把 claims 放进请求 context，模拟装配层的 `captureClaims`。
type claimsCtx struct{ claims *authz.Claims }

func withClaims(c *authz.Claims) claimsCtx { return claimsCtx{claims: c} }

func (cc claimsCtx) from(context.Context) (*authz.Claims, bool) {
	if cc.claims == nil {
		return nil, false
	}
	return cc.claims, true
}

// newTestHandler 构造一个可注入 claims 的 handler。
func newTestHandler(t *testing.T, cc claimsCtx, s StatsRepository, r MonthlyRevenueRepository) *Handler {
	t.Helper()
	svc := newTestService(t, s, r)
	h, err := NewHandler(Deps{Service: svc, ClaimsFrom: cc.from})
	if err != nil {
		t.Fatalf("构造 Handler 失败: %v", err)
	}
	return h
}

// adminClaims / memberClaims 是权限断言用的两种令牌端。
func adminClaims() *authz.Claims { return &authz.Claims{Subject: "1", Type: authz.TypAdmin} }
func memberClaims() *authz.Claims { return &authz.Claims{Subject: "2", Type: authz.TypClient} }

// doGet 发一个 GET 到指定路径。
func doGet(h http.Handler, path string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, path, nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestHandlerRejectsMissingClaims(t *testing.T) {
	t.Parallel()
	h := newTestHandler(t, withClaims(nil), &fakeStats{}, &fakeRevenue{})
	rec := doGet(h.Routes(), "/admin/dashboard/stats")
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("无 claims 必须 401，实际 %d", rec.Code)
	}
}

func TestHandlerRejectsMemberToken(t *testing.T) {
	t.Parallel()
	h := newTestHandler(t, withClaims(memberClaims()), &fakeStats{}, &fakeRevenue{})
	for _, path := range []string{"/admin/dashboard/stats", "/admin/dashboard/monthly_revenue"} {
		rec := doGet(h.Routes(), path)
		if rec.Code != http.StatusForbidden {
			t.Errorf("%s：会员令牌必须 403，实际 %d", path, rec.Code)
		}
	}
}

func TestHandlerStatsReturnsEnvelope(t *testing.T) {
	t.Parallel()
	h := newTestHandler(t, withClaims(adminClaims()), &fakeStats{raw: StatsRaw{
		TotalUsers: 7, TodayIncomeCents: 12345,
	}}, &fakeRevenue{})

	rec := doGet(h.Routes(), "/admin/dashboard/stats")
	if rec.Code != http.StatusOK {
		t.Fatalf("期望 200，实际 %d（body=%s）", rec.Code, rec.Body.String())
	}
	var body struct {
		Code    int             `json:"code"`
		Message string          `json:"message"`
		Data    json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("响应不是合法 JSON: %v", err)
	}
	if body.Code != 0 || body.Message != "ok" {
		t.Errorf("信封 = {code:%d message:%q}，期望 {0 ok}", body.Code, body.Message)
	}
	var data StatsView
	if err := json.Unmarshal(body.Data, &data); err != nil {
		t.Fatalf("data 不是 StatsView: %v", err)
	}
	if data.Today.IncomeCents != 12345 {
		t.Errorf("今日收入 = %d，期望 12345", data.Today.IncomeCents)
	}
	if data.Counts.TotalUsers != 7 {
		t.Errorf("累计用户 = %d，期望 7", data.Counts.TotalUsers)
	}
}

func TestHandlerMonthlyRevenueReturnsEnvelope(t *testing.T) {
	t.Parallel()
	h := newTestHandler(t, withClaims(adminClaims()), &fakeStats{}, &fakeRevenue{
		rev: &MonthlyRevenue{
			RevenueByProduct: []ProductRevenue{{Label: "云服务器", AmountCents: 5000, Count: 2}},
			DailyRevenue:     []DailyRevenue{{Date: "2026-11-01", Day: 1, AmountCents: 100}},
		},
	})

	rec := doGet(h.Routes(), "/admin/dashboard/monthly_revenue")
	if rec.Code != http.StatusOK {
		t.Fatalf("期望 200，实际 %d（body=%s）", rec.Code, rec.Body.String())
	}
	var body struct {
		Data json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("响应不是合法 JSON: %v", err)
	}
	var data MonthlyRevenueView
	if err := json.Unmarshal(body.Data, &data); err != nil {
		t.Fatalf("data 不是 MonthlyRevenueView: %v", err)
	}
	if len(data.RevenueByProduct) != 1 || data.RevenueByProduct[0].AmountCents != 5000 {
		t.Errorf("商品收入 = %+v，期望 1 条金额 5000", data.RevenueByProduct)
	}
	if data.MonthLabel != "2026年11月" {
		t.Errorf("MonthLabel = %q，期望 2026年11月", data.MonthLabel)
	}
}

func TestHandlerMapsRepoErrorToInternal(t *testing.T) {
	t.Parallel()
	h := newTestHandler(t, withClaims(adminClaims()),
		&fakeStats{err: errors.New("boom")}, &fakeRevenue{err: errors.New("boom")})

	for _, path := range []string{"/admin/dashboard/stats", "/admin/dashboard/monthly_revenue"} {
		rec := doGet(h.Routes(), path)
		if rec.Code != http.StatusInternalServerError {
			t.Errorf("%s：仓储故障必须 500，实际 %d", path, rec.Code)
		}
	}
}

func TestNewHandlerRejectsNilDeps(t *testing.T) {
	t.Parallel()
	if _, err := NewHandler(Deps{ClaimsFrom: withClaims(nil).from}); err == nil {
		t.Error("缺 Service 必须拒绝构造")
	}
	if _, err := NewHandler(Deps{Service: newTestService(t, &fakeStats{}, &fakeRevenue{})}); err == nil {
		t.Error("缺 ClaimsFrom 必须拒绝构造（否则会员端令牌能读经营数据）")
	}
}

// 断言窗口里的时间都带 UTC（避免夏令时/本地时区悄悄混入参数）。
func TestWindowTimesAreUTC(t *testing.T) {
	t.Parallel()
	repo := &fakeStats{}
	svc := newTestService(t, repo, &fakeRevenue{})
	if _, err := svc.Stats(context.Background()); err != nil {
		t.Fatalf("Stats 失败: %v", err)
	}
	for name, tm := range map[string]time.Time{
		"TodayStart":        repo.last.TodayStart,
		"TodayEnd":          repo.last.TodayEnd,
		"YesterdayStart":    repo.last.YesterdayStart,
		"YesterdayEnd":      repo.last.YesterdayEnd,
		"MonthStart":        repo.last.MonthStart,
		"MonthEnd":          repo.last.MonthEnd,
		"Now":               repo.last.Now,
		"ExpiringDeadline":  repo.last.ExpiringDeadline,
	} {
		if tm.Location() != time.UTC {
			t.Errorf("%s 必须是 UTC，实际 %v", name, tm.Location())
		}
	}
}
