package billing

// 客户端计费补全 HTTP 层单测（client_extra_http.go）。
//
// 覆盖的核心风险（每条对应一种真实事故形态）：
//   - 缺幂等键被放行 → 重复下单；
//   - 越权取消他人账单/订单 → 可枚举 + 越权写；
//   - 取消成功的响应形状与契约不符（应 204 无 body）；
//   - 支付查询把 failed 原样暴露（spec 枚举里没有 failed）；
//   - payment_no 缺失（spec 必填）；
//   - 下单响应缺 Location 或返回 200 而不是 201。

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"caiwu/reconstruction/internal/platform/authz"
	"caiwu/reconstruction/internal/platform/errs"
)

// clientExtraServe 在只挂客户端计费补全路由的 router 上执行一次请求。
//
// 不复用 httpServe：那个会挂完整的 client+admin 路由，混入其他路由会让
// 「这条路径独立成立」的断言失去意义。
//
// **两个 Mount 都要挂**：取消订单由独立的 `MountClientOrderCancel` 注册
// （理由见该方法——它需要与 `apiRoutes` 表条目同批落地）。测试 router 必须
// 与生产接线方式一致，否则「路由没挂」这类缺陷在测试里看不见。
func clientExtraServe(h *ClientExtraHandler, method, path, body string,
	c *authz.Claims, headers map[string]string) *httptest.ResponseRecorder {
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
	h.MountClientExtra(r)
	h.MountClientOrderCancel(r)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	return rec
}

// clientExtraBase 构造一个只依赖既有替身的 `*Handler`（用于 claims 解析）。
func clientExtraBase(t *testing.T) *Handler {
	t.Helper()
	orderSvc, err := NewOrderService(newMemOrders())
	if err != nil {
		t.Fatalf("NewOrderService: %v", err)
	}
	invoiceSvc, err := NewInvoiceService(newMemInvoices())
	if err != nil {
		t.Fatalf("NewInvoiceService: %v", err)
	}
	paySvc, err := NewInvoicePaymentService(newMemInvoices(), &fakeBalance{}, &fakeUpdater{},
		&fakeLocks{}, &fakeAuditor{}, &mpTx{commit: true})
	if err != nil {
		t.Fatalf("NewInvoicePaymentService: %v", err)
	}
	wf, err := NewRefundWorkflow(&stubWfRepo{affected: 1}, &stubRefunder{})
	if err != nil {
		t.Fatalf("NewRefundWorkflow: %v", err)
	}
	base, err := NewHandler(Deps{
		Orders: orderSvc, Invoices: invoiceSvc, Payments: paySvc, Refunds: wf,
		ClaimsFrom: func(ctx context.Context) (*authz.Claims, bool) {
			c, ok := ctx.Value(httpClaimsKey{}).(*authz.Claims)
			return c, ok
		},
	})
	if err != nil {
		t.Fatalf("NewHandler: %v", err)
	}
	return base
}

// ── 取消账单 ────────────────────────────────────────────────────────────

func TestClientExtraCancelInvoice204(t *testing.T) {
	svc, _, _, _ := newCancelService(t, cancelInvoiceFixture())
	h, err := NewClientExtraHandler(ClientExtraDeps{Base: clientExtraBase(t), InvoiceCancel: svc})
	if err != nil {
		t.Fatalf("NewClientExtraHandler: %v", err)
	}
	rec := clientExtraServe(h, http.MethodPost, "/client/billing/invoices/1/cancel", "",
		httpClientClaims("508"), nil)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("应 204，实际 %d（%s）", rec.Code, rec.Body.String())
	}
	if rec.Body.Len() != 0 {
		t.Fatalf("204 不得有响应体，实际 %q", rec.Body.String())
	}
}

// TestClientExtraCancelInvoiceForeignIs404 越权统一 404（硬规则：越权 404）。
func TestClientExtraCancelInvoiceForeignIs404(t *testing.T) {
	svc, _, _, _ := newCancelService(t, cancelInvoiceFixture())
	h, err := NewClientExtraHandler(ClientExtraDeps{Base: clientExtraBase(t), InvoiceCancel: svc})
	if err != nil {
		t.Fatalf("NewClientExtraHandler: %v", err)
	}
	rec := clientExtraServe(h, http.MethodPost, "/client/billing/invoices/1/cancel", "",
		httpClientClaims("999"), nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("他人账单应 404，实际 %d（%s）", rec.Code, rec.Body.String())
	}
}

// TestClientExtraCancelInvoicePaidIs409 已支付账单 409 且带业务码。
func TestClientExtraCancelInvoicePaidIs409(t *testing.T) {
	inv := cancelInvoiceFixture()
	inv.Status = InvoicePaid
	svc, _, _, _ := newCancelService(t, inv)
	h, err := NewClientExtraHandler(ClientExtraDeps{Base: clientExtraBase(t), InvoiceCancel: svc})
	if err != nil {
		t.Fatalf("NewClientExtraHandler: %v", err)
	}
	rec := clientExtraServe(h, http.MethodPost, "/client/billing/invoices/1/cancel", "",
		httpClientClaims("508"), nil)
	if rec.Code != http.StatusConflict {
		t.Fatalf("已支付应 409，实际 %d（%s）", rec.Code, rec.Body.String())
	}
	var p errs.Problem
	if jer := json.Unmarshal(rec.Body.Bytes(), &p); jer != nil {
		t.Fatalf("响应必须是 problem+json: %v（body=%s）", jer, rec.Body.String())
	}
	if p.Code != errs.CodeBILInvoiceStatusInvalid {
		t.Fatalf("业务码应为 %s，实际 %s", errs.CodeBILInvoiceStatusInvalid, p.Code)
	}
}

// TestClientExtraCancelInvoiceBadPathID 非正整数路径参数 → 422。
func TestClientExtraCancelInvoiceBadPathID(t *testing.T) {
	svc, _, _, _ := newCancelService(t, cancelInvoiceFixture())
	h, err := NewClientExtraHandler(ClientExtraDeps{Base: clientExtraBase(t), InvoiceCancel: svc})
	if err != nil {
		t.Fatalf("NewClientExtraHandler: %v", err)
	}
	rec := clientExtraServe(h, http.MethodPost, "/client/billing/invoices/abc/cancel", "",
		httpClientClaims("508"), nil)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("非法 ID 应 422，实际 %d（%s）", rec.Code, rec.Body.String())
	}
}

// TestClientExtraCancelInvoiceNoClaims 无 claims → 401。
func TestClientExtraCancelInvoiceNoClaims(t *testing.T) {
	svc, _, _, _ := newCancelService(t, cancelInvoiceFixture())
	h, err := NewClientExtraHandler(ClientExtraDeps{Base: clientExtraBase(t), InvoiceCancel: svc})
	if err != nil {
		t.Fatalf("NewClientExtraHandler: %v", err)
	}
	rec := clientExtraServe(h, http.MethodPost, "/client/billing/invoices/1/cancel", "", nil, nil)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("无 claims 应 401，实际 %d（%s）", rec.Code, rec.Body.String())
	}
}

// ── 取消订单 ────────────────────────────────────────────────────────────

func TestClientExtraCancelOrder204(t *testing.T) {
	svc, _, _, _ := newOrderCancelService(t, pendingOrderFixture())
	h, err := NewClientExtraHandler(ClientExtraDeps{Base: clientExtraBase(t), OrderCancel: svc})
	if err != nil {
		t.Fatalf("NewClientExtraHandler: %v", err)
	}
	rec := clientExtraServe(h, http.MethodPost, "/client/billing/orders/7/cancel", "",
		httpClientClaims("508"), nil)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("应 204，实际 %d（%s）", rec.Code, rec.Body.String())
	}
}

func TestClientExtraCancelOrderForeignIs404(t *testing.T) {
	svc, _, _, _ := newOrderCancelService(t, pendingOrderFixture())
	h, err := NewClientExtraHandler(ClientExtraDeps{Base: clientExtraBase(t), OrderCancel: svc})
	if err != nil {
		t.Fatalf("NewClientExtraHandler: %v", err)
	}
	rec := clientExtraServe(h, http.MethodPost, "/client/billing/orders/7/cancel", "",
		httpClientClaims("999"), nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("他人订单应 404，实际 %d（%s）", rec.Code, rec.Body.String())
	}
}

// TestClientExtraCancelOrderNoClaims 无 claims → 401（与账单取消同一口径）。
//
// 这条必须有：`subjectID` 的「解析失败绝不回退到 0」是资金域的提权边界。
// 三个客户端写端点各自独立挂载，只测其中一个不足以证明其余两个也走了同一个解析。
func TestClientExtraCancelOrderNoClaims(t *testing.T) {
	svc, _, _, _ := newOrderCancelService(t, pendingOrderFixture())
	h, err := NewClientExtraHandler(ClientExtraDeps{Base: clientExtraBase(t), OrderCancel: svc})
	if err != nil {
		t.Fatalf("NewClientExtraHandler: %v", err)
	}
	rec := clientExtraServe(h, http.MethodPost, "/client/billing/orders/7/cancel", "", nil, nil)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("无 claims 应 401，实际 %d（%s）", rec.Code, rec.Body.String())
	}
}

// ── 支付查询 ────────────────────────────────────────────────────────────

// TestClientExtraGetPayment200 返回 spec `Payment` 的必填字段。
func TestClientExtraGetPayment200(t *testing.T) {
	qsvc, _ := newPayQueryService()
	h, err := NewClientExtraHandler(ClientExtraDeps{Base: clientExtraBase(t), PaymentQuery: qsvc})
	if err != nil {
		t.Fatalf("NewClientExtraHandler: %v", err)
	}
	rec := clientExtraServe(h, http.MethodGet, "/client/billing/invoices/1/payments/11", "",
		httpClientClaims("508"), nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("应 200，实际 %d（%s）", rec.Code, rec.Body.String())
	}
	body := httpDecodeData[map[string]any](t, rec)
	for _, field := range []string{"id", "payment_no", "channel", "amount_cents", "status", "created_at"} {
		if _, ok := body[field]; !ok {
			t.Fatalf("缺少 spec 必填字段 %q（body=%s）", field, rec.Body.String())
		}
	}
	// 金额必须是整数（不转字符串/浮点）。
	if _, ok := body["amount_cents"].(float64); !ok {
		t.Fatalf("amount_cents 必须是数字，实际 %T", body["amount_cents"])
	}
}

// TestClientExtraGetPaymentFailedMappedToCancelled spec 枚举里没有 failed。
func TestClientExtraGetPaymentFailedMappedToCancelled(t *testing.T) {
	qsvc, r := newPayQueryService()
	r.payments[11].Status = PaymentFailed
	h, err := NewClientExtraHandler(ClientExtraDeps{Base: clientExtraBase(t), PaymentQuery: qsvc})
	if err != nil {
		t.Fatalf("NewClientExtraHandler: %v", err)
	}
	rec := clientExtraServe(h, http.MethodGet, "/client/billing/invoices/1/payments/11", "",
		httpClientClaims("508"), nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("应 200，实际 %d（%s）", rec.Code, rec.Body.String())
	}
	var body struct {
		Status string `json:"status"`
	}
	body.Status = httpDecodeData[map[string]any](t, rec)["status"].(string)
	if body.Status != string(PaymentCancelled) {
		t.Fatalf("failed 对外应呈现 cancelled（spec 枚举），实际 %q", body.Status)
	}
}

// TestClientExtraGetPaymentForeignIs404 别人的账单 → 404。
func TestClientExtraGetPaymentForeignIs404(t *testing.T) {
	qsvc, _ := newPayQueryService()
	h, err := NewClientExtraHandler(ClientExtraDeps{Base: clientExtraBase(t), PaymentQuery: qsvc})
	if err != nil {
		t.Fatalf("NewClientExtraHandler: %v", err)
	}
	rec := clientExtraServe(h, http.MethodGet, "/client/billing/invoices/1/payments/11", "",
		httpClientClaims("999"), nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("他人账单应 404，实际 %d（%s）", rec.Code, rec.Body.String())
	}
}

// TestClientExtraGetPaymentNoClaims 无 claims → 401。
//
// 读端点同样要测：如果这里退化成「userID=0 就当系统查询」，
// 攻击者凭账单 ID + 支付 ID 就能读到任意用户的支付记录。
func TestClientExtraGetPaymentNoClaims(t *testing.T) {
	qsvc, _ := newPayQueryService()
	h, err := NewClientExtraHandler(ClientExtraDeps{Base: clientExtraBase(t), PaymentQuery: qsvc})
	if err != nil {
		t.Fatalf("NewClientExtraHandler: %v", err)
	}
	rec := clientExtraServe(h, http.MethodGet, "/client/billing/invoices/1/payments/11", "", nil, nil)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("无 claims 应 401，实际 %d（%s）", rec.Code, rec.Body.String())
	}
}

// TestClientExtraGetPaymentBadPaymentID 非法 payment_id → 422 且字段名正确。
func TestClientExtraGetPaymentBadPaymentID(t *testing.T) {
	qsvc, _ := newPayQueryService()
	h, err := NewClientExtraHandler(ClientExtraDeps{Base: clientExtraBase(t), PaymentQuery: qsvc})
	if err != nil {
		t.Fatalf("NewClientExtraHandler: %v", err)
	}
	rec := clientExtraServe(h, http.MethodGet, "/client/billing/invoices/1/payments/0", "",
		httpClientClaims("508"), nil)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("非法 payment_id 应 422，实际 %d（%s）", rec.Code, rec.Body.String())
	}
	var p errs.Problem
	if jer := json.Unmarshal(rec.Body.Bytes(), &p); jer != nil {
		t.Fatalf("解析 problem: %v", jer)
	}
	if len(p.Errors) == 0 || p.Errors[0].Field != "payment_id" {
		t.Fatalf("字段级错误应指向 payment_id，实际 %+v", p.Errors)
	}
}

// ── 下单 ────────────────────────────────────────────────────────────────

// createHTTPFixture 构造带下单用例的 handler。
func createHTTPFixture(t *testing.T) (*ClientExtraHandler, *createFixture) {
	t.Helper()
	f := newCreateFixture(t)
	h, err := NewClientExtraHandler(ClientExtraDeps{
		Base: clientExtraBase(t), CreateInvoice: f.svc,
	})
	if err != nil {
		t.Fatalf("NewClientExtraHandler: %v", err)
	}
	return h, f
}

// TestClientExtraCreateInvoice201 下单成功 201 + Location + 账单体。
func TestClientExtraCreateInvoice201(t *testing.T) {
	h, _ := createHTTPFixture(t)
	body := `{"items":[{"product_id":"501","quantity":2,"billing_cycle":"monthly"}]}`
	rec := clientExtraServe(h, http.MethodPost, "/client/billing/invoices", body,
		httpClientClaims("508"), map[string]string{IdempotencyHeader: createValidKey})
	if rec.Code != http.StatusCreated {
		t.Fatalf("应 201，实际 %d（%s）", rec.Code, rec.Body.String())
	}
	loc := rec.Header().Get("Location")
	if !strings.HasPrefix(loc, "/api/v1/client/billing/invoices/") {
		t.Fatalf("Location 应指向新账单，实际 %q", loc)
	}
	inv := httpDecodeData[invoiceDTO](t, rec)
	if inv.AmountCents != 10000 || inv.PayableCents != 10000 {
		t.Fatalf("金额应为 10000，实际 amount=%d payable=%d", inv.AmountCents, inv.PayableCents)
	}
}

// TestClientExtraCreateInvoiceNoClaims 无 claims → 401，且不进入定价/幂等。
//
// 下单是最危险的匿名入口：若 claims 解析退化成 0，任何人都能以
// 「系统用户」身份建出账单并把券绑定到别人的账户上。
func TestClientExtraCreateInvoiceNoClaims(t *testing.T) {
	h, f := createHTTPFixture(t)
	body := `{"items":[{"product_id":"501","quantity":1}]}`
	rec := clientExtraServe(h, http.MethodPost, "/client/billing/invoices", body, nil,
		map[string]string{IdempotencyHeader: createValidKey})
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("无 claims 应 401，实际 %d（%s）", rec.Code, rec.Body.String())
	}
	if f.pricer.calls != 0 || f.guard.begins != 0 {
		t.Fatal("无 claims 不得进入定价或占用幂等键")
	}
}

// TestClientExtraCreateInvoiceMissingKeyIs422 缺幂等键 → 422 且不进入定价。
func TestClientExtraCreateInvoiceMissingKeyIs422(t *testing.T) {
	h, f := createHTTPFixture(t)
	body := `{"items":[{"product_id":"501","quantity":1}]}`
	rec := clientExtraServe(h, http.MethodPost, "/client/billing/invoices", body,
		httpClientClaims("508"), nil)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("应 422，实际 %d（%s）", rec.Code, rec.Body.String())
	}
	var p errs.Problem
	if jer := json.Unmarshal(rec.Body.Bytes(), &p); jer != nil {
		t.Fatalf("解析 problem: %v", jer)
	}
	if p.Code != errs.CodePLTIdempotencyKeyInvalid {
		t.Fatalf("业务码应为 PLT_IDEMPOTENCY_KEY_INVALID，实际 %q", p.Code)
	}
	if f.pricer.calls != 0 || f.guard.begins != 0 {
		t.Fatal("缺幂等键不得进入定价或占用幂等键")
	}
}

// TestClientExtraCreateInvoiceBodyValidation 请求体形状错误的字段级断言。
func TestClientExtraCreateInvoiceBodyValidation(t *testing.T) {
	cases := []struct {
		name  string
		body  string
		field string
	}{
		{"空 items", `{"items":[]}`, "items"},
		{"items 缺失", `{}`, "items"},
		{"product_id 非数字", `{"items":[{"product_id":"abc","quantity":1}]}`, "items[0].product_id"},
		{"product_id 为 0", `{"items":[{"product_id":"0","quantity":1}]}`, "items[0].product_id"},
		{"quantity 为 0", `{"items":[{"product_id":"501","quantity":0}]}`, "items[0].quantity"},
		{"quantity 为负", `{"items":[{"product_id":"501","quantity":-1}]}`, "items[0].quantity"},
		// config 必须是 JSON **对象**：`5` 能被 encoding/json 解进 RawMessage，
		// 但它在语义上不是「配置」，落进快照会变成一个无法解释的标量。
		{"config 非对象", `{"items":[{"product_id":"501","quantity":1,"config":5}]}`, "items[0].config"},
		{"券 ID 非法", `{"items":[{"product_id":"501","quantity":1}],"user_coupon_id":"x"}`, "user_coupon_id"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			h, f := createHTTPFixture(t)
			rec := clientExtraServe(h, http.MethodPost, "/client/billing/invoices", c.body,
				httpClientClaims("508"), map[string]string{IdempotencyHeader: createValidKey})
			if rec.Code != http.StatusUnprocessableEntity {
				t.Fatalf("应 422，实际 %d（%s）", rec.Code, rec.Body.String())
			}
			var p errs.Problem
			if jer := json.Unmarshal(rec.Body.Bytes(), &p); jer != nil {
				t.Fatalf("解析 problem: %v（body=%s）", jer, rec.Body.String())
			}
			if len(p.Errors) == 0 {
				t.Fatalf("422 必须带字段级错误（body=%s）", rec.Body.String())
			}
			if p.Errors[0].Field != c.field {
				t.Fatalf("字段级错误应指向 %q，实际 %+v", c.field, p.Errors)
			}
			if f.pricer.calls != 0 {
				t.Fatal("形状非法时不得进入定价")
			}
		})
	}
}

// TestClientExtraCreateInvoiceUnknownFieldRejected 未知字段必须拒绝（防静默忽略）。
func TestClientExtraCreateInvoiceUnknownFieldRejected(t *testing.T) {
	h, _ := createHTTPFixture(t)
	body := `{"items":[{"product_id":"501","quantity":1}],"amount_cents":1}`
	rec := clientExtraServe(h, http.MethodPost, "/client/billing/invoices", body,
		httpClientClaims("508"), map[string]string{IdempotencyHeader: createValidKey})
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("未知字段应 422，实际 %d（%s）", rec.Code, rec.Body.String())
	}
}

// ── 挂载 ────────────────────────────────────────────────────────────────

// TestClientExtraMountSkipsNilUsecases 未接的用例不注册路由（交由 verifyRouteTable 在启动期暴露）。
func TestClientExtraMountSkipsNilUsecases(t *testing.T) {
	h, err := NewClientExtraHandler(ClientExtraDeps{Base: clientExtraBase(t)})
	if err != nil {
		t.Fatalf("NewClientExtraHandler: %v", err)
	}
	r := chi.NewRouter()
	h.MountClientExtra(r)
	h.MountClientOrderCancel(r)
	var routes []string
	if werr := chi.Walk(r, func(method, route string, _ http.Handler,
		_ ...func(http.Handler) http.Handler) error {
		routes = append(routes, method+" "+route)
		return nil
	}); werr != nil {
		t.Fatalf("chi.Walk: %v", werr)
	}
	if len(routes) != 0 {
		t.Fatalf("所有用例为 nil 时不应注册任何路由，实际 %v", routes)
	}
}

// TestClientOrderCancelIsSeparateMount 取消订单必须由独立的 Mount 注册。
//
// # 为什么这条用例重要
//
// 路由的注册必须与 `cmd/api/routes.go` 的 `apiRoutes` 条目**同批**出现，
// 否则 `verifyRouteTable` 在装配期 panic（整个服务起不来）。而本批不允许改
// 那张表，所以 `orders/{id}/cancel` 不能写进 `MountClientExtra`——否则协调者
// 接线前服务就已经站不起来（同 Mount 的另外三条已在表中，不能一起挪走）。
//
// 与 ticket 的 `TestReopenRoutesAreSeparateMounts` 同一先例。任何人把这条挪回
// `MountClientExtra`，本用例第一条断言即变红，而不是等到线上启动 panic。
func TestClientOrderCancelIsSeparateMount(t *testing.T) {
	svc, _, _, _ := newOrderCancelService(t, pendingOrderFixture())
	h, err := NewClientExtraHandler(ClientExtraDeps{Base: clientExtraBase(t), OrderCancel: svc})
	if err != nil {
		t.Fatalf("NewClientExtraHandler: %v", err)
	}

	// 只挂 MountClientExtra：取消订单不得出现在路由表里。
	withoutExtra := chi.NewRouter()
	h.MountClientExtra(withoutExtra)
	rec := httptest.NewRecorder()
	withoutExtra.ServeHTTP(rec, httptest.NewRequest(
		http.MethodPost, "/client/billing/orders/7/cancel", http.NoBody))
	if rec.Code != http.StatusNotFound && rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("只挂 MountClientExtra 时取消订单不应可达（实际 %d）——"+
			"请把它移回 MountClientOrderCancel", rec.Code)
	}

	// 挂上独立 Mount 后：路由存在（用无 claims 请求验证它不再是 404）。
	withCancel := chi.NewRouter()
	h.MountClientExtra(withCancel)
	h.MountClientOrderCancel(withCancel)
	rec = httptest.NewRecorder()
	withCancel.ServeHTTP(rec, httptest.NewRequest(
		http.MethodPost, "/client/billing/orders/7/cancel", http.NoBody))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("挂载后应命中断言 401，实际 %d（%s）", rec.Code, rec.Body.String())
	}

	// OrderCancel 为 nil 时连独立 Mount 也不注册：缺口交由 verifyRouteTable 暴露。
	nilSvc, nerr := NewClientExtraHandler(ClientExtraDeps{Base: clientExtraBase(t)})
	if nerr != nil {
		t.Fatalf("NewClientExtraHandler: %v", nerr)
	}
	empty := chi.NewRouter()
	nilSvc.MountClientOrderCancel(empty)
	rec = httptest.NewRecorder()
	empty.ServeHTTP(rec, httptest.NewRequest(
		http.MethodPost, "/client/billing/orders/7/cancel", http.NoBody))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("用例为 nil 时不应注册路由，实际 %d", rec.Code)
	}
}

func TestNewClientExtraHandlerRequiresBase(t *testing.T) {
	if _, err := NewClientExtraHandler(ClientExtraDeps{}); err == nil {
		t.Fatal("Base 为 nil 必须拒绝构造")
	}
}

// 保持 time 引用。
var _ = time.Now
