package billing

// 开放 API 账单投影测试。
//
// 两类断言最重要：
//   1. **响应里不得出现内部字段**（user_id / requires_refund / fulfillment_pending
//      / refund_cents / origin_invoice_id / product_id / billing_cycle / quantity）——
//      它们要么是内部运营状态，要么是 spec 未定义的；
//   2. **越权与不存在同响应**（都是 404「账单不存在」），否则账单 ID 可枚举。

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

	"caiwu/reconstruction/internal/platform/apauth"
	"caiwu/reconstruction/internal/platform/httpx"
)

// fakeInvoiceRepo 是 InvoiceRepository 的最小替身。
//
// 必须实现**全部**接口方法（含本测试不用的 CountByUser / ListByOrder /
// ListRequiringRefund）：少一个就编译不过，这是接口作为契约的价值。
type fakeInvoiceRepo struct {
	byID   map[uint64]*Invoice
	byUser map[uint64][]Invoice
	err    error
}

func (f *fakeInvoiceRepo) Get(_ context.Context, id uint64) (*Invoice, error) {
	if f.err != nil {
		return nil, f.err
	}
	inv, ok := f.byID[id]
	if !ok {
		return nil, ErrInvoiceNotFound
	}
	return inv, nil
}

func (f *fakeInvoiceRepo) ListByUser(_ context.Context, userID uint64, _ string, _ bool, _, _ int32) ([]Invoice, error) {
	if f.err != nil {
		return nil, f.err
	}
	return f.byUser[userID], nil
}

func (f *fakeInvoiceRepo) CountByUser(_ context.Context, userID uint64) (int64, error) {
	if f.err != nil {
		return 0, f.err
	}
	return int64(len(f.byUser[userID])), nil
}

func (f *fakeInvoiceRepo) ListByOrder(_ context.Context, _ uint64) ([]Invoice, error) {
	if f.err != nil {
		return nil, f.err
	}
	return nil, nil
}

func (f *fakeInvoiceRepo) ListRequiringRefund(_ context.Context, _ int32) ([]Invoice, error) {
	if f.err != nil {
		return nil, f.err
	}
	return nil, nil
}

// openTestInvoice 构造一条含全部内部字段的账单，用来验证裁剪。
func openTestInvoice(id, userID uint64) Invoice {
	orderID := uint64(9001)
	productID := uint64(301)
	originID := uint64(7001)
	due := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	paid := time.Date(2026, 11, 20, 8, 30, 0, 0, time.UTC)
	state := RefundStateNone
	return Invoice{
		ID:                  id,
		InvoiceNo:           "INV-2026-0001",
		UserID:              userID,
		OrderID:             &orderID,
		OriginInvoiceID:     &originID,
		ProductID:           &productID,
		Type:                "renew",
		Status:              InvoiceUnpaid,
		Currency:            "CNY",
		BillingCycle:        "monthly",
		Quantity:            2,
		AmountCents:         10000,
		DiscountCents:       500,
		MemberDiscountCents: 300,
		PayableCents:        9200,
		PaidCents:           0,
		RefundCents:         0,
		DueAt:               &due,
		PaidAt:              &paid,
		FulfillmentPending:  true,
		RequiresRefund:      true,
		RequiresRefundState: state,
		CreatedAt:           time.Date(2026, 11, 1, 3, 0, 0, 0, time.UTC),
		UpdatedAt:           time.Date(2026, 11, 2, 3, 0, 0, 0, time.UTC),
	}
}

// newOpenTestHandler 构造一个只依赖替身的 handler 与路由。
func newOpenTestHandler(t *testing.T, repo *fakeInvoiceRepo) (*OpenBillingHandler, chi.Router) {
	t.Helper()
	svc, err := NewInvoiceService(repo)
	if err != nil {
		t.Fatalf("构造 InvoiceService 失败: %v", err)
	}
	h, err := NewOpenBillingHandler(svc)
	if err != nil {
		t.Fatalf("构造 handler 失败: %v", err)
	}
	r := chi.NewRouter()
	h.MountOpen(r)
	return h, r
}

// doOpen 在请求里注入开放 API 身份后发请求。
func doOpen(r chi.Router, method, path string, userID uint64) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, nil)
	ctx := apauth.WithOpenIdentity(req.Context(), apauth.OpenIdentity{UserID: userID})
	req = req.WithContext(ctx)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	return rec
}

// ── 主路径 ────────────────────────────────────────────────────────

// TestOpenListInvoicesTrimsInternalFields 列表响应不得含内部字段。
func TestOpenListInvoicesTrimsInternalFields(t *testing.T) {
	repo := &fakeInvoiceRepo{byUser: map[uint64][]Invoice{
		508: {openTestInvoice(1, 508), openTestInvoice(2, 508)},
	}}
	_, r := newOpenTestHandler(t, repo)

	rec := doOpen(r, http.MethodGet, "/open/invoices", 508)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d：%s", rec.Code, rec.Body.String())
	}

	body := rec.Body.String()
	forbidden := []string{
		"user_id", "requires_refund", "fulfillment_pending",
		"refund_cents", "origin_invoice_id", "product_id",
		"billing_cycle", "quantity", "updated_at", "partially_paid",
	}
	for _, f := range forbidden {
		if strings.Contains(body, f) {
			t.Errorf("响应含内部字段 %q：%s", f, body)
		}
	}

	// 必须含的字段
	for _, want := range []string{"invoice_no", "payable_cents", "paid_cents", "created_at"} {
		if !strings.Contains(body, want) {
			t.Errorf("响应缺字段 %q：%s", want, body)
		}
	}
}

// TestOpenListInvoicesOnlyReturnsOwn 只返回归属用户的账单。
func TestOpenListInvoicesOnlyReturnsOwn(t *testing.T) {
	repo := &fakeInvoiceRepo{byUser: map[uint64][]Invoice{
		508: {openTestInvoice(1, 508)},
		509: {openTestInvoice(2, 509), openTestInvoice(3, 509)},
	}}
	_, r := newOpenTestHandler(t, repo)

	rec := doOpen(r, http.MethodGet, "/open/invoices", 508)
	var resp struct {
		Data httpx.PageData[OpenInvoiceView] `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("解析失败: %v", err)
	}
	if len(resp.Data.List) != 1 {
		t.Fatalf("只应返回 1 条（自己的），实际 %d", len(resp.Data.List))
	}
	if resp.Data.List[0].ID != "1" {
		t.Fatalf("返回了错误的账单: %+v", resp.Data.List[0])
	}
}

// TestOpenGetInvoiceTrimsInternalFields 详情响应同样不得含内部字段。
func TestOpenGetInvoiceTrimsInternalFields(t *testing.T) {
	inv := openTestInvoice(1, 508)
	repo := &fakeInvoiceRepo{byID: map[uint64]*Invoice{1: &inv}}
	_, r := newOpenTestHandler(t, repo)

	rec := doOpen(r, http.MethodGet, "/open/invoices/1", 508)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d：%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	for _, f := range []string{"user_id", "requires_refund", "fulfillment_pending", "refund_cents"} {
		if strings.Contains(body, f) {
			t.Errorf("详情含内部字段 %q：%s", f, body)
		}
	}
}

// TestOpenGetInvoiceCrossTenantIs404 他人账单返回 404（不是 403）。
//
// 403 会告诉调用方「这个 id 存在，只是不属于你」——账单 ID 就成了可枚举的。
func TestOpenGetInvoiceCrossTenantIs404(t *testing.T) {
	inv := openTestInvoice(1, 509) // 属于 509
	repo := &fakeInvoiceRepo{byID: map[uint64]*Invoice{1: &inv}}
	_, r := newOpenTestHandler(t, repo)

	rec := doOpen(r, http.MethodGet, "/open/invoices/1", 508) // 以 508 身份访问
	if rec.Code != http.StatusNotFound {
		t.Fatalf("越权应 404，实际 %d：%s", rec.Code, rec.Body.String())
	}
}

// TestOpenGetInvoiceMissingIs404 不存在与越权同响应。
func TestOpenGetInvoiceMissingIs404(t *testing.T) {
	repo := &fakeInvoiceRepo{byID: map[uint64]*Invoice{}}
	_, r := newOpenTestHandler(t, repo)

	missing := doOpen(r, http.MethodGet, "/open/invoices/999", 508)

	crossInv := openTestInvoice(1, 509)
	repo2 := &fakeInvoiceRepo{byID: map[uint64]*Invoice{1: &crossInv}}
	_, r2 := newOpenTestHandler(t, repo2)
	cross := doOpen(r2, http.MethodGet, "/open/invoices/1", 508)

	if missing.Code != cross.Code {
		t.Fatalf("不存在(%d) 与越权(%d) 状态码必须一致", missing.Code, cross.Code)
	}
	// 响应体除 instance 字段（含路径）外必须一致
	if stripInstance(missing.Body.String()) != stripInstance(cross.Body.String()) {
		t.Fatalf("不存在与越权的响应体必须一致\n不存在: %s\n越权:   %s",
			missing.Body.String(), cross.Body.String())
	}
}

// TestOpenGetInvoiceInvalidIDIs404 非法 id 也返回 404 而非 422。
//
// 422 会泄露「路径模式存在但参数格式有要求」，而 404 与不存在不可区分。
func TestOpenGetInvoiceInvalidIDIs404(t *testing.T) {
	repo := &fakeInvoiceRepo{byID: map[uint64]*Invoice{}}
	_, r := newOpenTestHandler(t, repo)

	for _, bad := range []string{"abc", "0", "-1", "1.5"} {
		rec := doOpen(r, http.MethodGet, "/open/invoices/"+bad, 508)
		if rec.Code != http.StatusNotFound {
			t.Errorf("非法 id %q 应 404，实际 %d", bad, rec.Code)
		}
	}
}

// TestOpenMissingIdentityIs500 缺身份是装配错误，返回 500 而非 401。
//
// 已通过鉴权的请求不该再因「没有身份」被拒——那会掩盖中间件没挂上的装配问题。
func TestOpenMissingIdentityIs500(t *testing.T) {
	repo := &fakeInvoiceRepo{byUser: map[uint64][]Invoice{}}
	_, r := newOpenTestHandler(t, repo)

	req := httptest.NewRequest(http.MethodGet, "/open/invoices", nil)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req) // 不注入身份

	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("缺身份应 500，实际 %d：%s", rec.Code, rec.Body.String())
	}
}

// TestOpenRepoErrorNotZero 仓储故障不得返回空列表或零值。
func TestOpenRepoErrorNotZero(t *testing.T) {
	repo := &fakeInvoiceRepo{err: errors.New("db down")}
	_, r := newOpenTestHandler(t, repo)

	rec := doOpen(r, http.MethodGet, "/open/invoices", 508)
	if rec.Code == http.StatusOK {
		t.Fatal("仓储故障不得返回 200 空列表")
	}

	rec2 := doOpen(r, http.MethodGet, "/open/invoices/1", 508)
	if rec2.Code == http.StatusOK {
		t.Fatal("仓储故障不得返回 200")
	}
}

// TestNewOpenBillingHandlerRejectsNil nil 依赖必须拒绝构造。
func TestNewOpenBillingHandlerRejectsNil(t *testing.T) {
	if _, err := NewOpenBillingHandler(nil); err == nil {
		t.Fatal("nil InvoiceService 必须构造失败")
	}
}

// TestOpenInvoiceSortFieldsSameAsClient 开放端与 client 端共用同一组排序字段。
//
// 放宽会让第三方能按 admin 才该用的字段排序，间接探测数据分布。
func TestOpenInvoiceSortFieldsSameAsClient(t *testing.T) {
	if len(openInvoiceSortFields) != len(invoiceSortFields) {
		t.Fatalf("排序字段数量不一致: open=%d client=%d",
			len(openInvoiceSortFields), len(invoiceSortFields))
	}
	for k := range invoiceSortFields {
		if !openInvoiceSortFields[k] {
			t.Errorf("open 端缺排序字段 %q", k)
		}
	}
}

// ── 辅助 ──────────────────────────────────────────────────────────

// stripInstance 去掉 problem+json 里的 instance 字段（含请求路径，本就不同）。
func stripInstance(body string) string {
	var m map[string]any
	if err := json.Unmarshal([]byte(body), &m); err != nil {
		return body
	}
	delete(m, "instance")
	delete(m, "request_id")
	out, _ := json.Marshal(m)
	return string(out)
}
