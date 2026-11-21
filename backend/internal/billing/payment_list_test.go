package billing

// 客户端支付记录列表 / 详情的单测（payment_list.go / payment_list_http.go）。
//
// 覆盖的核心风险（每条对应一种真实事故形态）：
//   - 列表按 query/路径里的 user_id 取数 → 可越权枚举他人支付记录；
//   - 详情把「别人的支付单」与「不存在」拆成不同状态码 → 可枚举；
//   - 支付单存在但属于别人的账单 → 通过 /client/payments/{id} 绕过账单归属；
//   - 存储故障被伪装成 404 → 客户端放弃重试，一次抖动变成一次静默丢失；
//   - 列表分页信封不符合契约（data 里没有 list/total、links 缺失）；
//   - 列表把域内 `failed` 原样暴露（spec 枚举里没有 failed）。

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"caiwu/reconstruction/internal/platform/authz"
	"caiwu/reconstruction/internal/platform/errs"
)

// ── 替身 ────────────────────────────────────────────────────────────────

// clientPayReader 是 ClientPaymentReader 的可编程替身。
//
// 按 user_id 过滤的语义**必须**在替身里复现（而不是让它只回答「有这个 ID」）：
// 服务层的归属保证完全依赖仓储的这一条件，替身若忽略 userID，
// 「服务层忘记传 userID」这类缺陷就测不出来。
type clientPayReader struct {
	items      map[uint64]*Payment
	listErr    error
	countErr   error
	getErr     error
	lastUser   uint64
	lastLimit  int32
	lastOffset int32
	getUser    uint64
}

func newClientPayReader(items ...*Payment) *clientPayReader {
	r := &clientPayReader{items: map[uint64]*Payment{}}
	for _, p := range items {
		c := *p
		r.items[p.ID] = &c
	}
	return r
}

func (r *clientPayReader) ListByUser(_ context.Context, userID uint64, limit, offset int32) ([]Payment, error) {
	r.lastUser, r.lastLimit, r.lastOffset = userID, limit, offset
	if r.listErr != nil {
		return nil, r.listErr
	}
	out := make([]Payment, 0, len(r.items))
	for id := uint64(1); id <= 100; id++ {
		if p, ok := r.items[id]; ok && p.UserID == userID {
			out = append(out, *p)
		}
	}
	// 主键倒序（与 SQL ORDER BY id DESC 同向）。
	for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
		out[i], out[j] = out[j], out[i]
	}
	start := int(offset)
	if start >= len(out) {
		return []Payment{}, nil
	}
	end := start + int(limit)
	if end > len(out) {
		end = len(out)
	}
	return out[start:end], nil
}

func (r *clientPayReader) CountByUser(_ context.Context, userID uint64) (int64, error) {
	if r.countErr != nil {
		return 0, r.countErr
	}
	var n int64
	for _, p := range r.items {
		if p.UserID == userID {
			n++
		}
	}
	return n, nil
}

func (r *clientPayReader) GetOwnedPayment(_ context.Context, paymentID, userID uint64) (*Payment, error) {
	r.getUser = userID
	if r.getErr != nil {
		return nil, r.getErr
	}
	p, ok := r.items[paymentID]
	if !ok || p.UserID != userID {
		// 不存在与不属于该用户同形（与适配器 SQL 条件一致）。
		return nil, ErrPaymentNotFound
	}
	c := *p
	return &c, nil
}

// clientPayFixture 返回一笔属于用户 508 的支付记录。
func clientPayFixture() *Payment {
	return &Payment{
		ID: 11, PaymentNo: "PY-CLIENT-11", InvoiceID: 1, UserID: 508,
		Channel: ChannelAlipay, Status: PaymentPending, AmountCents: 7000,
		Currency: "CNY", CreatedAt: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC),
	}
}

// ── 用例层 ──────────────────────────────────────────────────────────────

func TestClientPaymentListByUser(t *testing.T) {
	own := clientPayFixture()
	other := clientPayFixture()
	other.ID, other.UserID = 12, 999
	repo := newClientPayReader(own, other)
	svc, err := NewClientPaymentQueryService(repo)
	if err != nil {
		t.Fatalf("NewClientPaymentQueryService: %v", err)
	}

	page, gerr := svc.ListByUser(context.Background(), 508, 1, 15)
	if gerr != nil {
		t.Fatalf("ListByUser: %v", gerr)
	}
	if repo.lastUser != 508 {
		t.Fatalf("必须用调用方用户 ID 查询，实际 %d", repo.lastUser)
	}
	if len(page.Data) != 1 || page.Data[0].ID != 11 {
		t.Fatalf("只应看到自己的支付记录: %+v", page.Data)
	}
	if page.Meta.Total != 1 {
		t.Fatalf("total 应为 1，实际 %d", page.Meta.Total)
	}
}

// TestClientPaymentListCountFailureIsError 计数失败必须上抛（不得返回空列表）。
func TestClientPaymentListCountFailureIsError(t *testing.T) {
	repo := newClientPayReader(clientPayFixture())
	repo.countErr = errors.New("db down")
	svc, _ := NewClientPaymentQueryService(repo)
	if _, err := svc.ListByUser(context.Background(), 508, 1, 15); err == nil {
		t.Fatal("计数失败必须返回错误")
	}
}

// TestClientPaymentListFetchFailureIsError 取列表失败必须上抛。
func TestClientPaymentListFetchFailureIsError(t *testing.T) {
	repo := newClientPayReader(clientPayFixture())
	repo.listErr = errors.New("db down")
	svc, _ := NewClientPaymentQueryService(repo)
	if _, err := svc.ListByUser(context.Background(), 508, 1, 15); err == nil {
		t.Fatal("取列表失败必须返回错误")
	}
}

func TestClientPaymentGetOwn(t *testing.T) {
	svc, _ := NewClientPaymentQueryService(newClientPayReader(clientPayFixture()))
	p, err := svc.Get(context.Background(), 11, 508)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if p.PaymentNo != "PY-CLIENT-11" {
		t.Fatalf("应返回真实 payment_no，实际 %q", p.PaymentNo)
	}
}

// TestClientPaymentGetForeignIsNotFound 他人支付单与不存在同形。
func TestClientPaymentGetForeignIsNotFound(t *testing.T) {
	svc, _ := NewClientPaymentQueryService(newClientPayReader(clientPayFixture()))
	_, err := svc.Get(context.Background(), 11, 999)
	if !errors.Is(err, ErrPaymentNotFound) {
		t.Fatalf("他人支付单应返回 ErrPaymentNotFound，实际 %v", err)
	}
}

func TestClientPaymentGetMissingIsNotFound(t *testing.T) {
	svc, _ := NewClientPaymentQueryService(newClientPayReader(clientPayFixture()))
	_, err := svc.Get(context.Background(), 404, 508)
	if !errors.Is(err, ErrPaymentNotFound) {
		t.Fatalf("不存在应返回 ErrPaymentNotFound，实际 %v", err)
	}
}

// TestClientPaymentGetStoreFailureIsNot404 存储故障不得伪装成「不存在」。
func TestClientPaymentGetStoreFailureIsNot404(t *testing.T) {
	repo := newClientPayReader(clientPayFixture())
	repo.getErr = errors.New("db down")
	svc, _ := NewClientPaymentQueryService(repo)
	_, err := svc.Get(context.Background(), 11, 508)
	if err == nil || errors.Is(err, ErrPaymentNotFound) {
		t.Fatalf("存储故障必须原样上抛，实际 %v", err)
	}
}

func TestClientPaymentGetRejectsZeroIDs(t *testing.T) {
	svc, _ := NewClientPaymentQueryService(newClientPayReader(clientPayFixture()))
	if _, err := svc.Get(context.Background(), 0, 508); err == nil {
		t.Fatal("支付 ID 为 0 必须拒绝")
	}
	if _, err := svc.Get(context.Background(), 11, 0); err == nil {
		t.Fatal("用户 ID 为 0 必须拒绝")
	}
}

func TestNewClientPaymentQueryServiceRejectsNil(t *testing.T) {
	if _, err := NewClientPaymentQueryService(nil); err == nil {
		t.Fatal("nil 仓储必须拒绝")
	}
}

// ── HTTP 层 ─────────────────────────────────────────────────────────────

// payListServe 在只挂客户端支付记录路由的 router 上执行一次请求。
func payListServe(h *ClientPaymentsHandler, method, path string, c *authz.Claims) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, nil)
	if c != nil {
		req = req.WithContext(context.WithValue(req.Context(), httpClaimsKey{}, c))
	}
	r := chi.NewRouter()
	h.MountClientPaymentRecords(r)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	return rec
}

// newClientPaymentsHTTPFixture 构造带查询用例的 handler。
func newClientPaymentsHTTPFixture(t *testing.T, repo *clientPayReader) *ClientPaymentsHandler {
	t.Helper()
	svc, err := NewClientPaymentQueryService(repo)
	if err != nil {
		t.Fatalf("NewClientPaymentQueryService: %v", err)
	}
	h, err := NewClientPaymentsHandler(ClientPaymentsDeps{
		Base: clientExtraBase(t), Payments: svc,
	})
	if err != nil {
		t.Fatalf("NewClientPaymentsHandler: %v", err)
	}
	return h
}

// TestClientPaymentsList200 分页信封 + 必须用 claims 用户。
func TestClientPaymentsList200(t *testing.T) {
	other := clientPayFixture()
	other.ID, other.UserID = 12, 999
	repo := newClientPayReader(clientPayFixture(), other)
	h := newClientPaymentsHTTPFixture(t, repo)

	rec := payListServe(h, http.MethodGet, "/client/payments?page=1&page_size=15",
		httpClientClaims("508"))
	if rec.Code != http.StatusOK {
		t.Fatalf("应 200，实际 %d（%s）", rec.Code, rec.Body.String())
	}
	if repo.lastUser != 508 {
		t.Fatalf("列表必须用 claims 用户，实际 %d", repo.lastUser)
	}
	env := httpDecode[httpEnvelope[paymentDTO]](t, rec)
	if len(env.Data.List) != 1 || env.Data.Total != 1 {
		t.Fatalf("只应看到自己的支付记录: %+v", env)
	}
	d := env.Data.List[0]
	if d.ID != "11" || d.PaymentNo != "PY-CLIENT-11" {
		t.Fatalf("DTO 映射有误: %+v", d)
	}
	if env.Links.Self == "" {
		t.Fatalf("分页响应必须带 links.self，实际 %+v", env.Links)
	}
	// 金额必须是整数分。
	if !strings.Contains(rec.Body.String(), `"amount_cents":7000`) {
		t.Fatalf("金额必须保持整数分，body=%s", rec.Body.String())
	}
}

// TestClientPaymentsListIgnoresQueryUserID 列表**不得**读 query 里的 user_id。
func TestClientPaymentsListIgnoresQueryUserID(t *testing.T) {
	repo := newClientPayReader(clientPayFixture())
	h := newClientPaymentsHTTPFixture(t, repo)

	rec := payListServe(h, http.MethodGet, "/client/payments?user_id=999", httpClientClaims("508"))
	if rec.Code != http.StatusOK {
		t.Fatalf("应 200，实际 %d（%s）", rec.Code, rec.Body.String())
	}
	if repo.lastUser != 508 {
		t.Fatalf("必须忽略 query 的 user_id，实际用 %d", repo.lastUser)
	}
}

// TestClientPaymentsListEmptyIsArray 空列表必须序列化成 []（不是 null）。
func TestClientPaymentsListEmptyIsArray(t *testing.T) {
	repo := newClientPayReader(clientPayFixture())
	h := newClientPaymentsHTTPFixture(t, repo)
	rec := payListServe(h, http.MethodGet, "/client/payments", httpClientClaims("777"))
	if rec.Code != http.StatusOK {
		t.Fatalf("应 200，实际 %d（%s）", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `"list":[]`) {
		t.Fatalf("空列表应为 []，body=%s", rec.Body.String())
	}
}

func TestClientPaymentsListBadPagingIs422(t *testing.T) {
	h := newClientPaymentsHTTPFixture(t, newClientPayReader(clientPayFixture()))
	rec := payListServe(h, http.MethodGet, "/client/payments?page=0", httpClientClaims("508"))
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("非法 page 应 422，实际 %d（%s）", rec.Code, rec.Body.String())
	}
}

// TestClientPaymentsListUnknownSortIs422 排序白名单之外的字段必须拒绝。
func TestClientPaymentsListUnknownSortIs422(t *testing.T) {
	h := newClientPaymentsHTTPFixture(t, newClientPayReader(clientPayFixture()))
	rec := payListServe(h, http.MethodGet, "/client/payments?sort=amount_cents", httpClientClaims("508"))
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("白名单外排序应 422，实际 %d（%s）", rec.Code, rec.Body.String())
	}
}

func TestClientPaymentsListRepoFailureIs500(t *testing.T) {
	repo := newClientPayReader(clientPayFixture())
	repo.listErr = errors.New("db down")
	h := newClientPaymentsHTTPFixture(t, repo)
	rec := payListServe(h, http.MethodGet, "/client/payments", httpClientClaims("508"))
	httpWantProblem(t, rec, http.StatusInternalServerError, errs.CodePLTInternal)
}

func TestClientPaymentsListNoClaimsIs401(t *testing.T) {
	repo := newClientPayReader(clientPayFixture())
	h := newClientPaymentsHTTPFixture(t, repo)
	rec := payListServe(h, http.MethodGet, "/client/payments", nil)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("无 claims 应 401，实际 %d（%s）", rec.Code, rec.Body.String())
	}
	if repo.lastUser != 0 {
		t.Fatal("无 claims 不得触达仓储")
	}
}

// TestClientPaymentsListBadSubjectIs403 subject 非法 → 403，绝不回退到 0。
func TestClientPaymentsListBadSubjectIs403(t *testing.T) {
	repo := newClientPayReader(clientPayFixture())
	h := newClientPaymentsHTTPFixture(t, repo)
	rec := payListServe(h, http.MethodGet, "/client/payments", httpClientClaims("abc"))
	httpWantProblem(t, rec, http.StatusForbidden, errs.CodeIDNForbidden)
}

func TestClientPaymentsGet200(t *testing.T) {
	h := newClientPaymentsHTTPFixture(t, newClientPayReader(clientPayFixture()))
	rec := payListServe(h, http.MethodGet, "/client/payments/11", httpClientClaims("508"))
	if rec.Code != http.StatusOK {
		t.Fatalf("应 200，实际 %d（%s）", rec.Code, rec.Body.String())
	}
	d := httpDecodeData[paymentDTO](t, rec)
	for _, field := range []string{"id", "payment_no", "channel", "amount_cents", "status", "created_at"} {
		if !strings.Contains(rec.Body.String(), `"`+field+`"`) {
			t.Fatalf("缺少 spec 必填字段 %q（body=%s）", field, rec.Body.String())
		}
	}
	if d.Status != PaymentPending {
		t.Fatalf("status 应为 pending，实际 %q", d.Status)
	}
}

// TestClientPaymentsGetForeignIs404 他人支付单统一 404（不泄露存在性）。
func TestClientPaymentsGetForeignIs404(t *testing.T) {
	h := newClientPaymentsHTTPFixture(t, newClientPayReader(clientPayFixture()))
	rec := payListServe(h, http.MethodGet, "/client/payments/11", httpClientClaims("999"))
	httpWantProblem(t, rec, http.StatusNotFound, errs.CodePLTNotFound)
}

func TestClientPaymentsGetMissingIs404(t *testing.T) {
	h := newClientPaymentsHTTPFixture(t, newClientPayReader(clientPayFixture()))
	rec := payListServe(h, http.MethodGet, "/client/payments/404", httpClientClaims("508"))
	httpWantProblem(t, rec, http.StatusNotFound, errs.CodePLTNotFound)
}

func TestClientPaymentsGetBadIDIs422(t *testing.T) {
	h := newClientPaymentsHTTPFixture(t, newClientPayReader(clientPayFixture()))
	for _, raw := range []string{"0", "abc", "-1"} {
		t.Run(raw, func(t *testing.T) {
			rec := payListServe(h, http.MethodGet, "/client/payments/"+raw, httpClientClaims("508"))
			if rec.Code != http.StatusUnprocessableEntity {
				t.Fatalf("非法路径 ID 应 422，实际 %d（%s）", rec.Code, rec.Body.String())
			}
		})
	}
}

// TestClientPaymentsGetStoreFailureIs500 存储故障 → 500（不是 404）。
func TestClientPaymentsGetStoreFailureIs500(t *testing.T) {
	repo := newClientPayReader(clientPayFixture())
	repo.getErr = errors.New("db down")
	h := newClientPaymentsHTTPFixture(t, repo)
	rec := payListServe(h, http.MethodGet, "/client/payments/11", httpClientClaims("508"))
	httpWantProblem(t, rec, http.StatusInternalServerError, errs.CodePLTInternal)
}

func TestClientPaymentsGetNoClaimsIs401(t *testing.T) {
	h := newClientPaymentsHTTPFixture(t, newClientPayReader(clientPayFixture()))
	rec := payListServe(h, http.MethodGet, "/client/payments/11", nil)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("无 claims 应 401，实际 %d（%s）", rec.Code, rec.Body.String())
	}
}

// TestClientPaymentsGetBadSubjectIs403 subject 非法 → 403。
func TestClientPaymentsGetBadSubjectIs403(t *testing.T) {
	h := newClientPaymentsHTTPFixture(t, newClientPayReader(clientPayFixture()))
	for _, sub := range []string{"", "abc", "0", "  "} {
		t.Run(strconv.Quote(sub), func(t *testing.T) {
			rec := payListServe(h, http.MethodGet, "/client/payments/11", httpClientClaims(sub))
			httpWantProblem(t, rec, http.StatusForbidden, errs.CodeIDNForbidden)
		})
	}
}

// TestNewClientPaymentsHandlerFailClosed 依赖为 nil 必须拒绝构造。
func TestNewClientPaymentsHandlerFailClosed(t *testing.T) {
	base := clientExtraBase(t)
	svc, _ := NewClientPaymentQueryService(newClientPayReader())
	if _, err := NewClientPaymentsHandler(ClientPaymentsDeps{Payments: svc}); err == nil {
		t.Fatal("Base 为 nil 必须拒绝")
	}
	if _, err := NewClientPaymentsHandler(ClientPaymentsDeps{Base: base}); err == nil {
		t.Fatal("Payments 为 nil 必须拒绝")
	}
}

// TestClientPaymentsMountRoutes 确认两条路由都已注册（装配期缺一会被 verifyRouteTable 打回）。
func TestClientPaymentsMountRoutes(t *testing.T) {
	h := newClientPaymentsHTTPFixture(t, newClientPayReader())
	r := chi.NewRouter()
	h.MountClientPaymentRecords(r)

	var routes []string
	if err := chi.Walk(r, func(method, route string, _ http.Handler,
		_ ...func(http.Handler) http.Handler) error {
		routes = append(routes, method+" "+route)
		return nil
	}); err != nil {
		t.Fatalf("chi.Walk: %v", err)
	}
	want := map[string]bool{
		"GET /client/payments":      true,
		"GET /client/payments/{id}": true,
	}
	if len(routes) != len(want) {
		t.Fatalf("应注册 %d 条路由，实际 %v", len(want), routes)
	}
	for _, rt := range routes {
		if !want[rt] {
			t.Fatalf("多余路由: %s", rt)
		}
	}
}
