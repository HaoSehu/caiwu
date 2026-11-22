package finance

// admin_extra_test.go —— 管理端财务运营补充端点的单测。
//
// 覆盖四类（ADR-014 §5）：
//  1. 成功路径 + 字段映射（对账差异 / ack_pending / 两张报表）
//  2. 参数校验（未知状态、缺结论、复核人自审、短依据、日期格式、区间上限）
//  3. 依赖故障（仓储错误必须冒泡成 5xx，**不得**回 200 + 空列表）
//  4. 身份边界（未认证 401、client 令牌 403、越权不得触达仓储）
//
// 全部用内存替身驱动，不触数据库。

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"

	"caiwu/reconstruction/internal/platform/authz"
	"caiwu/reconstruction/internal/platform/errs"
)

// ── 替身 ────────────────────────────────────────────────────────────────

// axStubDiffs 是 DiffLister 替身：记录收到的查询条件。
type axStubDiffs struct {
	list  []ReconciliationDiff
	total int64
	err   error
	calls int
	gotQ  *DiffListQuery
}

func (s *axStubDiffs) ListDiffsPage(_ context.Context, q *DiffListQuery) ([]ReconciliationDiff, int64, error) {
	s.calls++
	cp := *q
	s.gotQ = &cp
	if s.err != nil {
		return nil, 0, s.err
	}
	return s.list, s.total, nil
}

// axStubResolve 是 DiffResolver 替身。
type axStubResolve struct {
	err       error
	calls     int
	gotID     uint64
	gotOp     uint64
	gotStatus DiffStatus
	gotNote   string
}

func (s *axStubResolve) Resolve(_ context.Context, id, operatorID uint64, status DiffStatus, note string) error {
	s.calls++
	s.gotID, s.gotOp, s.gotStatus, s.gotNote = id, operatorID, status, note
	return s.err
}

// axStubAck 是 AckAdminRepository 替身。
type axStubAck struct {
	ops        []Operation
	total      int64
	listErr    error
	resolveN   int64
	resolveErr error

	listCalls    int
	gotLimit     int
	gotOffset    int
	resolveCalls int
	gotID        uint64
	gotOp        uint64
	gotOutcome   AckOutcome
	gotNote      string
}

func (s *axStubAck) ListAckPendingPage(_ context.Context, limit, offset int) ([]Operation, int64, error) {
	s.listCalls++
	s.gotLimit, s.gotOffset = limit, offset
	if s.listErr != nil {
		return nil, 0, s.listErr
	}
	return s.ops, s.total, nil
}

func (s *axStubAck) ResolveAckPending(_ context.Context, id, operatorID uint64, outcome AckOutcome, note string) (int64, error) {
	s.resolveCalls++
	s.gotID, s.gotOp, s.gotOutcome, s.gotNote = id, operatorID, outcome, note
	if s.resolveErr != nil {
		return 0, s.resolveErr
	}
	return s.resolveN, nil
}

// axStubReports 是 ReportRepository 替身。
type axStubReports struct {
	income      []IncomeReportRow
	incomeErr   error
	newUsers    []DayNewUsers
	newUsersErr error
	paid        []DayPaidStat
	paidErr     error

	incomeCalls int
	gotGroupBy  ReportGroupBy
	gotFrom     time.Time
	gotTo       time.Time
}

func (s *axStubReports) ProductIncome(_ context.Context, groupBy ReportGroupBy, from, toExclusive time.Time) ([]IncomeReportRow, error) {
	s.incomeCalls++
	s.gotGroupBy, s.gotFrom, s.gotTo = groupBy, from, toExclusive
	if s.incomeErr != nil {
		return nil, s.incomeErr
	}
	return s.income, nil
}

func (s *axStubReports) NewUsersByDay(_ context.Context, from, toExclusive time.Time) ([]DayNewUsers, error) {
	s.gotFrom, s.gotTo = from, toExclusive
	if s.newUsersErr != nil {
		return nil, s.newUsersErr
	}
	return s.newUsers, nil
}

func (s *axStubReports) PaidByDay(_ context.Context, from, toExclusive time.Time) ([]DayPaidStat, error) {
	s.gotFrom, s.gotTo = from, toExclusive
	if s.paidErr != nil {
		return nil, s.paidErr
	}
	return s.paid, nil
}

// ── 装配 ────────────────────────────────────────────────────────────────

// axFixture 是 AdminExtraHandler 的测试装配。
type axFixture struct {
	diffs   *axStubDiffs
	resolve *axStubResolve
	acks    *axStubAck
	reports *axStubReports
	handler *AdminExtraHandler
	// claims 为 nil 表示「本请求未经鉴权」（中间件缺失的模拟）。
	claims *authz.Claims
}

// newAxFixture 装配一个各依赖均可预置的 Handler。
func newAxFixture(t *testing.T) *axFixture {
	t.Helper()

	f := &axFixture{
		diffs:   &axStubDiffs{total: 1, list: []ReconciliationDiff{axSampleDiff()}},
		resolve: &axStubResolve{},
		acks:    &axStubAck{total: 1, ops: []Operation{axSampleOperation()}, resolveN: 1},
		reports: &axStubReports{
			income:   []IncomeReportRow{axSampleIncomeRow()},
			newUsers: []DayNewUsers{},
			paid:     []DayPaidStat{},
		},
	}

	diffSvc, err := NewDiffAdminService(f.diffs)
	if err != nil {
		t.Fatalf("NewDiffAdminService: %v", err)
	}
	ackSvc, err := NewAckAdminService(f.acks)
	if err != nil {
		t.Fatalf("NewAckAdminService: %v", err)
	}
	reportSvc, err := NewReportService(f.reports)
	if err != nil {
		t.Fatalf("NewReportService: %v", err)
	}
	f.handler, err = NewAdminExtraHandler(AdminExtraDeps{
		Diffs:       diffSvc,
		DiffResolve: f.resolve,
		Acks:        ackSvc,
		Reports:     reportSvc,
		ClaimsFrom: func(context.Context) (*authz.Claims, bool) {
			if f.claims == nil {
				return nil, false
			}
			return f.claims, true
		},
	})
	if err != nil {
		t.Fatalf("NewAdminExtraHandler: %v", err)
	}
	return f
}

// axSampleDiff 是一条字段齐全的对账差异（ID 超出 JS 安全整数）。
func axSampleDiff() ReconciliationDiff {
	resolvedAt := time.Date(2026, 11, 19, 1, 2, 3, 0, time.UTC)
	return ReconciliationDiff{
		ID:            9007199254740995,
		ObjectType:    "finance_account:ledger_vs_account",
		ObjectID:      314,
		ExpectedValue: "1000",
		ActualValue:   "900",
		Status:        DiffOpen,
		Details:       []byte(`{"kind":"ledger_vs_account"}`),
		CreatedAt:     time.Date(2026, 11, 18, 3, 4, 5, 0, time.UTC),
		ResolvedAt:    &resolvedAt,
	}
}

// axSampleOperation 是一条 ack_pending 记录。
func axSampleOperation() Operation {
	return Operation{
		ID:          9007199254740997,
		Scope:       "invoice.pay",
		ActorType:   "client",
		ActorID:     508,
		RequestKey:  "key-0123456789abcdef",
		RequestHash: strings.Repeat("a", 64),
		Status:      OpAckPending,
		ResultJSON:  []byte(`{"invoice_id":"77"}`),
		TraceID:     "tr-abc",
		CreatedAt:   time.Date(2026, 11, 18, 3, 4, 5, 0, time.UTC),
	}
}

// axSampleIncomeRow 是一行商品收入。
func axSampleIncomeRow() IncomeReportRow {
	pid := uint64(42)
	return IncomeReportRow{
		Label:       "云服务器",
		ProductID:   &pid,
		IncomeCents: 123400,
		RefundCents: 3400,
		OrderCount:  7,
	}
}

// asAdmin 让后续请求以指定管理员身份通过鉴权。
func (f *axFixture) asAdmin(subject string) {
	f.claims = &authz.Claims{Subject: subject, Type: authz.TypAdmin, ID: "jti-a", Issuer: "caiwu"}
}

// do 发送一个请求（body 为空则不带请求体）。
func (f *axFixture) do(t *testing.T, method, path, body string, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	var r *http.Request
	if body == "" {
		r = httptest.NewRequest(method, path, http.NoBody)
	} else {
		r = httptest.NewRequest(method, path, strings.NewReader(body))
	}
	r.RemoteAddr = "203.0.113.7:51234"
	for k, v := range headers {
		r.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	router := chi.NewRouter()
	f.handler.MountAdmin(router)
	router.ServeHTTP(w, r)
	return w
}

// axDataList 取出分页信封里的 list 数组。
func axDataList(t *testing.T, w *httptest.ResponseRecorder) []any {
	t.Helper()
	body := finDecode(t, w)
	data, ok := body["data"].(map[string]any)
	if !ok {
		t.Fatalf("data 必须是对象，得到 %T", body["data"])
	}
	arr, ok := data["list"].([]any)
	if !ok {
		t.Fatalf("data.list 必须是数组，得到 %T", data["list"])
	}
	return arr
}

// axFirstItem 取出分页信封里 list 的第一项。
func axFirstItem(t *testing.T, w *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	arr := axDataList(t, w)
	if len(arr) != 1 {
		t.Fatalf("data.list 长度应为 1，得到 %d", len(arr))
	}
	item, ok := arr[0].(map[string]any)
	if !ok {
		t.Fatalf("data.list[0] 必须是对象，得到 %T", arr[0])
	}
	return item
}

// axReportRows 取出报表响应体里的 data 数组（无分页元数据）。
func axReportRows(t *testing.T, w *httptest.ResponseRecorder) []any {
	t.Helper()
	body := finDecode(t, w)
	data, ok := body["data"].(map[string]any)
	if !ok {
		t.Fatalf("data 必须是对象（信封），得到 %T", body["data"])
	}
	arr, ok := data["data"].([]any)
	if !ok {
		t.Fatalf("data.data 必须是数组，得到 %T", data["data"])
	}
	return arr
}

// axIdempotencyHeader 是合法的幂等键请求头。
var axIdempotencyHeader = map[string]string{"Idempotency-Key": "abcdefghij-1234567890"}

// ── 构造与身份 ──────────────────────────────────────────────────────────

// TestAdminExtraNewHandlerFailClosed 任一依赖缺失都必须启动失败。
func TestAdminExtraNewHandlerFailClosed(t *testing.T) {
	diffSvc, _ := NewDiffAdminService(&axStubDiffs{})
	ackSvc, _ := NewAckAdminService(&axStubAck{})
	reportSvc, _ := NewReportService(&axStubReports{})
	claims := func(context.Context) (*authz.Claims, bool) { return nil, false }

	cases := []struct {
		name string
		deps AdminExtraDeps
	}{
		{"缺 Diffs", AdminExtraDeps{DiffResolve: &axStubResolve{}, Acks: ackSvc, Reports: reportSvc, ClaimsFrom: claims}},
		{"缺 DiffResolve", AdminExtraDeps{Diffs: diffSvc, Acks: ackSvc, Reports: reportSvc, ClaimsFrom: claims}},
		{"缺 Acks", AdminExtraDeps{Diffs: diffSvc, DiffResolve: &axStubResolve{}, Reports: reportSvc, ClaimsFrom: claims}},
		{"缺 Reports", AdminExtraDeps{Diffs: diffSvc, DiffResolve: &axStubResolve{}, Acks: ackSvc, ClaimsFrom: claims}},
		{"缺 ClaimsFrom", AdminExtraDeps{Diffs: diffSvc, DiffResolve: &axStubResolve{}, Acks: ackSvc, Reports: reportSvc}},
	}
	for _, tc := range cases {
		if _, err := NewAdminExtraHandler(tc.deps); err == nil {
			t.Errorf("%s：应报错", tc.name)
		}
	}
}

// TestAdminExtraServicesRejectNilRepo 三个服务构造器同样 fail-closed。
func TestAdminExtraServicesRejectNilRepo(t *testing.T) {
	if _, err := NewDiffAdminService(nil); err == nil {
		t.Error("NewDiffAdminService(nil) 应报错")
	}
	if _, err := NewAckAdminService(nil); err == nil {
		t.Error("NewAckAdminService(nil) 应报错")
	}
	if _, err := NewReportService(nil); err == nil {
		t.Error("NewReportService(nil) 应报错")
	}
}

// TestAdminExtraUnauthenticatedIs401 未认证不得触达任何仓储。
func TestAdminExtraUnauthenticatedIs401(t *testing.T) {
	f := newAxFixture(t)
	paths := []struct{ method, path string }{
		{http.MethodGet, "/admin/finance/reconciliation_diffs"},
		{http.MethodPost, "/admin/finance/reconciliation_diffs/1/resolve"},
		{http.MethodGet, "/admin/finance/ack_pending_operations"},
		{http.MethodPost, "/admin/finance/ack_pending_operations/1/resolve"},
		{http.MethodGet, "/admin/finance/reports/product_income?from=2026-11-01&to=2026-11-02"},
		{http.MethodGet, "/admin/finance/reports/new_customer_daily?from=2026-11-01&to=2026-11-02"},
	}
	for _, p := range paths {
		w := f.do(t, p.method, p.path, "", nil)
		if w.Code != http.StatusUnauthorized {
			t.Errorf("%s %s: status = %d，期望 401（%s）", p.method, p.path, w.Code, w.Body.String())
		}
	}
	if f.diffs.calls != 0 || f.resolve.calls != 0 || f.acks.listCalls != 0 || f.reports.incomeCalls != 0 {
		t.Fatal("未认证请求不得触达任何仓储")
	}
}

// TestAdminExtraClientTokenIs403 client 令牌不得进入管理端运营面。
func TestAdminExtraClientTokenIs403(t *testing.T) {
	f := newAxFixture(t)
	f.claims = &authz.Claims{Subject: "508", Type: authz.TypClient, ID: "jti-c", Issuer: "caiwu"}

	w := f.do(t, http.MethodGet, "/admin/finance/ack_pending_operations", "", nil)
	if w.Code != http.StatusForbidden {
		t.Fatalf("client 令牌 status = %d，期望 403（%s）", w.Code, w.Body.String())
	}
	if f.acks.listCalls != 0 {
		t.Fatal("client 令牌不得触达管理端仓储")
	}
}

// ── 对账差异 ────────────────────────────────────────────────────────────

// TestAdminListDiffsSuccess 分页形状、字段映射与 ID 字符串化。
func TestAdminListDiffsSuccess(t *testing.T) {
	f := newAxFixture(t)
	f.asAdmin("1")

	w := f.do(t, http.MethodGet, "/admin/finance/reconciliation_diffs?page=2&page_size=15", "", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d（%s）", w.Code, w.Body.String())
	}
	item := axFirstItem(t, w)
	if item["id"] != "9007199254740995" {
		t.Fatalf("id 必须是字符串：%v", item["id"])
	}
	if item["object_id"] != "314" {
		t.Fatalf("object_id 必须是字符串：%v", item["object_id"])
	}
	if item["object_type"] != "finance_account:ledger_vs_account" ||
		item["expected_value"] != "1000" || item["actual_value"] != "900" ||
		item["status"] != "open" {
		t.Fatalf("字段映射错误：%v", item)
	}
	details, ok := item["details"].(map[string]any)
	if !ok || details["kind"] != "ledger_vs_account" {
		t.Fatalf("details 必须透传为对象：%v", item["details"])
	}
	if item["resolved_at"] != "2026-11-19T01:02:03Z" {
		t.Fatalf("resolved_at 格式错误：%v", item["resolved_at"])
	}
	meta := finMeta(t, finDecode(t, w))
	if finInt(t, meta, "total") != 1 || finInt(t, meta, "page") != 2 || finInt(t, meta, "page_size") != 15 {
		t.Fatalf("分页元数据错误：%v", meta)
	}
	if f.diffs.gotQ.Offset != 15 || f.diffs.gotQ.Limit != 15 {
		t.Fatalf("分页未下推到仓储：%+v", f.diffs.gotQ)
	}
}

// TestAdminListDiffsStatusFilter 状态过滤：空表示不限，非法值 422 且不触达仓储。
func TestAdminListDiffsStatusFilter(t *testing.T) {
	f := newAxFixture(t)
	f.asAdmin("1")

	if w := f.do(t, http.MethodGet, "/admin/finance/reconciliation_diffs?status=resolved", "", nil); w.Code != http.StatusOK {
		t.Fatalf("合法状态 status = %d（%s）", w.Code, w.Body.String())
	}
	if f.diffs.gotQ.Status != DiffResolved {
		t.Fatalf("状态未下推：%q", f.diffs.gotQ.Status)
	}

	f.diffs.calls = 0
	w := f.do(t, http.MethodGet, "/admin/finance/reconciliation_diffs?status=bogus", "", nil)
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("非法状态 status = %d，期望 422（%s）", w.Code, w.Body.String())
	}
	if f.diffs.calls != 0 {
		t.Fatal("非法状态不得触达仓储（静默返回空集会让人误以为没有差异）")
	}
}

// TestAdminListDiffsDatabaseError 数据库故障必须 5xx，不得回 200 + 空列表。
func TestAdminListDiffsDatabaseError(t *testing.T) {
	f := newAxFixture(t)
	f.asAdmin("1")
	f.diffs.err = errors.New("db down")

	w := f.do(t, http.MethodGet, "/admin/finance/reconciliation_diffs", "", nil)
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d，期望 500（%s）", w.Code, w.Body.String())
	}
	if strings.Contains(w.Body.String(), `"list"`) {
		t.Fatalf("错误响应不得携带列表字段：%s", w.Body.String())
	}
}

// TestAdminListDiffsEmptyRendersArray 空结果序列化成 []，不是 null。
func TestAdminListDiffsEmptyRendersArray(t *testing.T) {
	f := newAxFixture(t)
	f.asAdmin("1")
	f.diffs.list, f.diffs.total = nil, 0

	w := f.do(t, http.MethodGet, "/admin/finance/reconciliation_diffs", "", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d", w.Code)
	}
	if arr := axDataList(t, w); len(arr) != 0 {
		t.Fatalf("应为空数组，得到 %v", arr)
	}
}

// TestAdminResolveDiffSuccess 处理差异：操作人取自 claims，note 透传。
func TestAdminResolveDiffSuccess(t *testing.T) {
	f := newAxFixture(t)
	f.asAdmin("7")

	w := f.do(t, http.MethodPost, "/admin/finance/reconciliation_diffs/9007199254740995/resolve",
		`{"status":"resolved","note":"已核对台账与账户，差额来自校准批次"}`,
		map[string]string{"Content-Type": "application/json"})
	if w.Code != http.StatusNoContent {
		t.Fatalf("status = %d，期望 204（%s）", w.Code, w.Body.String())
	}
	if f.resolve.gotID != 9007199254740995 || f.resolve.gotOp != 7 {
		t.Fatalf("ID/操作人错误：%d/%d", f.resolve.gotID, f.resolve.gotOp)
	}
	if f.resolve.gotStatus != DiffResolved {
		t.Fatalf("状态错误：%q", f.resolve.gotStatus)
	}
	if !strings.Contains(f.resolve.gotNote, "校准批次") {
		t.Fatalf("note 未透传：%q", f.resolve.gotNote)
	}
}

// TestAdminResolveDiffValidation 参数校验：状态白名单、note 长度、路径 ID。
func TestAdminResolveDiffValidation(t *testing.T) {
	cases := []struct {
		name string
		path string
		body string
		want int
	}{
		{
			name: "状态不可设为 open",
			path: "/admin/finance/reconciliation_diffs/1/resolve",
			body: `{"status":"open","note":"理由足够长了吧"}`,
			want: http.StatusUnprocessableEntity,
		},
		{
			name: "状态不在白名单",
			path: "/admin/finance/reconciliation_diffs/1/resolve",
			body: `{"status":"deleted","note":"理由足够长了吧"}`,
			want: http.StatusUnprocessableEntity,
		},
		{
			name: "note 过短",
			path: "/admin/finance/reconciliation_diffs/1/resolve",
			body: `{"status":"resolved","note":"ok"}`,
			want: http.StatusUnprocessableEntity,
		},
		{
			name: "路径 ID 非数字",
			path: "/admin/finance/reconciliation_diffs/abc/resolve",
			body: `{"status":"resolved","note":"理由足够长了吧"}`,
			want: http.StatusUnprocessableEntity,
		},
		{
			name: "路径 ID 为 0",
			path: "/admin/finance/reconciliation_diffs/0/resolve",
			body: `{"status":"resolved","note":"理由足够长了吧"}`,
			want: http.StatusUnprocessableEntity,
		},
		{
			name: "未知字段",
			path: "/admin/finance/reconciliation_diffs/1/resolve",
			body: `{"status":"resolved","note":"理由足够长了吧","extra":1}`,
			want: http.StatusUnprocessableEntity,
		},
	}
	for _, tc := range cases {
		f := newAxFixture(t)
		f.asAdmin("1")
		w := f.do(t, http.MethodPost, tc.path, tc.body, nil)
		if w.Code != tc.want {
			t.Errorf("%s：status = %d，期望 %d（%s）", tc.name, w.Code, tc.want, w.Body.String())
		}
		if f.resolve.calls != 0 {
			t.Errorf("%s：校验失败不得触达仓储", tc.name)
		}
	}
}

// TestAdminResolveDiffConflictIs409 服务层的「已被处理」必须原样透出为 409。
func TestAdminResolveDiffConflictIs409(t *testing.T) {
	f := newAxFixture(t)
	f.asAdmin("1")
	f.resolve.err = errs.New(errs.CodeFINConcurrentModified, "该差异已被处理")

	w := f.do(t, http.MethodPost, "/admin/finance/reconciliation_diffs/1/resolve",
		`{"status":"ignored","note":"长期可接受差异，已确认"}`, nil)
	if w.Code != http.StatusConflict {
		t.Fatalf("status = %d，期望 409（%s）", w.Code, w.Body.String())
	}
	p := finProblem(t, w)
	if p.Code != errs.CodeFINConcurrentModified {
		t.Fatalf("错误码 = %q", p.Code)
	}
}

// ── ack_pending ─────────────────────────────────────────────────────────

// TestAdminListAckPendingSuccess 分页与字段映射。
func TestAdminListAckPendingSuccess(t *testing.T) {
	f := newAxFixture(t)
	f.asAdmin("1")

	w := f.do(t, http.MethodGet, "/admin/finance/ack_pending_operations?page=3&page_size=10", "", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d（%s）", w.Code, w.Body.String())
	}
	item := axFirstItem(t, w)
	if item["id"] != "9007199254740997" || item["scope"] != "invoice.pay" ||
		item["actor_id"] != "508" || item["status"] != "ack_pending" {
		t.Fatalf("字段映射错误：%v", item)
	}
	result, ok := item["result"].(map[string]any)
	if !ok || result["invoice_id"] != "77" {
		t.Fatalf("result 必须透传为对象：%v", item["result"])
	}
	// error 为空必须渲染 null（不是空串）。
	if item["error"] != nil {
		t.Fatalf("error 应为 null：%v", item["error"])
	}
	if f.acks.gotLimit != 10 || f.acks.gotOffset != 20 {
		t.Fatalf("分页未下推：limit=%d offset=%d", f.acks.gotLimit, f.acks.gotOffset)
	}
}

// TestAdminListAckPendingDatabaseError 数据库故障不得回 200。
func TestAdminListAckPendingDatabaseError(t *testing.T) {
	f := newAxFixture(t)
	f.asAdmin("1")
	f.acks.listErr = errors.New("db down")

	w := f.do(t, http.MethodGet, "/admin/finance/ack_pending_operations", "", nil)
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d，期望 500（%s）", w.Code, w.Body.String())
	}
}

// TestAdminResolveAckPendingSuccess 核销成功：结论 + 依据 + 复核人写进说明。
func TestAdminResolveAckPendingSuccess(t *testing.T) {
	f := newAxFixture(t)
	f.asAdmin("11")

	w := f.do(t, http.MethodPost, "/admin/finance/ack_pending_operations/9007199254740997/resolve",
		`{"outcome":"confirmed_failure","evidence":"网关流水号在支付宝账单中查无此单","reviewer_id":"12"}`,
		axIdempotencyHeader)
	if w.Code != http.StatusNoContent {
		t.Fatalf("status = %d，期望 204（%s）", w.Code, w.Body.String())
	}
	if f.acks.gotID != 9007199254740997 || f.acks.gotOp != 11 {
		t.Fatalf("ID/操作人错误：%d/%d", f.acks.gotID, f.acks.gotOp)
	}
	// 结论必须以结构化形式交给仓储（由它决定终态），不能只拼在说明文字里。
	if f.acks.gotOutcome != AckConfirmedFailure {
		t.Fatalf("结论未下推：%q", f.acks.gotOutcome)
	}
	note := f.acks.gotNote
	for _, want := range []string{"confirmed_failure", "支付宝账单中查无此单", "reviewer=12"} {
		if !strings.Contains(note, want) {
			t.Fatalf("核销说明缺少 %q：%q", want, note)
		}
	}
}

// TestAdminResolveAckPendingRequiresIdempotencyKey 缺幂等键必须 422 且不触达仓储。
func TestAdminResolveAckPendingRequiresIdempotencyKey(t *testing.T) {
	f := newAxFixture(t)
	f.asAdmin("11")

	body := `{"outcome":"confirmed_failure","evidence":"网关流水号在支付宝账单中查无此单","reviewer_id":"12"}`
	w := f.do(t, http.MethodPost, "/admin/finance/ack_pending_operations/1/resolve", body, nil)
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("缺幂等键 status = %d，期望 422（%s）", w.Code, w.Body.String())
	}
	if p := finProblem(t, w); p.Code != errs.CodePLTIdempotencyKeyInvalid {
		t.Fatalf("错误码 = %q", p.Code)
	}
	if f.acks.resolveCalls != 0 {
		t.Fatal("缺幂等键不得触达仓储")
	}
}

// TestAdminResolveAckPendingValidation 核销参数校验（双人复核是关键）。
func TestAdminResolveAckPendingValidation(t *testing.T) {
	const path = "/admin/finance/ack_pending_operations/1/resolve"
	cases := []struct {
		name string
		body string
		want int
	}{
		{
			name: "缺复核人",
			body: `{"outcome":"confirmed_success","evidence":"资金已到账并核对完毕"}`,
			want: http.StatusUnprocessableEntity,
		},
		{
			name: "复核人为 0",
			body: `{"outcome":"confirmed_success","evidence":"资金已到账并核对完毕","reviewer_id":"0"}`,
			want: http.StatusUnprocessableEntity,
		},
		{
			name: "复核人等于操作人",
			body: `{"outcome":"confirmed_success","evidence":"资金已到账并核对完毕","reviewer_id":"11"}`,
			want: http.StatusForbidden,
		},
		{
			name: "结论不在白名单",
			body: `{"outcome":"whatever","evidence":"资金已到账并核对完毕","reviewer_id":"12"}`,
			want: http.StatusUnprocessableEntity,
		},
		{
			name: "依据过短",
			body: `{"outcome":"confirmed_success","evidence":"ok","reviewer_id":"12"}`,
			want: http.StatusUnprocessableEntity,
		},
		{
			name: "依据仅空白",
			body: `{"outcome":"confirmed_success","evidence":"              ","reviewer_id":"12"}`,
			want: http.StatusUnprocessableEntity,
		},
		{
			name: "依据超过列宽（拼装后 > 1000）",
			body: `{"outcome":"confirmed_success","evidence":"` + strings.Repeat("依", 1000) + `","reviewer_id":"12"}`,
			want: http.StatusUnprocessableEntity,
		},
		{
			name: "未知字段",
			body: `{"outcome":"confirmed_success","evidence":"资金已到账并核对完毕","reviewer_id":"12","x":1}`,
			want: http.StatusUnprocessableEntity,
		},
	}
	for _, tc := range cases {
		f := newAxFixture(t)
		f.asAdmin("11")
		w := f.do(t, http.MethodPost, path, tc.body, axIdempotencyHeader)
		if w.Code != tc.want {
			t.Errorf("%s：status = %d，期望 %d（%s）", tc.name, w.Code, tc.want, w.Body.String())
		}
		if f.acks.resolveCalls != 0 {
			t.Errorf("%s：校验失败不得触达仓储", tc.name)
		}
	}
}

// TestAdminResolveAckPendingAlreadyResolved 条件更新返回 0 行 → 409（不是静默成功）。
func TestAdminResolveAckPendingAlreadyResolved(t *testing.T) {
	f := newAxFixture(t)
	f.asAdmin("11")
	f.acks.resolveN = 0

	w := f.do(t, http.MethodPost, "/admin/finance/ack_pending_operations/9/resolve",
		`{"outcome":"confirmed_success","evidence":"资金已到账并核对完毕","reviewer_id":"12"}`,
		axIdempotencyHeader)
	if w.Code != http.StatusConflict {
		t.Fatalf("status = %d，期望 409（%s）", w.Code, w.Body.String())
	}
	if p := finProblem(t, w); p.Code != errs.CodeFINConcurrentModified {
		t.Fatalf("错误码 = %q", p.Code)
	}
}

// TestAdminResolveAckPendingDatabaseError 仓储故障必须冒泡成 5xx。
func TestAdminResolveAckPendingDatabaseError(t *testing.T) {
	f := newAxFixture(t)
	f.asAdmin("11")
	f.acks.resolveErr = errors.New("db down")

	w := f.do(t, http.MethodPost, "/admin/finance/ack_pending_operations/9/resolve",
		`{"outcome":"confirmed_success","evidence":"资金已到账并核对完毕","reviewer_id":"12"}`,
		axIdempotencyHeader)
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d，期望 500（%s）", w.Code, w.Body.String())
	}
}

// ── 报表 ────────────────────────────────────────────────────────────────

// TestAdminProductIncomeReportSuccess 报表响应形状与字段映射。
func TestAdminProductIncomeReportSuccess(t *testing.T) {
	f := newAxFixture(t)
	f.asAdmin("1")

	w := f.do(t, http.MethodGet,
		"/admin/finance/reports/product_income?from=2026-11-01&to=2026-11-03&group_by=product", "", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d（%s）", w.Code, w.Body.String())
	}
	rows := axReportRows(t, w)
	if len(rows) != 1 {
		t.Fatalf("行数 = %d，期望 1", len(rows))
	}
	row, ok := rows[0].(map[string]any)
	if !ok {
		t.Fatalf("行必须是对象：%T", rows[0])
	}
	if row["label"] != "云服务器" || row["product_id"] != "42" {
		t.Fatalf("字段映射错误：%v", row)
	}
	if finInt(t, row, "income_cents") != 123400 || finInt(t, row, "refund_cents") != 3400 ||
		finInt(t, row, "order_count") != 7 {
		t.Fatalf("金额/订单数错误：%v", row)
	}
	if f.reports.gotGroupBy != ReportGroupByProduct {
		t.Fatalf("group_by 未下推：%q", f.reports.gotGroupBy)
	}
	wantFrom := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	wantTo := time.Date(2026, 11, 4, 0, 0, 0, 0, time.UTC)
	if !f.reports.gotFrom.Equal(wantFrom) || !f.reports.gotTo.Equal(wantTo) {
		t.Fatalf("时间窗 = [%v, %v)，期望 [%v, %v)", f.reports.gotFrom, f.reports.gotTo, wantFrom, wantTo)
	}
}

// TestAdminProductIncomeReportDefaultsGroupBy 缺省 group_by 取 product。
func TestAdminProductIncomeReportDefaultsGroupBy(t *testing.T) {
	f := newAxFixture(t)
	f.asAdmin("1")

	w := f.do(t, http.MethodGet,
		"/admin/finance/reports/product_income?from=2026-11-01&to=2026-11-01", "", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d（%s）", w.Code, w.Body.String())
	}
	if f.reports.gotGroupBy != ReportGroupByProduct {
		t.Fatalf("缺省 group_by 应为 product，得到 %q", f.reports.gotGroupBy)
	}
}

// TestAdminProductIncomeReportValidation 日期与分组维度的校验。
func TestAdminProductIncomeReportValidation(t *testing.T) {
	const base = "/admin/finance/reports/product_income"
	cases := []struct {
		name  string
		query string
	}{
		{"缺 from", "?to=2026-11-02"},
		{"缺 to", "?from=2026-11-01"},
		{"from 格式非法", "?from=2026/11/01&to=2026-11-02"},
		{"to 是时间戳", "?from=2026-11-01&to=2026-11-02T00:00:00Z"},
		{"to 早于 from", "?from=2026-11-05&to=2026-11-01"},
		{"区间超上限", "?from=2020-01-01&to=2026-11-01"},
		{"未知 group_by", "?from=2026-11-01&to=2026-11-02&group_by=user"},
	}
	for _, tc := range cases {
		f := newAxFixture(t)
		f.asAdmin("1")
		w := f.do(t, http.MethodGet, base+tc.query, "", nil)
		if w.Code != http.StatusUnprocessableEntity {
			t.Errorf("%s：status = %d，期望 422（%s）", tc.name, w.Code, w.Body.String())
		}
		if f.reports.incomeCalls != 0 {
			t.Errorf("%s：校验失败不得触达仓储", tc.name)
		}
	}
}

// TestAdminProductIncomeReportDatabaseError 仓储故障不得回 200 + 空报表。
func TestAdminProductIncomeReportDatabaseError(t *testing.T) {
	f := newAxFixture(t)
	f.asAdmin("1")
	f.reports.incomeErr = errors.New("db down")

	w := f.do(t, http.MethodGet,
		"/admin/finance/reports/product_income?from=2026-11-01&to=2026-11-02", "", nil)
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d，期望 500（%s）", w.Code, w.Body.String())
	}
}

// TestAdminNewCustomerDailyReportFillsMissingDays 日序列必须补全（缺行会让
// 「当天零新增」被读成「数据缺失」）。
func TestAdminNewCustomerDailyReportFillsMissingDays(t *testing.T) {
	f := newAxFixture(t)
	f.asAdmin("1")
	// 仓储只返回中间一天的新增与最后一天的付费。
	f.reports.newUsers = []DayNewUsers{{Day: "2026-11-02", Count: 3}}
	f.reports.paid = []DayPaidStat{{Day: "2026-11-03", PaidUsers: 2, IncomeCents: 9900}}

	w := f.do(t, http.MethodGet,
		"/admin/finance/reports/new_customer_daily?from=2026-11-01&to=2026-11-03", "", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d（%s）", w.Code, w.Body.String())
	}
	rows := axReportRows(t, w)
	if len(rows) != 3 {
		t.Fatalf("应补全为 3 行，得到 %d（%v）", len(rows), rows)
	}
	first := rows[0].(map[string]any)
	second := rows[1].(map[string]any)
	third := rows[2].(map[string]any)
	if first["date"] != "2026-11-01" || finInt(t, first, "new_users") != 0 ||
		finInt(t, first, "paid_users") != 0 || finInt(t, first, "income_cents") != 0 {
		t.Fatalf("首日应为全零：%v", first)
	}
	if second["date"] != "2026-11-02" || finInt(t, second, "new_users") != 3 {
		t.Fatalf("次日新增错误：%v", second)
	}
	if third["date"] != "2026-11-03" || finInt(t, third, "paid_users") != 2 ||
		finInt(t, third, "income_cents") != 9900 {
		t.Fatalf("末日付费错误：%v", third)
	}
}

// TestAdminNewCustomerDailyReportValidation 复用同一套日期校验。
func TestAdminNewCustomerDailyReportValidation(t *testing.T) {
	f := newAxFixture(t)
	f.asAdmin("1")

	w := f.do(t, http.MethodGet, "/admin/finance/reports/new_customer_daily?to=2026-11-03", "", nil)
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d，期望 422（%s）", w.Code, w.Body.String())
	}
}

// TestAdminNewCustomerDailyReportDatabaseError 两个数据源任一失败都必须 5xx。
func TestAdminNewCustomerDailyReportDatabaseError(t *testing.T) {
	for _, tc := range []struct {
		name string
		set  func(*axStubReports)
	}{
		{"新增会员查询失败", func(r *axStubReports) { r.newUsersErr = errors.New("db down") }},
		{"付费统计查询失败", func(r *axStubReports) { r.paidErr = errors.New("db down") }},
	} {
		f := newAxFixture(t)
		f.asAdmin("1")
		tc.set(f.reports)

		w := f.do(t, http.MethodGet,
			"/admin/finance/reports/new_customer_daily?from=2026-11-01&to=2026-11-03", "", nil)
		if w.Code != http.StatusInternalServerError {
			t.Errorf("%s：status = %d，期望 500（%s）", tc.name, w.Code, w.Body.String())
		}
	}
}

// ── 服务层直测（不经 HTTP）────────────────────────────────────────────

// TestAdminExtraReportWindowRejectsSpan 区间上限是正确性约束，不是性能优化。
func TestAdminExtraReportWindowRejectsSpan(t *testing.T) {
	from := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	// 正好 MaxReportSpanDays 天（含首尾）通过
	okEnd := from.AddDate(0, 0, MaxReportSpanDays-1)
	if _, _, err := reportWindow(from, okEnd); err != nil {
		t.Fatalf("%d 天应通过：%v", MaxReportSpanDays, err)
	}
	if _, _, err := reportWindow(from, okEnd.AddDate(0, 0, 1)); err == nil {
		t.Fatal("超上限应被拒绝")
	}
}

// TestAdminExtraReportWindowNormalizesTime 任意时刻的时间戳都按 UTC 日期归一。
func TestAdminExtraReportWindowNormalizesTime(t *testing.T) {
	from := time.Date(2026, 11, 1, 23, 59, 59, 0, time.UTC)
	to := time.Date(2026, 11, 2, 0, 0, 1, 0, time.UTC)
	start, end, err := reportWindow(from, to)
	if err != nil {
		t.Fatalf("reportWindow: %v", err)
	}
	if !start.Equal(time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("start = %v", start)
	}
	if !end.Equal(time.Date(2026, 11, 3, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("end = %v（必须是 to 次日零点，才能包含 to 当天全部记录）", end)
	}
}

// TestAdminExtraRejectsNonJSONColumn 数据库 JSON 列损坏必须报错，不得渲染成 null。
func TestAdminExtraRejectsNonJSONColumn(t *testing.T) {
	d := axSampleDiff()
	d.Details = []byte("{not json")
	if _, err := newReconciliationDiffDTO(&d); err == nil {
		t.Fatal("非法 JSON 应报错（渲染 null 会把「数据坏了」伪装成「本来没有」）")
	}
	o := axSampleOperation()
	o.ResultJSON = []byte("[1,")
	if _, err := newFinanceOperationDTO(&o); err == nil {
		t.Fatal("非法 result_json 应报错")
	}
}

// TestAdminExtraNilJSONColumnRendersNull 空 JSON 列渲染 null。
func TestAdminExtraNilJSONColumnRendersNull(t *testing.T) {
	d := axSampleDiff()
	d.Details = nil
	dto, err := newReconciliationDiffDTO(&d)
	if err != nil {
		t.Fatalf("newReconciliationDiffDTO: %v", err)
	}
	if dto.Details != nil {
		t.Fatalf("空 details 应为 nil：%v", dto.Details)
	}
	o := axSampleOperation()
	o.ResultJSON = nil
	odto, err := newFinanceOperationDTO(&o)
	if err != nil {
		t.Fatalf("newFinanceOperationDTO: %v", err)
	}
	if odto.Result != nil {
		t.Fatalf("空 result 应为 nil：%v", odto.Result)
	}
}

// TestAdminExtraAckOutcomeAndGroupByValid 两个枚举的白名单。
func TestAdminExtraAckOutcomeAndGroupByValid(t *testing.T) {
	for _, o := range []AckOutcome{AckConfirmedSuccess, AckConfirmedFailure, AckCompensated} {
		if !o.Valid() {
			t.Errorf("%q 应为合法结论", o)
		}
	}
	for _, o := range []AckOutcome{"", "success", "CONFIRMED_SUCCESS"} {
		if o.Valid() {
			t.Errorf("%q 不应为合法结论", o)
		}
	}
	for _, g := range []ReportGroupBy{ReportGroupByProduct, ReportGroupByProductGroup, ReportGroupByDay} {
		if !g.Valid() {
			t.Errorf("%q 应为合法维度", g)
		}
	}
	for _, g := range []ReportGroupBy{"", "user", "PRODUCT"} {
		if g.Valid() {
			t.Errorf("%q 不应为合法维度", g)
		}
	}
}

// TestAdminExtraDiffListForwardsLimit 服务层对分页的归一（上界与负值）。
func TestAdminExtraDiffListForwardsLimit(t *testing.T) {
	repo := &axStubDiffs{}
	svc, err := NewDiffAdminService(repo)
	if err != nil {
		t.Fatalf("NewDiffAdminService: %v", err)
	}
	if _, _, err := svc.List(context.Background(), "", 0, -5); err != nil {
		t.Fatalf("List: %v", err)
	}
	if repo.gotQ.Limit != DefaultQueryLimit || repo.gotQ.Offset != 0 {
		t.Fatalf("归一错误：limit=%d offset=%d", repo.gotQ.Limit, repo.gotQ.Offset)
	}
	if _, _, err := svc.List(context.Background(), "", MaxQueryLimit+50, 0); err != nil {
		t.Fatalf("List: %v", err)
	}
	if repo.gotQ.Limit != MaxQueryLimit {
		t.Fatalf("上界未夹取：%d", repo.gotQ.Limit)
	}
}

// TestAdminExtraAckListForwardsLimit 同上（ack_pending 一侧）。
func TestAdminExtraAckListForwardsLimit(t *testing.T) {
	repo := &axStubAck{}
	svc, err := NewAckAdminService(repo)
	if err != nil {
		t.Fatalf("NewAckAdminService: %v", err)
	}
	if _, _, err := svc.List(context.Background(), 0, -1); err != nil {
		t.Fatalf("List: %v", err)
	}
	if repo.gotLimit != DefaultQueryLimit || repo.gotOffset != 0 {
		t.Fatalf("归一错误：limit=%d offset=%d", repo.gotLimit, repo.gotOffset)
	}
}

// TestAdminExtraResolveRejectsNilRequest nil 请求必须报错而不是 panic。
func TestAdminExtraResolveRejectsNilRequest(t *testing.T) {
	svc, err := NewAckAdminService(&axStubAck{})
	if err != nil {
		t.Fatalf("NewAckAdminService: %v", err)
	}
	if err := svc.Resolve(context.Background(), nil); err == nil {
		t.Fatal("nil 请求应报错")
	}
}

// TestAdminExtraAckPrefixBudgetMatchesConstant 列宽预算必须覆盖前缀的最坏情况。
//
// 这条不是形式主义：`ackResolvePrefixMaxRunes` 是手算的字面量（22+20+2），
// 一旦有人改了 `AckResolvePrefixFormat`（比如把 `by` 换成更长的词），
// 预算就会偏小，恰好接近上限的依据会在落库时超列宽，从 422 变成 500。
func TestAdminExtraAckPrefixBudgetMatchesConstant(t *testing.T) {
	// 用最大 uint64 拼一次前缀，确认字符数不超过预算。
	worst := fmt.Sprintf(AckResolvePrefixFormat, uint64(18446744073709551615))
	if n := utf8.RuneCountInString(worst); n > ackResolvePrefixMaxRunes {
		t.Fatalf("前缀最坏长度 %d 超过预算 %d（请同步 ackResolvePrefixMaxRunes）",
			n, ackResolvePrefixMaxRunes)
	}
	if ackNoteBodyMaxRunes <= 0 || ackNoteBodyMaxRunes >= ackNoteMaxRunes {
		t.Fatalf("正文预算异常：%d（列宽 %d）", ackNoteBodyMaxRunes, ackNoteMaxRunes)
	}
	// 正文预算 + 前缀最坏长度必须不超过列宽。
	if ackNoteBodyMaxRunes+ackResolvePrefixMaxRunes > ackNoteMaxRunes {
		t.Fatalf("预算超列宽：%d + %d > %d",
			ackNoteBodyMaxRunes, ackResolvePrefixMaxRunes, ackNoteMaxRunes)
	}
}
