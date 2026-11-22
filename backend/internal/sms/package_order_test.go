package sms

// 购买资源包（`POST /client/sms/packages/orders`）的领域层与 HTTP 层单测。
//
// 重点不在「能不能返回 201」，而在几条最容易出事的边界：
//
//  1. **没有下单链路时必须 501，绝不能伪造账单**。伪造的代价是客户端拿到
//     一个不存在的 invoice_id 去支付：用户被告知「下单成功」，支付链路却
//     以「账单不存在」失败。
//  2. **参数错误必须先于 501**：客户端应先看到「你的参数错了」，而不是
//     「能力没接入」——后者会让人误以为改参数就能用。
//  3. **金额只由服务端算**：份数 × 每份售价（分），含溢出检查。契约的
//     请求体里没有金额字段，信任任何客户端金额都是改价攻击。
//  4. **sku_id 严格解析**：`"5abc"` 不得被截断成 5（那会按另一个规格的
//     价格下单）。
//  5. **未注入 placer 时不得阻止构造**（它是可选能力）；但缺仓储必须
//     拒绝构造（无法校验 SKU）。
//  6. **响应 DTO 只含契约字段**：billing 的 user_id / refund_cents /
//     requires_refund_state 等一个都不下发。
//
// 测试用内存替身而不是 sqlmock：本文件验证领域与传输语义，
// 适配器 ↔ database/sql 的接缝由 `cmd/adapter` 的用例钉死。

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
	"caiwu/reconstruction/internal/platform/idempotency"
)

const (
	// testOrderSKUID 是一个上架规格的主键。
	testOrderSKUID uint64 = 41
	// testOrderKey 是合法幂等键（16..128 位字母数字下划线连字符）。
	testOrderKey = "order-key-0123456789"
)

// orderTestNow 是账单 created_at 的固定值（消除时钟抖动）。
var orderTestNow = time.Date(2026, 11, 22, 9, 30, 0, 0, time.UTC)

// fakePlacer 是 PackageOrderPlacer 的内存替身。
//
// 它只记录收到的请求并回放预设结果——**不模拟 billing**：本层要验证的是
// 「sms 把什么交给了跨域实现」，账单的生成语义归 billing 自己的用例。
type fakePlacer struct {
	got        *PackageOrderRequest
	calls      int
	invoice    *PackageOrderInvoice
	replayed   bool
	err        error
	zeroIDInv  bool
	zeroTimeIn bool
}

func (f *fakePlacer) PlacePackageOrder(_ context.Context, in PackageOrderRequest) (*PackageOrderInvoice, bool, error) {
	f.calls++
	cp := in
	f.got = &cp
	if f.err != nil {
		return nil, false, f.err
	}
	if f.zeroIDInv {
		inv := *f.invoice
		inv.ID = 0
		return &inv, f.replayed, nil
	}
	if f.zeroTimeIn {
		inv := *f.invoice
		inv.CreatedAt = time.Time{}
		return &inv, f.replayed, nil
	}
	inv := *f.invoice
	return &inv, f.replayed, nil
}

// newSellableRepo 返回一个只有上架规格的货架仓储。
func newSellableRepo() *memPackRepo {
	return &memPackRepo{skus: []PackageSKU{
		{ID: testOrderSKUID, Name: "1000 条包", Messages: 1000,
			PriceCents: 4500, ValidityDays: 365, Enabled: true},
		// 第二个规格只为确认「按 ID 命中」而不是「取第一个」。
		{ID: testOrderSKUID + 1, Name: "5000 条包", Messages: 5000,
			PriceCents: 20000, ValidityDays: 365, Enabled: true},
	}}
}

// sampleInvoice 返回一张形状合法的账单。
func sampleInvoice() *PackageOrderInvoice {
	return &PackageOrderInvoice{
		ID:                  8801,
		InvoiceNo:           "INV202611220001",
		Type:                "new",
		Status:              "unpaid",
		Currency:            "CNY",
		AmountCents:         9000,
		DiscountCents:       0,
		MemberDiscountCents: 0,
		PayableCents:        9000,
		PaidCents:           0,
		Items: []PackageOrderInvoiceItem{{
			Description: "短信资源包 1000 条 × 2",
			AmountCents: 9000,
		}},
		CreatedAt: orderTestNow,
	}
}

// mustOrderService 构造服务（缺仓储时直接失败）。
func mustOrderService(t *testing.T, repo ResourcePackRepository, placer PackageOrderPlacer) *PackageOrderService {
	t.Helper()
	svc, err := NewPackageOrderService(repo, placer)
	if err != nil {
		t.Fatalf("NewPackageOrderService: %v", err)
	}
	return svc
}

// ─────────────────────────────────────────────────────────────
// 构造与 fail-closed
// ─────────────────────────────────────────────────────────────

// TestNewPackageOrderServiceRejectsNilRepo 缺仓储必须拒绝构造。
func TestNewPackageOrderServiceRejectsNilRepo(t *testing.T) {
	if _, err := NewPackageOrderService(nil, &fakePlacer{}); err == nil {
		t.Fatal("nil 仓储必须拒绝构造（无法校验 SKU 与售价）")
	}
}

// TestNewPackageOrderServiceAllowsNilPlacer placer 可为 nil（= 本部署无下单链路）。
func TestNewPackageOrderServiceAllowsNilPlacer(t *testing.T) {
	if _, err := NewPackageOrderService(newSellableRepo(), nil); err != nil {
		t.Fatalf("nil placer 应允许构造（501 在调用期给出）: %v", err)
	}
}

// TestNewPackageOrderHandlerRejectsNilDeps 任一依赖缺失都拒绝构造。
func TestNewPackageOrderHandlerRejectsNilDeps(t *testing.T) {
	svc := mustOrderService(t, newSellableRepo(), &fakePlacer{})
	if _, err := NewPackageOrderHandler(PackageOrderDeps{Orders: svc}); err == nil {
		t.Fatal("缺 ClaimsFrom 必须拒绝构造")
	}
	if _, err := NewPackageOrderHandler(PackageOrderDeps{ClaimsFrom: stubClaimsFrom}); err == nil {
		t.Fatal("缺 Orders 必须拒绝构造")
	}
	if _, err := NewPackageOrderHandler(PackageOrderDeps{}); err == nil {
		t.Fatal("空依赖必须拒绝构造")
	}
}

// ─────────────────────────────────────────────────────────────
// 服务层：501 与参数校验的先后
// ─────────────────────────────────────────────────────────────

// TestCreateWithoutPlacerIs501 参数合法但无下单链路 → 501 + 哨兵 cause。
func TestCreateWithoutPlacerIs501(t *testing.T) {
	svc := mustOrderService(t, newSellableRepo(), nil)
	_, _, err := svc.Create(context.Background(), testUserID, PackageOrderInput{
		SKUID:          "41",
		Quantity:       2,
		IdempotencyKey: testOrderKey,
	})
	e := errs.As(err)
	if e == nil {
		t.Fatalf("必须返回 *errs.Error，实际 %v", err)
	}
	if e.Code != errs.CodePLTNotImplemented || errs.Status(e.Code) != http.StatusNotImplemented {
		t.Fatalf("期望 501 PLT_NOT_IMPLEMENTED，实际 %s/%d", e.Code, errs.Status(e.Code))
	}
	if !errors.Is(err, ErrPackageOrderNotWired) {
		t.Fatal("501 必须把 ErrPackageOrderNotWired 挂为 cause，便于装配层识别")
	}
	if e.Detail == "" {
		t.Fatal("501 的 detail 必须写清缺什么（运维与前端都要读）")
	}
	if !strings.Contains(e.Detail, "本请求未做任何修改") {
		t.Fatalf("501 必须声明未做修改，避免客户端误判后重复提交：%s", e.Detail)
	}
}

// TestCreateValidatesBefore501 参数错误必须先于 501。
//
// 若把 501 判在参数校验之前，客户端会误以为「参数改对就能用」。
func TestCreateValidatesBefore501(t *testing.T) {
	svc := mustOrderService(t, newSellableRepo(), nil)
	cases := []struct {
		name string
		in   PackageOrderInput
		why  string
	}{
		{"缺幂等键", PackageOrderInput{SKUID: "41", Quantity: 1},
			"资金类写操作必须带键"},
		{"键太短", PackageOrderInput{SKUID: "41", Quantity: 1, IdempotencyKey: "short"},
			"键格式非法的拒绝先于 501"},
		{"数量为 0", PackageOrderInput{SKUID: "41", Quantity: 0, IdempotencyKey: testOrderKey},
			"quantity 下界 1"},
		{"数量超上限", PackageOrderInput{SKUID: "41", Quantity: 101, IdempotencyKey: testOrderKey},
			"quantity 上界 100"},
		{"sku 为空", PackageOrderInput{SKUID: "  ", Quantity: 1, IdempotencyKey: testOrderKey},
			"sku_id 必填"},
		{"sku 非数字", PackageOrderInput{SKUID: "abc", Quantity: 1, IdempotencyKey: testOrderKey},
			"sku_id 必须是正整数"},
		{"sku 截断", PackageOrderInput{SKUID: "41abc", Quantity: 1, IdempotencyKey: testOrderKey},
			"严格解析：不得把 41abc 截断成 41"},
		{"sku 不存在", PackageOrderInput{SKUID: "999999", Quantity: 1, IdempotencyKey: testOrderKey},
			"规格不存在或已下架 → 422"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, _, err := svc.Create(context.Background(), testUserID, c.in)
			e := errs.As(err)
			if e == nil {
				t.Fatalf("%s：必须返回 *errs.Error，实际 %v", c.why, err)
			}
			if e.Code == errs.CodePLTNotImplemented {
				t.Fatalf("%s：参数错误不得被 501 掩盖（detail=%s）", c.why, e.Detail)
			}
		})
	}
}

// TestCreateZeroUserIs422 用户 0 直接拒绝（不得命中平台预留行）。
func TestCreateZeroUserIs422(t *testing.T) {
	svc := mustOrderService(t, newSellableRepo(), &fakePlacer{invoice: sampleInvoice()})
	_, _, err := svc.Create(context.Background(), 0, PackageOrderInput{
		SKUID: "41", Quantity: 1, IdempotencyKey: testOrderKey,
	})
	if e := errs.As(err); e == nil || e.Code != errs.CodePLTValidationFailed {
		t.Fatalf("userID=0 必须 422，实际 %v", err)
	}
}

// ─────────────────────────────────────────────────────────────
// 服务层：金额与委托内容
// ─────────────────────────────────────────────────────────────

// TestCreateComputesAmountServerSide 金额 = 份数 × 每份售价（分），由服务端算。
func TestCreateComputesAmountServerSide(t *testing.T) {
	placer := &fakePlacer{invoice: sampleInvoice()}
	svc := mustOrderService(t, newSellableRepo(), placer)

	_, _, err := svc.Create(context.Background(), testUserID, PackageOrderInput{
		SKUID: "41", Quantity: 2, IdempotencyKey: testOrderKey,
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if placer.got == nil {
		t.Fatal("必须调用 placer")
	}
	if placer.got.AmountCents != 9000 {
		t.Fatalf("金额必须是 2 × 4500 = 9000 分，实际 %d", placer.got.AmountCents)
	}
	if placer.got.SKU.ID != testOrderSKUID || placer.got.SKU.PriceCents != 4500 {
		t.Fatalf("必须委托下单瞬间的 SKU 快照，实际 %+v", placer.got.SKU)
	}
	if placer.got.Quantity != 2 {
		t.Fatalf("份数必须原样传递（不是条数），实际 %d", placer.got.Quantity)
	}
	if placer.got.UserID != testUserID {
		t.Fatalf("用户必须来自调用方（claims），实际 %d", placer.got.UserID)
	}
	if placer.got.IdempotencyKey != testOrderKey {
		t.Fatal("幂等键必须原样交给 billing 的幂等守卫")
	}
}

// TestCreatePicksRightSKU 按主键命中，不取第一个上架规格。
func TestCreatePicksRightSKU(t *testing.T) {
	placer := &fakePlacer{invoice: sampleInvoice()}
	svc := mustOrderService(t, newSellableRepo(), placer)

	skuID := testOrderSKUID + 1
	if _, _, err := svc.Create(context.Background(), testUserID, PackageOrderInput{
		SKUID: packageFormatID(skuID), Quantity: 1, IdempotencyKey: testOrderKey,
	}); err != nil {
		t.Fatalf("Create: %v", err)
	}
	if placer.got.SKU.ID != skuID || placer.got.AmountCents != 20000 {
		t.Fatalf("必须命中 sku %d 且金额 20000 分，实际 %+v amount=%d",
			skuID, placer.got.SKU, placer.got.AmountCents)
	}
}

// TestCreatePassesCouponThrough 券 ID 原样交给 billing（归属与可用性由它校验）。
func TestCreatePassesCouponThrough(t *testing.T) {
	placer := &fakePlacer{invoice: sampleInvoice()}
	svc := mustOrderService(t, newSellableRepo(), placer)

	coupon := uint64(777)
	if _, _, err := svc.Create(context.Background(), testUserID, PackageOrderInput{
		SKUID: "41", Quantity: 1, UserCouponID: &coupon, IdempotencyKey: testOrderKey,
	}); err != nil {
		t.Fatalf("Create: %v", err)
	}
	if placer.got.UserCouponID == nil || *placer.got.UserCouponID != coupon {
		t.Fatal("user_coupon_id 必须原样交给 billing（它负责校验归属与可用性）")
	}
}

// TestCreateRejectsNegativePrice 售价为负是数据异常 → 500 而不是下单。
func TestCreateRejectsNegativePrice(t *testing.T) {
	repo := &memPackRepo{skus: []PackageSKU{
		{ID: testOrderSKUID, Name: "坏数据", PriceCents: -1, Enabled: true},
	}}
	placer := &fakePlacer{invoice: sampleInvoice()}
	svc := mustOrderService(t, repo, placer)

	_, _, err := svc.Create(context.Background(), testUserID, PackageOrderInput{
		SKUID: "41", Quantity: 1, IdempotencyKey: testOrderKey,
	})
	if err == nil {
		t.Fatal("负售价必须拒绝")
	}
	if placer.calls != 0 {
		t.Fatal("负售价不得进入下单")
	}
	if e := errs.As(err); e != nil && e.Code != errs.CodePLTInternal {
		t.Fatalf("负售价是服务端数据异常，应归一为 500，实际 %s", e.Code)
	}
}

// TestCreateRejectsZeroAmount 零金额由 placer 裁决，但服务层不得自己伪造成功。
//
// 本用例只确认：售价 0 的规格会把 0 原样交给 placer（由它决定 422 还是免费
// 开通），sms 不擅自改写金额。
func TestCreatePassesZeroPriceAsZero(t *testing.T) {
	repo := &memPackRepo{skus: []PackageSKU{
		{ID: testOrderSKUID, Name: "免费包", PriceCents: 0, Enabled: true},
	}}
	placer := &fakePlacer{invoice: sampleInvoice()}
	svc := mustOrderService(t, repo, placer)

	if _, _, err := svc.Create(context.Background(), testUserID, PackageOrderInput{
		SKUID: "41", Quantity: 1, IdempotencyKey: testOrderKey,
	}); err != nil {
		t.Fatalf("Create: %v", err)
	}
	if placer.got.AmountCents != 0 {
		t.Fatalf("零售价必须原样传 0，实际 %d", placer.got.AmountCents)
	}
}

// TestCreatePropagatesPlacerBusinessError placer 的业务错误必须原样冒泡（不被改写）。
func TestCreatePropagatesPlacerBusinessError(t *testing.T) {
	boom := errs.New(errs.CodeFINIdempotencyConflict, "同一 Idempotency-Key 被用于不同请求内容")
	svc := mustOrderService(t, newSellableRepo(), &fakePlacer{err: boom})

	_, _, err := svc.Create(context.Background(), testUserID, PackageOrderInput{
		SKUID: "41", Quantity: 1, IdempotencyKey: testOrderKey,
	})
	if !errors.Is(err, boom) {
		t.Fatalf("placer 业务错误必须冒泡，实际 %v", err)
	}
	if e := errs.As(err); e == nil || e.Code != errs.CodeFINIdempotencyConflict {
		t.Fatalf("必须保留 placer 的错误码（409），实际 %v", err)
	}
}

// TestCreateRejectsPlacerContractViolation 空账单 / ID=0 / 缺 created_at 都是实现违约。
//
// 这三种都意味着 placer 没有真的落库；把它们当成成功会让客户端拿到
// 不可用的 invoice_id 或缺失 required 字段的响应。
func TestCreateRejectsPlacerContractViolation(t *testing.T) {
	cases := []struct {
		name   string
		placer PackageOrderPlacer
	}{
		{"ID 为 0", &fakePlacer{invoice: sampleInvoice(), zeroIDInv: true}},
		{"缺 created_at", &fakePlacer{invoice: sampleInvoice(), zeroTimeIn: true}},
		{"返回 nil", &nilInvoicePlacer{}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			svc := mustOrderService(t, newSellableRepo(), c.placer)
			_, _, err := svc.Create(context.Background(), testUserID, PackageOrderInput{
				SKUID: "41", Quantity: 1, IdempotencyKey: testOrderKey,
			})
			if err == nil {
				t.Fatal("实现违约必须报错，不得当成成功")
			}
			e := errs.As(err)
			if e != nil && e.Code == errs.CodePLTNotImplemented {
				t.Fatalf("实现违约不是「能力缺失」：%s", e.Detail)
			}
		})
	}
}

// nilInvoicePlacer 返回 (nil, nil)，验证服务层的 nil 兜底。
type nilInvoicePlacer struct{}

func (nilInvoicePlacer) PlacePackageOrder(context.Context, PackageOrderRequest) (*PackageOrderInvoice, bool, error) {
	return nil, false, nil
}

// ─────────────────────────────────────────────────────────────
// HTTP 层
// ─────────────────────────────────────────────────────────────

// newOrderTestRouter 构造 handler 并返回路由器。
func newOrderTestRouter(t *testing.T, repo ResourcePackRepository, placer PackageOrderPlacer) *chi.Mux {
	t.Helper()
	svc := mustOrderService(t, repo, placer)
	h, err := NewPackageOrderHandler(PackageOrderDeps{Orders: svc, ClaimsFrom: stubClaimsFrom})
	if err != nil {
		t.Fatalf("NewPackageOrderHandler: %v", err)
	}
	r := chi.NewRouter()
	h.MountClient(r)
	return r
}

// doPostOrder 发起一次带 claims 的下单请求。
func doPostOrder(t *testing.T, r http.Handler, body string, claims *authz.Claims, key string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/client/sms/packages/orders", strings.NewReader(body))
	if key != "" {
		req.Header.Set("Idempotency-Key", key)
	}
	req.Header.Set("Content-Type", "application/json")
	if claims != nil {
		req = req.WithContext(ctxWithClaims(req.Context(), claims))
	}
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	return rec
}

// TestOrderHandlerRequiresClaims 缺 claims → 401；admin 令牌 → 403。
func TestOrderHandlerRequiresClaims(t *testing.T) {
	r := newOrderTestRouter(t, newSellableRepo(), &fakePlacer{invoice: sampleInvoice()})

	rec := doPostOrder(t, r, `{"sku_id":"41","quantity":1}`, nil, testOrderKey)
	requireProblem(t, rec, http.StatusUnauthorized, errs.CodeIDNUnauthenticated, "匿名下单")

	admin := &authz.Claims{Subject: "1", Type: authz.TypAdmin}
	rec = doPostOrder(t, r, `{"sku_id":"41","quantity":1}`, admin, testOrderKey)
	requireProblem(t, rec, http.StatusForbidden, errs.CodeIDNForbidden, "admin 令牌下单")
}

// TestOrderHandlerRequiresIdempotencyKey 缺键 / 键非法 → 422，且不读 body 之后的逻辑。
func TestOrderHandlerRequiresIdempotencyKey(t *testing.T) {
	placer := &fakePlacer{invoice: sampleInvoice()}
	r := newOrderTestRouter(t, newSellableRepo(), placer)

	rec := doPostOrder(t, r, `{"sku_id":"41","quantity":1}`, clientClaims("508"), "")
	requireProblem(t, rec, http.StatusUnprocessableEntity, errs.CodePLTIdempotencyKeyInvalid, "缺键")

	rec = doPostOrder(t, r, `{"sku_id":"41","quantity":1}`, clientClaims("508"), "short")
	requireProblem(t, rec, http.StatusUnprocessableEntity, errs.CodePLTIdempotencyKeyInvalid, "键过短")

	if placer.calls != 0 {
		t.Fatal("键非法不得进入下单")
	}
}

// TestOrderHandlerRejectsBadBody 请求体形状非法 → 422。
func TestOrderHandlerRejectsBadBody(t *testing.T) {
	r := newOrderTestRouter(t, newSellableRepo(), &fakePlacer{invoice: sampleInvoice()})
	claims := clientClaims("508")

	cases := []struct{ name, body string }{
		{"空体", ``},
		{"未知字段", `{"sku_id":"41","quantity":1,"amount_cents":1}`},
		{"缺 quantity", `{"sku_id":"41"}`},
		{"quantity 为 0", `{"sku_id":"41","quantity":0}`},
		{"quantity 超上限", `{"sku_id":"41","quantity":101}`},
		{"quantity 负", `{"sku_id":"41","quantity":-1}`},
		{"券为空串", `{"sku_id":"41","quantity":1,"user_coupon_id":""}`},
		{"券非数字", `{"sku_id":"41","quantity":1,"user_coupon_id":"abc"}`},
		{"券为 0", `{"sku_id":"41","quantity":1,"user_coupon_id":"0"}`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			rec := doPostOrder(t, r, c.body, claims, testOrderKey)
			requireProblem(t, rec, http.StatusUnprocessableEntity, errs.CodePLTValidationFailed, c.name)
		})
	}
}

// TestOrderHandlerNoPlacerIs501 无下单链路 → 501 problem+json（不是 500、不是 200）。
func TestOrderHandlerNoPlacerIs501(t *testing.T) {
	r := newOrderTestRouter(t, newSellableRepo(), nil)
	rec := doPostOrder(t, r, `{"sku_id":"41","quantity":1}`, clientClaims("508"), testOrderKey)
	requireProblem(t, rec, http.StatusNotImplemented, errs.CodePLTNotImplemented, "无下单链路")

	var p errs.Problem
	if err := json.Unmarshal(rec.Body.Bytes(), &p); err != nil {
		t.Fatalf("解析 problem 失败: %v", err)
	}
	if !strings.Contains(p.Detail, "PackageOrderPlacer") {
		t.Fatalf("501 detail 必须点名缺什么：%s", p.Detail)
	}
	if rec.Header().Get("Location") != "" {
		t.Fatal("501 不得带 Location（没有资源被创建）")
	}
}

// TestOrderHandlerCreatedShape 201 + Location + 契约字段集。
func TestOrderHandlerCreatedShape(t *testing.T) {
	r := newOrderTestRouter(t, newSellableRepo(), &fakePlacer{invoice: sampleInvoice()})
	rec := doPostOrder(t, r, `{"sku_id":"41","quantity":2}`, clientClaims("508"), testOrderKey)

	if rec.Code != http.StatusCreated {
		t.Fatalf("期望 201，实际 %d（body=%s）", rec.Code, rec.Body.String())
	}
	wantLoc := "/api/v1/client/billing/invoices/8801"
	if got := rec.Header().Get("Location"); got != wantLoc {
		t.Fatalf("Location 必须指向真实账单 URI：期望 %q，实际 %q", wantLoc, got)
	}
	if rec.Header().Get(idempotency.ReplayHeader) != "" {
		t.Fatal("首次创建不得带 Idempotent-Replay")
	}

	var env struct {
		Code int            `json:"code"`
		Data map[string]any `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
		t.Fatalf("解析响应失败: %v（body=%s）", err, rec.Body.String())
	}
	if env.Code != 0 {
		t.Fatalf("成功信封 code 必须为 0，实际 %d", env.Code)
	}
	// 契约 required 字段必须都在。
	for _, f := range []string{"id", "invoice_no", "type", "status", "payable_cents", "created_at"} {
		if _, ok := env.Data[f]; !ok {
			t.Fatalf("响应缺契约 required 字段 %q：%s", f, rec.Body.String())
		}
	}
	// billing 的内部字段一个都不许出现。
	for _, f := range []string{"user_id", "refund_cents", "fulfillment_pending",
		"requires_refund", "requires_refund_state", "partially_paid", "updated_at"} {
		if _, ok := env.Data[f]; ok {
			t.Fatalf("响应不得下发 billing 内部字段 %q：%s", f, rec.Body.String())
		}
	}
	// 金额是整数分。
	if v, ok := env.Data["payable_cents"].(float64); !ok || v != 9000 {
		t.Fatalf("payable_cents 必须是整数分 9000，实际 %v", env.Data["payable_cents"])
	}
	// items 是数组（不是 null）。
	if _, ok := env.Data["items"].([]any); !ok {
		t.Fatalf("items 必须是数组（null 会让前端 .map() 崩）：%v", env.Data["items"])
	}
}

// TestOrderHandlerReplayIs200WithHeader 重放 → 200 + Idempotent-Replay，不新建资源。
func TestOrderHandlerReplayIs200WithHeader(t *testing.T) {
	r := newOrderTestRouter(t, newSellableRepo(), &fakePlacer{invoice: sampleInvoice(), replayed: true})

	rec := doPostOrder(t, r, `{"sku_id":"41","quantity":2}`, clientClaims("508"), testOrderKey)
	if rec.Code != http.StatusOK {
		t.Fatalf("重放必须是 200（没有新建资源，不是 201），实际 %d", rec.Code)
	}
	if rec.Header().Get(idempotency.ReplayHeader) != "true" {
		t.Fatal("重放必须带 Idempotent-Replay: true")
	}
	if rec.Header().Get("Location") != "" {
		t.Fatal("重放不新建资源，不得带 Location")
	}
}

// TestOrderHandlerBadSubjectRejected claims 主体非法 → 403（不回退成 0）。
func TestOrderHandlerBadSubjectRejected(t *testing.T) {
	placer := &fakePlacer{invoice: sampleInvoice()}
	r := newOrderTestRouter(t, newSellableRepo(), placer)

	for _, sub := range []string{"abc", "0", "-1"} {
		rec := doPostOrder(t, r, `{"sku_id":"41","quantity":1}`, clientClaims(sub), testOrderKey)
		requireProblem(t, rec, http.StatusForbidden, errs.CodeIDNForbidden, "非法主体 "+sub)
	}
	if placer.calls != 0 {
		t.Fatal("claims 非法不得进入下单")
	}
}

// TestOrderHandlerCouponNullAllowed 券传 null 等价于不用券（不 422）。
func TestOrderHandlerCouponNullAllowed(t *testing.T) {
	placer := &fakePlacer{invoice: sampleInvoice()}
	r := newOrderTestRouter(t, newSellableRepo(), placer)

	rec := doPostOrder(t, r,
		`{"sku_id":"41","quantity":1,"user_coupon_id":null}`, clientClaims("508"), testOrderKey)
	if rec.Code != http.StatusCreated {
		t.Fatalf("null 券应被视为「不用券」：%d（body=%s）", rec.Code, rec.Body.String())
	}
	if placer.got.UserCouponID != nil {
		t.Fatal("null 券必须传成 nil")
	}
}
