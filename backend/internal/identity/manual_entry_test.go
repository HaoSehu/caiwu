package identity

// manual_entry_test.go —— 手工录单 / 手工建账单的传输层断言。
//
// 每个端点覆盖五类路径（任务验收要求）：
//
//	201（成功 + Location + 响应形状）
//	401（无 claims —— 匿名请求）
//	403（claims 类型不对 —— 客户端令牌打管理端）
//	404（目标会员不存在）
//	500（写能力故障 —— 不得返回零值单据）
//
// 另加：幂等键缺失/非法（422）、路径 ID 非法（422）、参数校验（422）、
// 以及「写能力未接入时显式拒绝而非伪造 201」这条本批次的核心裁决。
//
// 所有用例都用 httptest + 内存替身驱动，不触数据库、不签发真实 JWT。

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"caiwu/reconstruction/internal/platform/authz"
	"caiwu/reconstruction/internal/platform/errs"
)

// ── 替身 ────────────────────────────────────────────────────────────────

// stubManualWriter 记录补录入参并返回可控结果。
type stubManualWriter struct {
	orderRes    *ManualOrderResult
	orderErr    error
	invoiceRes  *ManualInvoiceResult
	invoiceErr  error
	gotOrder    ManualOrderInput
	gotInvoice  ManualInvoiceInput
	orderCalls  int
	invoiceCall int
}

func (s *stubManualWriter) CreateManualOrder(_ context.Context,
	in *ManualOrderInput) (*ManualOrderResult, error) {
	s.orderCalls++
	if in != nil {
		s.gotOrder = *in
	}
	if s.orderErr != nil {
		return nil, s.orderErr
	}
	if s.orderRes != nil {
		return s.orderRes, nil
	}
	return &ManualOrderResult{
		ID: 9001, OrderNo: "OD20261121120000ABCD1234", Type: "new",
		Status: "pending", Currency: "CNY", AmountCents: 9900,
		DiscountCents: 0, PayableCents: 9900, CreatedAt: nowTime(),
	}, nil
}

func (s *stubManualWriter) CreateManualInvoice(_ context.Context,
	in *ManualInvoiceInput) (*ManualInvoiceResult, error) {
	s.invoiceCall++
	if in != nil {
		s.gotInvoice = *in
	}
	if s.invoiceErr != nil {
		return nil, s.invoiceErr
	}
	if s.invoiceRes != nil {
		return s.invoiceRes, nil
	}
	return &ManualInvoiceResult{
		ID: 7001, InvoiceNo: "IV20261121120000ABCD1234", Type: "manual",
		Status: "unpaid", Currency: "CNY", AmountCents: 5000, PayableCents: 5000,
		Items:     []ManualInvoiceItemInput{{Description: "补录", AmountCents: 5000}},
		CreatedAt: nowTime(),
	}, nil
}

// ── 装配 ────────────────────────────────────────────────────────────────

// manualEntryFixture 是补录端点的完整依赖。
type manualEntryFixture struct {
	*httpFixture
	writer  *stubManualWriter
	service *ManualEntryService
	handler *ManualEntryHandler
	// unwired 为 true 时装配一个没有写能力的服务（本批次的默认形态）。
	unwired bool
}

// newManualEntryFixture 装配「既有 Handler + 补录 Handler」。
func newManualEntryFixture(t *testing.T, wired bool) *manualEntryFixture {
	t.Helper()
	base := newHTTPFixture(t, "###00000000000000000000000000000000")
	f := &manualEntryFixture{httpFixture: base, writer: &stubManualWriter{}, unwired: !wired}

	deps := ManualEntryServiceDeps{Users: base.users}
	if wired {
		deps.Writer = f.writer
	}
	svc, err := NewManualEntryService(deps)
	if err != nil {
		t.Fatalf("NewManualEntryService: %v", err)
	}
	f.service = svc

	h, err := NewManualEntryHandler(ManualEntryHandlerDeps{Base: base.handler, Entry: svc})
	if err != nil {
		t.Fatalf("NewManualEntryHandler: %v", err)
	}
	f.handler = h
	return f
}

// router 把既有三组路由与补录路由挂到同一棵树上（与生产装配同构）。
func (f *manualEntryFixture) router() chi.Router {
	r := chi.NewRouter()
	f.handler.base.MountPublic(r)
	f.handler.base.MountClient(r)
	f.handler.base.MountAdmin(r)
	f.handler.MountAdminExtra(r)
	return r
}

// do 发送一个 POST 请求（带默认幂等键）。
//
// 两条补录端点都只有 POST，参数化 method 只会制造「以为测了别的动词」的错觉；
// 需要不带幂等键时用 doWithKey。
func (f *manualEntryFixture) do(t *testing.T, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	return f.doWithKey(t, path, body, testIdempotencyKey)
}

// doWithKey 发送一个带指定幂等键的请求；key 为空表示不带该头。
func (f *manualEntryFixture) doWithKey(t *testing.T, path, body, key string) *httptest.ResponseRecorder {
	t.Helper()
	var r *http.Request
	if body == "" {
		r = httptest.NewRequest(http.MethodPost, path, http.NoBody)
	} else {
		r = httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
	}
	if key != "" {
		r.Header.Set("Idempotency-Key", key)
	}
	r.RemoteAddr = "203.0.113.7:51234"
	r.Header.Set("User-Agent", "Mozilla/5.0 (test)")
	w := httptest.NewRecorder()
	f.router().ServeHTTP(w, r)
	return w
}

// testIdempotencyKey 满足 `^[A-Za-z0-9_-]{16,128}$`。
const testIdempotencyKey = "test-idempotency-key-0001"

// manualOrderBody 构造一条合法的录单请求体。
func manualOrderBody() string {
	return `{"items":[{"product_id":"42","quantity":2}],"reason":"线下已收款，补录订单"}`
}

// manualInvoiceBody 构造一条合法的建账单请求体。
func manualInvoiceBody() string {
	return `{"type":"manual","items":[{"description":"补录服务费","amount_cents":5000}],` +
		`"reason":"线下已收款，补录账单"}`
}

// ── 装配 fail-closed ────────────────────────────────────────────────────

// TestNewManualEntryServiceFailClosed Users 缺失必须拒绝构造；Writer 可缺。
func TestNewManualEntryServiceFailClosed(t *testing.T) {
	if _, err := NewManualEntryService(ManualEntryServiceDeps{}); err == nil {
		t.Fatal("Users 为 nil 时必须拒绝构造")
	}
	svc, err := NewManualEntryService(ManualEntryServiceDeps{Users: &stubManualUsers{}})
	if err != nil {
		t.Fatalf("只有 Users 时应能构造（写能力可缺）：%v", err)
	}
	if svc.Wired() {
		t.Fatal("未注入 Writer 时 Wired() 必须为 false")
	}
	var zero *ManualEntryService
	if _, cerr := zero.CreateOrder(context.Background(), &ManualOrderInput{}); cerr == nil {
		t.Fatal("零值服务必须拒绝（fail-closed）")
	}
	if zero.Wired() {
		t.Fatal("零值服务的 Wired() 必须为 false")
	}
}

// stubManualUsers 是 ManualEntryUserReader 的最小替身。
type stubManualUsers struct {
	err error
}

func (s *stubManualUsers) Get(_ context.Context, id uint64) (*User, error) {
	if s.err != nil {
		return nil, s.err
	}
	return testUser(id, "user@example.com", "###00000000000000000000000000000000", UserActive), nil
}

// TestNewManualEntryHandlerFailClosed 任一依赖为 nil 都必须拒绝构造。
func TestNewManualEntryHandlerFailClosed(t *testing.T) {
	base := newHTTPFixture(t, "###00000000000000000000000000000000")
	svc, err := NewManualEntryService(ManualEntryServiceDeps{Users: base.users})
	if err != nil {
		t.Fatalf("NewManualEntryService: %v", err)
	}
	if _, err := NewManualEntryHandler(ManualEntryHandlerDeps{Entry: svc}); err == nil {
		t.Fatal("Base 为 nil 时必须拒绝构造")
	}
	if _, err := NewManualEntryHandler(ManualEntryHandlerDeps{Base: base.handler}); err == nil {
		t.Fatal("Entry 为 nil 时必须拒绝构造")
	}
}

// ── POST .../manual_orders ──────────────────────────────────────────────

// TestAdminCreateManualOrder 成功：201 + Location + 响应形状 + 入参透传。
func TestAdminCreateManualOrder(t *testing.T) {
	f := newManualEntryFixture(t, true)
	f.asAdmin()

	w := f.do(t, "/admin/identity/users/508/manual_orders", manualOrderBody())
	if w.Code != http.StatusCreated {
		t.Fatalf("期望 201，得到 %d（%s）", w.Code, w.Body.String())
	}
	if loc := w.Header().Get("Location"); loc != "/api/v1/admin/billing/orders/9001" {
		t.Fatalf("Location = %q，应指向新建订单", loc)
	}
	var dto manualOrderDTO
	decodeData(t, w, &dto)
	if dto.ID != "9001" || dto.OrderNo == "" {
		t.Fatalf("订单 DTO 不符：%+v", dto)
	}
	if dto.AmountCents != 9900 || dto.PayableCents != 9900 || dto.Currency != "CNY" {
		t.Fatalf("金额字段不符：%+v", dto)
	}
	if dto.User.ID != "508" {
		t.Fatalf("user.id 必须是补录目标：%+v", dto.User)
	}
	// 入参必须原样透传到写能力：操作人来自 claims、目标来自路径、键来自请求头。
	got := f.writer.gotOrder
	if got.UserID != 508 || got.AdminID != 1 || got.IdempotencyKey != testIdempotencyKey {
		t.Fatalf("写能力入参不符：%+v", got)
	}
	if len(got.Items) != 1 || got.Items[0].ProductID != 42 || got.Items[0].Quantity != 2 {
		t.Fatalf("明细不符：%+v", got.Items)
	}
	if got.Reason != "线下已收款，补录订单" {
		t.Fatalf("reason 必须透传：%q", got.Reason)
	}
}

// TestAdminCreateManualOrder401 匿名请求必须 401。
func TestAdminCreateManualOrder401(t *testing.T) {
	f := newManualEntryFixture(t, true)
	w := f.do(t, "/admin/identity/users/508/manual_orders", manualOrderBody())
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("缺 claims 必须 401，得到 %d（%s）", w.Code, w.Body.String())
	}
	if f.writer.orderCalls != 0 {
		t.Fatal("未鉴权的请求不得触达写能力")
	}
}

// TestAdminCreateManualOrder403 客户端令牌打管理端必须 403。
func TestAdminCreateManualOrder403(t *testing.T) {
	f := newManualEntryFixture(t, true)
	f.asClient("508")
	w := f.do(t, "/admin/identity/users/508/manual_orders", manualOrderBody())
	if w.Code != http.StatusForbidden {
		t.Fatalf("client 令牌必须 403，得到 %d（%s）", w.Code, w.Body.String())
	}
	if f.writer.orderCalls != 0 {
		t.Fatal("越权请求不得触达写能力")
	}
}

// TestAdminCreateManualOrder404 目标会员不存在必须 404（不得静默建单）。
func TestAdminCreateManualOrder404(t *testing.T) {
	f := newManualEntryFixture(t, true)
	f.asAdmin()
	w := f.do(t, "/admin/identity/users/999999/manual_orders", manualOrderBody())
	if w.Code != http.StatusNotFound {
		t.Fatalf("会员不存在必须 404，得到 %d（%s）", w.Code, w.Body.String())
	}
	if f.writer.orderCalls != 0 {
		t.Fatal("目标不存在时不得写库")
	}
}

// TestAdminCreateManualOrder500 写能力故障必须 500。
func TestAdminCreateManualOrder500(t *testing.T) {
	f := newManualEntryFixture(t, true)
	f.asAdmin()
	f.writer.orderErr = errors.New("db down")

	w := f.do(t, "/admin/identity/users/508/manual_orders", manualOrderBody())
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("写库故障必须 500，得到 %d（%s）", w.Code, w.Body.String())
	}
}

// TestAdminCreateManualOrderEmptyResultIs500 实现违约（返回零值单据）必须 500。
func TestAdminCreateManualOrderEmptyResultIs500(t *testing.T) {
	f := newManualEntryFixture(t, true)
	f.asAdmin()
	f.writer.orderRes = &ManualOrderResult{}

	w := f.do(t, "/admin/identity/users/508/manual_orders", manualOrderBody())
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("零值单据必须 500，得到 %d（%s）", w.Code, w.Body.String())
	}
}

// TestAdminCreateManualOrderIdempotencyKey 缺键/非法键必须 422，且不触达写能力。
func TestAdminCreateManualOrderIdempotencyKey(t *testing.T) {
	cases := []struct{ name, key string }{
		{"缺失", ""},
		{"过短", "short"},
		{"非法字符", "bad key with spaces@@@@@@@"},
	}
	for _, c := range cases {
		f := newManualEntryFixture(t, true)
		f.asAdmin()
		w := f.doWithKey(t, "/admin/identity/users/508/manual_orders",
			manualOrderBody(), c.key)
		if w.Code != http.StatusUnprocessableEntity {
			t.Fatalf("%s：期望 422，得到 %d（%s）", c.name, w.Code, w.Body.String())
		}
		if got := problemCode(t, w); got != errs.CodePLTIdempotencyKeyInvalid {
			t.Fatalf("%s：应为 PLT_IDEMPOTENCY_KEY_INVALID，得到 %s", c.name, got)
		}
		if f.writer.orderCalls != 0 {
			t.Fatalf("%s：幂等键非法时不得写库", c.name)
		}
	}
}

// TestAdminCreateManualOrderValidation 参数校验（422）逐项覆盖。
func TestAdminCreateManualOrderValidation(t *testing.T) {
	cases := []struct{ name, body string }{
		{"items 为空", `{"items":[],"reason":"线下已收款，补录订单"}`},
		{"product_id 非数字", `{"items":[{"product_id":"abc","quantity":1}],"reason":"线下已收款，补录订单"}`},
		{"product_id 为 0", `{"items":[{"product_id":"0","quantity":1}],"reason":"线下已收款，补录订单"}`},
		{"quantity 为 0", `{"items":[{"product_id":"42","quantity":0}],"reason":"线下已收款，补录订单"}`},
		{"quantity 为负", `{"items":[{"product_id":"42","quantity":-1}],"reason":"线下已收款，补录订单"}`},
		{"reason 过短", `{"items":[{"product_id":"42","quantity":1}],"reason":"补录"}`},
		{"config 非对象", `{"items":[{"product_id":"42","quantity":1,"config":[1,2]}],"reason":"线下已收款，补录订单"}`},
	}
	for _, c := range cases {
		f := newManualEntryFixture(t, true)
		f.asAdmin()
		w := f.do(t, "/admin/identity/users/508/manual_orders", c.body)
		if w.Code != http.StatusUnprocessableEntity {
			t.Fatalf("%s：期望 422，得到 %d（%s）", c.name, w.Code, w.Body.String())
		}
		if f.writer.orderCalls != 0 {
			t.Fatalf("%s：校验失败时不得写库", c.name)
		}
	}
}

// TestAdminCreateManualOrderInvalidPathID 路径 ID 非正整数必须 422。
func TestAdminCreateManualOrderInvalidPathID(t *testing.T) {
	for _, id := range []string{"0", "abc", "-1"} {
		f := newManualEntryFixture(t, true)
		f.asAdmin()
		w := f.do(t, "/admin/identity/users/"+id+"/manual_orders", manualOrderBody())
		if w.Code != http.StatusUnprocessableEntity {
			t.Fatalf("id=%q 应 422，得到 %d（%s）", id, w.Code, w.Body.String())
		}
	}
}

// TestAdminCreateManualOrderUnwired 写能力未接入时必须 422 并说明「尚未接入」，
// **不得**伪造 201（伪造会让运营拿一个不存在的单号去对账）。
func TestAdminCreateManualOrderUnwired(t *testing.T) {
	f := newManualEntryFixture(t, false)
	f.asAdmin()
	w := f.do(t, "/admin/identity/users/508/manual_orders", manualOrderBody())
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("写能力未接入必须 422，得到 %d（%s）", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "尚未接入") {
		t.Fatalf("必须说明能力缺口：%s", w.Body.String())
	}
}

// TestAdminCreateManualOrderUnwiredStillValidates 未接入时**参数校验仍先行**。
//
// 反过来（先判能力再校验）会让所有格式错误都被「未接入」掩盖，
// 客户端永远修不好请求——与 client_auth_extra 的发码端点同一裁决。
func TestAdminCreateManualOrderUnwiredStillValidates(t *testing.T) {
	f := newManualEntryFixture(t, false)
	f.asAdmin()
	w := f.do(t, "/admin/identity/users/508/manual_orders",
		`{"items":[],"reason":"线下已收款，补录订单"}`)
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("期望 422，得到 %d（%s）", w.Code, w.Body.String())
	}
	if strings.Contains(w.Body.String(), "尚未接入") {
		t.Fatalf("参数错误不得被能力缺口掩盖：%s", w.Body.String())
	}
	var p errs.Problem
	decodeBody(t, w, &p)
	if len(p.Errors) == 0 || p.Errors[0].Field != "items" {
		t.Fatalf("必须是字段级错误：%+v", p.Errors)
	}
}

// ── POST .../manual_invoices ────────────────────────────────────────────

// TestAdminCreateManualInvoice 成功：201 + Location + 响应形状 + 入参透传。
func TestAdminCreateManualInvoice(t *testing.T) {
	f := newManualEntryFixture(t, true)
	f.asAdmin()

	w := f.do(t, "/admin/identity/users/508/manual_invoices", manualInvoiceBody())
	if w.Code != http.StatusCreated {
		t.Fatalf("期望 201，得到 %d（%s）", w.Code, w.Body.String())
	}
	if loc := w.Header().Get("Location"); loc != "/api/v1/admin/billing/invoices/7001" {
		t.Fatalf("Location = %q，应指向新建账单", loc)
	}
	var dto manualInvoiceDTO
	decodeData(t, w, &dto)
	if dto.ID != "7001" || dto.InvoiceNo == "" || dto.Type != "manual" {
		t.Fatalf("账单 DTO 不符：%+v", dto)
	}
	if dto.AmountCents != 5000 || dto.PayableCents != 5000 || dto.Currency != "CNY" {
		t.Fatalf("金额字段不符：%+v", dto)
	}
	if dto.User.ID != "508" {
		t.Fatalf("user.id 必须是补录目标：%+v", dto.User)
	}
	if dto.Refunds == nil {
		t.Fatal("refunds 必须是 [] 而不是 null（前端按数组渲染）")
	}
	got := f.writer.gotInvoice
	if got.UserID != 508 || got.AdminID != 1 || got.Type != "manual" {
		t.Fatalf("写能力入参不符：%+v", got)
	}
	if len(got.Items) != 1 || got.Items[0].AmountCents != 5000 {
		t.Fatalf("明细不符：%+v", got.Items)
	}
	if got.IdempotencyKey != testIdempotencyKey {
		t.Fatalf("幂等键必须透传：%q", got.IdempotencyKey)
	}
}

// TestAdminCreateManualInvoice401 匿名请求必须 401。
func TestAdminCreateManualInvoice401(t *testing.T) {
	f := newManualEntryFixture(t, true)
	w := f.do(t, "/admin/identity/users/508/manual_invoices", manualInvoiceBody())
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("缺 claims 必须 401，得到 %d（%s）", w.Code, w.Body.String())
	}
}

// TestAdminCreateManualInvoice403 客户端令牌打管理端必须 403。
func TestAdminCreateManualInvoice403(t *testing.T) {
	f := newManualEntryFixture(t, true)
	f.asClient("508")
	w := f.do(t, "/admin/identity/users/508/manual_invoices", manualInvoiceBody())
	if w.Code != http.StatusForbidden {
		t.Fatalf("client 令牌必须 403，得到 %d（%s）", w.Code, w.Body.String())
	}
}

// TestAdminCreateManualInvoice404 目标会员不存在必须 404。
func TestAdminCreateManualInvoice404(t *testing.T) {
	f := newManualEntryFixture(t, true)
	f.asAdmin()
	w := f.do(t, "/admin/identity/users/999999/manual_invoices", manualInvoiceBody())
	if w.Code != http.StatusNotFound {
		t.Fatalf("会员不存在必须 404，得到 %d（%s）", w.Code, w.Body.String())
	}
	if f.writer.invoiceCall != 0 {
		t.Fatal("目标不存在时不得写库")
	}
}

// TestAdminCreateManualInvoice500 写能力故障必须 500。
func TestAdminCreateManualInvoice500(t *testing.T) {
	f := newManualEntryFixture(t, true)
	f.asAdmin()
	f.writer.invoiceErr = errors.New("db down")

	w := f.do(t, "/admin/identity/users/508/manual_invoices", manualInvoiceBody())
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("写库故障必须 500，得到 %d（%s）", w.Code, w.Body.String())
	}
}

// TestAdminCreateManualInvoiceEmptyResultIs500 实现违约（零值单据）必须 500。
func TestAdminCreateManualInvoiceEmptyResultIs500(t *testing.T) {
	f := newManualEntryFixture(t, true)
	f.asAdmin()
	f.writer.invoiceRes = &ManualInvoiceResult{}

	w := f.do(t, "/admin/identity/users/508/manual_invoices", manualInvoiceBody())
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("零值单据必须 500，得到 %d（%s）", w.Code, w.Body.String())
	}
}

// TestAdminCreateManualInvoiceIdempotencyKey 缺键必须 422。
func TestAdminCreateManualInvoiceIdempotencyKey(t *testing.T) {
	f := newManualEntryFixture(t, true)
	f.asAdmin()
	w := f.doWithKey(t, "/admin/identity/users/508/manual_invoices",
		manualInvoiceBody(), "")
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("缺幂等键必须 422，得到 %d（%s）", w.Code, w.Body.String())
	}
	if got := problemCode(t, w); got != errs.CodePLTIdempotencyKeyInvalid {
		t.Fatalf("应为 PLT_IDEMPOTENCY_KEY_INVALID，得到 %s", got)
	}
}

// TestAdminCreateManualInvoiceValidation 参数校验（422）逐项覆盖。
func TestAdminCreateManualInvoiceValidation(t *testing.T) {
	cases := []struct{ name, body string }{
		{"items 为空", `{"type":"manual","items":[],"reason":"线下已收款，补录账单"}`},
		{"type 为空", `{"type":"","items":[{"description":"补录","amount_cents":100}],"reason":"线下已收款"}`},
		{"type 未知", `{"type":"bogus","items":[{"description":"补录","amount_cents":100}],"reason":"线下已收款"}`},
		{"refund 被拒", `{"type":"refund","items":[{"description":"补录","amount_cents":100}],"reason":"线下已收款"}`},
		{"description 为空", `{"type":"manual","items":[{"description":"  ","amount_cents":100}],"reason":"线下已收款"}`},
		{"金额为 0", `{"type":"manual","items":[{"description":"补录","amount_cents":0}],"reason":"线下已收款"}`},
		{"金额为负", `{"type":"manual","items":[{"description":"补录","amount_cents":-100}],"reason":"线下已收款"}`},
		{"reason 过短", `{"type":"manual","items":[{"description":"补录","amount_cents":100}],"reason":"补"}`},
		{"product_id 非法", `{"type":"manual","items":[{"description":"补录","amount_cents":100,"product_id":"x"}],"reason":"线下已收款"}`},
	}
	for _, c := range cases {
		f := newManualEntryFixture(t, true)
		f.asAdmin()
		w := f.do(t, "/admin/identity/users/508/manual_invoices", c.body)
		if w.Code != http.StatusUnprocessableEntity {
			t.Fatalf("%s：期望 422，得到 %d（%s）", c.name, w.Code, w.Body.String())
		}
		if f.writer.invoiceCall != 0 {
			t.Fatalf("%s：校验失败时不得写库", c.name)
		}
	}
}

// TestAdminCreateManualInvoiceUnwired 写能力未接入时必须 422 并说明能力缺口。
func TestAdminCreateManualInvoiceUnwired(t *testing.T) {
	f := newManualEntryFixture(t, false)
	f.asAdmin()
	w := f.do(t, "/admin/identity/users/508/manual_invoices", manualInvoiceBody())
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("写能力未接入必须 422，得到 %d（%s）", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "尚未接入") {
		t.Fatalf("必须说明能力缺口：%s", w.Body.String())
	}
}

// ── 服务层细节 ──────────────────────────────────────────────────────────

// TestManualEntryReasonRunes 原因按字符而非字节计数（500 个汉字必须通过）。
func TestManualEntryReasonRunes(t *testing.T) {
	f := newManualEntryFixture(t, true)
	f.asAdmin()
	reason := strings.Repeat("补", maxManualReasonRunes)
	body := `{"items":[{"product_id":"42","quantity":1}],"reason":"` + reason + `"}`
	w := f.do(t, "/admin/identity/users/508/manual_orders", body)
	if w.Code != http.StatusCreated {
		t.Fatalf("500 个汉字的原因应通过，得到 %d（%s）", w.Code, w.Body.String())
	}

	f2 := newManualEntryFixture(t, true)
	f2.asAdmin()
	tooLong := strings.Repeat("补", maxManualReasonRunes+1)
	body2 := `{"items":[{"product_id":"42","quantity":1}],"reason":"` + tooLong + `"}`
	w2 := f2.do(t, "/admin/identity/users/508/manual_orders", body2)
	if w2.Code != http.StatusUnprocessableEntity {
		t.Fatalf("超长原因必须 422，得到 %d（%s）", w2.Code, w2.Body.String())
	}
}

// TestManualEntryOperationIDFromClaims 操作人只从 claims 取（请求体里的同名字段无效）。
func TestManualEntryOperationIDFromClaims(t *testing.T) {
	f := newManualEntryFixture(t, true)
	f.claims = &authz.Claims{Subject: "77", Type: authz.TypAdmin, ID: "jti-a", Issuer: "caiwu"}
	body := `{"items":[{"product_id":"42","quantity":1}],"reason":"线下已收款，补录订单","admin_id":"999"}`
	w := f.do(t, "/admin/identity/users/508/manual_orders", body)
	// 请求体里的未知字段 `admin_id` 会被 DecodeJSON 拒绝（DisallowUnknownFields），
	// 这本身就是「不接受请求体里的操作人」的强保证。
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("未知字段必须 422，得到 %d（%s）", w.Code, w.Body.String())
	}

	f2 := newManualEntryFixture(t, true)
	f2.claims = &authz.Claims{Subject: "77", Type: authz.TypAdmin, ID: "jti-a", Issuer: "caiwu"}
	if w2 := f2.do(t, "/admin/identity/users/508/manual_orders",
		manualOrderBody()); w2.Code != http.StatusCreated {
		t.Fatalf("期望 201，得到 %d（%s）", w2.Code, w2.Body.String())
	}
	if f2.writer.gotOrder.AdminID != 77 {
		t.Fatalf("操作人必须来自 claims.sub，得到 %d", f2.writer.gotOrder.AdminID)
	}
}

// TestManualEntryBadSubject claims.sub 非数字必须 403（不得回退到 0）。
func TestManualEntryBadSubject(t *testing.T) {
	f := newManualEntryFixture(t, true)
	f.claims = &authz.Claims{Subject: "not-a-number", Type: authz.TypAdmin, ID: "jti-a", Issuer: "caiwu"}
	w := f.do(t, "/admin/identity/users/508/manual_orders", manualOrderBody())
	if w.Code != http.StatusForbidden {
		t.Fatalf("非法 subject 必须 403，得到 %d（%s）", w.Code, w.Body.String())
	}
	if got := problemCode(t, w); got != errs.CodeIDNForbidden {
		t.Fatalf("应为 IDN_FORBIDDEN，得到 %s", got)
	}
	if f.writer.orderCalls != 0 {
		t.Fatal("非法 subject 时不得写库")
	}
}

// TestManualEntryZeroClockFallback 未注入时钟时用 time.Now（不得 panic）。
func TestManualEntryZeroClockFallback(t *testing.T) {
	writer := &stubManualWriter{}
	svc, err := NewManualEntryService(ManualEntryServiceDeps{
		Users:  &stubManualUsers{},
		Writer: writer,
	})
	if err != nil {
		t.Fatalf("NewManualEntryService: %v", err)
	}
	if _, cerr := svc.CreateOrder(context.Background(), &ManualOrderInput{
		UserID: 1, AdminID: 2, Reason: "补录订单原因",
		Items:          []ManualOrderItemInput{{ProductID: 1, Quantity: 1}},
		IdempotencyKey: testIdempotencyKey,
	}); cerr != nil {
		t.Fatalf("CreateOrder: %v", cerr)
	}
	// At 由用例层用服务时钟填充后交给写能力（写能力不得自己再取一次时间：
	// 那会让单据时间与幂等记录时间落在不同时刻）。
	if writer.gotOrder.At.IsZero() || time.Since(writer.gotOrder.At) > time.Minute {
		t.Fatalf("At 必须由服务时钟填充：%v", writer.gotOrder.At)
	}
}

// TestManualEntryRepoFailureIsWrapped 仓储故障不得被吞成「会员不存在」。
func TestManualEntryRepoFailureIsWrapped(t *testing.T) {
	base := newHTTPFixture(t, "###00000000000000000000000000000000")
	base.users.getErr = errors.New("db down")
	svc, err := NewManualEntryService(ManualEntryServiceDeps{
		Users: base.users, Writer: &stubManualWriter{},
	})
	if err != nil {
		t.Fatalf("NewManualEntryService: %v", err)
	}
	if _, cerr := svc.CreateOrder(context.Background(), &ManualOrderInput{
		UserID: 508, AdminID: 1, Reason: "补录订单原因",
		Items:          []ManualOrderItemInput{{ProductID: 1, Quantity: 1}},
		IdempotencyKey: testIdempotencyKey,
	}); cerr == nil {
		t.Fatal("仓储故障必须返回错误")
	} else if errs.As(cerr) != nil && errs.As(cerr).Code == errs.CodePLTNotFound {
		t.Fatalf("仓储故障不得映射成 404：%v", cerr)
	}
}

// TestManualEntryMountRoutes 两条路由都必须注册。
func TestManualEntryMountRoutes(t *testing.T) {
	f := newManualEntryFixture(t, true)
	var got []string
	if err := chi.Walk(f.router(), func(method, route string, _ http.Handler,
		_ ...func(http.Handler) http.Handler) error {
		got = append(got, method+" "+route)
		return nil
	}); err != nil {
		t.Fatalf("chi.Walk: %v", err)
	}
	want := []string{
		"POST /admin/identity/users/{id}/manual_orders",
		"POST /admin/identity/users/{id}/manual_invoices",
	}
	for _, w := range want {
		found := false
		for _, g := range got {
			if g == w {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("路由 %q 未注册；实际：%v", w, got)
		}
	}
}
