package billing

// 管理端计费补全（admin_extra.go）的单测。
//
// # 测什么、为什么
//
// 这一层是资金域的对外门面（8 条 `/admin/billing/*` 端点），事故形态几乎
// 都不是「少个字段」，而是：
//
//   - 关闭权益回收被放行 → 买包退款后包还在（套利窗口）；
//   - 部分退款被接受 → refund_cents 不累加，剩余可退被永久高估 → 可重复退款；
//   - 操作人从 query 取 → 任意管理端用户可冒名操作；
//   - 排序字段直接进 ORDER BY → 注入口；
//   - 清除退款标记不看处理方式 → 对着「还没退款」的账单声称「已退款」。
//
// 这些都不需要数据库，用内存替身即可精确断言状态码、业务码与文案。
//
// 复用同包既有替身（memOrders / memInvoices / fakeAuditor / 内存 Refunder）：
// 另造一套会让「幂等与 CAS 语义」出现两个版本，测出来的保证就不一致了。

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
)

// adminExtraTestTime 是本文件用例统一使用的固定时间（UTC）。
var adminExtraTestTime = time.Date(2026, 11, 21, 12, 0, 0, 0, time.UTC)

// ── 测试替身 ────────────────────────────────────────────────────────────

// memUserBriefs 是 `UserBriefReader` 的内存实现。
type memUserBriefs struct {
	briefs map[uint64]UserBrief
	err    error
	lastID []uint64
}

func (m *memUserBriefs) GetBriefs(_ context.Context, ids []uint64) (map[uint64]UserBrief, error) {
	m.lastID = append([]uint64(nil), ids...)
	if m.err != nil {
		return nil, m.err
	}
	out := make(map[uint64]UserBrief, len(ids))
	for _, id := range ids {
		if b, ok := m.briefs[id]; ok {
			out[id] = b
		}
	}
	return out, nil
}

// memAdminOrders 是 `AdminOrderRepository` 的内存实现。
type memAdminOrders struct {
	items    []AdminOrderRecord
	listErr  error
	countErr error
	getErr   error
	lastF    *AdminOrderFilter
	lastLim  int32
	lastOff  int32
}

func (m *memAdminOrders) ListAdmin(_ context.Context, f *AdminOrderFilter, limit, offset int32) ([]AdminOrderRecord, error) {
	m.lastF, m.lastLim, m.lastOff = f, limit, offset
	if m.listErr != nil {
		return nil, m.listErr
	}
	return m.items, nil
}

func (m *memAdminOrders) CountAdmin(_ context.Context, f *AdminOrderFilter) (int64, error) {
	m.lastF = f
	if m.countErr != nil {
		return 0, m.countErr
	}
	return int64(len(m.items)), nil
}

func (m *memAdminOrders) GetAdmin(_ context.Context, id uint64) (*AdminOrderRecord, error) {
	if m.getErr != nil {
		return nil, m.getErr
	}
	for i := range m.items {
		if m.items[i].ID == id {
			rec := m.items[i]
			return &rec, nil
		}
	}
	return nil, ErrOrderNotFound
}

// memAdminInvoices 是 `AdminInvoiceRepository` 的内存实现。
type memAdminInvoices struct {
	items        []AdminInvoiceRecord
	refunds      []AdminRefundRecord
	// invoiceLines / invoicePayments 是账单详情的明细与支付记录，
	// 与列表中用的 items（账单行）区分开。
	invoiceLines    []AdminInvoiceItemRecord
	invoicePayments []AdminInvoicePaymentRecord
	linesErr        error
	paymentsErr     error
	provision       map[uint64]AdminProvisionStatus
	listErr         error
	countErr        error
	getErr          error
	refundsErr      error
	provisionErr    error
	lastF           *AdminInvoiceFilter
	lastProvIDs     []uint64
}

func (m *memAdminInvoices) ListAdmin(_ context.Context, f *AdminInvoiceFilter, _, _ int32) ([]AdminInvoiceRecord, error) {
	m.lastF = f
	if m.listErr != nil {
		return nil, m.listErr
	}
	return m.items, nil
}

func (m *memAdminInvoices) CountAdmin(_ context.Context, f *AdminInvoiceFilter) (int64, error) {
	m.lastF = f
	if m.countErr != nil {
		return 0, m.countErr
	}
	return int64(len(m.items)), nil
}

func (m *memAdminInvoices) GetAdmin(_ context.Context, id uint64) (*AdminInvoiceRecord, error) {
	if m.getErr != nil {
		return nil, m.getErr
	}
	for i := range m.items {
		if m.items[i].ID == id {
			rec := m.items[i]
			return &rec, nil
		}
	}
	return nil, ErrInvoiceNotFound
}

func (m *memAdminInvoices) ListRefunds(_ context.Context, _ uint64) ([]AdminRefundRecord, error) {
	if m.refundsErr != nil {
		return nil, m.refundsErr
	}
	return m.refunds, nil
}

func (m *memAdminInvoices) ListItems(_ context.Context, _ uint64) ([]AdminInvoiceItemRecord, error) {
	return m.invoiceLines, m.linesErr
}

func (m *memAdminInvoices) ListPayments(_ context.Context, _ uint64) ([]AdminInvoicePaymentRecord, error) {
	return m.invoicePayments, m.paymentsErr
}

func (m *memAdminInvoices) ProvisionStatuses(_ context.Context, serviceIDs []uint64) (map[uint64]AdminProvisionStatus, error) {
	m.lastProvIDs = append([]uint64(nil), serviceIDs...)
	if m.provisionErr != nil {
		return nil, m.provisionErr
	}
	out := map[uint64]AdminProvisionStatus{}
	for _, id := range serviceIDs {
		if st, ok := m.provision[id]; ok {
			out[id] = st
		}
	}
	return out, nil
}

// memReversals 是 `AdminReversalRepository` 的内存实现。
type memReversals struct {
	inserted    *Invoice
	insertMeta  *ManualReversalMeta
	insertErr   error
	clearN      int64
	clearErr    error
	lastClearID uint64
	lastFrom    []RequiresRefundState
	lastNote    string
}

func (m *memReversals) InsertManualReversal(_ context.Context, rev *Invoice, meta *ManualReversalMeta) (*Invoice, error) {
	m.inserted, m.insertMeta = rev, meta
	if m.insertErr != nil {
		return nil, m.insertErr
	}
	out := *rev
	out.ID = 9001
	return &out, nil
}

func (m *memReversals) ClearRefundRequirement(_ context.Context, id uint64, from []RequiresRefundState, note string) (int64, error) {
	m.lastClearID, m.lastFrom, m.lastNote = id, from, note
	if m.clearErr != nil {
		return 0, m.clearErr
	}
	return m.clearN, nil
}

// captureRefunder 记录 Create 入参并返回可控结果。
type captureRefunder struct {
	calls int
	last  *RefundRequest
	err   error
	id    uint64
}

func (c *captureRefunder) Create(_ context.Context, req *RefundRequest) (*RefundRecord, error) {
	c.calls++
	c.last = req
	if c.err != nil {
		return nil, c.err
	}
	id := c.id
	if id == 0 {
		id = 7001
	}
	return &RefundRecord{
		ID: id, InvoiceID: req.InvoiceID, AmountCents: req.AmountCents,
		Reason: req.Reason, OperatorID: req.OperatorID,
		IdempotencyKey: req.IdempotencyKey, CreatedAt: time.Date(2026, 11, 21, 0, 0, 0, 0, time.UTC),
	}, nil
}

// ── 组装 ────────────────────────────────────────────────────────────────

const adminExtraValidKey = "idem-key-0000000001"

// adminExtraClaimsKey 是测试注入 claims 的 context key。
type adminExtraClaimsKey struct{}

// adminExtraFixture 持有一次测试所需的全部替身与 handler。
type adminExtraFixture struct {
	h        *AdminExtraHandler
	orders   *memAdminOrders
	invoices *memAdminInvoices
	users    *memUserBriefs
	rev      *memReversals
	fund     *captureRefunder
	auditor  *fakeAuditor
}

// newAdminExtraFixture 用全部替身构造 handler。
func newAdminExtraFixture(t *testing.T) *adminExtraFixture {
	t.Helper()

	orderRepo := &memAdminOrders{}
	invoiceRepo := &memAdminInvoices{}
	users := &memUserBriefs{briefs: map[uint64]UserBrief{
		508: {ID: 508, Account: "buyer", DisplayName: "买家", PhoneMasked: "138****5678", CustomerType: "personal"},
	}}
	reversals := &memReversals{clearN: 1}
	fund := &captureRefunder{}
	auditor := &fakeAuditor{}

	orderSvc, err := NewAdminOrderQueryService(orderRepo, users)
	if err != nil {
		t.Fatalf("NewAdminOrderQueryService: %v", err)
	}
	invoiceSvc, err := NewAdminInvoiceQueryService(invoiceRepo, users)
	if err != nil {
		t.Fatalf("NewAdminInvoiceQueryService: %v", err)
	}
	refundSvc, err := NewAdminRefundService(
		&memInvoiceLookup{items: map[uint64]*Invoice{}},
		&memOrderLookup{},
		fund, auditor)
	if err != nil {
		t.Fatalf("NewAdminRefundService: %v", err)
	}
	reversalSvc, err := NewAdminReversalService(&memInvoiceLookup{items: map[uint64]*Invoice{}}, reversals, auditor)
	if err != nil {
		t.Fatalf("NewAdminReversalService: %v", err)
	}
	clearSvc, err := NewAdminRefundRequirementService(&memInvoiceLookup{items: map[uint64]*Invoice{}}, reversals, auditor)
	if err != nil {
		t.Fatalf("NewAdminRefundRequirementService: %v", err)
	}

	h, err := NewAdminExtraHandler(AdminExtraDeps{
		Orders:    orderSvc,
		Invoices:  invoiceSvc,
		Refunds:   refundSvc,
		Reversals: reversalSvc,
		Clearance: clearSvc,
		ClaimsFrom: func(ctx context.Context) (*authz.Claims, bool) {
			c, ok := ctx.Value(adminExtraClaimsKey{}).(*authz.Claims)
			return c, ok
		},
	})
	if err != nil {
		t.Fatalf("NewAdminExtraHandler: %v", err)
	}
	return &adminExtraFixture{
		h: h, orders: orderRepo, invoices: invoiceRepo,
		users: users, rev: reversals, fund: fund, auditor: auditor,
	}
}

// withLookup 替换 fixture 的账单/订单读取面（退款与冲正用例需要具体账单）。
//
// 服务在构造时就捕获了依赖，因此必须**重建**服务的 handler 部分。
// 这里只重建 Refunds / Reversals / Clearance 三个服务，查询侧保持原样。
func (f *adminExtraFixture) withLookup(t *testing.T, invs []*Invoice, orders []*Order) {
	t.Helper()
	invLookup := newMemInvoiceLookup(invs...)
	orderLookup := &memOrderLookup{orders: map[uint64]*Order{}}
	for _, o := range orders {
		orderLookup.orders[o.ID] = o
	}

	refundSvc, err := NewAdminRefundService(invLookup, orderLookup, f.fund, f.auditor)
	if err != nil {
		t.Fatalf("NewAdminRefundService: %v", err)
	}
	reversalSvc, err := NewAdminReversalService(invLookup, f.rev, f.auditor)
	if err != nil {
		t.Fatalf("NewAdminReversalService: %v", err)
	}
	clearSvc, err := NewAdminRefundRequirementService(invLookup, f.rev, f.auditor)
	if err != nil {
		t.Fatalf("NewAdminRefundRequirementService: %v", err)
	}

	orderSvc, err := NewAdminOrderQueryService(f.orders, f.users)
	if err != nil {
		t.Fatalf("NewAdminOrderQueryService: %v", err)
	}
	invoiceSvc, err := NewAdminInvoiceQueryService(f.invoices, f.users)
	if err != nil {
		t.Fatalf("NewAdminInvoiceQueryService: %v", err)
	}

	h, err := NewAdminExtraHandler(AdminExtraDeps{
		Orders:    orderSvc,
		Invoices:  invoiceSvc,
		Refunds:   refundSvc,
		Reversals: reversalSvc,
		Clearance: clearSvc,
		ClaimsFrom: func(ctx context.Context) (*authz.Claims, bool) {
			c, ok := ctx.Value(adminExtraClaimsKey{}).(*authz.Claims)
			return c, ok
		},
	})
	if err != nil {
		t.Fatalf("NewAdminExtraHandler: %v", err)
	}
	f.h = h
}

// memInvoiceLookup 是 `InvoiceLookup` 的内存实现。
type memInvoiceLookup struct {
	items   map[uint64]*Invoice
	getErr  error
	byOrder map[uint64][]Invoice
	listErr error
}

func newMemInvoiceLookup(items ...*Invoice) *memInvoiceLookup {
	m := &memInvoiceLookup{
		items:   map[uint64]*Invoice{},
		byOrder: map[uint64][]Invoice{},
	}
	for _, inv := range items {
		c := *inv
		m.items[inv.ID] = &c
		if inv.OrderID != nil {
			m.byOrder[*inv.OrderID] = append(m.byOrder[*inv.OrderID], c)
		}
	}
	return m
}

func (m *memInvoiceLookup) Get(_ context.Context, id uint64) (*Invoice, error) {
	if m.getErr != nil {
		return nil, m.getErr
	}
	inv, ok := m.items[id]
	if !ok {
		return nil, ErrInvoiceNotFound
	}
	c := *inv
	return &c, nil
}

func (m *memInvoiceLookup) ListByOrder(_ context.Context, orderID uint64) ([]Invoice, error) {
	if m.listErr != nil {
		return nil, m.listErr
	}
	out := append([]Invoice(nil), m.byOrder[orderID]...)
	if out == nil {
		out = []Invoice{}
	}
	return out, nil
}

// memOrderLookup 是 `OrderLookup` 的内存实现。
type memOrderLookup struct {
	orders map[uint64]*Order
	err    error
}

func (m *memOrderLookup) Get(_ context.Context, id uint64) (*Order, error) {
	if m.err != nil {
		return nil, m.err
	}
	for _, o := range m.orders {
		if o.ID == id {
			c := *o
			return &c, nil
		}
	}
	return nil, ErrOrderNotFound
}

// ── 请求辅助 ────────────────────────────────────────────────────────────

// adminExtraServe 在完整管理端路由上执行一次请求。
func adminExtraServe(h *AdminExtraHandler, method, path, body string, c *authz.Claims, headers map[string]string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	if c != nil {
		req = req.WithContext(context.WithValue(req.Context(), adminExtraClaimsKey{}, c))
	}
	r := chi.NewRouter()
	h.MountAdminExtra(r)
	// 退款标记清除由独立的 MountAdminRefundRequirement 注册（理由见该方法：
	// 它需要与 apiRoutes 表条目同批落地）。测试 router 必须与生产接线一致。
	h.MountAdminRefundRequirement(r)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	return rec
}

// adminExtraAdminClaims 返回管理端 claims（操作人 9）。
func adminExtraAdminClaims() *authz.Claims {
	return &authz.Claims{Subject: "9", Type: authz.TypAdmin}
}

// wantProblem 断言 RFC 9457 错误响应并返回载荷。
func wantProblem(t *testing.T, rec *httptest.ResponseRecorder, status int, code errs.Code) errs.Problem {
	t.Helper()
	if rec.Code != status {
		t.Fatalf("状态码应为 %d，实际 %d（body=%s）", status, rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/problem+json") {
		t.Fatalf("Content-Type 应为 application/problem+json，实际 %q", ct)
	}
	var p errs.Problem
	if err := json.Unmarshal(rec.Body.Bytes(), &p); err != nil {
		t.Fatalf("解析 problem+json 失败: %v（body=%s）", err, rec.Body.String())
	}
	if p.Code != code {
		t.Fatalf("业务码应为 %q，实际 %q（detail=%s）", code, p.Code, p.Detail)
	}
	return p
}

// refundableInvoice 返回一张可整单退款的已付账单（10000 分）。
func refundableInvoice() *Invoice {
	orderID := uint64(3)
	return &Invoice{
		ID: 11, InvoiceNo: "IV-11", UserID: 508,
		OrderID:             &orderID,
		Type:                "new",
		Status:              InvoicePaid,
		Currency:            CurrencyCNY,
		BillingCycle:        "monthly",
		Quantity:            1,
		AmountCents:         10000,
		PayableCents:        10000,
		PaidCents:           10000,
		RequiresRefundState: RefundStateNone,
		CreatedAt:           adminExtraTestTime,
		UpdatedAt:           adminExtraTestTime,
	}
}

// ── 用例：构造器 fail-closed ────────────────────────────────────────────

// TestAdminExtraConstructorsRejectNil 每个构造器都必须拒绝 nil 依赖。
func TestAdminExtraConstructorsRejectNil(t *testing.T) {
	users := &memUserBriefs{}
	if _, err := NewAdminOrderQueryService(nil, users); err == nil {
		t.Fatal("nil 仓储应拒绝构造订单查询服务")
	}
	if _, err := NewAdminOrderQueryService(&memAdminOrders{}, nil); err == nil {
		t.Fatal("nil 会员读取器应拒绝构造订单查询服务（列表需要展示会员摘要）")
	}
	if _, err := NewAdminInvoiceQueryService(nil, users); err == nil {
		t.Fatal("nil 仓储应拒绝构造账单查询服务")
	}
	if _, err := NewAdminInvoiceQueryService(&memAdminInvoices{}, nil); err == nil {
		t.Fatal("nil 会员读取器应拒绝构造账单查询服务")
	}
	invLookup := newMemInvoiceLookup()
	orderLookup := &memOrderLookup{}
	fund := &captureRefunder{}
	auditor := &fakeAuditor{}
	if _, err := NewAdminRefundService(nil, orderLookup, fund, auditor); err == nil {
		t.Fatal("nil 账单读取应拒绝构造退款服务")
	}
	if _, err := NewAdminRefundService(invLookup, nil, fund, auditor); err == nil {
		t.Fatal("nil 订单读取应拒绝构造退款服务")
	}
	if _, err := NewAdminRefundService(invLookup, orderLookup, nil, auditor); err == nil {
		t.Fatal("nil Refunder 应拒绝构造退款服务（必须走唯一入账通道）")
	}
	if _, err := NewAdminRefundService(invLookup, orderLookup, fund, nil); err == nil {
		t.Fatal("nil 审计应拒绝构造退款服务")
	}
	rev := &memReversals{}
	if _, err := NewAdminReversalService(nil, rev, auditor); err == nil {
		t.Fatal("nil 账单读取应拒绝构造冲正服务")
	}
	if _, err := NewAdminReversalService(invLookup, nil, auditor); err == nil {
		t.Fatal("nil 冲正仓储应拒绝构造冲正服务")
	}
	if _, err := NewAdminReversalService(invLookup, rev, nil); err == nil {
		t.Fatal("nil 审计应拒绝构造冲正服务")
	}
	if _, err := NewAdminRefundRequirementService(nil, rev, auditor); err == nil {
		t.Fatal("nil 账单读取应拒绝构造标记清除服务")
	}
	if _, err := NewAdminRefundRequirementService(invLookup, nil, auditor); err == nil {
		t.Fatal("nil 冲正仓储应拒绝构造标记清除服务")
	}
	if _, err := NewAdminRefundRequirementService(invLookup, rev, nil); err == nil {
		t.Fatal("nil 审计应拒绝构造标记清除服务")
	}

	if _, err := NewAdminExtraHandler(AdminExtraDeps{}); err == nil {
		t.Fatal("空依赖应拒绝构造 handler")
	}
}

// ── 用例：订单列表/详情 ────────────────────────────────────────────────

// TestAdminListOrdersEnvelopeAndUser 断言列表形状（分页信封 + 会员摘要）。
func TestAdminListOrdersEnvelopeAndUser(t *testing.T) {
	f := newAdminExtraFixture(t)
	uid := uint64(508)
	f.orders.items = []AdminOrderRecord{{
		Order:  Order{ID: 3, OrderNo: "OD-3", UserID: uid, Type: "new", Status: OrderPaid, Currency: CurrencyCNY, AmountCents: 10000, CreatedAt: adminExtraTestTime},
		Remark: "运营补录",
	}}

	rec := adminExtraServe(f.h, http.MethodGet, "/admin/billing/orders", "",
		adminExtraAdminClaims(), nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码应为 200，实际 %d（body=%s）", rec.Code, rec.Body.String())
	}
	var body struct {
		Code int `json:"code"`
		Data struct {
			List []struct {
				ID   string `json:"id"`
				User *struct {
					Account string `json:"account"`
				} `json:"user"`
				Remark *string `json:"remark"`
			} `json:"list"`
			Total int `json:"total"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("解析响应失败: %v（body=%s）", err, rec.Body.String())
	}
	if body.Code != 0 || body.Data.Total != 1 || len(body.Data.List) != 1 {
		t.Fatalf("分页信封异常: %s", rec.Body.String())
	}
	row := body.Data.List[0]
	if row.ID != "3" {
		t.Fatalf("ID 应为字符串 \"3\"，实际 %q", row.ID)
	}
	if row.User == nil || row.User.Account != "buyer" {
		t.Fatalf("会员摘要缺失或错误: %+v", row.User)
	}
	if row.Remark == nil || *row.Remark != "运营补录" {
		t.Fatalf("remark 应透传，实际 %+v", row.Remark)
	}
	// user_id 必须在一次批量调用里取完（不能 N+1）。
	if len(f.users.lastID) != 1 || f.users.lastID[0] != 508 {
		t.Fatalf("会员摘要应按批量方式取一次，实际请求 ID = %v", f.users.lastID)
	}
}

// TestAdminListOrdersRejectsBadSort 排序字段非法必须 422，不能静默回落。
func TestAdminListOrdersRejectsBadSort(t *testing.T) {
	f := newAdminExtraFixture(t)
	rec := adminExtraServe(f.h, http.MethodGet, "/admin/billing/orders?sort=password", "",
		adminExtraAdminClaims(), nil)
	wantProblem(t, rec, http.StatusUnprocessableEntity, errs.CodePLTValidationFailed)
}

// TestAdminListOrdersRejectsMultiSort 多字段排序必须 422（应用层只支持单列）。
func TestAdminListOrdersRejectsMultiSort(t *testing.T) {
	f := newAdminExtraFixture(t)
	rec := adminExtraServe(f.h, http.MethodGet, "/admin/billing/orders?sort=-created_at,id", "",
		adminExtraAdminClaims(), nil)
	wantProblem(t, rec, http.StatusUnprocessableEntity, errs.CodePLTValidationFailed)
}

// TestAdminListOrdersRejectsBadStatus 非法枚举不能悄悄返回空列表。
func TestAdminListOrdersRejectsBadStatus(t *testing.T) {
	f := newAdminExtraFixture(t)
	rec := adminExtraServe(f.h, http.MethodGet, "/admin/billing/orders?status=whatever", "",
		adminExtraAdminClaims(), nil)
	wantProblem(t, rec, http.StatusUnprocessableEntity, errs.CodePLTValidationFailed)
}

// TestAdminListOrdersCreatedRange 时间区间反向必须 422。
func TestAdminListOrdersCreatedRange(t *testing.T) {
	f := newAdminExtraFixture(t)
	rec := adminExtraServe(f.h, http.MethodGet,
		"/admin/billing/orders?created_from=2026-11-21T00:00:00Z&created_to=2026-11-20T00:00:00Z", "",
		adminExtraAdminClaims(), nil)
	wantProblem(t, rec, http.StatusUnprocessableEntity, errs.CodePLTValidationFailed)
}

// TestAdminListOrdersPropagatesFilter 筛选条件必须原样透传到仓储
// （否则「按状态筛」会静默退化成「全表」）。
func TestAdminListOrdersPropagatesFilter(t *testing.T) {
	f := newAdminExtraFixture(t)
	// 必须有一行数据：total=0 时服务层短路，不会调用 ListAdmin，
	// 也就观察不到 limit/offset 的透传。
	f.orders.items = []AdminOrderRecord{{
		Order: Order{ID: 1, OrderNo: "OD-1", UserID: 508, Type: "new",
			Status: OrderPaid, Currency: CurrencyCNY, CreatedAt: adminExtraTestTime},
	}}
	rec := adminExtraServe(f.h, http.MethodGet,
		"/admin/billing/orders?status=paid&type=new&user_id=508&q=OD-1&page=2&page_size=5", "",
		adminExtraAdminClaims(), nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码应为 200，实际 %d（body=%s）", rec.Code, rec.Body.String())
	}
	got := f.orders.lastF
	if got == nil {
		t.Fatal("筛选条件未透传")
	}
	if got.Status == nil || *got.Status != OrderPaid {
		t.Fatalf("status 未透传: %+v", got.Status)
	}
	if got.Type == nil || *got.Type != "new" {
		t.Fatalf("type 未透传: %+v", got.Type)
	}
	if got.UserID == nil || *got.UserID != 508 {
		t.Fatalf("user_id 未透传: %+v", got.UserID)
	}
	if got.Query != "OD-1" {
		t.Fatalf("q 未透传: %q", got.Query)
	}
	if f.orders.lastLim != 5 {
		t.Fatalf("page_size 应为 5，实际 %d", f.orders.lastLim)
	}
	// 第 2 页、每页 5 条 → offset 5。
	if f.orders.lastOff != 5 {
		t.Fatalf("offset 应为 5，实际 %d", f.orders.lastOff)
	}
}

// TestAdminGetOrderNotFound 不存在必须 404，且 detail 不泄露其它信息。
func TestAdminGetOrderNotFound(t *testing.T) {
	f := newAdminExtraFixture(t)
	rec := adminExtraServe(f.h, http.MethodGet, "/admin/billing/orders/999", "",
		adminExtraAdminClaims(), nil)
	wantProblem(t, rec, http.StatusNotFound, errs.CodePLTNotFound)
}

// TestAdminGetOrderRejectsNonNumericID 路径 ID 非正整数必须 422。
func TestAdminGetOrderRejectsNonNumericID(t *testing.T) {
	f := newAdminExtraFixture(t)
	rec := adminExtraServe(f.h, http.MethodGet, "/admin/billing/orders/abc", "",
		adminExtraAdminClaims(), nil)
	wantProblem(t, rec, http.StatusUnprocessableEntity, errs.CodePLTValidationFailed)
}

// ── 用例：账单列表/详情 ────────────────────────────────────────────────

// TestAdminListInvoicesShape 账单列表必须带 requires_refund_state / 开通状态 / 退款列表。
func TestAdminListInvoicesShape(t *testing.T) {
	f := newAdminExtraFixture(t)
	inv := refundableInvoice()
	inv.FulfillmentPending = true
	f.invoices.items = []AdminInvoiceRecord{{
		Invoice:              *inv,
		RequiresRefundReason: "上游开通失败，待退款",
	}}

	rec := adminExtraServe(f.h, http.MethodGet, "/admin/billing/invoices", "",
		adminExtraAdminClaims(), nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码应为 200，实际 %d（body=%s）", rec.Code, rec.Body.String())
	}
	var body struct {
		Data struct {
			List []struct {
				ID                   string  `json:"id"`
				RequiresRefund       bool    `json:"requires_refund"`
				RequiresRefundReason *string `json:"requires_refund_reason"`
				ProvisionStatus      string  `json:"provision_status"`
				Refunds              []any   `json:"refunds"`
				User                 *struct {
					ID string `json:"id"`
				} `json:"user"`
			} `json:"list"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("解析响应失败: %v（body=%s）", err, rec.Body.String())
	}
	if len(body.Data.List) != 1 {
		t.Fatalf("应有 1 行，实际 %d（body=%s）", len(body.Data.List), rec.Body.String())
	}
	row := body.Data.List[0]
	if row.RequiresRefundReason == nil || *row.RequiresRefundReason != "上游开通失败，待退款" {
		t.Fatalf("requires_refund_reason 应透传，实际 %+v", row.RequiresRefundReason)
	}
	// fulfillment_pending=1 → pending（钱已收、开通未完成）。
	if row.ProvisionStatus != string(ProvisionStatusPending) {
		t.Fatalf("开通状态应为 pending，实际 %q", row.ProvisionStatus)
	}
	if row.User == nil || row.User.ID != "508" {
		t.Fatalf("会员摘要缺失: %+v", row.User)
	}
	// 退款列表即使为空也必须是 []（不能是 null）。
	if row.Refunds == nil {
		t.Fatal("refunds 必须是空数组而不是 null")
	}
}

// TestAdminListInvoicesRequiresRefundStateFilter 必须按状态机筛并把值透传。
func TestAdminListInvoicesRequiresRefundStateFilter(t *testing.T) {
	f := newAdminExtraFixture(t)
	rec := adminExtraServe(f.h, http.MethodGet,
		"/admin/billing/invoices?requires_refund_state=flagged", "",
		adminExtraAdminClaims(), nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码应为 200，实际 %d（body=%s）", rec.Code, rec.Body.String())
	}
	got := f.invoices.lastF
	if got == nil || got.RequiresRefundState == nil || *got.RequiresRefundState != RefundStateFlagged {
		t.Fatalf("requires_refund_state 未透传: %+v", got)
	}
}

// TestAdminListInvoicesRejectsPartiallyPaid 派生态 partially_paid 不在落库枚举里，
// 必须 422 而不是静默返回空列表。
func TestAdminListInvoicesRejectsPartiallyPaid(t *testing.T) {
	f := newAdminExtraFixture(t)
	rec := adminExtraServe(f.h, http.MethodGet,
		"/admin/billing/invoices?status=partially_paid", "",
		adminExtraAdminClaims(), nil)
	wantProblem(t, rec, http.StatusUnprocessableEntity, errs.CodePLTValidationFailed)
}

// TestAdminGetInvoiceIncludesRefundsAndProvision 详情要带退款列表与推导后的开通状态。
func TestAdminGetInvoiceIncludesRefundsAndProvision(t *testing.T) {
	f := newAdminExtraFixture(t)
	inv := refundableInvoice()
	serviceID := uint64(42)
	f.invoices.items = []AdminInvoiceRecord{{Invoice: *inv, ServiceID: &serviceID}}
	f.invoices.provision = map[uint64]AdminProvisionStatus{42: ProvisionStatusSucceeded}
	f.invoices.refunds = []AdminRefundRecord{{
		ID: 7001, InvoiceID: 11, AmountCents: 3000, Status: "completed",
		Reason: "部分退款", CreatedAt: adminExtraTestTime,
	}}

	rec := adminExtraServe(f.h, http.MethodGet, "/admin/billing/invoices/11", "",
		adminExtraAdminClaims(), nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码应为 200，实际 %d（body=%s）", rec.Code, rec.Body.String())
	}
	var body struct {
		Data struct {
			ProvisionStatus string `json:"provision_status"`
			Refunds         []struct {
				ID          string `json:"id"`
				AmountCents int64  `json:"amount_cents"`
			} `json:"refunds"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("解析响应失败: %v（body=%s）", err, rec.Body.String())
	}
	if body.Data.ProvisionStatus != string(ProvisionStatusSucceeded) {
		t.Fatalf("开通状态应为 succeeded，实际 %q", body.Data.ProvisionStatus)
	}
	if len(body.Data.Refunds) != 1 || body.Data.Refunds[0].ID != "7001" {
		t.Fatalf("退款列表异常: %+v", body.Data.Refunds)
	}
	// 金额必须是整数分（不能被 JSON 变成浮点或字符串）。
	if body.Data.Refunds[0].AmountCents != 3000 {
		t.Fatalf("退款金额应为 3000 分，实际 %d", body.Data.Refunds[0].AmountCents)
	}
}

// TestAdminGetInvoiceNotFound 不存在必须 404。
func TestAdminGetInvoiceNotFound(t *testing.T) {
	f := newAdminExtraFixture(t)
	rec := adminExtraServe(f.h, http.MethodGet, "/admin/billing/invoices/404", "",
		adminExtraAdminClaims(), nil)
	wantProblem(t, rec, http.StatusNotFound, errs.CodePLTNotFound)
}

// ── 用例：退款 ──────────────────────────────────────────────────────────

// TestAdminRefundInvoiceRequiresIdempotencyKey 缺幂等键必须 422，且不得调用退款。
func TestAdminRefundInvoiceRequiresIdempotencyKey(t *testing.T) {
	f := newAdminExtraFixture(t)
	f.withLookup(t, []*Invoice{refundableInvoice()}, nil)

	rec := adminExtraServe(f.h, http.MethodPost, "/admin/billing/invoices/11/refunds",
		`{"amount_cents":10000,"reason":"客户要求退款"}`, adminExtraAdminClaims(), nil)
	wantProblem(t, rec, http.StatusUnprocessableEntity, errs.CodePLTIdempotencyKeyInvalid)
	if f.fund.calls != 0 {
		t.Fatalf("缺幂等键时不得调用退款，实际调用 %d 次", f.fund.calls)
	}
}

// TestAdminRefundInvoiceHappyPath 整单退款必须走 Refunder、并带上正确的 CAS 计划。
func TestAdminRefundInvoiceHappyPath(t *testing.T) {
	f := newAdminExtraFixture(t)
	f.withLookup(t, []*Invoice{refundableInvoice()}, nil)

	rec := adminExtraServe(f.h, http.MethodPost, "/admin/billing/invoices/11/refunds",
		`{"amount_cents":10000,"reason":"客户要求退款","reviewer_id":"12"}`,
		adminExtraAdminClaims(), map[string]string{IdempotencyHeader: adminExtraValidKey})
	if rec.Code != http.StatusCreated {
		t.Fatalf("状态码应为 201，实际 %d（body=%s）", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("Location") == "" {
		t.Fatal("201 必须带 Location 头")
	}
	if f.fund.calls != 1 {
		t.Fatalf("应调用退款 1 次，实际 %d", f.fund.calls)
	}
	req := f.fund.last
	if req.InvoiceID != 11 || req.AmountCents != 10000 || req.RefundableCents != 10000 {
		t.Fatalf("退款入参金额/账单错误: %+v", req)
	}
	if req.OperatorID != 9 {
		t.Fatalf("操作人必须来自 claims（9），实际 %d", req.OperatorID)
	}
	if req.IdempotencyKey != adminExtraValidKey {
		t.Fatalf("幂等键未透传: %q", req.IdempotencyKey)
	}
	if !req.MarkInvoiceRefunded {
		t.Fatal("必须置 MarkInvoiceRefunded（否则账单状态仍为 paid，履约逻辑会再次开通）")
	}
	// 账单从未打标 → 不需要清状态。
	if req.ClearRequiresRefundState {
		t.Fatal("state=none 的账单不应触发状态 CAS")
	}
	// 审计必须写。
	if f.auditor.calls != 1 {
		t.Fatalf("应写 1 条审计，实际 %d", f.auditor.calls)
	}
}

// TestAdminRefundInvoiceFlaggedStateCAS flagged 账单退款必须带 CAS 前置状态。
func TestAdminRefundInvoiceFlaggedStateCAS(t *testing.T) {
	f := newAdminExtraFixture(t)
	inv := refundableInvoice()
	inv.RequiresRefund = true
	inv.RequiresRefundState = RefundStateFlagged
	f.withLookup(t, []*Invoice{inv}, nil)

	rec := adminExtraServe(f.h, http.MethodPost, "/admin/billing/invoices/11/refunds",
		`{"amount_cents":10000,"reason":"上游失败退款"}`,
		adminExtraAdminClaims(), map[string]string{IdempotencyHeader: adminExtraValidKey})
	if rec.Code != http.StatusCreated {
		t.Fatalf("状态码应为 201，实际 %d（body=%s）", rec.Code, rec.Body.String())
	}
	req := f.fund.last
	if !req.ClearRequiresRefundState || req.StateFrom != RefundStateFlagged {
		t.Fatalf("flagged 账单应 CAS flagged→resolved，实际 clear=%t from=%q",
			req.ClearRequiresRefundState, req.StateFrom)
	}
}

// TestAdminRefundInvoiceRejectsPartial 部分退款必须 422。
//
// 理由：唯一会累加 `refund_cents` 的写入点（`RefundSettlementAdapter.
// markInvoiceRefundedSQL`）同时把账单置为 `status='refunded'`，
// 而 `recheckRefundable` 只允许 `paid` 账单退款。接受一次部分退款后，
// 账单变成 refunded，剩余额度再也退不出来——钱被永久锁死。
// 本批次不得改那个写入点，因此只接受整单退款。
func TestAdminRefundInvoiceRejectsPartial(t *testing.T) {
	f := newAdminExtraFixture(t)
	f.withLookup(t, []*Invoice{refundableInvoice()}, nil)

	rec := adminExtraServe(f.h, http.MethodPost, "/admin/billing/invoices/11/refunds",
		`{"amount_cents":3000,"reason":"部分退款"}`,
		adminExtraAdminClaims(), map[string]string{IdempotencyHeader: adminExtraValidKey})
	p := wantProblem(t, rec, http.StatusUnprocessableEntity, errs.CodeBILPaymentAmountOutOfRange)
	if !strings.Contains(p.Detail, "整单退款") {
		t.Fatalf("detail 应说明只支持整单退款，实际 %q", p.Detail)
	}
	if f.fund.calls != 0 {
		t.Fatalf("拒绝时不得调用退款，实际 %d 次", f.fund.calls)
	}
}

// TestAdminRefundInvoiceRejectsDisablingRevoke 关闭权益回收必须拒绝（fail-closed）。
func TestAdminRefundInvoiceRejectsDisablingRevoke(t *testing.T) {
	f := newAdminExtraFixture(t)
	f.withLookup(t, []*Invoice{refundableInvoice()}, nil)

	rec := adminExtraServe(f.h, http.MethodPost, "/admin/billing/invoices/11/refunds",
		`{"amount_cents":10000,"reason":"客户要求退款","revoke_entitlements":false}`,
		adminExtraAdminClaims(), map[string]string{IdempotencyHeader: adminExtraValidKey})
	p := wantProblem(t, rec, http.StatusUnprocessableEntity, errs.CodePLTValidationFailed)
	if !strings.Contains(p.Detail, "权益回收") {
		t.Fatalf("detail 应说明权益回收不可关闭，实际 %q", p.Detail)
	}
	if f.fund.calls != 0 {
		t.Fatalf("拒绝时不得调用退款，实际 %d 次", f.fund.calls)
	}
}

// TestAdminRefundInvoiceRejectsNonRefundableTypes 充值/补录/扣款/返利不得退到余额。
func TestAdminRefundInvoiceRejectsNonRefundableTypes(t *testing.T) {
	cases := []string{"recharge", "manual", "deduction", "referral_credit"}
	for _, typ := range cases {
		t.Run(typ, func(t *testing.T) {
			f := newAdminExtraFixture(t)
			inv := refundableInvoice()
			inv.Type = typ
			f.withLookup(t, []*Invoice{inv}, nil)

			rec := adminExtraServe(f.h, http.MethodPost, "/admin/billing/invoices/11/refunds",
				`{"amount_cents":10000,"reason":"客户要求退款"}`,
				adminExtraAdminClaims(), map[string]string{IdempotencyHeader: adminExtraValidKey})
			wantProblem(t, rec, http.StatusConflict, errs.CodeBILInvoiceStatusInvalid)
			if f.fund.calls != 0 {
				t.Fatalf("类型 %s 不得退款，实际调用 %d 次", typ, f.fund.calls)
			}
		})
	}
}

// TestAdminRefundInvoiceRejectsNonPaidStatuses 未付/已取消/已退款都不得再退。
func TestAdminRefundInvoiceRejectsNonPaidStatuses(t *testing.T) {
	cases := []InvoiceStatus{InvoiceUnpaid, InvoiceCancelled, InvoiceRefunded}
	for _, st := range cases {
		t.Run(string(st), func(t *testing.T) {
			f := newAdminExtraFixture(t)
			inv := refundableInvoice()
			inv.Status = st
			f.withLookup(t, []*Invoice{inv}, nil)

			rec := adminExtraServe(f.h, http.MethodPost, "/admin/billing/invoices/11/refunds",
				`{"amount_cents":10000,"reason":"客户要求退款"}`,
				adminExtraAdminClaims(), map[string]string{IdempotencyHeader: adminExtraValidKey})
			wantProblem(t, rec, http.StatusConflict, errs.CodeBILInvoiceStatusInvalid)
		})
	}
}

// TestAdminRefundInvoiceRejectsSameReviewer 复核人不得与操作人相同。
func TestAdminRefundInvoiceRejectsSameReviewer(t *testing.T) {
	f := newAdminExtraFixture(t)
	f.withLookup(t, []*Invoice{refundableInvoice()}, nil)

	rec := adminExtraServe(f.h, http.MethodPost, "/admin/billing/invoices/11/refunds",
		`{"amount_cents":10000,"reason":"客户要求退款","reviewer_id":"9"}`,
		adminExtraAdminClaims(), map[string]string{IdempotencyHeader: adminExtraValidKey})
	wantProblem(t, rec, http.StatusUnprocessableEntity, errs.CodePLTValidationFailed)
}

// TestAdminRefundInvoiceNotFound 账单不存在必须 404。
func TestAdminRefundInvoiceNotFound(t *testing.T) {
	f := newAdminExtraFixture(t)
	f.withLookup(t, nil, nil)

	rec := adminExtraServe(f.h, http.MethodPost, "/admin/billing/invoices/11/refunds",
		`{"amount_cents":10000,"reason":"客户要求退款"}`,
		adminExtraAdminClaims(), map[string]string{IdempotencyHeader: adminExtraValidKey})
	wantProblem(t, rec, http.StatusNotFound, errs.CodePLTNotFound)
}

// TestAdminRefundOrderPicksPayableInvoice 订单退款必须挑出有可退额的已付账单。
func TestAdminRefundOrderPicksPayableInvoice(t *testing.T) {
	f := newAdminExtraFixture(t)
	orderID := uint64(3)
	paid := refundableInvoice()
	paid.OrderID = &orderID
	refunded := refundableInvoice()
	refunded.ID = 12
	refunded.OrderID = &orderID
	refunded.Status = InvoiceRefunded
	refunded.PaidCents = 5000
	refunded.RefundCents = 5000
	f.withLookup(t, []*Invoice{refunded, paid},
		[]*Order{{ID: orderID, OrderNo: "OD-3", UserID: 508, Status: OrderPaid}})

	rec := adminExtraServe(f.h, http.MethodPost, "/admin/billing/orders/3/refunds",
		`{"amount_cents":10000,"reason":"客户要求退款"}`,
		adminExtraAdminClaims(), map[string]string{IdempotencyHeader: adminExtraValidKey})
	if rec.Code != http.StatusCreated {
		t.Fatalf("状态码应为 201，实际 %d（body=%s）", rec.Code, rec.Body.String())
	}
	if f.fund.last.InvoiceID != 11 {
		t.Fatalf("应选中账单 11（唯一仍有可退额的已付账单），实际 %d", f.fund.last.InvoiceID)
	}
}

// TestAdminRefundOrderNoPayableInvoice 订单下没有可退账单必须 409，不能猜一张去退。
func TestAdminRefundOrderNoPayableInvoice(t *testing.T) {
	f := newAdminExtraFixture(t)
	orderID := uint64(3)
	inv := refundableInvoice()
	inv.OrderID = &orderID
	inv.Status = InvoiceRefunded
	inv.RefundCents = inv.PaidCents
	f.withLookup(t, []*Invoice{inv},
		[]*Order{{ID: orderID, OrderNo: "OD-3", UserID: 508, Status: OrderRefunded}})

	rec := adminExtraServe(f.h, http.MethodPost, "/admin/billing/orders/3/refunds",
		`{"amount_cents":10000,"reason":"客户要求退款"}`,
		adminExtraAdminClaims(), map[string]string{IdempotencyHeader: adminExtraValidKey})
	wantProblem(t, rec, http.StatusConflict, errs.CodeBILOrderStatusInvalid)
	if f.fund.calls != 0 {
		t.Fatalf("无账单可退时不得调用退款，实际 %d 次", f.fund.calls)
	}
}

// TestAdminRefundRejectsAnonymous 无 claims 必须 401，不得回退到 0。
func TestAdminRefundRejectsAnonymous(t *testing.T) {
	f := newAdminExtraFixture(t)
	f.withLookup(t, []*Invoice{refundableInvoice()}, nil)

	rec := adminExtraServe(f.h, http.MethodPost, "/admin/billing/invoices/11/refunds",
		`{"amount_cents":10000,"reason":"客户要求退款"}`, nil,
		map[string]string{IdempotencyHeader: adminExtraValidKey})
	wantProblem(t, rec, http.StatusUnauthorized, errs.CodeIDNUnauthenticated)
}

// TestAdminRefundPropagatesRefunderError 退款失败必须如实上抛（不得返回零值）。
func TestAdminRefundPropagatesRefunderError(t *testing.T) {
	f := newAdminExtraFixture(t)
	f.withLookup(t, []*Invoice{refundableInvoice()}, nil)
	f.fund.err = errs.New(errs.CodeBILRefundRequiresEntitlement, "权益回收失败")

	rec := adminExtraServe(f.h, http.MethodPost, "/admin/billing/invoices/11/refunds",
		`{"amount_cents":10000,"reason":"客户要求退款"}`,
		adminExtraAdminClaims(), map[string]string{IdempotencyHeader: adminExtraValidKey})
	wantProblem(t, rec, http.StatusConflict, errs.CodeBILRefundRequiresEntitlement)
}

// ── 用例：手工冲正 ─────────────────────────────────────────────────────

// TestAdminManualReversalHappyPath 红字账单必须是负数，且带原单与复核人。
func TestAdminManualReversalHappyPath(t *testing.T) {
	f := newAdminExtraFixture(t)
	f.withLookup(t, []*Invoice{refundableInvoice()}, nil)

	rec := adminExtraServe(f.h, http.MethodPost,
		"/admin/billing/invoices/11/manual_reversal",
		`{"amount_cents":10000,"reason":"补录账单记错金额，需冲正","reviewer_id":"12"}`,
		adminExtraAdminClaims(), map[string]string{IdempotencyHeader: adminExtraValidKey})
	if rec.Code != http.StatusCreated {
		t.Fatalf("状态码应为 201，实际 %d（body=%s）", rec.Code, rec.Body.String())
	}

	rev := f.rev.inserted
	if rev == nil {
		t.Fatal("冲正仓储未被调用")
	}
	if rev.AmountCents != -10000 || rev.PayableCents != -10000 || rev.PaidCents != -10000 {
		t.Fatalf("红字金额必须全为负（ck_invoice_amounts），实际 amount=%d payable=%d paid=%d",
			rev.AmountCents, rev.PayableCents, rev.PaidCents)
	}
	if rev.Type != "refund" {
		t.Fatalf("红字账单 type 必须为 refund，实际 %q", rev.Type)
	}
	if rev.OriginInvoiceID == nil || *rev.OriginInvoiceID != 11 {
		t.Fatalf("必须挂原单，实际 %+v", rev.OriginInvoiceID)
	}
	// 恒等式 payable = amount - discount - member_discount 必须成立。
	if rev.PayableCents != rev.AmountCents-rev.DiscountCents-rev.MemberDiscountCents {
		t.Fatalf("金额恒等式不成立: %+v", rev)
	}
	if f.rev.insertMeta.ReviewerID != 12 || f.rev.insertMeta.OperatorID != 9 {
		t.Fatalf("复核/操作人错误: %+v", f.rev.insertMeta)
	}

	var body struct {
		Data struct {
			Type         string `json:"type"`
			AmountCents  int64  `json:"amount_cents"`
			PayableCents int64  `json:"payable_cents"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("解析响应失败: %v（body=%s）", err, rec.Body.String())
	}
	if body.Data.AmountCents != -10000 || body.Data.PayableCents != -10000 {
		t.Fatalf("响应金额必须为负数，实际 %+v", body.Data)
	}
}

// TestAdminManualReversalRequiresReviewer 缺复核人必须 422（资金操作需二次复核）。
func TestAdminManualReversalRequiresReviewer(t *testing.T) {
	f := newAdminExtraFixture(t)
	f.withLookup(t, []*Invoice{refundableInvoice()}, nil)

	rec := adminExtraServe(f.h, http.MethodPost,
		"/admin/billing/invoices/11/manual_reversal",
		`{"amount_cents":10000,"reason":"补录账单记错金额，需冲正"}`,
		adminExtraAdminClaims(), map[string]string{IdempotencyHeader: adminExtraValidKey})
	wantProblem(t, rec, http.StatusUnprocessableEntity, errs.CodePLTValidationFailed)
	if f.rev.inserted != nil {
		t.Fatal("缺复核人时不得写入红字账单")
	}
}

// TestAdminManualReversalRequiresReasonLength 原因过短必须 422。
func TestAdminManualReversalRequiresReasonLength(t *testing.T) {
	f := newAdminExtraFixture(t)
	f.withLookup(t, []*Invoice{refundableInvoice()}, nil)

	rec := adminExtraServe(f.h, http.MethodPost,
		"/admin/billing/invoices/11/manual_reversal",
		`{"amount_cents":10000,"reason":"短","reviewer_id":"12"}`,
		adminExtraAdminClaims(), map[string]string{IdempotencyHeader: adminExtraValidKey})
	wantProblem(t, rec, http.StatusUnprocessableEntity, errs.CodePLTValidationFailed)
}

// TestAdminManualReversalRejectsOverpay 冲正金额不得超过原单入账金额。
func TestAdminManualReversalRejectsOverpay(t *testing.T) {
	f := newAdminExtraFixture(t)
	f.withLookup(t, []*Invoice{refundableInvoice()}, nil)

	rec := adminExtraServe(f.h, http.MethodPost,
		"/admin/billing/invoices/11/manual_reversal",
		`{"amount_cents":20000,"reason":"冲正金额超过原单入账金额","reviewer_id":"12"}`,
		adminExtraAdminClaims(), map[string]string{IdempotencyHeader: adminExtraValidKey})
	wantProblem(t, rec, http.StatusUnprocessableEntity, errs.CodeBILPaymentAmountOutOfRange)
	if f.rev.inserted != nil {
		t.Fatal("超额的冲正必须被拒绝，不得写入红字单")
	}
}

// TestAdminManualReversalRejectsRefundInvoice 红字账单本身不能再冲正。
func TestAdminManualReversalRejectsRefundInvoice(t *testing.T) {
	f := newAdminExtraFixture(t)
	inv := refundableInvoice()
	inv.Type = "refund"
	inv.AmountCents, inv.PayableCents, inv.PaidCents = -10000, -10000, -10000
	f.withLookup(t, []*Invoice{inv}, nil)

	rec := adminExtraServe(f.h, http.MethodPost,
		"/admin/billing/invoices/11/manual_reversal",
		`{"amount_cents":10000,"reason":"对红字单再冲正","reviewer_id":"12"}`,
		adminExtraAdminClaims(), map[string]string{IdempotencyHeader: adminExtraValidKey})
	wantProblem(t, rec, http.StatusConflict, errs.CodeBILInvoiceStatusInvalid)
}

// TestAdminManualReversalConflict 已有红字必须 409（同原单至多一张）。
func TestAdminManualReversalConflict(t *testing.T) {
	f := newAdminExtraFixture(t)
	f.withLookup(t, []*Invoice{refundableInvoice()}, nil)
	f.rev.insertErr = ErrRedLetterExists

	rec := adminExtraServe(f.h, http.MethodPost,
		"/admin/billing/invoices/11/manual_reversal",
		`{"amount_cents":10000,"reason":"重复冲正应被拒绝","reviewer_id":"12"}`,
		adminExtraAdminClaims(), map[string]string{IdempotencyHeader: adminExtraValidKey})
	// spec 明确：同原单已有红字 → 409（不是 500，也不得映射成 404）。
	p := wantProblem(t, rec, http.StatusConflict, errs.CodeBILInvoiceStatusInvalid)
	if !strings.Contains(p.Detail, "红字") {
		t.Fatalf("detail 应说明已有红字账单，实际 %q", p.Detail)
	}
}

// ── 用例：退款标记清除 ─────────────────────────────────────────────────

// TestAdminClearRefundRequirementResolutionMapping 每种处理方式只允许对应的前置状态。
func TestAdminClearRefundRequirementResolutionMapping(t *testing.T) {
	cases := []struct {
		name       string
		state      RequiresRefundState
		resolution RefundRequirementResolution
		wantOK     bool
		wantFrom   []RequiresRefundState
	}{
		{"已退款+refunded", RefundStateResolved, ResolutionRefunded, true, []RequiresRefundState{RefundStateResolved}},
		{"已冲抵+offset", RefundStateOffset, ResolutionOffsetByCreditNote, true, []RequiresRefundState{RefundStateOffset}},
		{"flagged+written_off", RefundStateFlagged, ResolutionWrittenOff, true, []RequiresRefundState{RefundStateFlagged, RefundStateInProgress}},
		{"in_progress+written_off", RefundStateInProgress, ResolutionWrittenOff, true, []RequiresRefundState{RefundStateFlagged, RefundStateInProgress}},
		// 关键反例：还没退款就声称"已退款"必须被拒。
		{"flagged+refunded", RefundStateFlagged, ResolutionRefunded, false, nil},
		{"none+written_off", RefundStateNone, ResolutionWrittenOff, false, nil},
		{"cleared+written_off", RefundStateCleared, ResolutionWrittenOff, false, nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newAdminExtraFixture(t)
			inv := refundableInvoice()
			inv.RequiresRefundState = c.state
			if c.state != RefundStateNone {
				inv.RequiresRefund = true
			}
			f.withLookup(t, []*Invoice{inv}, nil)

			body := `{"resolution":"` + string(c.resolution) + `","evidence":"退款单 RF-2026-001"}`
			rec := adminExtraServe(f.h, http.MethodDelete,
				"/admin/billing/invoices/11/refund_requirement", body,
				adminExtraAdminClaims(), map[string]string{IdempotencyHeader: adminExtraValidKey})

			if c.wantOK {
				if rec.Code != http.StatusNoContent {
					t.Fatalf("状态码应为 204，实际 %d（body=%s）", rec.Code, rec.Body.String())
				}
				if f.rev.lastClearID != 11 {
					t.Fatalf("账单 ID 未透传: %d", f.rev.lastClearID)
				}
				if len(f.rev.lastFrom) != len(c.wantFrom) {
					t.Fatalf("前置状态白名单应为 %v，实际 %v", c.wantFrom, f.rev.lastFrom)
				}
				for i := range c.wantFrom {
					if f.rev.lastFrom[i] != c.wantFrom[i] {
						t.Fatalf("前置状态白名单应为 %v，实际 %v", c.wantFrom, f.rev.lastFrom)
					}
				}
				// note 必须带上处理依据与操作人（唯一的事后解释）。
				if !strings.Contains(f.rev.lastNote, "退款单 RF-2026-001") ||
					!strings.Contains(f.rev.lastNote, "9") {
					t.Fatalf("note 应包含处理依据与操作人，实际 %q", f.rev.lastNote)
				}
				return
			}
			wantProblem(t, rec, http.StatusConflict, errs.CodeBILInvoiceStatusInvalid)
			if f.rev.lastClearID != 0 {
				t.Fatal("状态不允许时不得调用 CAS 更新")
			}
		})
	}
}

// TestAdminClearRefundRequirementRejectsBadResolution 非法 resolution 必须 422。
func TestAdminClearRefundRequirementRejectsBadResolution(t *testing.T) {
	f := newAdminExtraFixture(t)
	inv := refundableInvoice()
	inv.RequiresRefund = true
	inv.RequiresRefundState = RefundStateFlagged
	f.withLookup(t, []*Invoice{inv}, nil)

	rec := adminExtraServe(f.h, http.MethodDelete,
		"/admin/billing/invoices/11/refund_requirement",
		`{"resolution":"forgiven","evidence":"退款单 RF-2026-001"}`,
		adminExtraAdminClaims(), map[string]string{IdempotencyHeader: adminExtraValidKey})
	wantProblem(t, rec, http.StatusUnprocessableEntity, errs.CodePLTValidationFailed)
}

// TestAdminClearRefundRequirementRejectsShortEvidence 依据过短必须 422。
func TestAdminClearRefundRequirementRejectsShortEvidence(t *testing.T) {
	f := newAdminExtraFixture(t)
	inv := refundableInvoice()
	inv.RequiresRefund = true
	inv.RequiresRefundState = RefundStateFlagged
	f.withLookup(t, []*Invoice{inv}, nil)

	rec := adminExtraServe(f.h, http.MethodDelete,
		"/admin/billing/invoices/11/refund_requirement",
		`{"resolution":"written_off","evidence":"x"}`,
		adminExtraAdminClaims(), map[string]string{IdempotencyHeader: adminExtraValidKey})
	wantProblem(t, rec, http.StatusUnprocessableEntity, errs.CodePLTValidationFailed)
}

// TestAdminClearRefundRequirementRequiresIdempotencyKey 资金相关必须带幂等键。
func TestAdminClearRefundRequirementRequiresIdempotencyKey(t *testing.T) {
	f := newAdminExtraFixture(t)
	inv := refundableInvoice()
	inv.RequiresRefund = true
	inv.RequiresRefundState = RefundStateFlagged
	f.withLookup(t, []*Invoice{inv}, nil)

	rec := adminExtraServe(f.h, http.MethodDelete,
		"/admin/billing/invoices/11/refund_requirement",
		`{"resolution":"written_off","evidence":"审批单 AP-2026-001"}`,
		adminExtraAdminClaims(), nil)
	wantProblem(t, rec, http.StatusUnprocessableEntity, errs.CodePLTIdempotencyKeyInvalid)
}

// TestAdminClearRefundRequirementCASMiss CAS 未命中必须 409（状态已被别人改过）。
func TestAdminClearRefundRequirementCASMiss(t *testing.T) {
	f := newAdminExtraFixture(t)
	inv := refundableInvoice()
	inv.RequiresRefund = true
	inv.RequiresRefundState = RefundStateFlagged
	f.withLookup(t, []*Invoice{inv}, nil)
	f.rev.clearN = 0

	rec := adminExtraServe(f.h, http.MethodDelete,
		"/admin/billing/invoices/11/refund_requirement",
		`{"resolution":"written_off","evidence":"审批单 AP-2026-001"}`,
		adminExtraAdminClaims(), map[string]string{IdempotencyHeader: adminExtraValidKey})
	wantProblem(t, rec, http.StatusConflict, errs.CodeFINConcurrentModified)
}

// TestAdminClearRefundRequirementNotFound 账单不存在必须 404。
func TestAdminClearRefundRequirementNotFound(t *testing.T) {
	f := newAdminExtraFixture(t)
	f.withLookup(t, nil, nil)

	rec := adminExtraServe(f.h, http.MethodDelete,
		"/admin/billing/invoices/11/refund_requirement",
		`{"resolution":"written_off","evidence":"审批单 AP-2026-001"}`,
		adminExtraAdminClaims(), map[string]string{IdempotencyHeader: adminExtraValidKey})
	wantProblem(t, rec, http.StatusNotFound, errs.CodePLTNotFound)
}

// TestAdminClearRefundRequirementNoClaims 无 claims → 401（不得回退到 0 号操作人）。
func TestAdminClearRefundRequirementNoClaims(t *testing.T) {
	f := newAdminExtraFixture(t)
	inv := refundableInvoice()
	inv.RequiresRefund = true
	inv.RequiresRefundState = RefundStateFlagged
	f.withLookup(t, []*Invoice{inv}, nil)

	rec := adminExtraServe(f.h, http.MethodDelete,
		"/admin/billing/invoices/11/refund_requirement",
		`{"resolution":"written_off","evidence":"审批单 AP-2026-001"}`, nil,
		map[string]string{IdempotencyHeader: adminExtraValidKey})
	wantProblem(t, rec, http.StatusUnauthorized, errs.CodeIDNUnauthenticated)
	if f.rev.lastClearID != 0 {
		t.Fatal("无操作人不得调用 CAS 更新")
	}
}

// TestAdminClearRefundRequirementBadSubjectIs403 claims 主体非法 → 403。
func TestAdminClearRefundRequirementBadSubjectIs403(t *testing.T) {
	f := newAdminExtraFixture(t)
	inv := refundableInvoice()
	inv.RequiresRefund = true
	inv.RequiresRefundState = RefundStateFlagged
	f.withLookup(t, []*Invoice{inv}, nil)

	for _, sub := range []string{"", "abc", "0", "  "} {
		t.Run(sub, func(t *testing.T) {
			rec := adminExtraServe(f.h, http.MethodDelete,
				"/admin/billing/invoices/11/refund_requirement",
				`{"resolution":"written_off","evidence":"审批单 AP-2026-001"}`,
				&authz.Claims{Subject: sub, Type: authz.TypAdmin},
				map[string]string{IdempotencyHeader: adminExtraValidKey})
			wantProblem(t, rec, http.StatusForbidden, errs.CodeIDNForbidden)
		})
	}
	if f.rev.lastClearID != 0 {
		t.Fatal("claims 非法不得调用 CAS 更新")
	}
}

// TestAdminClearRefundRequirementStoreFailureIs500 行锁/CAS 存储故障 → 500。
//
// 不得伪装成 404（客户端会停止重试）或 409（客户端会以为是并发冲突而刷新重试，
// 但根本原因是数据库不可用）。
func TestAdminClearRefundRequirementStoreFailureIs500(t *testing.T) {
	f := newAdminExtraFixture(t)
	inv := refundableInvoice()
	inv.RequiresRefund = true
	inv.RequiresRefundState = RefundStateFlagged
	f.withLookup(t, []*Invoice{inv}, nil)
	f.rev.clearErr = errors.New("db down")

	rec := adminExtraServe(f.h, http.MethodDelete,
		"/admin/billing/invoices/11/refund_requirement",
		`{"resolution":"written_off","evidence":"审批单 AP-2026-001"}`,
		adminExtraAdminClaims(), map[string]string{IdempotencyHeader: adminExtraValidKey})
	wantProblem(t, rec, http.StatusInternalServerError, errs.CodePLTInternal)
}

// TestAdminClearRefundRequirementAuditFailureIs500 状态已落库但审计失败 → 500。
//
// 500 的 detail 按设计恒为空（`errs.WriteProblem` 不外泄内部细节），
// 因此这里只断言状态码与「CAS 确实已执行」：审计失败不能让人误以为
// 整笔操作被回滚——账单状态已经变了，必须进人工补录流程。
func TestAdminClearRefundRequirementAuditFailureIs500(t *testing.T) {
	f := newAdminExtraFixture(t)
	inv := refundableInvoice()
	inv.RequiresRefund = true
	inv.RequiresRefundState = RefundStateFlagged
	f.withLookup(t, []*Invoice{inv}, nil)
	f.auditor.err = errors.New("audit db down")

	rec := adminExtraServe(f.h, http.MethodDelete,
		"/admin/billing/invoices/11/refund_requirement",
		`{"resolution":"written_off","evidence":"审批单 AP-2026-001"}`,
		adminExtraAdminClaims(), map[string]string{IdempotencyHeader: adminExtraValidKey})
	wantProblem(t, rec, http.StatusInternalServerError, errs.CodePLTInternal)
	if f.rev.lastClearID != 11 {
		t.Fatal("审计失败时状态已落库，CAS 应已执行")
	}
}

// TestAdminClearRefundRequirementBadPathID 非法路径 ID → 422。
func TestAdminClearRefundRequirementBadPathID(t *testing.T) {
	f := newAdminExtraFixture(t)

	rec := adminExtraServe(f.h, http.MethodDelete,
		"/admin/billing/invoices/abc/refund_requirement",
		`{"resolution":"written_off","evidence":"审批单 AP-2026-001"}`,
		adminExtraAdminClaims(), map[string]string{IdempotencyHeader: adminExtraValidKey})
	wantProblem(t, rec, http.StatusUnprocessableEntity, errs.CodePLTValidationFailed)
}

// TestAdminRefundRequirementIsSeparateMount 退款标记清除必须由独立的 Mount 注册。
//
// # 为什么这条用例重要
//
// 路由的注册必须与 `cmd/api/routes.go` 的 `apiRoutes` 条目**同批**出现，
// 否则 `verifyRouteTable` 在装配期 panic（整个服务起不来）。而本批不允许改
// 那张表，所以 `DELETE …/refund_requirement` 不能写进 `MountAdminExtra`——
// 否则协调者接线前服务就已经站不起来（同 Mount 的另外七条已在表中，
// 不能一起挪走）。
//
// 与 ticket 的 `TestReopenRoutesAreSeparateMounts`、billing 客户端的
// `TestClientOrderCancelIsSeparateMount` 同一先例。任何人把它挪回
// `MountAdminExtra`，本用例第一条断言即变红，而不是等到线上启动 panic。
func TestAdminRefundRequirementIsSeparateMount(t *testing.T) {
	f := newAdminExtraFixture(t)

	// 只挂 MountAdminExtra：清除标记不得出现在路由表里。
	withoutExtra := chi.NewRouter()
	f.h.MountAdminExtra(withoutExtra)
	req := httptest.NewRequest(http.MethodDelete,
		"/admin/billing/invoices/11/refund_requirement", http.NoBody)
	rec := httptest.NewRecorder()
	withoutExtra.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound && rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("只挂 MountAdminExtra 时清除标记不应可达（实际 %d）——"+
			"请把它移回 MountAdminRefundRequirement", rec.Code)
	}

	// 挂上独立 Mount 后：路由存在（无 claims 时命中 401，而不是 404）。
	withClear := chi.NewRouter()
	f.h.MountAdminExtra(withClear)
	f.h.MountAdminRefundRequirement(withClear)
	req = httptest.NewRequest(http.MethodDelete,
		"/admin/billing/invoices/11/refund_requirement", http.NoBody)
	rec = httptest.NewRecorder()
	withClear.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("挂载后应命中断言 401，实际 %d（%s）", rec.Code, rec.Body.String())
	}
}

// TestRefundStateClearPlan 只有 flagged / in_progress 需要 CAS 推进。
func TestRefundStateClearPlan(t *testing.T) {
	cases := []struct {
		state     RequiresRefundState
		wantClear bool
		wantFrom  RequiresRefundState
	}{
		{RefundStateFlagged, true, RefundStateFlagged},
		{RefundStateInProgress, true, RefundStateInProgress},
		{RefundStateNone, false, ""},
		{RefundStateResolved, false, ""},
		{RefundStateOffset, false, ""},
		{RefundStateCleared, false, ""},
	}
	for _, c := range cases {
		clear, from := refundStateClearPlan(c.state)
		if clear != c.wantClear || from != c.wantFrom {
			t.Fatalf("state=%s: got (clear=%t, from=%q)，期望 (%t, %q)",
				c.state, clear, from, c.wantClear, c.wantFrom)
		}
	}
}

// TestNormalizeAdminSort 空值走默认，非法值必须报 false（不静默回落）。
func TestNormalizeAdminSort(t *testing.T) {
	if got, ok := normalizeAdminSort(""); !ok || got != AdminSortByID {
		t.Fatalf("空 sort 应默认为 id，实际 (%q, %t)", got, ok)
	}
	if got, ok := normalizeAdminSort(AdminSortByCreatedAt); !ok || got != AdminSortByCreatedAt {
		t.Fatalf("created_at 应被接受，实际 (%q, %t)", got, ok)
	}
	if _, ok := normalizeAdminSort("password"); ok {
		t.Fatal("非法排序字段必须被拒绝")
	}
}

// TestAdminProvisionStatusValid 枚举校验必须覆盖全部取值。
func TestAdminProvisionStatusValid(t *testing.T) {
	for _, st := range []AdminProvisionStatus{
		ProvisionStatusNone, ProvisionStatusPending, ProvisionStatusSucceeded, ProvisionStatusFailed,
	} {
		if !st.Valid() {
			t.Fatalf("%q 应为合法状态", st)
		}
	}
	if AdminProvisionStatus("unknown").Valid() {
		t.Fatal("未知状态必须判非法")
	}
}

// TestRefundRequirementResolutionValid 枚举校验。
func TestRefundRequirementResolutionValid(t *testing.T) {
	for _, r := range []RefundRequirementResolution{
		ResolutionRefunded, ResolutionOffsetByCreditNote, ResolutionWrittenOff,
	} {
		if !r.Valid() {
			t.Fatalf("%q 应为合法处理方式", r)
		}
		if len(r.fromStates()) == 0 {
			t.Fatalf("%q 必须有前置状态白名单", r)
		}
	}
	if RefundRequirementResolution("whatever").Valid() {
		t.Fatal("未知处理方式必须判非法")
	}
	if len(RefundRequirementResolution("whatever").fromStates()) != 0 {
		t.Fatal("未知处理方式不得有前置状态白名单")
	}
}

// TestAdminOrderQueryErrorsPropagate 仓储错误必须上抛（不得返回零值）。
func TestAdminOrderQueryErrorsPropagate(t *testing.T) {
	f := newAdminExtraFixture(t)
	boom := errors.New("db down")
	f.orders.countErr = boom

	rec := adminExtraServe(f.h, http.MethodGet, "/admin/billing/orders", "",
		adminExtraAdminClaims(), nil)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("状态码应为 500，实际 %d（body=%s）", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "db down") {
		t.Fatal("响应不得回显内部错误细节")
	}
}

// TestAdminInvoiceQueryMembersErr 会员摘要读取失败必须上抛（不得输出空账号）。
func TestAdminInvoiceQueryMembersErr(t *testing.T) {
	f := newAdminExtraFixture(t)
	f.invoices.items = []AdminInvoiceRecord{{Invoice: *refundableInvoice()}}
	f.users.err = errors.New("identity down")

	rec := adminExtraServe(f.h, http.MethodGet, "/admin/billing/invoices", "",
		adminExtraAdminClaims(), nil)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("状态码应为 500，实际 %d（body=%s）", rec.Code, rec.Body.String())
	}
}
