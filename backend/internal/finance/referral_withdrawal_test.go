package finance

// referral_withdrawal_test.go —— 管理端推荐提现列表的域层与传输层测试。
//
// 四类覆盖（ADR-014 §5）：
//  1. 成功路径：分页与状态过滤透传、DTO 字段映射；
//  2. 参数校验：非法分页、非法 status、user_id 越权参数；
//  3. 依赖故障：仓储错误必须冒泡，不得返回空列表；
//  4. 边界：状态映射 2↔3 互换（DB rejected=2 / paid=3，契约枚举顺序不同）、
//     未知 DB 序号渲染 null、空集渲染 []、金额保持整数分、PII 不出现。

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

// finStubReferralWithdrawals 是 ReferralWithdrawalRepository 的替身。
type finStubReferralWithdrawals struct {
	items []ReferralWithdrawal
	total int64
	err   error

	calls  int
	gotDB  *int8
	gotLim int
	gotOff int
}

func (s *finStubReferralWithdrawals) List(
	_ context.Context, statusDB *int8, limit, offset int,
) ([]ReferralWithdrawal, int64, error) {
	s.calls++
	s.gotDB, s.gotLim, s.gotOff = statusDB, limit, offset
	if s.err != nil {
		return nil, 0, s.err
	}
	return s.items, s.total, nil
}

// newReferralWithdrawalSvc 构造带替身的服务。
func newReferralWithdrawalSvc(t *testing.T, repo *finStubReferralWithdrawals) *ReferralWithdrawalService {
	t.Helper()
	svc, err := NewReferralWithdrawalService(repo)
	if err != nil {
		t.Fatalf("NewReferralWithdrawalService: %v", err)
	}
	return svc
}

// ── 状态映射（最危险的一条）────────────────────────────────────────────

// TestReferralWithdrawalStatusMappingByName 钉住「按名字映射」。
//
// 契约枚举是 pending/approved/paid/rejected/failed，DB 是 0..4 但
// **2=已拒绝、3=已打款**。按序号直传会把「拒绝」显示成「已打款」。
func TestReferralWithdrawalStatusMappingByName(t *testing.T) {
	cases := []struct {
		db   int8
		want string
	}{
		{0, WithdrawalStatusPending},
		{1, WithdrawalStatusApproved},
		{2, WithdrawalStatusRejected},
		{3, WithdrawalStatusPaid},
		{4, WithdrawalStatusFailed},
	}
	for _, c := range cases {
		if got := ReferralWithdrawalStatusFromDB(c.db); got != c.want {
			t.Errorf("DB %d → %q，期望 %q", c.db, got, c.want)
		}
	}

	// 反向：契约值必须落回**同名**的 DB 序号，而不是同序号的 DB 值。
	for _, c := range cases {
		got, ok := ReferralWithdrawalStatusDBValue(c.want)
		if !ok || got != c.db {
			t.Errorf("契约 %q → DB %d（ok=%v），期望 %d", c.want, got, ok, c.db)
		}
	}

	// 最容易写错的两条，单独再钉一次：防止将来有人「顺手」改成按序号。
	if got, _ := ReferralWithdrawalStatusDBValue(WithdrawalStatusPaid); got != 3 {
		t.Fatalf("paid 必须映射到 DB 3（已打款），实际 %d——映射到 2 会把「已拒绝」当「已打款」", got)
	}
	if got, _ := ReferralWithdrawalStatusDBValue(WithdrawalStatusRejected); got != 2 {
		t.Fatalf("rejected 必须映射到 DB 2（已拒绝），实际 %d", got)
	}
}

// TestReferralWithdrawalStatusUnknown 未知序号不得编造契约状态。
//
// 契约把 status 标为 required，所以不能输出 null/空串；也不能编成 pending
// （那会让运营对终态单据重复审批）。正确做法是原样回显 DB 值。
func TestReferralWithdrawalStatusUnknown(t *testing.T) {
	if got := ReferralWithdrawalStatusFromDB(9); got != "9" {
		t.Fatalf("未知 DB 序号 9 → %q，期望 \"9\"（原样回显，不是编造的状态）", got)
	}
	if got := ReferralWithdrawalStatusFromDB(-1); got != "-1" {
		t.Fatalf("负数序号 → %q，期望 \"-1\"", got)
	}
	// 已知值不受影响。
	if got := ReferralWithdrawalStatusFromDB(3); got != WithdrawalStatusPaid {
		t.Fatalf("DB 3 → %q，期望 %q", got, WithdrawalStatusPaid)
	}
	if _, ok := ReferralWithdrawalStatusDBValue("bogus"); ok {
		t.Fatal("未知契约值不应被接受")
	}
}

// ── 服务层 ─────────────────────────────────────────────────────────────

// TestReferralWithdrawalListPassesPagingAndStatus 分页与状态过滤原样透传。
func TestReferralWithdrawalListPassesPagingAndStatus(t *testing.T) {
	repo := &finStubReferralWithdrawals{items: []ReferralWithdrawal{{ID: 1, AmountCents: 100}}, total: 1}
	svc := newReferralWithdrawalSvc(t, repo)

	if _, _, err := svc.List(context.Background(), &ReferralWithdrawalQuery{
		Status: WithdrawalStatusRejected, Limit: 20, Offset: 40,
	}); err != nil {
		t.Fatalf("List: %v", err)
	}
	if repo.gotLim != 20 || repo.gotOff != 40 {
		t.Fatalf("分页未透传: limit=%d offset=%d", repo.gotLim, repo.gotOff)
	}
	if repo.gotDB == nil {
		t.Fatal("status 过滤未透传（gotDB=nil）")
	}
	// 关键：传给仓储的必须是 **DB 序号 2**（已拒绝），不是契约枚举序号。
	if *repo.gotDB != 2 {
		t.Fatalf("status=rejected 传给仓储的是 %d，期望 DB 2", *repo.gotDB)
	}
}

// TestReferralWithdrawalListNoStatusDoesNotFilter 空 status 表示不过滤（nil，不是 0）。
func TestReferralWithdrawalListNoStatusDoesNotFilter(t *testing.T) {
	repo := &finStubReferralWithdrawals{}
	svc := newReferralWithdrawalSvc(t, repo)
	if _, _, err := svc.List(context.Background(), &ReferralWithdrawalQuery{Limit: 20}); err != nil {
		t.Fatalf("List: %v", err)
	}
	if repo.gotDB != nil {
		t.Fatalf("空 status 应传 nil，实际 %v——传 0 会静默只查「待处理」", *repo.gotDB)
	}
}

// TestReferralWithdrawalListRejectsBadPaging 非法分页在发 SQL 前拒绝。
func TestReferralWithdrawalListRejectsBadPaging(t *testing.T) {
	svc := newReferralWithdrawalSvc(t, &finStubReferralWithdrawals{})
	for _, c := range []struct{ limit, off int }{
		{0, 0}, {-1, 0}, {MaxQueryLimit + 1, 0}, {20, -1},
	} {
		if _, _, err := svc.List(context.Background(),
			&ReferralWithdrawalQuery{Limit: c.limit, Offset: c.off}); err == nil {
			t.Fatalf("limit=%d offset=%d 应被拒", c.limit, c.off)
		}
	}
}

// TestReferralWithdrawalListRejectsUnknownStatus 非法 status 返回 REF_STATUS_INVALID（422）。
func TestReferralWithdrawalListRejectsUnknownStatus(t *testing.T) {
	svc := newReferralWithdrawalSvc(t, &finStubReferralWithdrawals{})
	_, _, err := svc.List(context.Background(),
		&ReferralWithdrawalQuery{Status: "done", Limit: 20})
	if err == nil {
		t.Fatal("非法 status 应被拒")
	}
	var be *errs.Error
	if !errors.As(err, &be) || be.Code != errs.CodeREFStatusInvalid {
		t.Fatalf("错误码应为 %s，实际 %v", errs.CodeREFStatusInvalid, err)
	}
	if st := errs.Status(be.Code); st != http.StatusUnprocessableEntity {
		t.Fatalf("状态码应为 422，实际 %d", st)
	}
}

// TestReferralWithdrawalListPropagatesRepoError 仓储故障必须冒泡。
func TestReferralWithdrawalListPropagatesRepoError(t *testing.T) {
	boom := errors.New("db down")
	svc := newReferralWithdrawalSvc(t, &finStubReferralWithdrawals{err: boom})
	items, total, err := svc.List(context.Background(), &ReferralWithdrawalQuery{Limit: 20})
	if !errors.Is(err, boom) {
		t.Fatalf("应返回仓储错误，实际 %v", err)
	}
	if items != nil || total != 0 {
		t.Fatalf("故障时不得返回零值列表: items=%v total=%d", items, total)
	}
}

// TestReferralWithdrawalListNilResult 仓储返回 nil 时上层拿到空切片（不是 nil）。
func TestReferralWithdrawalListNilResult(t *testing.T) {
	svc := newReferralWithdrawalSvc(t, &finStubReferralWithdrawals{items: nil, total: 0})
	items, total, err := svc.List(context.Background(), &ReferralWithdrawalQuery{Limit: 20})
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if items == nil {
		t.Fatal("空结果应返回空切片，nil 会被 JSON 序列化成 null")
	}
	if total != 0 || len(items) != 0 {
		t.Fatalf("total/len = %d/%d", total, len(items))
	}
}

// TestReferralWithdrawalConstructorRejectsNil 构造器必须 fail-closed。
func TestReferralWithdrawalConstructorRejectsNil(t *testing.T) {
	if _, err := NewReferralWithdrawalService(nil); err == nil {
		t.Fatal("nil 仓储应被拒绝")
	}
}

// ── HTTP 层 ────────────────────────────────────────────────────────────

// rwFixture 是带提现列表路由的 HTTP 夹具。
//
// 路由**不在** `Handler.Routes()` 里：`cmd/api` 的 `verifyRouteTable` 逐步核对
// `apiRoutes` 表，本批不得改那张表，所以提现路由挂在独立的
// `MountAdminReferralWithdrawals` 上，测试自己拼一个 router。
type rwFixture struct {
	*finFixture
	repo   *finStubReferralWithdrawals
	router chi.Router
}

// newRwFixture 构造夹具；withService=false 模拟「未接线」。
func newRwFixture(t *testing.T, withService bool) *rwFixture {
	t.Helper()
	base := newFinFixture(t)
	repo := &finStubReferralWithdrawals{}

	deps := HandlerDeps{
		Accounts: base.accounts,
		Ledger:   base.ledger,
		ClaimsFrom: func(context.Context) (*authz.Claims, bool) {
			if base.claims == nil {
				return nil, false
			}
			return base.claims, true
		},
	}
	if withService {
		deps.ReferralWithdrawals = newReferralWithdrawalSvc(t, repo)
	}
	h, err := NewHandler(deps)
	if err != nil {
		t.Fatalf("NewHandler: %v", err)
	}
	base.handler = h

	r := chi.NewRouter()
	h.MountClient(r)
	h.MountAdmin(r)
	h.MountAdminReferralWithdrawals(r)
	return &rwFixture{finFixture: base, repo: repo, router: r}
}

// doRW 发送请求到含提现路由的 router。
func (f *rwFixture) doRW(path string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodGet, path, http.NoBody)
	w := httptest.NewRecorder()
	f.router.ServeHTTP(w, r)
	return w
}

// finSampleWithdrawal 是一条字段齐全的提现单。
//
// ID 取 2^53+1：超出 JS 安全整数，被序列化成数字时前端会静默丢精度。
func finSampleWithdrawal() ReferralWithdrawal {
	paid := time.Date(2026, 11, 20, 9, 30, 0, 0, time.UTC)
	return ReferralWithdrawal{
		ID:                  9007199254740993,
		UserID:              508,
		AmountCents:         12345,
		Method:              "alipay",
		AlipayAccountMasked: "ali***@example.com",
		Status:              WithdrawalStatusPaid,
		RejectReason:        "打款退回",
		VoucherNo:           "202611200001",
		ReviewerName:        "ops",
		CreatedAt:           time.Date(2026, 11, 18, 3, 4, 5, 0, time.UTC),
		PaidAt:              &paid,
	}
}

// TestHandleAdminListReferralWithdrawals 成功路径：字段映射与分页信封。
func TestHandleAdminListReferralWithdrawals(t *testing.T) {
	f := newRwFixture(t, true)
	f.asAdmin()
	f.repo.items = []ReferralWithdrawal{finSampleWithdrawal()}
	f.repo.total = 1

	w := f.doRW("/admin/referral_withdrawals?page=1&page_size=20")
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d，body=%s", w.Code, w.Body.String())
	}

	var env struct {
		Code int `json:"code"`
		Data struct {
			List       []map[string]any `json:"list"`
			Total      int              `json:"total"`
			Page       int              `json:"page"`
			PageSize   int              `json:"page_size"`
			TotalPages int              `json:"total_pages"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &env); err != nil {
		t.Fatalf("body 不是合法 JSON: %v（%s）", err, w.Body.String())
	}
	if env.Code != 0 || env.Data.Total != 1 || env.Data.Page != 1 || env.Data.TotalPages != 1 {
		t.Fatalf("信封异常: %+v", env.Data)
	}
	if len(env.Data.List) != 1 {
		t.Fatalf("list 长度 = %d", len(env.Data.List))
	}

	row := env.Data.List[0]
	// ID 必须是字符串：数字会在前端丢精度。
	if id, ok := row["id"].(string); !ok || id != "9007199254740993" {
		t.Fatalf("id = %#v，期望字符串 \"9007199254740993\"", row["id"])
	}
	// 金额必须是整数分（JSON 数字），不是字符串。
	if amt, ok := row["amount_cents"].(float64); !ok || int64(amt) != 12345 {
		t.Fatalf("amount_cents = %#v", row["amount_cents"])
	}
	if row["status"] != WithdrawalStatusPaid {
		t.Fatalf("status = %#v，期望 %q", row["status"], WithdrawalStatusPaid)
	}
	if row["voucher_no"] != "202611200001" {
		t.Fatalf("voucher_no = %#v", row["voucher_no"])
	}
	if row["reviewer_name"] != "ops" {
		t.Fatalf("reviewer_name = %#v", row["reviewer_name"])
	}
	if row["paid_at"] != "2026-11-20T09:30:00Z" {
		t.Fatalf("paid_at = %#v", row["paid_at"])
	}
	// 不回显 user_id（契约无 user 对象）与 account_no 原文。
	if _, has := row["user_id"]; has {
		t.Error("响应不应含 user_id（契约 ReferralWithdrawal 无 user 字段）")
	}
	if _, has := row["account_no"]; has {
		t.Fatal("响应不得含 account_no（只允许 alipay_account_masked）")
	}
}

// TestHandleAdminListReferralWithdrawalsEmpty 空集必须序列化成 []。
func TestHandleAdminListReferralWithdrawalsEmpty(t *testing.T) {
	f := newRwFixture(t, true)
	f.asAdmin()

	w := f.doRW("/admin/referral_withdrawals")
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d", w.Code)
	}
	var env struct {
		Data struct {
			List  []map[string]any `json:"list"`
			Total int              `json:"total"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &env); err != nil {
		t.Fatalf("body: %v", err)
	}
	if env.Data.List == nil {
		t.Fatalf("空集应为 []，实际 null：%s", w.Body.String())
	}
	if len(env.Data.List) != 0 || env.Data.Total != 0 {
		t.Fatalf("list/total = %d/%d", len(env.Data.List), env.Data.Total)
	}
}

// TestHandleAdminListReferralWithdrawalsNullFields 空字符串字段渲染 null。
func TestHandleAdminListReferralWithdrawalsNullFields(t *testing.T) {
	f := newRwFixture(t, true)
	f.asAdmin()
	f.repo.items = []ReferralWithdrawal{{
		ID:          7,
		AmountCents: 100,
		// balance 方式：无账号、无凭证、无审核人、未打款。
		Method:    "balance",
		Status:    WithdrawalStatusPending,
		CreatedAt: time.Date(2026, 11, 18, 0, 0, 0, 0, time.UTC),
	}}
	f.repo.total = 1

	w := f.doRW("/admin/referral_withdrawals")
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d", w.Code)
	}
	var env struct {
		Data struct {
			List []map[string]any `json:"list"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &env); err != nil {
		t.Fatalf("body: %v", err)
	}
	row := env.Data.List[0]
	for _, k := range []string{"alipay_account_masked", "reject_reason", "voucher_no", "reviewer_name", "paid_at"} {
		v, has := row[k]
		if !has {
			t.Errorf("字段 %q 缺失（应显式为 null）", k)
			continue
		}
		if v != nil {
			t.Errorf("字段 %q = %#v，期望 null", k, v)
		}
	}
}

// TestHandleAdminListReferralWithdrawalsRejectsUserID user_id 参数必须 422。
func TestHandleAdminListReferralWithdrawalsRejectsUserID(t *testing.T) {
	f := newRwFixture(t, true)
	f.asAdmin()

	w := f.doRW("/admin/referral_withdrawals?user_id=508")
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d，期望 422（静默忽略会让「筛选没生效」难查）", w.Code)
	}
	if f.repo.calls != 0 {
		t.Fatal("参数校验失败时不应查询仓储")
	}
}

// TestHandleAdminListReferralWithdrawalsBadStatus 非法 status 走 422 + REF 码。
func TestHandleAdminListReferralWithdrawalsBadStatus(t *testing.T) {
	f := newRwFixture(t, true)
	f.asAdmin()

	w := f.doRW("/admin/referral_withdrawals?status=done")
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d，期望 422", w.Code)
	}
	var p errs.Problem
	if err := json.Unmarshal(w.Body.Bytes(), &p); err != nil {
		t.Fatalf("body: %v", err)
	}
	if p.Code != errs.CodeREFStatusInvalid {
		t.Fatalf("code = %q，期望 %q", p.Code, errs.CodeREFStatusInvalid)
	}
}

// TestHandleAdminListReferralWithdrawalsRequiresAdmin client 令牌必须 403。
func TestHandleAdminListReferralWithdrawalsRequiresAdmin(t *testing.T) {
	f := newRwFixture(t, true)
	f.asClient("508")

	w := f.doRW("/admin/referral_withdrawals")
	if w.Code != http.StatusForbidden {
		t.Fatalf("status = %d，期望 403", w.Code)
	}
}

// TestHandleAdminListReferralWithdrawalsUnauthenticated 无 claims → 401。
func TestHandleAdminListReferralWithdrawalsUnauthenticated(t *testing.T) {
	f := newRwFixture(t, true)
	f.claims = nil

	w := f.doRW("/admin/referral_withdrawals")
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d，期望 401", w.Code)
	}
}

// TestHandleAdminListReferralWithdrawalsNotWired 未接线时 404 而不是空列表。
func TestHandleAdminListReferralWithdrawalsNotWired(t *testing.T) {
	f := newRwFixture(t, false) // 未注入提现列表服务
	f.asAdmin()

	w := f.doRW("/admin/referral_withdrawals")
	if w.Code != http.StatusNotFound {
		t.Fatalf("status = %d，期望 404（未接线不得返回 200 空列表）", w.Code)
	}
	if strings.Contains(w.Body.String(), `"list"`) {
		t.Fatalf("未接线响应不得含 list（会被当成「查询结果为空」）：%s", w.Body.String())
	}
}

// TestHandleAdminListReferralWithdrawalsRepoError 仓储故障 → 500，不返回零值。
func TestHandleAdminListReferralWithdrawalsRepoError(t *testing.T) {
	f := newRwFixture(t, true)
	f.asAdmin()
	f.repo.err = errors.New("db down")

	w := f.doRW("/admin/referral_withdrawals")
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d，期望 500", w.Code)
	}
	if !strings.Contains(w.Body.String(), "内部错误") {
		t.Fatalf("body 应含「内部错误」，实际 %s", w.Body.String())
	}
	// 原始 DB 错误不得外泄。
	if strings.Contains(w.Body.String(), "db down") {
		t.Fatal("响应泄露了内部错误文本")
	}
}

// TestHandleAdminListReferralWithdrawalsUnknownStatusExposesRawDB 未知 DB 序号原样回显。
//
// 契约 `ReferralWithdrawal.status` 是 required，所以既不能输出 null，
// 也不能编一个看似合理的状态（编成 pending 会让运营对终态单据重复审批）。
func TestHandleAdminListReferralWithdrawalsUnknownStatusExposesRawDB(t *testing.T) {
	f := newRwFixture(t, true)
	f.asAdmin()
	f.repo.items = []ReferralWithdrawal{{
		ID: 1, AmountCents: 100, Method: "alipay",
		Status:    ReferralWithdrawalStatusFromDB(9), // "9"
		CreatedAt: time.Date(2026, 11, 18, 0, 0, 0, 0, time.UTC),
	}}
	f.repo.total = 1

	w := f.doRW("/admin/referral_withdrawals")
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d", w.Code)
	}
	var env struct {
		Data struct {
			List []map[string]any `json:"list"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &env); err != nil {
		t.Fatalf("body: %v", err)
	}
	v, has := env.Data.List[0]["status"]
	if !has {
		t.Fatal("status 必须存在（契约 required）")
	}
	if v != "9" {
		t.Fatalf("未知状态应原样回显 \"9\"，实际 %#v", v)
	}
}

// TestHandleAdminListReferralWithdrawalsStatusFilterEndToEnd 端点级的 status 透传。
func TestHandleAdminListReferralWithdrawalsStatusFilterEndToEnd(t *testing.T) {
	f := newRwFixture(t, true)
	f.asAdmin()

	if w := f.doRW("/admin/referral_withdrawals?status=failed"); w.Code != http.StatusOK {
		t.Fatalf("status = %d", w.Code)
	}
	if f.repo.gotDB == nil || *f.repo.gotDB != 4 {
		t.Fatalf("status=failed 应传 DB 4，实际 %v", f.repo.gotDB)
	}
}
