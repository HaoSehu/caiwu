package billing

// 本批六个端点中四个（下单 / 取消 / 支付 / 支付查询）的**边界状态码**补测。
//
// # 为什么单独一个文件
//
// 批次硬规则要求「每端点四类测试（成功 / 401 / 403 / 404 / 500）」。
// 既有用例已覆盖成功、401、404、409、422，但**漏了 403（claims 主体非法）
// 与 500（存储故障）**两类——而这两类恰好是资金端点最容易被实现成
// 「静默降级」的地方：
//   - claims 解析失败若回退到 0，服务层会把请求当成「系统发起」，
//     等于把匿名请求提权（403 用例就是这条红线的回归）；
//   - 存储故障若被包成业务错误或 404，客户端会放弃重试，
//     一次数据库抖动就变成一次静默的数据丢失。
//
// 放在独立文件而不是改既有用例：既有四个测试文件已被逐条钉死，
// 追加会与并行写者改动同一区域；独立文件只增加用例、不改动任何断言。

import (
	"errors"
	"net/http"
	"testing"

	"caiwu/reconstruction/internal/platform/errs"
)

// ── 下单（clientCreateInvoice）──────────────────────────────────────────

// TestClientExtraCreateInvoiceBadSubjectIs403 claims 主体非法 → 403，不进入定价/幂等。
func TestClientExtraCreateInvoiceBadSubjectIs403(t *testing.T) {
	h, f := createHTTPFixture(t)
	for _, sub := range []string{"", "abc", "0", "  "} {
		t.Run(sub, func(t *testing.T) {
			rec := clientExtraServe(h, http.MethodPost, "/client/billing/invoices",
				`{"items":[{"product_id":"501","quantity":1}]}`,
				httpClientClaims(sub), map[string]string{IdempotencyHeader: createValidKey})
			httpWantProblem(t, rec, http.StatusForbidden, errs.CodeIDNForbidden)
		})
	}
	if f.guard.begins != 0 {
		t.Fatalf("claims 非法不得占用幂等键，实际 %d 次", f.guard.begins)
	}
	if f.pricer.calls != 0 {
		t.Fatalf("claims 非法不得进入定价，实际 %d 次", f.pricer.calls)
	}
}

// TestClientExtraCreateInvoiceStoreFailureIs500 存储故障 → 500（不得伪装成 4xx）。
//
// 用幂等键占用失败模拟「finance_operations 不可用」：那是最常见的存储故障点，
// 且失败必须发生在定价之后（避免误把「商品不存在」的 404 当成用例通过）。
func TestClientExtraCreateInvoiceStoreFailureIs500(t *testing.T) {
	h, f := createHTTPFixture(t)
	f.guard.beginErr = errors.New("db down")

	rec := clientExtraServe(h, http.MethodPost, "/client/billing/invoices",
		`{"items":[{"product_id":"501","quantity":1}]}`,
		httpClientClaims("508"), map[string]string{IdempotencyHeader: createValidKey})
	httpWantProblem(t, rec, http.StatusInternalServerError, errs.CodePLTInternal)
	if f.items.calls != 0 {
		t.Fatalf("幂等键占用失败不得写入明细，实际 %d 次", f.items.calls)
	}
}

// TestClientExtraCreateInvoiceUnknownProductIs404 商品不存在 → 404（透传 CAT_PRODUCT_NOT_FOUND）。
//
// 这条覆盖「业务对象不存在」这一类：它不是 422（参数形状合法），
// 也不是 500（不是服务端故障），客户端据此应停止对同一 product_id 重试。
func TestClientExtraCreateInvoiceUnknownProductIs404(t *testing.T) {
	h, _ := createHTTPFixture(t)
	rec := clientExtraServe(h, http.MethodPost, "/client/billing/invoices",
		`{"items":[{"product_id":"999999","quantity":1}]}`,
		httpClientClaims("508"), map[string]string{IdempotencyHeader: createValidKey})
	httpWantProblem(t, rec, http.StatusNotFound, errs.CodeCATProductNotFound)
}

// ── 取消账单（clientCancelInvoice）──────────────────────────────────────

// TestClientExtraCancelInvoiceBadSubjectIs403 claims 主体非法 → 403。
func TestClientExtraCancelInvoiceBadSubjectIs403(t *testing.T) {
	svc, w, _, _ := newCancelService(t, cancelInvoiceFixture())
	h, err := NewClientExtraHandler(ClientExtraDeps{Base: clientExtraBase(t), InvoiceCancel: svc})
	if err != nil {
		t.Fatalf("NewClientExtraHandler: %v", err)
	}
	for _, sub := range []string{"", "abc", "0", "  "} {
		t.Run(sub, func(t *testing.T) {
			rec := clientExtraServe(h, http.MethodPost, "/client/billing/invoices/1/cancel", "",
				httpClientClaims(sub), nil)
			httpWantProblem(t, rec, http.StatusForbidden, errs.CodeIDNForbidden)
		})
	}
	if w.calls != 0 {
		t.Fatalf("claims 非法不得进入写入路径，实际 %d 次", w.calls)
	}
}

// TestClientExtraCancelInvoiceStoreFailureIs500 写入失败 → 500。
func TestClientExtraCancelInvoiceStoreFailureIs500(t *testing.T) {
	svc, w, _, _ := newCancelService(t, cancelInvoiceFixture())
	w.err = errors.New("db down")
	h, err := NewClientExtraHandler(ClientExtraDeps{Base: clientExtraBase(t), InvoiceCancel: svc})
	if err != nil {
		t.Fatalf("NewClientExtraHandler: %v", err)
	}
	rec := clientExtraServe(h, http.MethodPost, "/client/billing/invoices/1/cancel", "",
		httpClientClaims("508"), nil)
	httpWantProblem(t, rec, http.StatusInternalServerError, errs.CodePLTInternal)
	if w.calls != 1 {
		t.Fatalf("应尝试写入一次（失败后上抛），实际 %d 次", w.calls)
	}
}

// ── 取消订单（clientCancelOrder）────────────────────────────────────────

// TestClientExtraCancelOrderBadSubjectIs403 claims 主体非法 → 403，且不得进入写入路径。
//
// 与账单取消同一红线：`subjectID` 解析失败若回退到 0，服务层会把它当成
// "系统发起"，等于把匿名请求提权到可以取消他人订单。
func TestClientExtraCancelOrderBadSubjectIs403(t *testing.T) {
	svc, w, _, _ := newOrderCancelService(t, pendingOrderFixture())
	h, err := NewClientExtraHandler(ClientExtraDeps{Base: clientExtraBase(t), OrderCancel: svc})
	if err != nil {
		t.Fatalf("NewClientExtraHandler: %v", err)
	}
	for _, sub := range []string{"", "abc", "0", "  "} {
		t.Run(sub, func(t *testing.T) {
			rec := clientExtraServe(h, http.MethodPost, "/client/billing/orders/7/cancel", "",
				httpClientClaims(sub), nil)
			httpWantProblem(t, rec, http.StatusForbidden, errs.CodeIDNForbidden)
		})
	}
	if w.calls != 0 || w.invoiceCxl != 0 {
		t.Fatalf("claims 非法不得进入写入或级联取消（order=%d invoice=%d）", w.calls, w.invoiceCxl)
	}
}

// TestClientExtraCancelOrderPaidIs409 已支付订单 → 409，且不得写入。
//
// 覆盖"非法状态迁移是 409 不是 422"这条铁律：订单参数形状完全合法，
// 只是当前状态不允许取消。
func TestClientExtraCancelOrderPaidIs409(t *testing.T) {
	o := pendingOrderFixture()
	o.Status = OrderPaid
	svc, w, _, _ := newOrderCancelService(t, o)
	h, err := NewClientExtraHandler(ClientExtraDeps{Base: clientExtraBase(t), OrderCancel: svc})
	if err != nil {
		t.Fatalf("NewClientExtraHandler: %v", err)
	}
	rec := clientExtraServe(h, http.MethodPost, "/client/billing/orders/7/cancel", "",
		httpClientClaims("508"), nil)
	httpWantProblem(t, rec, http.StatusConflict, errs.CodeBILOrderStatusInvalid)
	if w.calls != 0 {
		t.Fatal("已支付订单不得被取消")
	}
}

// TestClientExtraCancelOrderMissingIs404 不存在的订单 → 404（与越权同一口径）。
func TestClientExtraCancelOrderMissingIs404(t *testing.T) {
	svc, _, _, _ := newOrderCancelService(t, pendingOrderFixture())
	h, err := NewClientExtraHandler(ClientExtraDeps{Base: clientExtraBase(t), OrderCancel: svc})
	if err != nil {
		t.Fatalf("NewClientExtraHandler: %v", err)
	}
	rec := clientExtraServe(h, http.MethodPost, "/client/billing/orders/999/cancel", "",
		httpClientClaims("508"), nil)
	httpWantProblem(t, rec, http.StatusNotFound, errs.CodePLTNotFound)
}

// TestClientExtraCancelOrderStoreFailureIs500 行锁读故障 → 500（不得伪装成 404）。
//
// 区分两种"查不到"：不存在是 404（客户端可停止重试），
// 存储故障是 500（客户端应重试）。混成一个会把一次数据库抖动变成静默丢单。
func TestClientExtraCancelOrderStoreFailureIs500(t *testing.T) {
	repo := newMemOrders(pendingOrderFixture())
	w := &orderCancelWriter{affected: 1}
	p := &pendingLister{}
	// 构造一个行锁读必然失败的 store（模拟存储故障）。
	svc, err := NewOrderCancelService(
		&cancelOrderStore{memOrders: repo, err: errors.New("db down")},
		w, p, &mpTx{commit: true}, &fakeAuditor{})
	if err != nil {
		t.Fatalf("NewOrderCancelService: %v", err)
	}
	h, herr := NewClientExtraHandler(ClientExtraDeps{Base: clientExtraBase(t), OrderCancel: svc})
	if herr != nil {
		t.Fatalf("NewClientExtraHandler: %v", herr)
	}
	rec := clientExtraServe(h, http.MethodPost, "/client/billing/orders/7/cancel", "",
		httpClientClaims("508"), nil)
	httpWantProblem(t, rec, http.StatusInternalServerError, errs.CodePLTInternal)
	if w.calls != 0 {
		t.Fatal("行锁读失败不得进入写入路径")
	}
}

// ── 支付查询（clientGetInvoicePayment）──────────────────────────────────

// TestClientExtraGetPaymentBadSubjectIs403 claims 主体非法 → 403。
func TestClientExtraGetPaymentBadSubjectIs403(t *testing.T) {
	qsvc, _ := newPayQueryService()
	h, err := NewClientExtraHandler(ClientExtraDeps{Base: clientExtraBase(t), PaymentQuery: qsvc})
	if err != nil {
		t.Fatalf("NewClientExtraHandler: %v", err)
	}
	for _, sub := range []string{"", "abc", "0", "  "} {
		t.Run(sub, func(t *testing.T) {
			rec := clientExtraServe(h, http.MethodGet, "/client/billing/invoices/1/payments/11", "",
				httpClientClaims(sub), nil)
			httpWantProblem(t, rec, http.StatusForbidden, errs.CodeIDNForbidden)
		})
	}
}

// TestClientExtraGetPaymentStoreFailureIs500 存储故障 → 500（不是 404）。
//
// 这条区分了两种「查不到」：不存在是 404（客户端可停止重试），
// 存储故障是 500（客户端应重试）——混成一个会把抖动变成数据丢失。
func TestClientExtraGetPaymentStoreFailureIs500(t *testing.T) {
	qsvc, r := newPayQueryService()
	r.paymentErr = errors.New("db down")
	h, err := NewClientExtraHandler(ClientExtraDeps{Base: clientExtraBase(t), PaymentQuery: qsvc})
	if err != nil {
		t.Fatalf("NewClientExtraHandler: %v", err)
	}
	rec := clientExtraServe(h, http.MethodGet, "/client/billing/invoices/1/payments/11", "",
		httpClientClaims("508"), nil)
	httpWantProblem(t, rec, http.StatusInternalServerError, errs.CodePLTInternal)
}

// ── 发起支付（clientPayInvoice）─────────────────────────────────────────

// TestPayHTTPBadSubjectIs403 claims 主体非法 → 403，且不触达任何支付分支。
func TestPayHTTPBadSubjectIs403(t *testing.T) {
	f := newPayHTTPFixture(t, payInvoices())
	for _, sub := range []string{"", "abc", "0", "  "} {
		t.Run(sub, func(t *testing.T) {
			rec := payServe(f.h, `{"channel":"balance"}`, httpClientClaims(sub), payHeaders())
			httpWantProblem(t, rec, http.StatusForbidden, errs.CodeIDNForbidden)
		})
	}
	if f.balance.calls != 0 || f.mix.calls != 0 {
		t.Fatalf("claims 非法不得进入支付分支（balance=%d mix=%d）", f.balance.calls, f.mix.calls)
	}
}

// TestPayHTTPBalanceStoreFailureIs500 余额侧存储故障 → 500。
//
// 余额不足（业务错误）是 409，由既有用例覆盖；这里覆盖的是**非业务错误**：
// 它不得被包成 4xx（那会让客户端以为「参数错了」而不重试）。
func TestPayHTTPBalanceStoreFailureIs500(t *testing.T) {
	f := newPayHTTPFixture(t, payInvoices())
	f.balance.err = errors.New("finance db down")

	rec := payServe(f.h, `{"channel":"balance"}`, httpClientClaims("508"), payHeaders())
	httpWantProblem(t, rec, http.StatusInternalServerError, errs.CodePLTInternal)
	if f.balance.calls != 1 {
		t.Fatalf("应尝试扣款一次，实际 %d 次", f.balance.calls)
	}
}

// TestPayHTTPMixStoreFailureIs500 混合支付侧存储故障 → 500。
func TestPayHTTPMixStoreFailureIs500(t *testing.T) {
	f := newPayHTTPFixture(t, payInvoices())
	f.mix.err = errors.New("gateway down")

	rec := payServe(f.h,
		`{"channel":"alipay","mix":{"balance_cents":3000,"gateway":"alipay"}}`,
		httpClientClaims("508"), payHeaders())
	httpWantProblem(t, rec, http.StatusInternalServerError, errs.CodePLTInternal)
	if f.mix.calls != 1 {
		t.Fatalf("应尝试一次混合支付，实际 %d 次", f.mix.calls)
	}
}
