package billing

// HTTP 适配层单测（http.go）。
//
// 为什么集中测这一层：http.go 是资金域的对外门面，事故形态几乎都不是
// 「少个字段」，而是「缺幂等键被放行导致重复扣款」「别人的账单被读走」
// 「ack_pending 被当成普通冲突让客户端无脑重试」。这些都不需要数据库，
// 用 httptest + 内存替身即可精确断言状态码、业务码与 detail 文案。
//
// 复用同包既有替身（memOrders / memInvoices / fakeBalance / fakeUpdater /
// fakeLocks / fakeAuditor）：另造一套会让「CAS 与幂等语义」出现两个版本，
// 测出来的保证就不再一致。

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"caiwu/reconstruction/internal/platform/authz"
	"caiwu/reconstruction/internal/platform/errs"
	"caiwu/reconstruction/internal/platform/httpx"
)

// ── 测试替身 ────────────────────────────────────────────────────────────

// httpClaimsKey 是测试注入 claims 的 context key（生产由鉴权中间件写入）。
type httpClaimsKey struct{}

// httpValidKey 是合法的幂等键（长度 18，落在 16..128 内且字符集合法）。
const httpValidKey = "idem-key-0000000001"

// stubOrderRepo 在内存仓储外包一层错误注入与参数记录。
//
// 为什么用嵌入而不是重写：Get 的行为与 memOrders 完全一致，
// 只有「列表/计数失败」与「参数透传」需要观察，重写全部方法会制造第二份真相。
type stubOrderRepo struct {
	*memOrders
	listErr  error
	countErr error
	lastUser uint64
	lastSize int32
}

var _ OrderRepository = (*stubOrderRepo)(nil)

func (s *stubOrderRepo) ListByUser(ctx context.Context, userID uint64, _ string, _ bool, limit, offset int32) ([]Order, error) {
	s.lastUser, s.lastSize = userID, limit
	if s.listErr != nil {
		return nil, s.listErr
	}
	return s.memOrders.ListByUser(ctx, userID, "", true, limit, offset)
}

func (s *stubOrderRepo) CountByUser(ctx context.Context, userID uint64) (int64, error) {
	if s.countErr != nil {
		return 0, s.countErr
	}
	return s.memOrders.CountByUser(ctx, userID)
}

// stubInvoiceRepo 同理，额外记录待退款队列的 limit。
type stubInvoiceRepo struct {
	*memInvoices
	listErr     error
	countErr    error
	requireErr  error
	lastUser    uint64
	lastRequire int32
}

var _ InvoiceRepository = (*stubInvoiceRepo)(nil)

func (s *stubInvoiceRepo) ListByUser(ctx context.Context, userID uint64, _ string, _ bool, limit, offset int32) ([]Invoice, error) {
	s.lastUser = userID
	if s.listErr != nil {
		return nil, s.listErr
	}
	return s.memInvoices.ListByUser(ctx, userID, "", true, limit, offset)
}

func (s *stubInvoiceRepo) CountByUser(ctx context.Context, userID uint64) (int64, error) {
	if s.countErr != nil {
		return 0, s.countErr
	}
	return s.memInvoices.CountByUser(ctx, userID)
}

func (s *stubInvoiceRepo) ListRequiringRefund(ctx context.Context, limit int32) ([]Invoice, error) {
	s.lastRequire = limit
	if s.requireErr != nil {
		return nil, s.requireErr
	}
	return s.memInvoices.ListRequiringRefund(ctx, limit)
}

// httpTransition 记录一次状态推进，便于断言 CAS 的前置/后置状态。
type httpTransition struct {
	ID   uint64
	From RequiresRefundState
	To   RequiresRefundState
	Note string
}

// stubWfRepo 是 RefundWorkflowRepository 的可编程替身。
type stubWfRepo struct {
	listErr       error
	transitionErr error
	affected      int64
	calls         []httpTransition
	count         int64
	countErr      error
}

var _ RefundWorkflowRepository = (*stubWfRepo)(nil)

func (s *stubWfRepo) ListByState(context.Context, RequiresRefundState, int32) ([]Invoice, error) {
	if s.listErr != nil {
		return nil, s.listErr
	}
	return nil, nil
}

func (s *stubWfRepo) TransitionState(_ context.Context, id uint64, from, to RequiresRefundState, note string) (int64, error) {
	s.calls = append(s.calls, httpTransition{ID: id, From: from, To: to, Note: note})
	if s.transitionErr != nil {
		return 0, s.transitionErr
	}
	return s.affected, nil
}

func (s *stubWfRepo) CountByState(context.Context, RequiresRefundState) (int64, error) {
	if s.countErr != nil {
		return 0, s.countErr
	}
	return s.count, nil
}

// stubRefunder 记录退款入参，并可注入错误。
type stubRefunder struct {
	err   error
	calls uint64
	last  *RefundRequest
}

var _ Refunder = (*stubRefunder)(nil)

func (s *stubRefunder) Create(_ context.Context, req *RefundRequest) (*RefundRecord, error) {
	s.calls++
	s.last = req
	if s.err != nil {
		return nil, s.err
	}
	return &RefundRecord{ID: s.calls, InvoiceID: req.InvoiceID, AmountCents: req.AmountCents}, nil
}

// 编译期断言：复用既有替身时必须始终满足各自契约。
var (
	_ BalanceCharger = (*fakeBalance)(nil)
	_ InvoiceUpdater = (*fakeUpdater)(nil)
	_ LockManager    = (*fakeLocks)(nil)
	_ Auditor        = (*fakeAuditor)(nil)
)

// ── 装配 ────────────────────────────────────────────────────────────────

// billingFake 是一次 HTTP 测试所需的完整服务图。
type billingFake struct {
	h        *Handler
	orders   *stubOrderRepo
	invoices *stubInvoiceRepo
	balance  *fakeBalance
	updater  *fakeUpdater
	locks    *fakeLocks
	auditor  *fakeAuditor
	wfRepo   *stubWfRepo
	refunder *stubRefunder
}

func newBillingFake(t *testing.T) *billingFake {
	t.Helper()
	return newBillingFakeWith(t, nil, nil)
}

func newBillingFakeWith(t *testing.T, orders []*Order, invoices []*Invoice) *billingFake {
	t.Helper()
	orderRepo := &stubOrderRepo{memOrders: newMemOrders(orders...)}
	invoiceRepo := &stubInvoiceRepo{memInvoices: newMemInvoices(invoices...)}

	orderSvc, err := NewOrderService(orderRepo)
	if err != nil {
		t.Fatalf("NewOrderService: %v", err)
	}
	invoiceSvc, err := NewInvoiceService(invoiceRepo)
	if err != nil {
		t.Fatalf("NewInvoiceService: %v", err)
	}

	b := &fakeBalance{}
	u := &fakeUpdater{}
	l := &fakeLocks{}
	a := &fakeAuditor{}
	paySvc, err := NewInvoicePaymentService(invoiceRepo, b, u, l, a, &fakeTxRunner{commit: true})
	if err != nil {
		t.Fatalf("NewInvoicePaymentService: %v", err)
	}

	wfRepo := &stubWfRepo{affected: 1}
	refunder := &stubRefunder{}
	wf, err := NewRefundWorkflow(wfRepo, refunder)
	if err != nil {
		t.Fatalf("NewRefundWorkflow: %v", err)
	}

	h, err := NewHandler(Deps{
		Orders:   orderSvc,
		Invoices: invoiceSvc,
		Payments: paySvc,
		Refunds:  wf,
		ClaimsFrom: func(ctx context.Context) (*authz.Claims, bool) {
			c, ok := ctx.Value(httpClaimsKey{}).(*authz.Claims)
			return c, ok
		},
	})
	if err != nil {
		t.Fatalf("NewHandler: %v", err)
	}
	return &billingFake{
		h: h, orders: orderRepo, invoices: invoiceRepo,
		balance: b, updater: u, locks: l, auditor: a,
		wfRepo: wfRepo, refunder: refunder,
	}
}

// httpServe 在完整路由上执行一次请求。
func httpServe(h *Handler, method, path, body string, c *authz.Claims, headers map[string]string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	if c != nil {
		req = req.WithContext(context.WithValue(req.Context(), httpClaimsKey{}, c))
	}
	r := chi.NewRouter()
	h.MountClient(r)
	h.MountAdmin(r)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	return rec
}

func httpClientClaims(id string) *authz.Claims {
	return &authz.Claims{Subject: id, Type: authz.TypClient}
}

func httpAdminClaims() *authz.Claims {
	return &authz.Claims{Subject: "9", Type: authz.TypAdmin}
}

// httpWantProblem 断言 RFC 9457 错误响应并返回载荷，供 detail 断言。
func httpWantProblem(t *testing.T, rec *httptest.ResponseRecorder, status int, code errs.Code) errs.Problem {
	t.Helper()
	if rec.Code != status {
		t.Fatalf("状态码应为 %d，实际 %d（body=%s）", status, rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/problem+json") {
		t.Fatalf("Content-Type 应为 application/problem+json，实际 %q", ct)
	}
	var p errs.Problem
	if err := json.Unmarshal(rec.Body.Bytes(), &p); err != nil {
		t.Fatalf("解析 problem 失败: %v（body=%s）", err, rec.Body.String())
	}
	if p.Code != code {
		t.Fatalf("错误码应为 %s，实际 %s（body=%s）", code, p.Code, rec.Body.String())
	}
	if p.Status != status {
		t.Fatalf("problem.status 应为 %d，实际 %d", status, p.Status)
	}
	return p
}

func httpDecode[T any](t *testing.T, rec *httptest.ResponseRecorder) T {
	t.Helper()
	var v T
	if err := json.Unmarshal(rec.Body.Bytes(), &v); err != nil {
		t.Fatalf("解析响应失败: %v（body=%s）", err, rec.Body.String())
	}
	return v
}

// httpDecodeData 解析成功响应并**剥掉外层信封**，返回 `data`（ADR-0001）。
func httpDecodeData[T any](t *testing.T, rec *httptest.ResponseRecorder) T {
	t.Helper()
	var env struct {
		Code int `json:"code"`
		Data T   `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
		t.Fatalf("解析响应失败: %v（body=%s）", err, rec.Body.String())
	}
	return env.Data
}

// httpMeta / httpLinks / httpEnvelope 复刻 httpx 的分页信封，用于断言
// 「data 是数组、meta.total 是数字、links 带页码」这三条契约。
type httpMeta struct {
	Page       int `json:"page"`
	PageSize   int `json:"page_size"`
	Total      int `json:"total"`
	TotalPages int `json:"total_pages"`
}

type httpLinks struct {
	Self string  `json:"self"`
	Next *string `json:"next"`
	Prev *string `json:"prev"`
}

// httpEnvelope 是**解码侧**的分页信封（ADR-0001）：
// {code, message, data:{list,total,page,page_size,total_pages}, links}。
type httpEnvelope[T any] struct {
	Code    int         `json:"code"`
	Message string      `json:"message"`
	Data    httpPage[T] `json:"data"`
	Links   httpLinks   `json:"links"`
}

type httpPage[T any] struct {
	List       []T `json:"list"`
	Total      int `json:"total"`
	Page       int `json:"page"`
	PageSize   int `json:"page_size"`
	TotalPages int `json:"total_pages"`
}

// ── 测试数据 ────────────────────────────────────────────────────────────

func httpPtrU64(v uint64) *uint64 { return &v }

func httpFixedTime() time.Time {
	return time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
}

// httpOrderFixture 构造订单；金额固定 10000 分，便于断言整数分序列化。
func httpOrderFixture(id, userID uint64, status OrderStatus) *Order {
	paid := httpFixedTime()
	return &Order{
		ID: id, OrderNo: "OD20260102030405AB12", UserID: userID,
		ProductID: httpPtrU64(77), ServiceID: httpPtrU64(88),
		Type: "new", Status: status, Currency: CurrencyCNY,
		AmountCents: 10000, DiscountCents: 100, MemberDiscountCents: 200,
		PaidCents: 9700, BillingCycle: "monthly", Quantity: 2,
		PaidAt: &paid, CreatedAt: httpFixedTime(),
	}
}

// httpInvoiceFixture 构造账单（默认已付 10000，可退）。
func httpInvoiceFixture(id, userID uint64) *Invoice {
	due := httpFixedTime().Add(24 * time.Hour)
	return &Invoice{
		ID: id, InvoiceNo: "IV20260102030405CD34", UserID: userID,
		OrderID: httpPtrU64(5), ProductID: httpPtrU64(77),
		Type: "new", Status: InvoicePaid, Currency: CurrencyCNY,
		BillingCycle: "monthly", Quantity: 1,
		AmountCents: 10000, PayableCents: 10000, PaidCents: 10000,
		DueAt: &due, CreatedAt: httpFixedTime(), UpdatedAt: httpFixedTime(),
		RequiresRefundState: RefundStateNone,
	}
}

// ── 构造器 fail-closed ──────────────────────────────────────────────────

func TestHTTPNewHandlerFailClosed(t *testing.T) {
	f := newBillingFake(t)
	claims := func(context.Context) (*authz.Claims, bool) { return nil, false }
	base := Deps{
		Orders: f.h.orders, Invoices: f.h.invoices, Payments: f.h.payments,
		Refunds: f.h.refunds, ClaimsFrom: claims,
	}
	cases := []struct {
		name string
		mut  func(*Deps)
	}{
		{"缺 Orders", func(d *Deps) { d.Orders = nil }},
		{"缺 Invoices", func(d *Deps) { d.Invoices = nil }},
		{"缺 Payments", func(d *Deps) { d.Payments = nil }},
		{"缺 Refunds", func(d *Deps) { d.Refunds = nil }},
		{"缺 ClaimsFrom", func(d *Deps) { d.ClaimsFrom = nil }},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			deps := base
			c.mut(&deps)
			if _, err := NewHandler(deps); err == nil {
				t.Fatal("依赖缺失时必须拒绝构造（fail-closed）")
			}
		})
	}
}

// ── 鉴权 ────────────────────────────────────────────────────────────────

func TestHTTPMissingClaimsIs401(t *testing.T) {
	f := newBillingFake(t)
	routes := []struct{ method, path, body string }{
		{http.MethodGet, "/client/billing/orders", ""},
		{http.MethodGet, "/client/billing/orders/1", ""},
		{http.MethodGet, "/client/billing/invoices", ""},
		{http.MethodGet, "/client/billing/invoices/1", ""},
		{http.MethodPost, "/client/billing/invoices/1/pay/balance", ""},
		{http.MethodPost, "/admin/billing/invoices/1/refund_claim", ""},
		{http.MethodPost, "/admin/billing/invoices/1/refund", `{"reason":"x"}`},
		{http.MethodPost, "/admin/billing/invoices/1/offset", `{"note":"x"}`},
	}
	for _, rt := range routes {
		t.Run(rt.method+" "+rt.path, func(t *testing.T) {
			httpWantProblem(t, httpServe(f.h, rt.method, rt.path, rt.body, nil, nil),
				http.StatusUnauthorized, errs.CodeIDNUnauthenticated)
		})
	}
}

func TestHTTPBadSubjectIs403(t *testing.T) {
	f := newBillingFake(t)
	for _, sub := range []string{"", "abc", "0", "  "} {
		rec := httpServe(f.h, http.MethodGet, "/client/billing/orders", "", httpClientClaims(sub), nil)
		httpWantProblem(t, rec, http.StatusForbidden, errs.CodeIDNForbidden)
	}
}

func TestHTTPSubjectIDDirect(t *testing.T) {
	f := newBillingFake(t)

	if _, err := f.h.subjectID(context.Background()); err == nil {
		t.Fatal("无 claims 必须报错（不得回退到 0）")
	} else if e := errs.As(err); e == nil || e.Code != errs.CodeIDNUnauthenticated {
		t.Fatalf("无 claims 应为 IDN_UNAUTHENTICATED，实际 %v", err)
	}

	// claimsFrom 返回 (nil, true)：同样是认证信息缺失，不能 panic。
	ctxNil := context.WithValue(context.Background(), httpClaimsKey{}, (*authz.Claims)(nil))
	if _, err := f.h.subjectID(ctxNil); err == nil {
		t.Fatal("nil claims 必须报错")
	}

	ctx := context.WithValue(context.Background(), httpClaimsKey{}, httpClientClaims("508"))
	got, err := f.h.subjectID(ctx)
	if err != nil || got != 508 {
		t.Fatalf("subjectID = %d, %v；期望 508", got, err)
	}
}

// ── 客户端：订单列表 ────────────────────────────────────────────────────

func TestHTTPClientListOrdersSuccess(t *testing.T) {
	o1 := httpOrderFixture(1, testUserID, OrderPaid)
	o2 := httpOrderFixture(2, testUserID, OrderPending)
	other := httpOrderFixture(3, 999, OrderPaid)
	f := newBillingFakeWith(t, []*Order{o1, o2, other}, nil)

	rec := httpServe(f.h, http.MethodGet, "/client/billing/orders?page=1&page_size=2", "", httpClientClaims("508"), nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("应 200，实际 %d（%s）", rec.Code, rec.Body.String())
	}
	// userID 必须取自 claims：即使 query 里带 user_id 也不得影响。
	if f.orders.lastUser != testUserID {
		t.Fatalf("列表用户应取自 claims(%d)，实际 %d", testUserID, f.orders.lastUser)
	}

	env := httpDecode[httpEnvelope[orderDTO]](t, rec)
	if len(env.Data.List) != 2 || env.Data.Total != 2 || env.Data.PageSize != 2 || env.Data.TotalPages != 1 {
		t.Fatalf("分页信封不符合预期: %+v", env)
	}
	// memOrders 按主键倒序：第一条是 ID=2。
	if env.Data.List[0].ID != "2" || env.Data.List[0].Status != OrderPending {
		t.Fatalf("订单 DTO 映射有误: %+v", env.Data.List[0])
	}
	if env.Data.List[0].ProductID == nil || *env.Data.List[0].ProductID != "77" {
		t.Fatalf("product_id 应渲染为字符串: %+v", env.Data.List[0].ProductID)
	}
	if env.Data.List[0].PaidAt == nil {
		t.Fatal("paid_at 应渲染为 RFC3339 字符串")
	}
	// 金额必须是 JSON 数字（整数分），不得字符串化或浮点化。
	if !strings.Contains(rec.Body.String(), `"amount_cents":10000`) {
		t.Fatalf("金额必须保持整数分数字，实际 body=%s", rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), `"amount_cents":"`) {
		t.Fatalf("金额不得字符串化，body=%s", rec.Body.String())
	}
}

func TestHTTPClientListOrdersIgnoresQueryUserID(t *testing.T) {
	own := httpOrderFixture(1, testUserID, OrderPaid)
	other := httpOrderFixture(2, 999, OrderPaid)
	f := newBillingFakeWith(t, []*Order{own, other}, nil)

	rec := httpServe(f.h, http.MethodGet, "/client/billing/orders?user_id=999", "", httpClientClaims("508"), nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("应 200，实际 %d（%s）", rec.Code, rec.Body.String())
	}
	if f.orders.lastUser != testUserID {
		t.Fatalf("必须用 claims 用户，query user_id 不得越权，实际 %d", f.orders.lastUser)
	}
	env := httpDecode[httpEnvelope[orderDTO]](t, rec)
	if len(env.Data.List) != 1 || env.Data.List[0].ID != "1" {
		t.Fatalf("只应看到自己的订单: %+v", env.Data)
	}
}

func TestHTTPClientListOrdersEmptyIsArray(t *testing.T) {
	f := newBillingFake(t)
	rec := httpServe(f.h, http.MethodGet, "/client/billing/orders", "", httpClientClaims("508"), nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("应 200，实际 %d", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), `"list":[]`) {
		t.Fatalf("空列表必须序列化为 []，实际 %s", rec.Body.String())
	}
}

func TestHTTPClientListOrdersBadPagingIs422(t *testing.T) {
	f := newBillingFake(t)
	cases := []string{
		"/client/billing/orders?page=0",
		"/client/billing/orders?page=x",
		"/client/billing/orders?page_size=0",
		"/client/billing/orders?page_size=101",
		"/client/billing/orders?sort=amount_cents",
	}
	for _, path := range cases {
		t.Run(path, func(t *testing.T) {
			httpWantProblem(t, httpServe(f.h, http.MethodGet, path, "", httpClientClaims("508"), nil),
				http.StatusUnprocessableEntity, errs.CodePLTValidationFailed)
		})
	}
}

func TestHTTPClientListOrdersHugePageIsClamped(t *testing.T) {
	f := newBillingFakeWith(t, []*Order{httpOrderFixture(1, testUserID, OrderPaid)}, nil)
	rec := httpServe(f.h, http.MethodGet, "/client/billing/orders?page=999999999", "", httpClientClaims("508"), nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("超大页码应被夹住而非报错，实际 %d（%s）", rec.Code, rec.Body.String())
	}
	env := httpDecode[httpEnvelope[orderDTO]](t, rec)
	if env.Data.Page != maxPageParam {
		t.Fatalf("page 应夹到 %d，实际 %d", maxPageParam, env.Data.Page)
	}
}

func TestHTTPClientListOrdersHugeTotalIsClamped(t *testing.T) {
	f := newBillingFake(t)
	// 用一个包装仓储返回超过 int32 的总数，验证 pageTotal 的饱和逻辑。
	overflow := &httpOverflowOrders{stubOrderRepo: f.orders, total: math.MaxInt32 + 500}
	svc, err := NewOrderService(overflow)
	if err != nil {
		t.Fatal(err)
	}
	h, err := NewHandler(Deps{
		Orders: svc, Invoices: f.h.invoices, Payments: f.h.payments,
		Refunds: f.h.refunds, ClaimsFrom: f.h.claimsFrom,
	})
	if err != nil {
		t.Fatal(err)
	}
	rec := httpServe(h, http.MethodGet, "/client/billing/orders", "", httpClientClaims("508"), nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("应 200，实际 %d（%s）", rec.Code, rec.Body.String())
	}
	env := httpDecode[httpEnvelope[orderDTO]](t, rec)
	if env.Data.Total != math.MaxInt32 {
		t.Fatalf("total 应饱和到 %d，实际 %d", math.MaxInt32, env.Data.Total)
	}
}

// httpOverflowOrders 只覆盖计数，用于验证巨大 total 的收敛。
type httpOverflowOrders struct {
	*stubOrderRepo
	total int64
}

func (o *httpOverflowOrders) CountByUser(context.Context, uint64) (int64, error) {
	return o.total, nil
}

func TestHTTPClientListOrdersRepoFailureIs500(t *testing.T) {
	// 必须放一条本用户订单：分页骨架在 total==0 时会短路，不会走到 ListByUser。
	f := newBillingFakeWith(t, []*Order{httpOrderFixture(1, testUserID, OrderPaid)}, nil)
	f.orders.listErr = errors.New("db down")
	httpWantProblem(t, httpServe(f.h, http.MethodGet, "/client/billing/orders", "", httpClientClaims("508"), nil),
		http.StatusInternalServerError, errs.CodePLTInternal)

	f.orders.listErr = nil
	f.orders.countErr = errors.New("count down")
	httpWantProblem(t, httpServe(f.h, http.MethodGet, "/client/billing/orders", "", httpClientClaims("508"), nil),
		http.StatusInternalServerError, errs.CodePLTInternal)
}

// ── 客户端：订单详情 ────────────────────────────────────────────────────

func TestHTTPClientGetOrderSuccess(t *testing.T) {
	f := newBillingFakeWith(t, []*Order{httpOrderFixture(7, testUserID, OrderPaid)}, nil)
	rec := httpServe(f.h, http.MethodGet, "/client/billing/orders/7", "", httpClientClaims("508"), nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("应 200，实际 %d（%s）", rec.Code, rec.Body.String())
	}
	dto := httpDecodeData[orderDTO](t, rec)
	if dto.ID != "7" || dto.OrderNo == "" || dto.Currency != CurrencyCNY {
		t.Fatalf("订单 DTO 有误: %+v", dto)
	}
	if dto.CreatedAt != "2026-01-02T03:04:05Z" {
		t.Fatalf("created_at 应为 RFC3339 UTC，实际 %q", dto.CreatedAt)
	}
}

func TestHTTPClientGetOrderOtherUserIs403(t *testing.T) {
	f := newBillingFakeWith(t, []*Order{httpOrderFixture(7, 999, OrderPaid)}, nil)
	// API-DESIGN.md §1.7：越权必须 403，不得用 404 掩盖（BE-API-SPEC-403）。
	httpWantProblem(t, httpServe(f.h, http.MethodGet, "/client/billing/orders/7", "", httpClientClaims("508"), nil),
		http.StatusForbidden, errs.CodeIDNForbidden)
}

func TestHTTPClientGetOrderMissingIs404(t *testing.T) {
	f := newBillingFake(t)
	httpWantProblem(t, httpServe(f.h, http.MethodGet, "/client/billing/orders/99", "", httpClientClaims("508"), nil),
		http.StatusNotFound, errs.CodePLTNotFound)
}

func TestHTTPClientGetOrderBadIDIs422(t *testing.T) {
	f := newBillingFake(t)
	for _, id := range []string{"0", "abc", "-1"} {
		httpWantProblem(t, httpServe(f.h, http.MethodGet, "/client/billing/orders/"+id, "", httpClientClaims("508"), nil),
			http.StatusUnprocessableEntity, errs.CodePLTValidationFailed)
	}
}

func TestHTTPClientGetOrderRepoFailureIs500(t *testing.T) {
	f := newBillingFakeWith(t, []*Order{httpOrderFixture(7, testUserID, OrderPaid)}, nil)
	f.orders.getErr = errors.New("db down")
	httpWantProblem(t, httpServe(f.h, http.MethodGet, "/client/billing/orders/7", "", httpClientClaims("508"), nil),
		http.StatusInternalServerError, errs.CodePLTInternal)
}

// ── 客户端：账单列表/详情 ────────────────────────────────────────────────

func TestHTTPClientListInvoicesSuccess(t *testing.T) {
	inv := httpInvoiceFixture(1, testUserID)
	inv.PaidCents = 5000 // 部分支付是派生状态：0 < paid < payable
	inv.RequiresRefund = true
	inv.RequiresRefundState = RefundStateFlagged
	inv.FulfillmentPending = true
	other := httpInvoiceFixture(2, 999)
	f := newBillingFakeWith(t, nil, []*Invoice{inv, other})

	rec := httpServe(f.h, http.MethodGet, "/client/billing/invoices?page=1&page_size=15", "", httpClientClaims("508"), nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("应 200，实际 %d（%s）", rec.Code, rec.Body.String())
	}
	if f.invoices.lastUser != testUserID {
		t.Fatalf("账单列表必须用 claims 用户，实际 %d", f.invoices.lastUser)
	}
	env := httpDecode[httpEnvelope[invoiceDTO]](t, rec)
	if len(env.Data.List) != 1 || env.Data.Total != 1 {
		t.Fatalf("只应看到自己的账单: %+v", env)
	}
	d := env.Data.List[0]
	if d.ID != "1" || d.UserID != "508" || d.Status != InvoicePaid {
		t.Fatalf("账单 DTO 映射有误: %+v", d)
	}
	// partially_paid 是派生状态：paid=5000 < payable=10000。
	if !d.PartiallyPaid {
		t.Fatalf("5000/10000 应标记 partially_paid: %+v", d)
	}
	if !d.RequiresRefund || d.RequiresRefundState != RefundStateFlagged || !d.FulfillmentPending {
		t.Fatalf("退款/履约标记映射有误: %+v", d)
	}
	if !strings.Contains(rec.Body.String(), `"payable_cents":10000`) {
		t.Fatalf("金额必须保持整数分，body=%s", rec.Body.String())
	}
}

func TestHTTPClientListInvoicesFailureIs500(t *testing.T) {
	// 同上：total==0 会短路，必须有本用户账单才能触达 ListByUser。
	f := newBillingFakeWith(t, nil, []*Invoice{httpInvoiceFixture(1, testUserID)})
	f.invoices.listErr = errors.New("db down")
	httpWantProblem(t, httpServe(f.h, http.MethodGet, "/client/billing/invoices", "", httpClientClaims("508"), nil),
		http.StatusInternalServerError, errs.CodePLTInternal)

	f.invoices.listErr = nil
	f.invoices.countErr = errors.New("count down")
	httpWantProblem(t, httpServe(f.h, http.MethodGet, "/client/billing/invoices", "", httpClientClaims("508"), nil),
		http.StatusInternalServerError, errs.CodePLTInternal)
}

func TestHTTPClientGetInvoiceSuccess(t *testing.T) {
	inv := httpInvoiceFixture(3, testUserID)
	inv.OriginInvoiceID = httpPtrU64(2)
	cancelled := httpFixedTime()
	inv.CancelledAt = &cancelled
	f := newBillingFakeWith(t, nil, []*Invoice{inv})

	rec := httpServe(f.h, http.MethodGet, "/client/billing/invoices/3", "", httpClientClaims("508"), nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("应 200，实际 %d（%s）", rec.Code, rec.Body.String())
	}
	dto := httpDecodeData[invoiceDTO](t, rec)
	if dto.ID != "3" || dto.OriginInvoiceID == nil || *dto.OriginInvoiceID != "2" {
		t.Fatalf("origin_invoice_id 应渲染为字符串: %+v", dto)
	}
	if dto.CancelledAt == nil {
		t.Fatal("cancelled_at 应渲染为时间字符串")
	}
	if dto.OrderID == nil || *dto.OrderID != "5" || dto.ProductID == nil || *dto.ProductID != "77" {
		t.Fatalf("可选 ID 映射有误: %+v", dto)
	}
}

func TestHTTPClientGetInvoiceOtherUserIs403(t *testing.T) {
	f := newBillingFakeWith(t, nil, []*Invoice{httpInvoiceFixture(3, 999)})
	// 同上：越权 403（API-DESIGN.md §1.7）。
	httpWantProblem(t, httpServe(f.h, http.MethodGet, "/client/billing/invoices/3", "", httpClientClaims("508"), nil),
		http.StatusForbidden, errs.CodeIDNForbidden)
}

func TestHTTPClientGetInvoiceMissingIs404(t *testing.T) {
	f := newBillingFake(t)
	httpWantProblem(t, httpServe(f.h, http.MethodGet, "/client/billing/invoices/99", "", httpClientClaims("508"), nil),
		http.StatusNotFound, errs.CodePLTNotFound)
}

func TestHTTPClientGetInvoiceBadIDIs422(t *testing.T) {
	f := newBillingFake(t)
	httpWantProblem(t, httpServe(f.h, http.MethodGet, "/client/billing/invoices/0", "", httpClientClaims("508"), nil),
		http.StatusUnprocessableEntity, errs.CodePLTValidationFailed)
}

func TestHTTPClientGetInvoiceRepoFailureIs500(t *testing.T) {
	f := newBillingFakeWith(t, nil, []*Invoice{httpInvoiceFixture(3, testUserID)})
	f.invoices.getErr = errors.New("db down")
	httpWantProblem(t, httpServe(f.h, http.MethodGet, "/client/billing/invoices/3", "", httpClientClaims("508"), nil),
		http.StatusInternalServerError, errs.CodePLTInternal)
}

// ── 客户端：余额支付 ────────────────────────────────────────────────────

func TestHTTPPayWithBalanceSuccess(t *testing.T) {
	f := newBillingFakeWith(t, nil, []*Invoice{unpaidInvoice()})
	rec := httpServe(f.h, http.MethodPost, "/client/billing/invoices/1/pay/balance", "",
		httpClientClaims("508"), map[string]string{IdempotencyHeader: httpValidKey})
	if rec.Code != http.StatusOK {
		t.Fatalf("应 200，实际 %d（%s）", rec.Code, rec.Body.String())
	}
	dto := httpDecodeData[invoiceDTO](t, rec)
	if dto.Status != InvoicePaid || dto.PaidCents != 10000 || dto.PaidAt == nil {
		t.Fatalf("支付后账单 DTO 有误: %+v", dto)
	}
	if f.balance.lastKey != httpValidKey {
		t.Fatalf("幂等键应透传到余额扣减，实际 %q", f.balance.lastKey)
	}
	if f.locks.calls != 1 || f.auditor.calls != 1 {
		t.Fatalf("支付必须走账单锁与审计，locks=%d audit=%d", f.locks.calls, f.auditor.calls)
	}
}

func TestHTTPPayWithBalanceMissingIdempotencyKeyIs422(t *testing.T) {
	f := newBillingFakeWith(t, nil, []*Invoice{unpaidInvoice()})
	// 缺键是「参数不合法」→ 422，而不是 400。缺键若被放行会重复扣款。
	p := httpWantProblem(t, httpServe(f.h, http.MethodPost, "/client/billing/invoices/1/pay/balance", "",
		httpClientClaims("508"), nil), http.StatusUnprocessableEntity, errs.CodePLTIdempotencyKeyInvalid)
	if len(p.Errors) == 0 || p.Errors[0].Field != IdempotencyHeader {
		t.Fatalf("422 必须带字段级错误，实际 %+v", p.Errors)
	}
	if f.balance.deductCalls != 0 {
		t.Fatalf("缺键不得扣款，实际 %d 次", f.balance.deductCalls)
	}
}

func TestHTTPPayWithBalanceInvalidIdempotencyKeyIs422(t *testing.T) {
	f := newBillingFakeWith(t, nil, []*Invoice{unpaidInvoice()})
	keys := []string{
		"short",                            // 长度不足
		strings.Repeat("a", 129),           // 超长
		"invalid key with spaces 123456",   // 非法字符
		"invalid/key/characters/123456789", // 斜杠
	}
	for _, key := range keys {
		t.Run(key, func(t *testing.T) {
			httpWantProblem(t, httpServe(f.h, http.MethodPost, "/client/billing/invoices/1/pay/balance", "",
				httpClientClaims("508"), map[string]string{IdempotencyHeader: key}),
				http.StatusUnprocessableEntity, errs.CodePLTIdempotencyKeyInvalid)
		})
	}
	if f.balance.deductCalls != 0 {
		t.Fatalf("非法键不得扣款，实际 %d 次", f.balance.deductCalls)
	}
}

func TestHTTPPayWithBalanceIdempotencyConflictIs409(t *testing.T) {
	f := newBillingFakeWith(t, nil, []*Invoice{unpaidInvoice()})
	f.balance.deductErr = errs.New(errs.CodeFINIdempotencyConflict,
		"同一 Idempotency-Key 被用于不同请求内容")
	p := httpWantProblem(t, httpServe(f.h, http.MethodPost, "/client/billing/invoices/1/pay/balance", "",
		httpClientClaims("508"), map[string]string{IdempotencyHeader: httpValidKey}),
		http.StatusConflict, errs.CodeFINIdempotencyConflict)
	if !strings.Contains(p.Detail, "Idempotency-Key") {
		t.Fatalf("detail 应说明幂等键冲突，实际 %q", p.Detail)
	}
}

func TestHTTPPayWithBalanceAckPendingIs409WithDetail(t *testing.T) {
	f := newBillingFakeWith(t, nil, []*Invoice{unpaidInvoice()})
	// ack_pending = 资金已提交但终态记录失败，绝不能当普通冲突让客户端重试。
	f.balance.deductErr = errs.New(errs.CodeFINAckPending,
		"该操作的资金已提交但终态未确认，需人工核销后才能继续")
	p := httpWantProblem(t, httpServe(f.h, http.MethodPost, "/client/billing/invoices/1/pay/balance", "",
		httpClientClaims("508"), map[string]string{IdempotencyHeader: httpValidKey}),
		http.StatusConflict, errs.CodeFINAckPending)
	if !strings.Contains(p.Detail, "人工核销") {
		t.Fatalf("detail 必须说明需人工核销，实际 %q", p.Detail)
	}
}

func TestHTTPPayWithBalanceInvoiceNotFoundIs404(t *testing.T) {
	f := newBillingFake(t)
	httpWantProblem(t, httpServe(f.h, http.MethodPost, "/client/billing/invoices/99/pay/balance", "",
		httpClientClaims("508"), map[string]string{IdempotencyHeader: httpValidKey}),
		http.StatusNotFound, errs.CodePLTNotFound)
}

func TestHTTPPayWithBalanceBadIDIs422(t *testing.T) {
	f := newBillingFake(t)
	httpWantProblem(t, httpServe(f.h, http.MethodPost, "/client/billing/invoices/0/pay/balance", "",
		httpClientClaims("508"), map[string]string{IdempotencyHeader: httpValidKey}),
		http.StatusUnprocessableEntity, errs.CodePLTValidationFailed)
}

func TestHTTPPayWithBalanceRepoFailureIs500(t *testing.T) {
	f := newBillingFakeWith(t, nil, []*Invoice{unpaidInvoice()})
	f.invoices.getErr = errors.New("db down")
	httpWantProblem(t, httpServe(f.h, http.MethodPost, "/client/billing/invoices/1/pay/balance", "",
		httpClientClaims("508"), map[string]string{IdempotencyHeader: httpValidKey}),
		http.StatusInternalServerError, errs.CodePLTInternal)
}

// ── 管理端：待退款队列 ──────────────────────────────────────────────────

func TestHTTPAdminListRequiringRefund(t *testing.T) {
	flagged := httpInvoiceFixture(1, 100)
	flagged.RequiresRefund = true
	flagged.RequiresRefundState = RefundStateFlagged
	cleared := httpInvoiceFixture(2, 100)
	cleared.RequiresRefund = true
	cleared.RequiresRefundState = RefundStateCleared
	f := newBillingFakeWith(t, nil, []*Invoice{flagged, cleared})

	rec := httpServe(f.h, http.MethodGet, "/admin/billing/invoices/requiring_refund", "", httpAdminClaims(), nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("应 200，实际 %d（%s）", rec.Code, rec.Body.String())
	}
	got := httpDecodeData[[]invoiceDTO](t, rec)
	if len(got) != 1 || got[0].ID != "1" {
		t.Fatalf("应只返回 flagged 的账单（按 state 而非 flag）: %+v", got)
	}
	// 队列不是通用分页列表：不得伪造 total。
	if strings.Contains(rec.Body.String(), `"total"`) {
		t.Fatalf("待退款队列不得携带伪造的 total，body=%s", rec.Body.String())
	}
	if f.invoices.lastRequire != adminDefaultQueueLimit {
		t.Fatalf("缺省 limit 应为 %d，实际 %d", adminDefaultQueueLimit, f.invoices.lastRequire)
	}
}

func TestHTTPAdminListRequiringRefundLimit(t *testing.T) {
	f := newBillingFake(t)
	cases := []struct {
		query string
		want  int32
	}{
		{"?limit=10", 10},
		{"?limit=0", adminDefaultQueueLimit},
		{"?limit=-5", adminDefaultQueueLimit},
		{"?limit=101", adminDefaultQueueLimit},
		{"?limit=100", 100},
	}
	for _, c := range cases {
		t.Run(c.query, func(t *testing.T) {
			rec := httpServe(f.h, http.MethodGet, "/admin/billing/invoices/requiring_refund"+c.query, "", httpAdminClaims(), nil)
			if rec.Code != http.StatusOK {
				t.Fatalf("应 200，实际 %d（%s）", rec.Code, rec.Body.String())
			}
			if f.invoices.lastRequire != c.want {
				t.Fatalf("limit 应归一为 %d，实际 %d", c.want, f.invoices.lastRequire)
			}
		})
	}

	httpWantProblem(t, httpServe(f.h, http.MethodGet, "/admin/billing/invoices/requiring_refund?limit=abc", "", httpAdminClaims(), nil),
		http.StatusUnprocessableEntity, errs.CodePLTValidationFailed)
}

func TestHTTPAdminListRequiringRefundFailureIs500(t *testing.T) {
	f := newBillingFake(t)
	f.invoices.requireErr = errors.New("db down")
	httpWantProblem(t, httpServe(f.h, http.MethodGet, "/admin/billing/invoices/requiring_refund", "", httpAdminClaims(), nil),
		http.StatusInternalServerError, errs.CodePLTInternal)
}

// ── 管理端：认领 ────────────────────────────────────────────────────────

func TestHTTPAdminClaimRefundSuccess(t *testing.T) {
	f := newBillingFake(t)
	rec := httpServe(f.h, http.MethodPost, "/admin/billing/invoices/1/refund_claim", "", httpAdminClaims(), nil)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("应 204，实际 %d（%s）", rec.Code, rec.Body.String())
	}
	if len(f.wfRepo.calls) != 1 {
		t.Fatalf("应发生一次 CAS，实际 %d", len(f.wfRepo.calls))
	}
	c := f.wfRepo.calls[0]
	if c.From != RefundStateFlagged || c.To != RefundStateInProgress {
		t.Fatalf("认领必须是 flagged → in_progress，实际 %s → %s", c.From, c.To)
	}
	if !strings.Contains(c.Note, "operator 9") {
		t.Fatalf("操作人必须进入审计备注，实际 %q", c.Note)
	}
}

func TestHTTPAdminClaimRefundConflictIs409(t *testing.T) {
	f := newBillingFake(t)
	f.wfRepo.affected = 0
	httpWantProblem(t, httpServe(f.h, http.MethodPost, "/admin/billing/invoices/1/refund_claim", "", httpAdminClaims(), nil),
		http.StatusConflict, errs.CodeFINConcurrentModified)
}

func TestHTTPAdminClaimRefundRepoFailureIs500(t *testing.T) {
	f := newBillingFake(t)
	f.wfRepo.transitionErr = errors.New("db down")
	httpWantProblem(t, httpServe(f.h, http.MethodPost, "/admin/billing/invoices/1/refund_claim", "", httpAdminClaims(), nil),
		http.StatusInternalServerError, errs.CodePLTInternal)
}

func TestHTTPAdminClaimRefundBadIDIs422(t *testing.T) {
	f := newBillingFake(t)
	httpWantProblem(t, httpServe(f.h, http.MethodPost, "/admin/billing/invoices/0/refund_claim", "", httpAdminClaims(), nil),
		http.StatusUnprocessableEntity, errs.CodePLTValidationFailed)
}

// ── 管理端：退款 ────────────────────────────────────────────────────────

func TestHTTPAdminRefundSuccess(t *testing.T) {
	f := newBillingFakeWith(t, nil, []*Invoice{httpInvoiceFixture(1, 100)})
	rec := httpServe(f.h, http.MethodPost, "/admin/billing/invoices/1/refund",
		`{"reason":"  上游永久不可用  "}`, httpAdminClaims(),
		map[string]string{IdempotencyHeader: httpValidKey})
	if rec.Code != http.StatusNoContent {
		t.Fatalf("应 204，实际 %d（%s）", rec.Code, rec.Body.String())
	}
	if f.refunder.calls != 1 || f.refunder.last == nil {
		t.Fatalf("应调用一次退款，实际 %d", f.refunder.calls)
	}
	got := f.refunder.last
	if got.AmountCents != 10000 || got.RefundableCents != 10000 {
		t.Fatalf("可退上限应为 paid-refund=10000，实际 amount=%d refundable=%d",
			got.AmountCents, got.RefundableCents)
	}
	if got.Reason != "上游永久不可用" {
		t.Fatalf("原因应去掉首尾空白，实际 %q", got.Reason)
	}
	if !got.ClearRequiresRefundState || got.StateFrom != RefundStateInProgress || !got.MarkInvoiceRefunded {
		t.Fatalf("退款必须同事务推进状态并标记账单已退: %+v", got)
	}
	if got.OperatorID != 9 {
		t.Fatalf("操作人必须来自 claims，实际 %d", got.OperatorID)
	}
}

func TestHTTPAdminRefundMissingIdempotencyKeyIs422(t *testing.T) {
	f := newBillingFakeWith(t, nil, []*Invoice{httpInvoiceFixture(1, 100)})
	httpWantProblem(t, httpServe(f.h, http.MethodPost, "/admin/billing/invoices/1/refund",
		`{"reason":"x"}`, httpAdminClaims(), nil),
		http.StatusUnprocessableEntity, errs.CodePLTIdempotencyKeyInvalid)
	if f.refunder.calls != 0 {
		t.Fatalf("缺键不得退款，实际 %d 次", f.refunder.calls)
	}
}

func TestHTTPAdminRefundBodyValidationIs422(t *testing.T) {
	f := newBillingFakeWith(t, nil, []*Invoice{httpInvoiceFixture(1, 100)})
	cases := []struct {
		name string
		body string
	}{
		{"空对象", `{}`},
		{"原因全空白", `{"reason":"   "}`},
		{"未知字段", `{"reason":"x","refund_all":true}`},
		{"非法 JSON", `{"reason":`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			httpWantProblem(t, httpServe(f.h, http.MethodPost, "/admin/billing/invoices/1/refund",
				c.body, httpAdminClaims(), map[string]string{IdempotencyHeader: httpValidKey}),
				http.StatusUnprocessableEntity, errs.CodePLTValidationFailed)
		})
	}
	if f.refunder.calls != 0 {
		t.Fatalf("校验失败不得退款，实际 %d 次", f.refunder.calls)
	}
}

func TestHTTPAdminRefundNoRefundableIs422(t *testing.T) {
	inv := httpInvoiceFixture(1, 100)
	inv.PaidCents = 0
	inv.RefundCents = 0
	f := newBillingFakeWith(t, nil, []*Invoice{inv})
	p := httpWantProblem(t, httpServe(f.h, http.MethodPost, "/admin/billing/invoices/1/refund",
		`{"reason":"x"}`, httpAdminClaims(), map[string]string{IdempotencyHeader: httpValidKey}),
		http.StatusUnprocessableEntity, errs.CodeBILPaymentAmountOutOfRange)
	if !strings.Contains(p.Detail, "无可退金额") {
		t.Fatalf("detail 应说明无可退金额，实际 %q", p.Detail)
	}
	if f.refunder.calls != 0 {
		t.Fatalf("无可退金额不得退款，实际 %d 次", f.refunder.calls)
	}
}

func TestHTTPAdminRefundInvoiceNotFoundIs404(t *testing.T) {
	f := newBillingFake(t)
	httpWantProblem(t, httpServe(f.h, http.MethodPost, "/admin/billing/invoices/99/refund",
		`{"reason":"x"}`, httpAdminClaims(), map[string]string{IdempotencyHeader: httpValidKey}),
		http.StatusNotFound, errs.CodePLTNotFound)
}

func TestHTTPAdminRefundIdempotencyConflictIs409(t *testing.T) {
	f := newBillingFakeWith(t, nil, []*Invoice{httpInvoiceFixture(1, 100)})
	f.refunder.err = errs.New(errs.CodeFINIdempotencyConflict,
		"同一 Idempotency-Key 的退款已提交过")
	httpWantProblem(t, httpServe(f.h, http.MethodPost, "/admin/billing/invoices/1/refund",
		`{"reason":"x"}`, httpAdminClaims(), map[string]string{IdempotencyHeader: httpValidKey}),
		http.StatusConflict, errs.CodeFINIdempotencyConflict)
}

func TestHTTPAdminRefundAckPendingIs409WithDetail(t *testing.T) {
	f := newBillingFakeWith(t, nil, []*Invoice{httpInvoiceFixture(1, 100)})
	f.refunder.err = errs.New(errs.CodeFINAckPending,
		"退款资金已提交但终态未确认，需人工核销")
	p := httpWantProblem(t, httpServe(f.h, http.MethodPost, "/admin/billing/invoices/1/refund",
		`{"reason":"x"}`, httpAdminClaims(), map[string]string{IdempotencyHeader: httpValidKey}),
		http.StatusConflict, errs.CodeFINAckPending)
	if !strings.Contains(p.Detail, "人工核销") {
		t.Fatalf("detail 必须说明需人工核销，实际 %q", p.Detail)
	}
}

func TestHTTPAdminRefundFailureIs500(t *testing.T) {
	f := newBillingFakeWith(t, nil, []*Invoice{httpInvoiceFixture(1, 100)})
	f.refunder.err = errors.New("gateway down")
	httpWantProblem(t, httpServe(f.h, http.MethodPost, "/admin/billing/invoices/1/refund",
		`{"reason":"x"}`, httpAdminClaims(), map[string]string{IdempotencyHeader: httpValidKey}),
		http.StatusInternalServerError, errs.CodePLTInternal)
}

func TestHTTPAdminRefundBadIDIs422(t *testing.T) {
	f := newBillingFake(t)
	httpWantProblem(t, httpServe(f.h, http.MethodPost, "/admin/billing/invoices/0/refund",
		`{"reason":"x"}`, httpAdminClaims(), map[string]string{IdempotencyHeader: httpValidKey}),
		http.StatusUnprocessableEntity, errs.CodePLTValidationFailed)
}

// ── 管理端：手工冲抵 ────────────────────────────────────────────────────

func TestHTTPAdminOffsetSuccess(t *testing.T) {
	f := newBillingFake(t)
	rec := httpServe(f.h, http.MethodPost, "/admin/billing/invoices/1/offset",
		`{"note":"  订单已取消，改开红字  "}`, httpAdminClaims(), nil)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("应 204，实际 %d（%s）", rec.Code, rec.Body.String())
	}
	if len(f.wfRepo.calls) != 1 {
		t.Fatalf("应发生一次状态推进，实际 %d", len(f.wfRepo.calls))
	}
	c := f.wfRepo.calls[0]
	if c.From != RefundStateInProgress || c.To != RefundStateOffset {
		t.Fatalf("冲抵必须是 in_progress → offset，实际 %s → %s", c.From, c.To)
	}
	if !strings.Contains(c.Note, "订单已取消") || !strings.Contains(c.Note, "operator 9") {
		t.Fatalf("依据与操作人必须进入审计备注，实际 %q", c.Note)
	}
}

func TestHTTPAdminOffsetEmptyNoteIs422(t *testing.T) {
	f := newBillingFake(t)
	for _, body := range []string{`{}`, `{"note":"   "}`, `{"note":`} {
		rec := httpServe(f.h, http.MethodPost, "/admin/billing/invoices/1/offset", body, httpAdminClaims(), nil)
		if rec.Code != http.StatusUnprocessableEntity {
			t.Fatalf("body=%s 应 422，实际 %d（%s）", body, rec.Code, rec.Body.String())
		}
	}
	if len(f.wfRepo.calls) != 0 {
		t.Fatalf("缺依据不得推进状态，实际 %d 次", len(f.wfRepo.calls))
	}
}

func TestHTTPAdminOffsetConflictIs409(t *testing.T) {
	f := newBillingFake(t)
	f.wfRepo.affected = 0
	httpWantProblem(t, httpServe(f.h, http.MethodPost, "/admin/billing/invoices/1/offset",
		`{"note":"依据"}`, httpAdminClaims(), nil),
		http.StatusConflict, errs.CodeFINConcurrentModified)
}

func TestHTTPAdminOffsetRepoFailureIs500(t *testing.T) {
	f := newBillingFake(t)
	f.wfRepo.transitionErr = errors.New("db down")
	httpWantProblem(t, httpServe(f.h, http.MethodPost, "/admin/billing/invoices/1/offset",
		`{"note":"依据"}`, httpAdminClaims(), nil),
		http.StatusInternalServerError, errs.CodePLTInternal)
}

func TestHTTPAdminOffsetBadIDIs422(t *testing.T) {
	f := newBillingFake(t)
	httpWantProblem(t, httpServe(f.h, http.MethodPost, "/admin/billing/invoices/abc/offset",
		`{"note":"依据"}`, httpAdminClaims(), nil),
		http.StatusUnprocessableEntity, errs.CodePLTValidationFailed)
}

// ── 请求解析辅助（直接调用）────────────────────────────────────────────

func TestHTTPPathIDDirect(t *testing.T) {
	makeReq := func(id string) *http.Request {
		req := httptest.NewRequest(http.MethodGet, "/x", http.NoBody)
		rctx := chi.NewRouteContext()
		if id != "" {
			rctx.URLParams.Add("id", id)
		}
		return req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, rctx))
	}
	if got, err := pathID(makeReq(" 42 ")); err != nil || got != 42 {
		t.Fatalf("pathID = %d, %v；期望 42", got, err)
	}
	for _, bad := range []string{"", "0", "abc", "-1", "1.5"} {
		if _, err := pathID(makeReq(bad)); err == nil {
			t.Fatalf("id=%q 应报错", bad)
		} else if e := errs.As(err); e == nil || e.Code != errs.CodePLTValidationFailed {
			t.Fatalf("id=%q 应为 PLT_VALIDATION_FAILED，实际 %v", bad, err)
		}
	}
}

func TestHTTPIdempotencyKeyDirect(t *testing.T) {
	makeReq := func(key string) *http.Request {
		req := httptest.NewRequest(http.MethodPost, "/x", http.NoBody)
		if key != "" {
			req.Header.Set(IdempotencyHeader, key)
		}
		return req
	}
	if got, err := idempotencyKey(makeReq("  " + httpValidKey + "  ")); err != nil || got != httpValidKey {
		t.Fatalf("合法键应去掉首尾空白，got=%q err=%v", got, err)
	}
	for _, bad := range []string{
		"",
		"   ",
		strings.Repeat("a", idempotencyKeyMinLen-1),
		strings.Repeat("a", idempotencyKeyMaxLen+1),
		"not-allowed-characters-!@#",
	} {
		if _, err := idempotencyKey(makeReq(bad)); err == nil {
			t.Fatalf("key=%q 应报错", bad)
		} else if e := errs.As(err); e == nil || e.Code != errs.CodePLTIdempotencyKeyInvalid {
			t.Fatalf("key=%q 应为 PLT_IDEMPOTENCY_KEY_INVALID，实际 %v", bad, err)
		}
	}
}

func TestHTTPQueueLimitDirect(t *testing.T) {
	cases := []struct {
		name    string
		raw     string
		want    int32
		wantErr bool
	}{
		{"缺省", "", adminDefaultQueueLimit, false},
		{"合法", " 20 ", 20, false},
		{"边界 1", "1", 1, false},
		{"边界 100", "100", 100, false},
		{"非整数", "abc", 0, true},
		{"零", "0", adminDefaultQueueLimit, false},
		{"负数", "-1", adminDefaultQueueLimit, false},
		{"超上限", "101", adminDefaultQueueLimit, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/?limit="+url.QueryEscape(c.raw), http.NoBody)
			got, err := queueLimit(req)
			if c.wantErr {
				if err == nil {
					t.Fatal("应报错")
				}
				return
			}
			if err != nil || got != c.want {
				t.Fatalf("limit = %d, %v；期望 %d", got, err, c.want)
			}
		})
	}
}

func TestHTTPClampPageAndPageParams(t *testing.T) {
	if got := clampPage(httpx.PageRequest{Page: maxPageParam + 100, PageSize: 15}); got.Page != maxPageParam {
		t.Fatalf("clampPage 应夹到 %d，实际 %d", maxPageParam, got.Page)
	}
	if got := clampPage(httpx.PageRequest{Page: 3, PageSize: 15}); got.Page != 3 {
		t.Fatalf("未越界不应改动，实际 %d", got.Page)
	}

	page, size, err := pageParams(httpx.PageRequest{Page: 2, PageSize: 20})
	if err != nil || page != 2 || size != 20 {
		t.Fatalf("pageParams = %d,%d,%v", page, size, err)
	}

	bad := []httpx.PageRequest{
		{Page: 0, PageSize: 15},
		{Page: -1, PageSize: 15},
		{Page: 1, PageSize: 0},
		{Page: 1, PageSize: MaxPageSize + 1},
	}
	for _, p := range bad {
		if _, _, err := pageParams(p); err == nil {
			t.Fatalf("page=%d size=%d 应报错", p.Page, p.PageSize)
		}
	}
}

func TestHTTPPageTotalSaturation(t *testing.T) {
	cases := []struct {
		in   int64
		want int
	}{
		{-5, 0},
		{0, 0},
		{42, 42},
		{math.MaxInt32, math.MaxInt32},
		{math.MaxInt32 + 1, math.MaxInt32},
		{math.MaxInt64, math.MaxInt32},
	}
	for _, c := range cases {
		if got := pageTotal(c.in); got != c.want {
			t.Fatalf("pageTotal(%d) = %d，期望 %d", c.in, got, c.want)
		}
	}
}

func TestHTTPNotFoundIf(t *testing.T) {
	got := notFoundIf(ErrOrderNotFound, ErrOrderNotFound, "订单不存在")
	if e := errs.As(got); e == nil || e.Code != errs.CodePLTNotFound {
		t.Fatalf("哨兵应映射为 PLT_NOT_FOUND，实际 %v", got)
	}

	// 未命中的错误原样透传（包括已带业务码的错误）。
	biz := errs.New(errs.CodeFINIdempotencyConflict, "冲突")
	if got := notFoundIf(biz, ErrOrderNotFound, "x"); !errors.Is(got, biz) {
		t.Fatalf("非哨兵错误必须原样返回，实际 %v", got)
	}
	plain := errors.New("boom")
	if got := notFoundIf(plain, ErrOrderNotFound, "x"); !errors.Is(got, plain) {
		t.Fatalf("普通错误必须原样返回，实际 %v", got)
	}
}

// ── DTO 映射（直接调用）────────────────────────────────────────────────

func TestHTTPFormatHelpers(t *testing.T) {
	if got := formatID(0); got != "0" {
		t.Fatalf("formatID(0) = %q", got)
	}
	if got := formatID(18446744073709551615); got != "18446744073709551615" {
		t.Fatalf("formatID 应保留 uint64 精度，实际 %q", got)
	}
	if got := formatOptID(nil); got != nil {
		t.Fatalf("nil 应保持 nil，实际 %v", *got)
	}
	id := uint64(42)
	if got := formatOptID(&id); got == nil || *got != "42" {
		t.Fatalf("formatOptID(&42) 有误: %v", got)
	}
	ts := time.Date(2026, 1, 2, 3, 4, 5, 0, time.FixedZone("CST", 8*3600))
	if got := formatTime(ts); got != "2026-01-01T19:04:05Z" {
		t.Fatalf("formatTime 应转 UTC RFC3339，实际 %q", got)
	}
	if got := formatOptTime(nil); got != nil {
		t.Fatalf("nil 时间应保持 nil，实际 %v", *got)
	}
	if got := formatOptTime(&ts); got == nil || *got != "2026-01-01T19:04:05Z" {
		t.Fatalf("formatOptTime 有误: %v", got)
	}
}

func TestHTTPOrderDTONilPointers(t *testing.T) {
	o := &Order{ID: 1, CreatedAt: httpFixedTime()}
	dto := newOrderDTO(o)
	if dto.ProductID != nil || dto.ServiceID != nil || dto.PaidAt != nil ||
		dto.RefundedAt != nil || dto.CancelledAt != nil {
		t.Fatalf("nil 指针必须保持 null: %+v", dto)
	}
	if dto.ID != "1" {
		t.Fatalf("ID 应字符串化，实际 %q", dto.ID)
	}
}

func TestHTTPInvoiceDTONilPointers(t *testing.T) {
	inv := &Invoice{ID: 1, UserID: 2, CreatedAt: httpFixedTime(), UpdatedAt: httpFixedTime()}
	dto := newInvoiceDTO(inv)
	if dto.OrderID != nil || dto.OriginInvoiceID != nil || dto.ProductID != nil ||
		dto.DueAt != nil || dto.PaidAt != nil || dto.CancelledAt != nil {
		t.Fatalf("nil 指针必须保持 null: %+v", dto)
	}
	if dto.PartiallyPaid {
		t.Fatal("paid=0 不应是 partially_paid")
	}
}
