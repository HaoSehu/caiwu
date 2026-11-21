package identity

// service_status_refresh_test.go —— 批量刷新服务状态的四类测试。
//
//	成功   202 + accepted/rejected/rejected_service_ids、任务登记、去重复用
//	401    匿名
//	403    client 令牌 / 主体非法
//	404    会员不存在
//	500    仓储故障（归属查询 / 任务登记 / 会员查找）
//	503    上游探测能力未接线
//	429    限流
//	422    service_ids 空 / 含 0 / 超上限 / 非数字
//
// 全部用内存替身驱动，不触数据库、不签发真实 JWT。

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
	"caiwu/reconstruction/internal/platform/errs"
	"caiwu/reconstruction/internal/platform/ratelimit"
)

// ── 替身 ────────────────────────────────────────────────────────────────

// memRefreshStore 是 ServiceStatusRefreshStore 的内存替身。
//
// 刻意实现**真实的去重语义**（同键未完成任务 → 复用）：若替身每次都
// 新建任务，「重复点击合并」这条行为就没有被测到。
type memRefreshStore struct {
	owned map[uint64]struct{} // 属于 memberID 的服务集合

	ownedErr   error
	enqueueErr error

	nextTaskID uint64
	tasks      map[string]uint64 // dedupeKey → taskID（未完成任务）

	calls     int
	lastInput ServiceStatusRefreshInput
}

func newMemRefreshStore(owned ...uint64) *memRefreshStore {
	set := make(map[uint64]struct{}, len(owned))
	for _, id := range owned {
		set[id] = struct{}{}
	}
	return &memRefreshStore{owned: set, nextTaskID: 100, tasks: map[string]uint64{}}
}

func (m *memRefreshStore) AssertServicesOwnedBy(_ context.Context, _ uint64,
	serviceIDs []uint64) ([]uint64, error) {
	if m.ownedErr != nil {
		return nil, m.ownedErr
	}
	out := make([]uint64, 0, len(serviceIDs))
	for _, id := range serviceIDs {
		if _, ok := m.owned[id]; !ok {
			out = append(out, id)
		}
	}
	return out, nil
}

func (m *memRefreshStore) Enqueue(_ context.Context,
	in ServiceStatusRefreshInput) (uint64, bool, error) {
	if m.enqueueErr != nil {
		return 0, false, m.enqueueErr
	}
	m.calls++
	m.lastInput = in
	if id, ok := m.tasks[in.DedupeKey]; ok {
		return id, false, nil
	}
	id := m.nextTaskID
	m.nextTaskID++
	m.tasks[in.DedupeKey] = id
	return id, true, nil
}

// stubProber 是 ServiceStatusProber 的替身（本用例集不驱动它）。
type stubProber struct{}

func (stubProber) ProbeServiceStatuses(_ context.Context, _ uint64,
	serviceIDs []uint64) ([]ServiceProbeResult, error) {
	out := make([]ServiceProbeResult, 0, len(serviceIDs))
	for _, id := range serviceIDs {
		out = append(out, ServiceProbeResult{ServiceID: id, Probed: true})
	}
	return out, nil
}

// ── 装配 ────────────────────────────────────────────────────────────────

type refreshFixture struct {
	base    *Handler
	httpFx  *httpFixture
	store   *memRefreshStore
	svc     *ServiceStatusRefreshService
	handler *ServiceStatusRefreshHandler
	clock   time.Time
}

func newRefreshFixture(t *testing.T, opts ...func(*refreshFixture)) *refreshFixture {
	t.Helper()
	base := newHTTPFixture(t, "###00000000000000000000000000000000")
	f := &refreshFixture{
		base:   base.handler,
		httpFx: base,
		store:  newMemRefreshStore(11, 12),
		clock:  time.Date(2026, 11, 21, 10, 0, 0, 0, time.UTC),
	}
	for _, opt := range opts {
		opt(f)
	}
	return f
}

// withProber 让服务具备上游探测能力（默认用例都需要它，否则一律 503）。
func withProber() func(*refreshFixture) {
	return func(f *refreshFixture) {
		svc, err := NewServiceStatusRefreshService(f.store, stubProber{})
		if err != nil {
			panic(err)
		}
		svc.now = func() time.Time { return f.clock }
		f.svc = svc
	}
}

// withoutProber 模拟「上游探测能力未接线」。
func withoutProber() func(*refreshFixture) {
	return func(f *refreshFixture) {
		svc, err := NewServiceStatusRefreshService(f.store, nil)
		if err != nil {
			panic(err)
		}
		f.svc = svc
	}
}

// build 装配 handler（在 opts 之后调用，保证 svc 已就位）。
func (f *refreshFixture) build(t *testing.T) {
	t.Helper()
	if f.svc == nil {
		withProber()(f)
	}
	h, err := NewServiceStatusRefreshHandler(ServiceStatusRefreshHandlerDeps{
		Base:    f.base,
		Service: f.svc,
		Limiter: ratelimit.NewMemoryChecker(ratelimit.NewLimiter(func() time.Time { return f.clock })),
	})
	if err != nil {
		t.Fatalf("NewServiceStatusRefreshHandler: %v", err)
	}
	f.handler = h
}

// asAdmin / asClient 操作 httpFixture 的 claims（base.claimsFrom 读的就是它）。
func (f *refreshFixture) asAdmin()  { f.httpFx.asAdmin() }
func (f *refreshFixture) asClient() { f.httpFx.asClient("508") }

// setBadSubject 构造「有令牌但主体不是合法 ID」的情形。
func (f *refreshFixture) setBadSubject() {
	f.httpFx.claims = &authz.Claims{
		Subject: "not-a-number", Type: authz.TypAdmin, ID: "jti",
	}
}

func (f *refreshFixture) do(t *testing.T, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	if f.handler == nil {
		f.build(t)
	}
	r := chi.NewRouter()
	f.handler.MountAdminExtra(r)
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

// decodeRefresh 解出 202 响应体。
func decodeRefresh(t *testing.T, w *httptest.ResponseRecorder) refreshServiceStatusesResponse {
	t.Helper()
	var env struct {
		Code int                            `json:"code"`
		Data refreshServiceStatusesResponse `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &env); err != nil {
		t.Fatalf("解析刷新响应失败: %v（body=%s）", err, w.Body.String())
	}
	return env.Data
}

// ── 成功路径 ────────────────────────────────────────────────────────────

// TestRefreshStatusesSuccess 全部归属正确：accepted=2、rejected=0、有任务。
func TestRefreshStatusesSuccess(t *testing.T) {
	f := newRefreshFixture(t, withProber())
	f.asAdmin()
	w := f.do(t, "/admin/identity/users/508/services/refresh_statuses",
		`{"service_ids":["11","12"]}`)
	if w.Code != http.StatusAccepted {
		t.Fatalf("期望 202，实际 %d（body=%s）", w.Code, w.Body.String())
	}
	res := decodeRefresh(t, w)
	if res.Accepted != 2 || res.Rejected != 0 {
		t.Errorf("期望 accepted=2 rejected=0，实际 %d/%d", res.Accepted, res.Rejected)
	}
	if len(res.RejectedServiceIDs) != 0 {
		t.Errorf("无拒绝项时 rejected_service_ids 应为空，实际 %v", res.RejectedServiceIDs)
	}
	if res.TaskID == "" {
		t.Error("受理成功应返回 task_id（否则运营无法查结果）")
	}
	if f.store.calls != 1 {
		t.Errorf("期望登记 1 次任务，实际 %d", f.store.calls)
	}
}

// TestRefreshStatusesPartialReject 部分不属于该会员：accepted + rejected 并存。
func TestRefreshStatusesPartialReject(t *testing.T) {
	f := newRefreshFixture(t, withProber())
	f.asAdmin()
	w := f.do(t, "/admin/identity/users/508/services/refresh_statuses",
		`{"service_ids":["11","99","12","98"]}`)
	if w.Code != http.StatusAccepted {
		t.Fatalf("期望 202，实际 %d（body=%s）", w.Code, w.Body.String())
	}
	res := decodeRefresh(t, w)
	if res.Accepted != 2 || res.Rejected != 2 {
		t.Fatalf("期望 2/2，实际 %d/%d", res.Accepted, res.Rejected)
	}
	// rejected 必须保持**入参顺序**（99 先于 98），运营据此判断是哪几个。
	if len(res.RejectedServiceIDs) != 2 ||
		res.RejectedServiceIDs[0] != "99" || res.RejectedServiceIDs[1] != "98" {
		t.Errorf("rejected_service_ids 应按入参顺序，实际 %v", res.RejectedServiceIDs)
	}
	// 只有被受理的那批进任务。
	if len(f.store.lastInput.ServiceIDs) != 2 {
		t.Errorf("任务只应含被受理的服务，实际 %v", f.store.lastInput.ServiceIDs)
	}
}

// TestRefreshStatusesAllRejected 全部被拒：不建任务。
func TestRefreshStatusesAllRejected(t *testing.T) {
	f := newRefreshFixture(t, withProber())
	f.asAdmin()
	w := f.do(t, "/admin/identity/users/508/services/refresh_statuses",
		`{"service_ids":["97","98"]}`)
	if w.Code != http.StatusAccepted {
		t.Fatalf("期望 202，实际 %d（body=%s）", w.Code, w.Body.String())
	}
	res := decodeRefresh(t, w)
	if res.Accepted != 0 || res.Rejected != 2 {
		t.Errorf("期望 0/2，实际 %d/%d", res.Accepted, res.Rejected)
	}
	if res.TaskID != "" {
		t.Error("全部被拒时不应建任务（空任务只会污染队列）")
	}
	if f.store.calls != 0 {
		t.Errorf("全部被拒时不应调用 Enqueue，实际 %d 次", f.store.calls)
	}
}

// TestRefreshStatusesDedupe 同批服务重复点击：复用任务，accepted 如实累加。
func TestRefreshStatusesDedupe(t *testing.T) {
	f := newRefreshFixture(t, withProber())
	f.asAdmin()
	body := `{"service_ids":["11","12"]}`
	first := f.do(t, "/admin/identity/users/508/services/refresh_statuses", body)
	if first.Code != http.StatusAccepted {
		t.Fatalf("首次期望 202，实际 %d", first.Code)
	}
	firstRes := decodeRefresh(t, first)
	second := f.do(t, "/admin/identity/users/508/services/refresh_statuses", body)
	if second.Code != http.StatusAccepted {
		t.Fatalf("二次期望 202，实际 %d", second.Code)
	}
	secondRes := decodeRefresh(t, second)
	if secondRes.TaskID != firstRes.TaskID {
		t.Errorf("同批服务应复用同一任务：首次 %s 二次 %s",
			firstRes.TaskID, secondRes.TaskID)
	}
	// accepted 是「本次受理的服务数」，两次都一样（同一个集合都被受理了）。
	// 这里强调的是**任务没有重复创建**，而不是 accepted 归零。
	if f.store.calls != 2 {
		t.Errorf("两次请求都应调用 Enqueue（去重发生在仓储层），实际 %d", f.store.calls)
	}
}

// TestRefreshStatusesDedupeKeyStableAcrossOrder 顺序不同但集合相同 → 同一任务。
func TestRefreshStatusesDedupeKeyStableAcrossOrder(t *testing.T) {
	f := newRefreshFixture(t, withProber())
	f.asAdmin()
	a := f.do(t, "/admin/identity/users/508/services/refresh_statuses", `{"service_ids":["11","12"]}`)
	b := f.do(t, "/admin/identity/users/508/services/refresh_statuses", `{"service_ids":["12","11"]}`)
	if a.Code != http.StatusAccepted || b.Code != http.StatusAccepted {
		t.Fatalf("两次都应 202，实际 %d / %d", a.Code, b.Code)
	}
	ra, rb := decodeRefresh(t, a), decodeRefresh(t, b)
	if ra.TaskID != rb.TaskID {
		t.Errorf("顺序不同的同一集合应命中同一去重键：%s vs %s", ra.TaskID, rb.TaskID)
	}
}

// TestRefreshStatusesDedupesDuplicateIDs 入参含重复 ID：去重后 accepted 不虚高。
func TestRefreshStatusesDedupesDuplicateIDs(t *testing.T) {
	f := newRefreshFixture(t, withProber())
	f.asAdmin()
	w := f.do(t, "/admin/identity/users/508/services/refresh_statuses",
		`{"service_ids":["11","11","12"]}`)
	if w.Code != http.StatusAccepted {
		t.Fatalf("期望 202，实际 %d（body=%s）", w.Code, w.Body.String())
	}
	res := decodeRefresh(t, w)
	if res.Accepted != 2 {
		t.Errorf("重复 ID 应去重，accepted 期望 2，实际 %d", res.Accepted)
	}
}

// ── 401 / 403 ───────────────────────────────────────────────────────────

// TestRefreshStatusesAnonymous 匿名 → 401。
func TestRefreshStatusesAnonymous(t *testing.T) {
	f := newRefreshFixture(t, withProber())
	f.build(t)
	w := f.do(t, "/admin/identity/users/508/services/refresh_statuses",
		`{"service_ids":["11"]}`)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("期望 401，实际 %d（body=%s）", w.Code, w.Body.String())
	}
}

// TestRefreshStatusesClientToken client 令牌 → 403。
func TestRefreshStatusesClientToken(t *testing.T) {
	f := newRefreshFixture(t, withProber())
	f.asClient()
	w := f.do(t, "/admin/identity/users/508/services/refresh_statuses",
		`{"service_ids":["11"]}`)
	if w.Code != http.StatusForbidden {
		t.Fatalf("期望 403，实际 %d（body=%s）", w.Code, w.Body.String())
	}
}

// TestRefreshStatusesBadSubject 主体非法 → 403（不是 500）。
func TestRefreshStatusesBadSubject(t *testing.T) {
	f := newRefreshFixture(t, withProber())
	f.setBadSubject()
	w := f.do(t, "/admin/identity/users/508/services/refresh_statuses",
		`{"service_ids":["11"]}`)
	if w.Code != http.StatusForbidden {
		t.Fatalf("期望 403，实际 %d（body=%s）", w.Code, w.Body.String())
	}
}

// ── 404 ─────────────────────────────────────────────────────────────────

// TestRefreshStatusesUserNotFound 会员不存在 → 404。
func TestRefreshStatusesUserNotFound(t *testing.T) {
	f := newRefreshFixture(t, withProber())
	f.asAdmin()
	w := f.do(t, "/admin/identity/users/999/services/refresh_statuses",
		`{"service_ids":["11"]}`)
	if w.Code != http.StatusNotFound {
		t.Fatalf("期望 404，实际 %d（body=%s）", w.Code, w.Body.String())
	}
}

// TestRefreshStatusesBadUserIDPath 路径参数非数字 → 422。
func TestRefreshStatusesBadUserIDPath(t *testing.T) {
	f := newRefreshFixture(t, withProber())
	f.asAdmin()
	w := f.do(t, "/admin/identity/users/abc/services/refresh_statuses",
		`{"service_ids":["11"]}`)
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("期望 422，实际 %d（body=%s）", w.Code, w.Body.String())
	}
}

// ── 503 ─────────────────────────────────────────────────────────────────

// TestRefreshStatusesProberUnavailable 上游探测未接线 → 503（不是 500）。
func TestRefreshStatusesProberUnavailable(t *testing.T) {
	f := newRefreshFixture(t, withoutProber())
	f.asAdmin()
	w := f.do(t, "/admin/identity/users/508/services/refresh_statuses",
		`{"service_ids":["11"]}`)
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("期望 503，实际 %d（body=%s）", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "服务暂不可用") {
		t.Errorf("响应应说明服务不可用，实际 %s", w.Body.String())
	}
	// 未接线时不得查库、不得建任务：那会让「不可用」变成「静默排队」。
	if f.store.calls != 0 {
		t.Errorf("未接线时不应登记任务，实际 %d 次", f.store.calls)
	}
}

// ── 429 ─────────────────────────────────────────────────────────────────

// TestRefreshStatusesRateLimited 超过突发上限 → 429 + Retry-After。
func TestRefreshStatusesRateLimited(t *testing.T) {
	f := newRefreshFixture(t, withProber())
	f.asAdmin()
	body := `{"service_ids":["11"]}`
	var last *httptest.ResponseRecorder
	// refreshStatusesLimit.Burst = 30；打 31 次，最后一次必被拒。
	for i := 0; i < 31; i++ {
		last = f.do(t, "/admin/identity/users/508/services/refresh_statuses", body)
	}
	if last.Code != http.StatusTooManyRequests {
		t.Fatalf("第 31 次期望 429，实际 %d（body=%s）", last.Code, last.Body.String())
	}
	if last.Header().Get("Retry-After") == "" {
		t.Error("429 必须带 Retry-After（API-DESIGN §1.3）")
	}
}

// ── 422 ─────────────────────────────────────────────────────────────────

// TestRefreshStatusesValidation service_ids 的字段级校验。
func TestRefreshStatusesValidation(t *testing.T) {
	cases := []struct{ name, body string }{
		{"空数组", `{"service_ids":[]}`},
		{"缺字段", `{}`},
		{"含 0", `{"service_ids":["0"]}`},
		{"非数字", `{"service_ids":["abc"]}`},
		{"负数", `{"service_ids":["-1"]}`},
		{"超上限", `{"service_ids":[` + repeatIDsJSON(51) + `]}`},
		{"未知字段", `{"service_ids":["11"],"foo":1}`},
		{"空体", ``},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newRefreshFixture(t, withProber())
			f.asAdmin()
			w := f.do(t, "/admin/identity/users/508/services/refresh_statuses", tc.body)
			if w.Code != http.StatusUnprocessableEntity {
				t.Fatalf("期望 422，实际 %d（body=%s）", w.Code, w.Body.String())
			}
			if f.store.calls != 0 {
				t.Errorf("校验失败不得登记任务，实际 %d 次", f.store.calls)
			}
		})
	}
}

// repeatIDsJSON 生成 n 个「不存在」的服务 ID（1000..1000+n-1）。
func repeatIDsJSON(n int) string {
	parts := make([]string, 0, n)
	for i := 0; i < n; i++ {
		parts = append(parts, `"`+itoa(1000+i)+`"`)
	}
	return strings.Join(parts, ",")
}

// ── 500 ─────────────────────────────────────────────────────────────────

// TestRefreshStatusesStoreErrors 仓储每一步的故障都必须 500。
func TestRefreshStatusesStoreErrors(t *testing.T) {
	cases := []struct {
		name string
		set  func(*memRefreshStore)
	}{
		{"归属查询失败", func(m *memRefreshStore) { m.ownedErr = errors.New("boom") }},
		{"任务登记失败", func(m *memRefreshStore) { m.enqueueErr = errors.New("boom") }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newRefreshFixture(t, withProber())
			tc.set(f.store)
			f.asAdmin()
			w := f.do(t, "/admin/identity/users/508/services/refresh_statuses",
				`{"service_ids":["11"]}`)
			if w.Code != http.StatusInternalServerError {
				t.Fatalf("期望 500，实际 %d（body=%s）", w.Code, w.Body.String())
			}
		})
	}
}

// ── 服务层直接调用 ──────────────────────────────────────────────────────

// TestRefreshServiceZeroValue 零值服务必须报内部错误而不是 panic。
func TestRefreshServiceZeroValue(t *testing.T) {
	var svc *ServiceStatusRefreshService
	if _, err := svc.Refresh(context.Background(), 1, 1, []uint64{1}); err == nil {
		t.Error("零值服务应报错")
	}
}

// TestNewRefreshServiceFailClosed store 为 nil 必须拒绝构造。
func TestNewRefreshServiceFailClosed(t *testing.T) {
	if _, err := NewServiceStatusRefreshService(nil, stubProber{}); err == nil {
		t.Error("nil store 应拒绝构造")
	}
	// prober 为 nil **允许**构造（能力尚未接线是合法状态），但 Refresh 报 503。
	svc, err := NewServiceStatusRefreshService(newMemRefreshStore(), nil)
	if err != nil {
		t.Fatalf("prober 为 nil 不应阻止构造: %v", err)
	}
	_, rerr := svc.Refresh(context.Background(), 508, 1, []uint64{11})
	if !errors.Is(rerr, ErrServiceStatusProberUnavailable) {
		t.Errorf("应返回 ErrServiceStatusProberUnavailable，实际 %v", rerr)
	}
}

// TestRefreshServiceRejectsZeroUser 会员 ID 为 0 必须 422 而不是查库。
func TestRefreshServiceRejectsZeroUser(t *testing.T) {
	svc, err := NewServiceStatusRefreshService(newMemRefreshStore(), stubProber{})
	if err != nil {
		t.Fatal(err)
	}
	_, rerr := svc.Refresh(context.Background(), 0, 1, []uint64{11})
	if rerr == nil {
		t.Fatal("userID=0 应被拒绝")
	}
	if errs.As(rerr) == nil {
		t.Errorf("应返回 *errs.Error，实际 %T", rerr)
	}
}

// TestRefreshDedupeKeyLength 去重键必须落在列宽内（191）。
func TestRefreshDedupeKeyLength(t *testing.T) {
	ids := make([]uint64, 0, 50)
	for i := 0; i < 50; i++ {
		// 用 20 位十进制上限构造最长输入。
		ids = append(ids, uint64(18_000_000_000_000_000_000)+uint64(i))
	}
	key := refreshDedupeKey(18446744073709551615, ids)
	if len(key) > 191 {
		t.Errorf("去重键长度 %d 超出 dedupe_key 列宽 191", len(key))
	}
	if len(key) != 32 {
		t.Errorf("去重键应为 32 hex（128 bit），实际 %d", len(key))
	}
	// 同一集合（不同顺序）必须得到同一键。
	reversed := make([]uint64, len(ids))
	for i := range ids {
		reversed[len(ids)-1-i] = ids[i]
	}
	if refreshDedupeKey(18446744073709551615, reversed) != key {
		t.Error("同集合不同顺序应得到同一去重键")
	}
}

// TestSubtractServiceIDs 差集保持 base 顺序。
func TestSubtractServiceIDs(t *testing.T) {
	got := subtractServiceIDs([]uint64{5, 3, 9, 1}, []uint64{3, 1})
	want := []uint64{5, 9}
	if len(got) != len(want) {
		t.Fatalf("期望 %v，实际 %v", want, got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("期望 %v，实际 %v", want, got)
		}
	}
	if empty := subtractServiceIDs([]uint64{1, 2}, nil); len(empty) != 2 {
		t.Errorf("remove 为空时应原样返回，实际 %v", empty)
	}
}

// TestRefreshHandlerFailClosed 缺依赖必须拒绝构造。
func TestRefreshHandlerFailClosed(t *testing.T) {
	svc, _ := NewServiceStatusRefreshService(newMemRefreshStore(), stubProber{})
	if _, err := NewServiceStatusRefreshHandler(ServiceStatusRefreshHandlerDeps{Service: svc}); err == nil {
		t.Error("缺 Base 应拒绝构造")
	}
	base := &Handler{}
	if _, err := NewServiceStatusRefreshHandler(
		ServiceStatusRefreshHandlerDeps{Base: base}); err == nil {
		t.Error("缺 Service 应拒绝构造")
	}
}
