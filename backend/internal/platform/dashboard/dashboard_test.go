package dashboard

// 仪表盘摘要的测试：时区口径 + 降级语义 + HTTP 层边界。
//
// # 为什么时区要单独测
//
// 「今日」边界算错**不会报错**——只会让运营看到一个对不上的数字。
// 这里用固定时钟 + 非 UTC 时区（Asia/Shanghai）钉死边界：
//
//	fixedNow = 2026-11-21 10:00 UTC
//	Asia/Shanghai 下是 2026-11-21 18:00
//	→ dayStart = 2026-11-20 16:00 UTC（= 上海 11-21 00:00）
//	→ dayEnd   = 2026-11-21 16:00 UTC（= 上海 11-22 00:00）
//
// 若实现误用 UTC 切分，dayStart 会变成 2026-11-21 00:00 UTC —— 两者相差
// 8 小时，而断言会直接失败。
//
// # 降级语义
//
// 单点失败 → 0 + degraded（不是 500，也不是静默 0）；
// 全部失败 → 500（否则是一张「一切正常」的假仪表盘）。

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"caiwu/reconstruction/internal/platform/authz"
)

// fixedNow 是测试时钟（UTC 2026-11-21 10:00）。
var fixedNow = time.Date(2026, 11, 21, 10, 0, 0, 0, time.UTC)

// shanghai 是测试时区（装配层的实际取值）。
var shanghai = mustLocation("Asia/Shanghai")

// mustLocation 加载时区；失败即测试失败（宿主机缺 tzdata 时应被发现）。
func mustLocation(name string) *time.Location {
	loc, err := time.LoadLocation(name)
	if err != nil {
		panic("加载时区失败: " + name + ": " + err.Error())
	}
	return loc
}

// ── 夹具 ──────────────────────────────────────────────────────────

// fakeRepo 是 `Repository` 的内存实现。
type fakeRepo struct {
	counts   Counts
	failures map[string]error
	err      error

	// 调用记录（断言时区口径用）。
	calls    int
	dayStart time.Time
	dayEnd   time.Time
}

func newFakeRepo() *fakeRepo {
	return &fakeRepo{counts: Counts{
		OpenAlerts:              3,
		PendingTickets:          7,
		PendingWithdrawals:      2,
		AckPendingOperations:    1,
		ReconciliationDiffsOpen: 4,
		RequiresRefund:          5,
		TodayIncomeCents:        123456,
		TodayRechargeCents:      654321,
	}}
}

func (f *fakeRepo) Snapshot(
	ctx context.Context, dayStart, dayEnd time.Time,
) (Counts, map[string]error, error) {
	f.calls++
	f.dayStart = dayStart
	f.dayEnd = dayEnd
	if f.err != nil {
		return Counts{}, nil, f.err
	}
	failures := f.failures
	if failures == nil {
		failures = map[string]error{}
	}
	return f.counts, failures, nil
}

// adminClaims 返回固定管理端身份访问器。
func adminClaims() func(context.Context) (*authz.Claims, bool) {
	return func(context.Context) (*authz.Claims, bool) {
		return &authz.Claims{Subject: "42", Type: authz.TypAdmin, ID: "jti-a"}, true
	}
}

// clientClaims 返回会员端身份访问器（用于 403 用例）。
func clientClaims() func(context.Context) (*authz.Claims, bool) {
	return func(context.Context) (*authz.Claims, bool) {
		return &authz.Claims{Subject: "508", Type: authz.TypClient, ID: "jti-c"}, true
	}
}

// newTestService 构造带固定时钟与时区的服务。
func newTestService(t *testing.T, repo Repository) *Service {
	t.Helper()
	svc, err := NewService(ServiceDeps{
		Repository: repo,
		Location:   shanghai,
		Clock:      func() time.Time { return fixedNow },
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	return svc
}

// newRouter 构造只含本域路由的 router。
func newRouter(t *testing.T, repo Repository, claims func(context.Context) (*authz.Claims, bool)) chi.Router {
	t.Helper()
	h, err := NewHandler(Deps{Service: newTestService(t, repo), ClaimsFrom: claims})
	if err != nil {
		t.Fatalf("NewHandler: %v", err)
	}
	return h.Routes()
}

// do 执行一次请求。
func do(r chi.Router, method, path string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, http.NoBody)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	return rec
}

// decodeBody 解析响应体。
func decodeBody(t *testing.T, body []byte) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(body, &m); err != nil {
		t.Fatalf("响应不是合法 JSON: %v\n%s", err, body)
	}
	return m
}

// problemCode 取 problem+json 的 code，并核对 HTTP 状态码。
func problemCode(t *testing.T, rec *httptest.ResponseRecorder, wantStatus int) string {
	t.Helper()
	if rec.Code != wantStatus {
		t.Fatalf("状态码应为 %d，实际 %d（body=%s）", wantStatus, rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/problem+json") {
		t.Errorf("Content-Type 应为 problem+json，实际 %q", ct)
	}
	body := decodeBody(t, rec.Body.Bytes())
	code, ok := body["code"].(string)
	if !ok {
		t.Fatalf("problem 响应缺 code 字段: %s", rec.Body.String())
	}
	return code
}

// ── 领域层 ────────────────────────────────────────────────────────

// TestSummaryDayBoundaryUsesServiceLocation 「今日」按服务端时区切分。
func TestSummaryDayBoundaryUsesServiceLocation(t *testing.T) {
	repo := newFakeRepo()
	svc := newTestService(t, repo)
	if _, err := svc.Summary(context.Background()); err != nil {
		t.Fatalf("Summary: %v", err)
	}
	// fixedNow = 2026-11-21 10:00 UTC = 上海 11-21 18:00
	// dayStart = 上海 11-21 00:00 = UTC 11-20 16:00
	wantStart := time.Date(2026, 11, 20, 16, 0, 0, 0, time.UTC)
	wantEnd := time.Date(2026, 11, 21, 16, 0, 0, 0, time.UTC)
	if !repo.dayStart.Equal(wantStart) {
		t.Fatalf("dayStart 应为 %v（上海当日 00:00 的 UTC），实际 %v", wantStart, repo.dayStart)
	}
	if !repo.dayEnd.Equal(wantEnd) {
		t.Fatalf("dayEnd 应为 %v（上海次日 00:00 的 UTC），实际 %v", wantEnd, repo.dayEnd)
	}
	// 传给仓储的时间必须是 UTC 时区对象（驱动按 loc=UTC 解释）。
	if repo.dayStart.Location() != time.UTC || repo.dayEnd.Location() != time.UTC {
		t.Fatalf("仓储入参必须是 UTC（实际 %v / %v）",
			repo.dayStart.Location(), repo.dayEnd.Location())
	}
}

// TestSummaryReturnsAllCounters 八个计数器原样透出。
func TestSummaryReturnsAllCounters(t *testing.T) {
	repo := newFakeRepo()
	svc := newTestService(t, repo)
	sum, err := svc.Summary(context.Background())
	if err != nil {
		t.Fatalf("Summary: %v", err)
	}
	if sum.Counts.OpenAlerts != 3 || sum.Counts.PendingTickets != 7 ||
		sum.Counts.PendingWithdrawals != 2 || sum.Counts.AckPendingOperations != 1 ||
		sum.Counts.ReconciliationDiffsOpen != 4 || sum.Counts.RequiresRefund != 5 ||
		sum.Counts.TodayIncomeCents != 123456 || sum.Counts.TodayRechargeCents != 654321 {
		t.Fatalf("计数器未原样透出：%+v", sum.Counts)
	}
	if len(sum.Degraded) != 0 {
		t.Fatalf("无失败时 degraded 应为空，实际 %v", sum.Degraded)
	}
	if sum.GeneratedAt.IsZero() {
		t.Fatal("generated_at 不得为零值")
	}
}

// TestSummarySingleFailureIsDegradedNotError 单点失败降级为 0 + degraded。
func TestSummarySingleFailureIsDegradedNotError(t *testing.T) {
	repo := newFakeRepo()
	repo.failures = map[string]error{"open_alerts": errors.New("table missing")}
	svc := newTestService(t, repo)
	sum, err := svc.Summary(context.Background())
	if err != nil {
		t.Fatalf("单点失败不应报错：%v", err)
	}
	if len(sum.Degraded) != 1 || sum.Degraded[0] != "open_alerts" {
		t.Fatalf("degraded 应为 [open_alerts]，实际 %v", sum.Degraded)
	}
	// 其余计数仍然可用。
	if sum.Counts.PendingTickets != 7 {
		t.Fatalf("未失败的计数应保留，实际 %+v", sum.Counts)
	}
}

// TestSummaryAllFailuresIsError 全部失败 → error（避免假仪表盘）。
func TestSummaryAllFailuresIsError(t *testing.T) {
	repo := newFakeRepo()
	failures := make(map[string]error, allCounterFields)
	for _, f := range []string{
		"open_alerts", "pending_tickets", "pending_withdrawals", "ack_pending_operations",
		"reconciliation_diffs_open", "requires_refund_count",
		"today_income_cents", "today_recharge_cents",
	} {
		failures[f] = errors.New("boom")
	}
	repo.failures = failures
	svc := newTestService(t, repo)
	if _, err := svc.Summary(context.Background()); err == nil {
		t.Fatal("全部计数器失败时必须报错（否则是一张假的「一切正常」仪表盘）")
	}
}

// TestSummaryRepoErrorIsError 仓储整体故障 → error。
func TestSummaryRepoErrorIsError(t *testing.T) {
	repo := newFakeRepo()
	repo.err = errors.New("pool exhausted")
	svc := newTestService(t, repo)
	if _, err := svc.Summary(context.Background()); err == nil {
		t.Fatal("仓储故障必须报错")
	}
}

// TestSummaryDegradedIsSortedAndNonNil degraded 稳定排序且非 nil。
func TestSummaryDegradedIsSortedAndNonNil(t *testing.T) {
	repo := newFakeRepo()
	repo.failures = map[string]error{
		"today_recharge_cents": errors.New("a"),
		"open_alerts":          errors.New("b"),
		"pending_tickets":      errors.New("c"),
	}
	svc := newTestService(t, repo)
	sum, err := svc.Summary(context.Background())
	if err != nil {
		t.Fatalf("Summary: %v", err)
	}
	want := []string{"open_alerts", "pending_tickets", "today_recharge_cents"}
	if len(sum.Degraded) != len(want) {
		t.Fatalf("degraded 长度应为 %d，实际 %v", len(want), sum.Degraded)
	}
	for i := range want {
		if sum.Degraded[i] != want[i] {
			t.Fatalf("degraded 应按字典序：期望 %v，实际 %v", want, sum.Degraded)
		}
	}
	// 空 degraded 时 View 输出 []（不是 null）。
	ok := newFakeRepo()
	sum2, err := newTestService(t, ok).Summary(context.Background())
	if err != nil {
		t.Fatalf("Summary: %v", err)
	}
	if v := sum2.View(); v.Degraded == nil {
		t.Fatal("View().Degraded 不得为 nil（应序列化成 []）")
	}
}

// TestNewServiceFailClosed 缺依赖即拒绝。
func TestNewServiceFailClosed(t *testing.T) {
	if _, err := NewService(ServiceDeps{Location: shanghai}); err == nil {
		t.Fatal("Repository 为 nil 时必须报错")
	}
	if _, err := NewService(ServiceDeps{Repository: newFakeRepo()}); err == nil {
		t.Fatal("Location 为 nil 时必须报错（静默回退 UTC 会让今日数字差 8 小时）")
	}
}

// TestViewConvertsToUTC generated_at 与时间字段统一 UTC 输出。
func TestViewConvertsToUTC(t *testing.T) {
	repo := newFakeRepo()
	svc := newTestService(t, repo)
	sum, err := svc.Summary(context.Background())
	if err != nil {
		t.Fatalf("Summary: %v", err)
	}
	view := sum.View()
	if view.GeneratedAt.Location() != time.UTC {
		t.Fatalf("generated_at 应为 UTC，实际 %v", view.GeneratedAt.Location())
	}
}

// ── HTTP 层 ──────────────────────────────────────────────────────

// TestHTTPRequiresAdminClaims 缺 claims → 401；client 令牌 → 403。
func TestHTTPRequiresAdminClaims(t *testing.T) {
	t.Run("缺 claims 返回 401", func(t *testing.T) {
		r := newRouter(t, newFakeRepo(), func(context.Context) (*authz.Claims, bool) { return nil, false })
		code := problemCode(t, do(r, http.MethodGet, "/admin/dashboard/summary"), http.StatusUnauthorized)
		if code != "IDN_UNAUTHENTICATED" {
			t.Fatalf("错误码应为 IDN_UNAUTHENTICATED，实际 %q", code)
		}
	})
	t.Run("client 令牌返回 403", func(t *testing.T) {
		r := newRouter(t, newFakeRepo(), clientClaims())
		code := problemCode(t, do(r, http.MethodGet, "/admin/dashboard/summary"), http.StatusForbidden)
		if code != "IDN_FORBIDDEN" {
			t.Fatalf("错误码应为 IDN_FORBIDDEN，实际 %q", code)
		}
	})
}

// TestHTTPSuccess 成功路径：信封 + 契约字段齐全。
func TestHTTPSuccess(t *testing.T) {
	r := newRouter(t, newFakeRepo(), adminClaims())
	rec := do(r, http.MethodGet, "/admin/dashboard/summary")
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码应为 200，实际 %d（body=%s）", rec.Code, rec.Body.String())
	}
	body := decodeBody(t, rec.Body.Bytes())
	if body["code"] != float64(0) {
		t.Fatalf("信封 code 应为 0，实际 %v", body["code"])
	}
	data, ok := body["data"].(map[string]any)
	if !ok {
		t.Fatalf("data 应为对象，实际 %T", body["data"])
	}
	// 契约要求的字段逐条存在。
	for _, field := range []string{
		"generated_at", "open_alerts", "pending_tickets", "pending_withdrawals",
		"ack_pending_operations", "reconciliation_diffs_open",
		"requires_refund_count", "today_income_cents", "today_recharge_cents",
		"degraded",
	} {
		if _, has := data[field]; !has {
			t.Errorf("响应缺字段 %q", field)
		}
	}
	// 金额必须是整数（不是浮点）。
	if _, isFloat := data["today_income_cents"].(float64); !isFloat {
		t.Fatalf("today_income_cents 应为整数，实际 %T", data["today_income_cents"])
	}
	if data["today_income_cents"] != float64(123456) {
		t.Fatalf("today_income_cents 应为 123456，实际 %v", data["today_income_cents"])
	}
	// degraded 是 []（不是 null）。
	degraded, ok := data["degraded"].([]any)
	if !ok {
		t.Fatalf("degraded 应为数组，实际 %T（%v）", data["degraded"], data["degraded"])
	}
	if len(degraded) != 0 {
		t.Fatalf("无降级时 degraded 应为空数组，实际 %v", degraded)
	}
}

// TestHTTPRepoFailureIs500 仓储故障 → 500，且不含内部原文。
func TestHTTPRepoFailureIs500(t *testing.T) {
	repo := newFakeRepo()
	repo.err = errors.New("dial tcp 10.0.0.1:3306: connection refused")
	r := newRouter(t, repo, adminClaims())
	rec := do(r, http.MethodGet, "/admin/dashboard/summary")
	code := problemCode(t, rec, http.StatusInternalServerError)
	if code != "PLT_INTERNAL" {
		t.Fatalf("错误码应为 PLT_INTERNAL，实际 %q", code)
	}
	if strings.Contains(rec.Body.String(), "10.0.0.1") {
		t.Fatal("响应体不得包含内部故障原文")
	}
}

// TestHTTPHandlerFailClosed 缺依赖即拒绝。
func TestHTTPHandlerFailClosed(t *testing.T) {
	if _, err := NewHandler(Deps{ClaimsFrom: adminClaims()}); err == nil {
		t.Fatal("Service 为 nil 时必须报错")
	}
	svc := newTestService(t, newFakeRepo())
	if _, err := NewHandler(Deps{Service: svc}); err == nil {
		t.Fatal("ClaimsFrom 为 nil 时必须报错")
	}
}

// TestHTTPMethodNotAllowed 非 GET → 405。
func TestHTTPMethodNotAllowed(t *testing.T) {
	r := newRouter(t, newFakeRepo(), adminClaims())
	rec := do(r, http.MethodPost, "/admin/dashboard/summary")
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST 应为 405，实际 %d", rec.Code)
	}
}
