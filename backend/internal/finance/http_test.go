package finance

// http_test.go —— finance 域 HTTP 适配层的传输层断言。
//
// 只测**本层**的行为：身份边界、参数校验、成功响应形状、错误映射。
// 账务规则（余额、台账链、批次、退款）已由同包的服务层测试覆盖，这里不重复。
//
// 身份边界是本文件的核心：client 端用户身份只能来自 claims，
// 请求里出现 user_id 必须 422 而不是静默忽略（见 http.go 文件头）。
//
// 全部用例用 httptest + 内存替身驱动，不触数据库、不签发真实 JWT。

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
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

// ── 替身 ────────────────────────────────────────────────────────────────

// finStubAccounts 是 AccountReader 的替身：记录入参，返回预置结果。
type finStubAccounts struct {
	acc         *Account
	err         error
	calls       int
	gotUserID   uint64
	gotCurrency Currency
}

func (s *finStubAccounts) Get(_ context.Context, userID uint64, c Currency) (*Account, error) {
	s.calls++
	s.gotUserID, s.gotCurrency = userID, c
	if s.err != nil {
		return nil, s.err
	}
	return s.acc, nil
}

// finStubLedger 是 LedgerQueryReader 的替身：记录两端各自收到的查询条件。
//
// 客户端与管理端分开记录：合并成一份会让「QueryClient 是否强制覆盖
// userID」这样的越权断言失去意义。
type finStubLedger struct {
	gotServiceID uint64
	entries      []LedgerEntry
	total        int64
	err          error

	clientCalls int
	adminCalls  int

	gotClientUserID uint64
	gotClientQuery  *LedgerQuery
	gotAdminQuery   *LedgerQuery
}

func (s *finStubLedger) ReadServiceLedger(_ context.Context, uid, sid uint64, limit, offset int) (ServiceLedgerResult, error) {
	s.gotClientUserID, s.gotServiceID = uid, sid
	s.gotClientQuery = &LedgerQuery{Limit: limit, Offset: offset}
	return ServiceLedgerResult{Total: 11, Entries: []ServiceLedgerEntry{{ID: 9007199254740993, ChangeCents: -345}}, Summary: ServiceLedgerSummary{ExpenseCents: 345}}, s.err
}

func TestServiceLedgerScopeAndPage(t *testing.T) {
	const path = "/client/finance/services/9007199254740997/ledger"
	f := newFinFixture(t)
	if w := f.do(t, path); w.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated status = %d", w.Code)
	}
	f.asClient("508")
	for _, invalid := range []string{path + "?user_id=900", path + "?service_id=12", "/client/finance/services/0/ledger", "/client/finance/services/1.2/ledger"} {
		if w := f.do(t, invalid); w.Code != http.StatusUnprocessableEntity || f.ledger.gotServiceID != 0 {
			t.Fatalf("%s: %d %s", invalid, w.Code, w.Body.String())
		}
	}
	w := f.do(t, path+"?page=2&page_size=10")
	if w.Code != http.StatusOK || f.ledger.gotClientUserID != 508 || f.ledger.gotServiceID != 9007199254740997 || f.ledger.gotClientQuery.Offset != 10 {
		t.Fatalf("wrong service scope: %+v, status=%d %s", f.ledger, w.Code, w.Body.String())
	}
	body := finDecode(t, w)
	row := finData(t, body)
	if row["id"] != "9007199254740993" || finInt(t, row, "change_cents") != -345 || finInt(t, finMeta(t, body), "total") != 11 || finInt(t, finMeta(t, body)["summary"].(map[string]any), "expense_cents") != 345 {
		t.Fatal(w.Body.String())
	}
}

func (s *finStubLedger) QueryClient(_ context.Context, userID uint64, q *LedgerQuery) ([]LedgerEntry, int64, error) {
	s.clientCalls++
	s.gotClientUserID = userID
	cp := *q
	s.gotClientQuery = &cp
	if s.err != nil {
		return nil, 0, s.err
	}
	return s.entries, s.total, nil
}

// TestServiceLedgerDatabaseErrorIsNotFakeZero 数据库故障必须转成 5xx 问题响应，
// 不得回 200 + 零值汇总——那会让前端把「查不到」显示成「这个服务没有任何资金往来」。
func TestServiceLedgerDatabaseErrorIsNotFakeZero(t *testing.T) {
	f := newFinFixture(t)
	f.asClient("508")
	f.ledger.err = errors.New("db down")

	w := f.do(t, "/client/finance/services/9/ledger")
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("数据库故障应返回 500，实际 %d：%s", w.Code, w.Body.String())
	}
	// 响应体里不能出现任何 summary 字段：一旦出现，客户端可能把它当真实汇总。
	if strings.Contains(w.Body.String(), "income_cents") || strings.Contains(w.Body.String(), "expense_cents") {
		t.Fatalf("错误响应不得携带汇总字段：%s", w.Body.String())
	}
}

// TestServiceLedgerAggregateOverflowIsNotOK 汇总溢出（仓储层返回错误）必须
// 转成 5xx，不能回 200 让客户端看到一个回绕后的金额。
//
// 金额解析本身（DECIMAL 文本 → int64、越界/非整数拒绝）由
// `cmd/adapter/service_ledger_test.go` 的 TestServiceLedgerAggregateOutOfRangeFails
// 直接钉死；本用例只断言 HTTP 层不会把这类错误吞成成功响应。
func TestServiceLedgerAggregateOverflowIsNotOK(t *testing.T) {
	f := newFinFixture(t)
	f.asClient("508")
	f.ledger.err = errors.New("invalid service ledger aggregate: value out of range")

	w := f.do(t, "/client/finance/services/9/ledger")
	if w.Code == http.StatusOK {
		t.Fatalf("汇总溢出不得返回 200：%s", w.Body.String())
	}
	if ct := w.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/problem+json") {
		t.Fatalf("错误必须是 problem+json，实际 %q", ct)
	}
}

func (s *finStubLedger) QueryAdmin(_ context.Context, q *LedgerQuery) ([]LedgerEntry, int64, error) {
	s.adminCalls++
	cp := *q
	s.gotAdminQuery = &cp
	if s.err != nil {
		return nil, 0, s.err
	}
	return s.entries, s.total, nil
}

// ── 装配 ────────────────────────────────────────────────────────────────

// finFixture 是 HTTP 测试的完整依赖。
type finFixture struct {
	accounts *finStubAccounts
	ledger   *finStubLedger
	handler  *Handler
	// claims 为 nil 表示「本请求未经鉴权」（中间件缺失的模拟）。
	claims *authz.Claims
}

// newFinFixture 装配一个带一个现金账户、一条流水的 Handler。
func newFinFixture(t *testing.T) *finFixture {
	t.Helper()

	f := &finFixture{
		accounts: &finStubAccounts{acc: &Account{
			ID: 61, UserID: 508, Currency: CurrencyCNY,
			AvailableCents: 12345, FrozenCents: 500, Version: 7,
		}},
		ledger: &finStubLedger{
			total: 1,
			entries: []LedgerEntry{
				finSampleEntry(),
			},
		},
	}

	var err error
	f.handler, err = NewHandler(HandlerDeps{
		Accounts: f.accounts,
		Ledger:   f.ledger,
		ClaimsFrom: func(context.Context) (*authz.Claims, bool) {
			if f.claims == nil {
				return nil, false
			}
			return f.claims, true
		},
	})
	if err != nil {
		t.Fatalf("NewHandler: %v", err)
	}
	return f
}

// finSampleEntry 是一条字段齐全的流水，用于断言 DTO 映射。
//
// ID 取 2^53+1：超出 JS 安全整数，若被序列化成数字，前端会静默丢精度。
func finSampleEntry() LedgerEntry {
	return LedgerEntry{
		ID:                9007199254740993,
		EntryNo:           "LE20261118000001",
		AccountID:         finUintPtr(61),
		UserID:            508,
		AccountType:       AccountTypeCash,
		EventType:         EventConsumption,
		ChangeCents:       -1234,
		BalanceAfterCents: 8766,
		Currency:          CurrencyCNY,
		SourceType:        "invoice",
		SourceID:          finUintPtr(77),
		OperatorType:      "admin",
		OperatorID:        finUintPtr(1),
		OperatorName:      "ops",
		Remark:            "短信扣费",
		TraceID:           "tr-abc",
		CreatedAt:         time.Date(2026, 11, 18, 3, 4, 5, 0, time.UTC),
	}
}

// asClient 让后续请求以指定会员身份通过鉴权。
func (f *finFixture) asClient(subject string) {
	f.claims = &authz.Claims{Subject: subject, Type: authz.TypClient, ID: "jti-c", Issuer: "caiwu"}
}

// asAdmin 让后续请求以管理员身份通过鉴权。
func (f *finFixture) asAdmin() {
	f.claims = &authz.Claims{Subject: "1", Type: authz.TypAdmin, ID: "jti-a", Issuer: "caiwu"}
}

// do 发送一个 GET 请求并返回响应。
func (f *finFixture) do(t *testing.T, path string) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest(http.MethodGet, path, http.NoBody)
	r.RemoteAddr = "203.0.113.7:51234"
	w := httptest.NewRecorder()
	f.handler.Routes().ServeHTTP(w, r)
	return w
}

// finDecode 解析 JSON 响应体；数字保留为 json.Number 以便断言「是整数」。
func finDecode(t *testing.T, w *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	dec := json.NewDecoder(strings.NewReader(w.Body.String()))
	dec.UseNumber()
	var m map[string]any
	if err := dec.Decode(&m); err != nil {
		t.Fatalf("响应不是合法 JSON：%v（body=%s）", err, w.Body.String())
	}
	return m
}

// finProblem 断言错误响应是 problem+json 并返回其载荷。
func finProblem(t *testing.T, w *httptest.ResponseRecorder) errs.Problem {
	t.Helper()
	if ct := w.Header().Get("Content-Type"); ct != "application/problem+json" {
		t.Fatalf("错误响应 Content-Type=%q，必须是 application/problem+json", ct)
	}
	var p errs.Problem
	if err := json.Unmarshal(w.Body.Bytes(), &p); err != nil {
		t.Fatalf("problem 体不是合法 JSON：%v（body=%s）", err, w.Body.String())
	}
	return p
}

// finData 取出分页信封里长度为 1 的 data 数组的唯一元素。
//
// 一律做带 ok 的类型断言（而不是 `.(map[string]any)`）：类型不符时给出
// 可读的失败信息，而不是 panic 把整个测试二进制带崩。
// finPayload 返回非分页成功响应的 data 对象（ADR-0001 信封内）。
func finPayload(t *testing.T, body map[string]any) map[string]any {
	t.Helper()
	data, ok := body["data"].(map[string]any)
	if !ok {
		t.Fatalf("data 必须是对象，得到 %T(%v)", body["data"], body["data"])
	}
	return data
}

func finData(t *testing.T, body map[string]any) map[string]any {
	t.Helper()
	data, ok := body["data"].(map[string]any)
	if !ok {
		t.Fatalf("data 必须是对象，得到 %T(%v)", body["data"], body["data"])
	}
	arr, ok := data["list"].([]any)
	if !ok {
		t.Fatalf("data.list 必须是数组，得到 %T(%v)", data["list"], data["list"])
	}
	if len(arr) != 1 {
		t.Fatalf("data 长度应为 1，得到 %d（%v）", len(arr), arr)
	}
	item, ok := arr[0].(map[string]any)
	if !ok {
		t.Fatalf("data[0] 必须是对象，得到 %T", arr[0])
	}
	return item
}

// finMeta 取出分页信封里的 meta 对象。
func finMeta(t *testing.T, body map[string]any) map[string]any {
	t.Helper()
	// ADR-0001：分页元数据在 data 内（total/page/page_size/total_pages）
	meta, ok := body["data"].(map[string]any)
	if !ok {
		t.Fatalf("data 必须是对象，得到 %T(%v)", body["data"], body["data"])
	}
	return meta
}

// finUintPtr 是 uint64 取址的小工具。
func finUintPtr(v uint64) *uint64 { return &v }

// finInt 断言 map 里的金额字段是整数（不是浮点、不是字符串）。
func finInt(t *testing.T, m map[string]any, key string) int64 {
	t.Helper()
	raw, ok := m[key]
	if !ok {
		t.Fatalf("响应缺少字段 %q：%v", key, m)
	}
	n, ok := raw.(json.Number)
	if !ok {
		t.Fatalf("%q 必须是 JSON 数字，得到 %T(%v)", key, raw, raw)
	}
	if strings.ContainsAny(n.String(), ".eE") {
		t.Fatalf("%q 必须是整数（分），得到 %s", key, n.String())
	}
	v, err := n.Int64()
	if err != nil {
		t.Fatalf("%q 无法解析为 int64：%v", key, err)
	}
	return v
}

// ── 装配与路由 ──────────────────────────────────────────────────────────

// TestFinanceNewHandlerFailClosed 三个依赖缺任一都必须拒绝构造。
//
// 资金链路上「少注入一个依赖」若等到第一个请求才暴露，问题会被推后到线上。
func TestFinanceNewHandlerFailClosed(t *testing.T) {
	f := newFinFixture(t)
	ok := func() HandlerDeps {
		return HandlerDeps{
			Accounts:   f.accounts,
			Ledger:     f.ledger,
			ClaimsFrom: func(context.Context) (*authz.Claims, bool) { return nil, false },
		}
	}

	cases := map[string]func(*HandlerDeps){
		"Accounts":   func(d *HandlerDeps) { d.Accounts = nil },
		"Ledger":     func(d *HandlerDeps) { d.Ledger = nil },
		"ClaimsFrom": func(d *HandlerDeps) { d.ClaimsFrom = nil },
	}
	for name, mutate := range cases {
		deps := ok()
		mutate(&deps)
		if _, err := NewHandler(deps); err == nil {
			t.Fatalf("%s 为 nil 时必须拒绝构造", name)
		}
	}

	// 全齐时必须成功：否则上面的断言可能因别的原因一直成立。
	if _, err := NewHandler(ok()); err != nil {
		t.Fatalf("依赖齐全时不应报错：%v", err)
	}
}

// TestFinanceRoutesAreMounted 路由表必须完整（缺一条就是某个端点线上 404）。
func TestFinanceRoutesAreMounted(t *testing.T) {
	f := newFinFixture(t)
	var got []string
	if err := chi.Walk(f.handler.Routes(), func(method, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		got = append(got, method+" "+route)
		return nil
	}); err != nil {
		t.Fatalf("chi.Walk: %v", err)
	}
	want := []string{
		"GET /client/finance/balance",
		"GET /client/finance/ledger",
		"GET /client/finance/services/{serviceId}/ledger",
		"GET /admin/finance/ledger",
		// 日报始终注册（未接线时返回明确的「尚未接线」而非 404）。
		"GET /admin/finance/reports/new_customer_daily",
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
			t.Fatalf("缺少路由 %q，实际 %v", w, got)
		}
	}
	if len(got) != len(want) {
		t.Fatalf("路由数量不符：%v", got)
	}
}

// ── 身份：401 / 403 / 越权 422 ──────────────────────────────────────────

// TestFinanceUnauthenticatedIs401 无 claims 时三个端点一律 401。
//
// 这是装配层漏套鉴权中间件的最后一道防线：handler 必须自己 fail-closed，
// 而不是把「没有 claims」当成匿名用户读到 userID=0。
func TestFinanceUnauthenticatedIs401(t *testing.T) {
	f := newFinFixture(t)
	paths := []string{
		"/client/finance/balance",
		"/client/finance/ledger",
		"/admin/finance/ledger",
	}
	for _, p := range paths {
		w := f.do(t, p)
		if w.Code != http.StatusUnauthorized {
			t.Fatalf("%s：期望 401，得到 %d（body=%s）", p, w.Code, w.Body.String())
		}
		if code := finProblem(t, w).Code; code != errs.CodeIDNUnauthenticated {
			t.Fatalf("%s：期望 IDN_UNAUTHENTICATED，得到 %s", p, code)
		}
	}
	if f.accounts.calls != 0 || f.ledger.clientCalls != 0 || f.ledger.adminCalls != 0 {
		t.Fatal("未认证请求不得触达服务层")
	}
}

// TestFinanceNilClaimsIs401 ClaimsFrom 返回 (nil, true) 也必须 401。
//
// 有些装配层实现会返回 (nil, true) 表示「解析过但无主体」，
// 若不拦下，后面 subjectID 会解引用 nil 直接 panic 成 500。
func TestFinanceNilClaimsIs401(t *testing.T) {
	f := newFinFixture(t)
	f.handler.claimsFrom = func(context.Context) (*authz.Claims, bool) { return nil, true }

	w := f.do(t, "/client/finance/balance")
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("期望 401，得到 %d（body=%s）", w.Code, w.Body.String())
	}
}

// TestFinanceCrossPrincipalIs403 令牌跨端使用必须 403（不是 401、也不是 500）。
func TestFinanceCrossPrincipalIs403(t *testing.T) {
	f := newFinFixture(t)

	f.asAdmin()
	for _, p := range []string{"/client/finance/balance", "/client/finance/ledger"} {
		w := f.do(t, p)
		if w.Code != http.StatusForbidden {
			t.Fatalf("admin 令牌访问 %s 必须 403，得到 %d", p, w.Code)
		}
		if code := finProblem(t, w).Code; code != errs.CodeIDNForbidden {
			t.Fatalf("%s：期望 IDN_FORBIDDEN，得到 %s", p, code)
		}
	}

	f.asClient("508")
	w := f.do(t, "/admin/finance/ledger")
	if w.Code != http.StatusForbidden {
		t.Fatalf("client 令牌访问 admin 端点必须 403，得到 %d", w.Code)
	}
	if code := finProblem(t, w).Code; code != errs.CodeIDNForbidden {
		t.Fatalf("期望 IDN_FORBIDDEN，得到 %s", code)
	}
	if f.ledger.adminCalls != 0 {
		t.Fatal("越权请求不得触达 QueryAdmin")
	}
}

// TestFinanceInvalidSubjectIs403 令牌主体不是正整数时不得回退到 0。
//
// 0 在服务层被当成「系统」，回退会让任何畸形令牌都变成读系统账户。
func TestFinanceInvalidSubjectIs403(t *testing.T) {
	f := newFinFixture(t)
	for _, sub := range []string{"", "abc", "0", "-1", "  "} {
		f.asClient(sub)
		w := f.do(t, "/client/finance/ledger")
		if w.Code != http.StatusForbidden {
			t.Fatalf("主体 %q：期望 403，得到 %d（body=%s）", sub, w.Code, w.Body.String())
		}
	}
}

// TestFinanceClientLedgerRejectsUserIDParam 防越权红线：
// client 端传 user_id 必须 422 且带字段级定位，不能静默忽略。
//
// 静默忽略会让「筛选没生效」变成难查的线上问题；放行则是任意用户读他人流水。
func TestFinanceClientLedgerRejectsUserIDParam(t *testing.T) {
	f := newFinFixture(t)
	f.asClient("508")

	for _, raw := range []string{"508", "1", " 999 ", "0", "abc"} {
		// 必须转义：直接拼进请求行会让 " 999 " 变成非法的 HTTP 版本号，
		// 测到的就不是 handler 而是 net/http 的解析器了。
		w := f.do(t, "/client/finance/ledger?user_id="+url.QueryEscape(raw))
		if w.Code != http.StatusUnprocessableEntity {
			t.Fatalf("user_id=%q：期望 422，得到 %d（body=%s）", raw, w.Code, w.Body.String())
		}
		p := finProblem(t, w)
		if p.Code != errs.CodePLTValidationFailed {
			t.Fatalf("user_id=%q：期望 PLT_VALIDATION_FAILED，得到 %s", raw, p.Code)
		}
		if len(p.Errors) != 1 || p.Errors[0].Field != fieldUserID {
			t.Fatalf("user_id=%q：必须带 user_id 字段级错误，得到 %+v", raw, p.Errors)
		}
	}
	if f.ledger.clientCalls != 0 {
		t.Fatal("被拒绝的请求不得触达 QueryClient")
	}
}

// TestFinanceClientLedgerForcesClaimsUserID 服务端用户身份只来自 claims。
func TestFinanceClientLedgerForcesClaimsUserID(t *testing.T) {
	f := newFinFixture(t)
	f.asClient("508")

	if w := f.do(t, "/client/finance/ledger"); w.Code != http.StatusOK {
		t.Fatalf("期望 200，得到 %d（body=%s）", w.Code, w.Body.String())
	}
	if f.ledger.gotClientUserID != 508 {
		t.Fatalf("QueryClient 的 userID 应为 claims 的 508，得到 %d", f.ledger.gotClientUserID)
	}
	if f.ledger.clientCalls != 1 || f.ledger.adminCalls != 0 {
		t.Fatalf("只应调用 QueryClient 一次，实际 client=%d admin=%d",
			f.ledger.clientCalls, f.ledger.adminCalls)
	}
}

// ── 余额 ────────────────────────────────────────────────────────────────

// TestFinanceClientBalanceSuccess 成功响应形状：金额整数、无 code=0 信封、无内部字段。
func TestFinanceClientBalanceSuccess(t *testing.T) {
	f := newFinFixture(t)
	f.asClient("508")

	w := f.do(t, "/client/finance/balance")
	if w.Code != http.StatusOK {
		t.Fatalf("期望 200，得到 %d（body=%s）", w.Code, w.Body.String())
	}
	if ct := w.Header().Get("Content-Type"); ct != "application/json" {
		t.Fatalf("Content-Type=%q，期望 application/json", ct)
	}

	body := finDecode(t, w)
	if got := finInt(t, finPayload(t, body), "available_cents"); got != 12345 {
		t.Fatalf("available_cents = %d，期望 12345", got)
	}
	if got := finInt(t, finPayload(t, body), "frozen_cents"); got != 500 {
		t.Fatalf("frozen_cents = %d，期望 500", got)
	}
	if finPayload(t, body)["currency"] != "CNY" {
		t.Fatalf("currency = %v，期望 CNY", finPayload(t, body)["currency"])
	}

	// ADR-0001：成功响应必须是 {code:0, message, data} 信封。
	if code, ok := body["code"]; !ok || code != json.Number("0") {
		t.Fatalf("成功响应必须有 code=0 信封：%v", body)
	}
	payload := finPayload(t, body)
	// 内部字段不外泄。
	for _, key := range []string{"id", "user_id", "version", "account_id"} {
		if _, ok := payload[key]; ok {
			t.Fatalf("响应不得含内部字段 %q：%v", key, payload)
		}
	}
	if f.accounts.gotUserID != 508 || f.accounts.gotCurrency != CurrencyCNY {
		t.Fatalf("服务入参错误：userID=%d currency=%s", f.accounts.gotUserID, f.accounts.gotCurrency)
	}
}

// TestFinanceClientBalanceExplicitCurrency 显式 currency=CNY 与缺省等价。
func TestFinanceClientBalanceExplicitCurrency(t *testing.T) {
	f := newFinFixture(t)
	f.asClient("508")

	if w := f.do(t, "/client/finance/balance?currency=CNY"); w.Code != http.StatusOK {
		t.Fatalf("期望 200，得到 %d（body=%s）", w.Code, w.Body.String())
	}
	if f.accounts.gotCurrency != CurrencyCNY {
		t.Fatalf("currency 未透传，得到 %s", f.accounts.gotCurrency)
	}
}

// TestFinanceClientBalanceNotFound ErrAccountNotFound 必须映射为 404，
// 而不是伪造一个 0 余额（那会让「钱去哪了」无从排查）。
func TestFinanceClientBalanceNotFound(t *testing.T) {
	f := newFinFixture(t)
	f.asClient("508")
	f.accounts.err = ErrAccountNotFound

	w := f.do(t, "/client/finance/balance")
	if w.Code != http.StatusNotFound {
		t.Fatalf("期望 404，得到 %d（body=%s）", w.Code, w.Body.String())
	}
	if code := finProblem(t, w).Code; code != errs.CodePLTNotFound {
		t.Fatalf("期望 PLT_NOT_FOUND，得到 %s", code)
	}
}

// TestFinanceNotFoundSurvivesWrapping 哨兵被 %w 包一层后仍必须识别为 404。
//
// 仓储适配器会用 fmt.Errorf("get account: %w", err) 加语境，
// 若这里只做 == 比较，线上就会退化成 500。
func TestFinanceNotFoundSurvivesWrapping(t *testing.T) {
	f := newFinFixture(t)
	f.asClient("508")
	f.accounts.err = fmt.Errorf("repo: %w", ErrAccountNotFound)

	w := f.do(t, "/client/finance/balance")
	if w.Code != http.StatusNotFound {
		t.Fatalf("期望 404，得到 %d（body=%s）", w.Code, w.Body.String())
	}
}

// TestFinanceClientBalanceInvalidCurrency 非法币种是 422（不是 500）。
//
// 末尾空白单独测：parseCurrency 先 TrimSpace，因此 "CNY " 必须被当成合法值，
// 否则「复制粘贴带了空格」会变成线上 422。
func TestFinanceClientBalanceInvalidCurrency(t *testing.T) {
	f := newFinFixture(t)
	f.asClient("508")

	for _, cur := range []string{"USD", "cny", "CN", "USDT"} {
		w := f.do(t, "/client/finance/balance?currency="+url.QueryEscape(cur))
		if w.Code != http.StatusUnprocessableEntity {
			t.Fatalf("currency=%q：期望 422，得到 %d（body=%s）", cur, w.Code, w.Body.String())
		}
		p := finProblem(t, w)
		if p.Code != errs.CodePLTValidationFailed {
			t.Fatalf("currency=%q：期望 PLT_VALIDATION_FAILED，得到 %s", cur, p.Code)
		}
		if len(p.Errors) != 1 || p.Errors[0].Field != "currency" {
			t.Fatalf("currency=%q：必须带 currency 字段级错误，得到 %+v", cur, p.Errors)
		}
	}
	if f.accounts.calls != 0 {
		t.Fatalf("参数非法时不得调用账户服务，实际调用 %d 次", f.accounts.calls)
	}

	f2 := newFinFixture(t)
	f2.asClient("508")
	if w := f2.do(t, "/client/finance/balance?currency="+url.QueryEscape("CNY ")); w.Code != http.StatusOK {
		t.Fatalf("带尾随空白的 CNY 应被接受，得到 %d（body=%s）", w.Code, w.Body.String())
	}
}

// TestFinanceServiceErrorIs500 非业务错误归一为 PLT_INTERNAL，且不泄露原始 message。
func TestFinanceServiceErrorIs500(t *testing.T) {
	f := newFinFixture(t)
	f.asClient("508")
	f.accounts.err = errors.New("dial tcp 10.0.0.5:3306: connection refused")

	w := f.do(t, "/client/finance/balance")
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("期望 500，得到 %d", w.Code)
	}
	p := finProblem(t, w)
	if p.Code != errs.CodePLTInternal {
		t.Fatalf("期望 PLT_INTERNAL，得到 %s", p.Code)
	}
	if strings.Contains(p.Detail, "10.0.0.5") || strings.Contains(w.Body.String(), "10.0.0.5") {
		t.Fatalf("内部原因不得进响应体：%s", w.Body.String())
	}
}

// TestFinanceBusinessErrorCodePassesThrough 服务层业务码必须原样透出（不被改写成 500）。
func TestFinanceBusinessErrorCodePassesThrough(t *testing.T) {
	f := newFinFixture(t)
	f.asClient("508")
	f.ledger.err = errs.New(errs.CodeFINAmountInvalid, "时间范围非法")

	w := f.do(t, "/client/finance/ledger")
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("期望 422，得到 %d（body=%s）", w.Code, w.Body.String())
	}
	if code := finProblem(t, w).Code; code != errs.CodeFINAmountInvalid {
		t.Fatalf("期望 FIN_AMOUNT_INVALID，得到 %s", code)
	}
}

// ── 客户端流水 ──────────────────────────────────────────────────────────

// TestFinanceClientLedgerSuccess 成功响应形状：分页信封 + 金额整数 + ID 字符串。
func TestFinanceClientLedgerSuccess(t *testing.T) {
	f := newFinFixture(t)
	f.asClient("508")

	w := f.do(t, "/client/finance/ledger")
	if w.Code != http.StatusOK {
		t.Fatalf("期望 200，得到 %d（body=%s）", w.Code, w.Body.String())
	}

	body := finDecode(t, w)
	// ADR-0001：成功响应带 {code:0, message, data}，分页 links 在信封顶层。
	if code, ok := body["code"]; !ok || code != json.Number("0") {
		t.Fatalf("成功响应必须有 code=0 信封：%v", body)
	}
	for _, key := range []string{"code", "message", "data", "links"} {
		if _, present := body[key]; !present {
			t.Fatalf("缺少 %q：%v", key, body)
		}
	}

	item := finData(t, body)

	if item["id"] != "9007199254740993" {
		t.Fatalf("id 必须是字符串（防 JS 精度丢失），得到 %T(%v)", item["id"], item["id"])
	}
	if item["entry_no"] != "LE20261118000001" {
		t.Fatalf("entry_no 错误：%v", item["entry_no"])
	}
	if got := finInt(t, item, "change_cents"); got != -1234 {
		t.Fatalf("change_cents = %d，期望 -1234", got)
	}
	if got := finInt(t, item, "balance_after_cents"); got != 8766 {
		t.Fatalf("balance_after_cents = %d，期望 8766", got)
	}
	if item["currency"] != "CNY" || item["account_type"] != AccountTypeCash {
		t.Fatalf("字段映射错误：%v", item)
	}
	if item["event_type"] != string(EventConsumption) {
		t.Fatalf("event_type 错误：%v", item["event_type"])
	}
	if item["source_id"] != "77" {
		t.Fatalf("source_id 必须是字符串，得到 %T(%v)", item["source_id"], item["source_id"])
	}
	if item["created_at"] != "2026-11-18T03:04:05Z" {
		t.Fatalf("created_at 必须是 UTC RFC3339，得到 %v", item["created_at"])
	}

	// 客户端可见字段里**不得**出现归属与操作人信息。
	for _, key := range []string{
		"user_id", "account_id", "operator_type", "operator_id",
		"operator_name", "trace_id", "origin_type", "funding_lot_id",
	} {
		if _, present := item[key]; present {
			t.Fatalf("客户端流水不得含 %q：%v", key, item)
		}
	}

	meta := finMeta(t, body)
	if got := finInt(t, meta, "page_size"); got != clientLedgerDefaultPageSize {
		t.Fatalf("client 默认每页应为 %d，得到 %d", clientLedgerDefaultPageSize, got)
	}
	if got := finInt(t, meta, "total"); got != 1 {
		t.Fatalf("total = %d，期望 1", got)
	}
	if got := finInt(t, meta, "total_pages"); got != 1 {
		t.Fatalf("total_pages = %d，期望 1", got)
	}
}

// TestFinanceLedgerEmptyRendersArray 空结果必须是 []，不能是 null。
//
// null 会让前端的 `list.map` 直接抛错；Nil 切片经 make(...,0,len) 后是 []。
func TestFinanceLedgerEmptyRendersArray(t *testing.T) {
	f := newFinFixture(t)
	f.asClient("508")
	f.ledger.entries = nil
	f.ledger.total = 0

	w := f.do(t, "/client/finance/ledger")
	if w.Code != http.StatusOK {
		t.Fatalf("期望 200，得到 %d", w.Code)
	}
	if !strings.Contains(w.Body.String(), `"list":[]`) {
		t.Fatalf("空列表必须序列化为 []，得到 %s", w.Body.String())
	}
}

// TestFinanceLedgerOptionalFieldsRenderNull 空字符串/空 ID 统一输出 null。
func TestFinanceLedgerOptionalFieldsRenderNull(t *testing.T) {
	f := newFinFixture(t)
	f.asClient("508")
	f.ledger.entries = []LedgerEntry{{
		ID: 1, EntryNo: "LE1", UserID: 508,
		AccountType: AccountTypeCash, EventType: EventRecharge,
		ChangeCents: 100, BalanceAfterCents: 100, Currency: CurrencyCNY,
		CreatedAt: time.Date(2026, 11, 18, 0, 0, 0, 0, time.UTC),
	}}

	w := f.do(t, "/client/finance/ledger")
	if w.Code != http.StatusOK {
		t.Fatalf("期望 200，得到 %d", w.Code)
	}
	item := finData(t, finDecode(t, w))
	for _, key := range []string{"source_type", "source_id", "remark"} {
		v, ok := item[key]
		if !ok {
			t.Fatalf("字段 %q 必须存在（值为 null）：%v", key, item)
		}
		if v != nil {
			t.Fatalf("%q 为空时必须渲染 null，得到 %v", key, v)
		}
	}
}

// TestFinanceClientLedgerPagination 分页参数换算为 limit/offset 并钳制上界。
func TestFinanceClientLedgerPagination(t *testing.T) {
	cases := []struct {
		name       string
		query      string
		wantLimit  int
		wantOffset int
	}{
		{"默认", "", clientLedgerDefaultPageSize, 0},
		{"第二页", "?page=2&page_size=30", 30, 30},
		{"超上界被钳制", fmt.Sprintf("?page=%d&page_size=100", maxPageParam+50), 100, (maxPageParam - 1) * 100},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFinFixture(t)
			f.asClient("508")

			w := f.do(t, "/client/finance/ledger"+tc.query)
			if w.Code != http.StatusOK {
				t.Fatalf("期望 200，得到 %d（body=%s）", w.Code, w.Body.String())
			}
			if f.ledger.gotClientQuery.Limit != tc.wantLimit {
				t.Fatalf("limit = %d，期望 %d", f.ledger.gotClientQuery.Limit, tc.wantLimit)
			}
			if f.ledger.gotClientQuery.Offset != tc.wantOffset {
				t.Fatalf("offset = %d，期望 %d", f.ledger.gotClientQuery.Offset, tc.wantOffset)
			}
		})
	}
}

// TestFinanceLedgerFiltersPassedThrough 过滤条件逐个透传到查询对象。
func TestFinanceLedgerFiltersPassedThrough(t *testing.T) {
	f := newFinFixture(t)
	f.asClient("508")

	w := f.do(t, "/client/finance/ledger?account_type=cash"+
		"&event_type=consumption&source_type=invoice&source_id=77"+
		"&from=2026-11-01T00:00:00Z&to=2026-11-18T00:00:00Z")
	if w.Code != http.StatusOK {
		t.Fatalf("期望 200，得到 %d（body=%s）", w.Code, w.Body.String())
	}

	q := f.ledger.gotClientQuery
	if q.AccountType != AccountTypeCash {
		t.Fatalf("account_type 未透传：%q", q.AccountType)
	}
	if q.EventType != EventConsumption {
		t.Fatalf("event_type 未透传：%q", q.EventType)
	}
	if q.SourceType != "invoice" {
		t.Fatalf("source_type 未透传：%q", q.SourceType)
	}
	if q.SourceID == nil || *q.SourceID != 77 {
		t.Fatalf("source_id 未透传：%v", q.SourceID)
	}
	wantFrom := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	wantTo := time.Date(2026, 11, 18, 0, 0, 0, 0, time.UTC)
	if q.From == nil || !q.From.Equal(wantFrom) {
		t.Fatalf("from 未透传：%v", q.From)
	}
	if q.To == nil || !q.To.Equal(wantTo) {
		t.Fatalf("to 未透传：%v", q.To)
	}
}

// TestFinanceInvalidQueryParams 各类非法查询参数 → 422 + 字段级定位。
func TestFinanceInvalidQueryParams(t *testing.T) {
	cases := []struct{ name, query, field string }{
		{"page 非数字", "?page=abc", "page"},
		{"page 为 0", "?page=0", "page"},
		{"page_size 越界", "?page_size=101", "page_size"},
		{"page_size 为 0", "?page_size=0", "page_size"},
		{"sort 不在白名单", "?sort=created_at", "sort"},
		{"account_type 大写", "?account_type=Cash", "account_type"},
		{"account_type 含连字符", "?account_type=cash-account", "account_type"},
		{"account_type 超长", "?account_type=" + strings.Repeat("a", maxAccountTypeLen+1), "account_type"},
		{"event_type 未登记", "?event_type=typo", "event_type"},
		{"source_type 超长", "?source_type=" + strings.Repeat("a", maxSourceTypeLen+1), "source_type"},
		{"source_id 为 0", "?source_id=0", "source_id"},
		{"source_id 非数字", "?source_id=abc", "source_id"},
		{"source_id 溢出", "?source_id=99999999999999999999999999", "source_id"},
		{"from 非 RFC3339", "?from=2026-11-01", "from"},
		{"to 非 RFC3339", "?to=yesterday", "to"},
		{"from 晚于 to", "?from=2026-11-18T00:00:00Z&to=2026-11-01T00:00:00Z", "from"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFinFixture(t)
			f.asClient("508")

			w := f.do(t, "/client/finance/ledger"+tc.query)
			if w.Code != http.StatusUnprocessableEntity {
				t.Fatalf("%s：期望 422，得到 %d（body=%s）", tc.name, w.Code, w.Body.String())
			}
			p := finProblem(t, w)
			if p.Code != errs.CodePLTValidationFailed {
				t.Fatalf("%s：期望 PLT_VALIDATION_FAILED，得到 %s", tc.name, p.Code)
			}
			if len(p.Errors) != 1 || p.Errors[0].Field != tc.field {
				t.Fatalf("%s：应带 %s 字段级错误，得到 %+v", tc.name, tc.field, p.Errors)
			}
			if f.ledger.clientCalls != 0 {
				t.Fatalf("%s：参数非法时不得触达服务层", tc.name)
			}
		})
	}
}

// ── 管理端流水 ──────────────────────────────────────────────────────────

// TestFinanceAdminLedgerSuccess 管理端额外带归属与操作人信息，ID 一律字符串。
func TestFinanceAdminLedgerSuccess(t *testing.T) {
	f := newFinFixture(t)
	f.asAdmin()

	w := f.do(t, "/admin/finance/ledger")
	if w.Code != http.StatusOK {
		t.Fatalf("期望 200，得到 %d（body=%s）", w.Code, w.Body.String())
	}

	body := finDecode(t, w)
	// ADR-0001：成功响应带 {code:0, message, data}，分页 links 在信封顶层。
	if code, ok := body["code"]; !ok || code != json.Number("0") {
		t.Fatalf("成功响应必须有 code=0 信封：%v", body)
	}
	item := finData(t, body)

	if item["user_id"] != "508" {
		t.Fatalf("user_id 必须是字符串，得到 %T(%v)", item["user_id"], item["user_id"])
	}
	if item["account_id"] != "61" {
		t.Fatalf("account_id 必须是字符串，得到 %T(%v)", item["account_id"], item["account_id"])
	}
	if item["operator_type"] != "admin" || item["operator_name"] != "ops" {
		t.Fatalf("操作人信息未映射：%v", item)
	}
	if item["operator_id"] != "1" {
		t.Fatalf("operator_id 必须是字符串，得到 %T(%v)", item["operator_id"], item["operator_id"])
	}
	if item["trace_id"] != "tr-abc" {
		t.Fatalf("trace_id 未映射：%v", item["trace_id"])
	}
	// 内部链路字段仍不暴露。
	for _, key := range []string{"origin_type", "origin_id", "funding_lot_id", "version"} {
		if _, present := item[key]; present {
			t.Fatalf("管理端流水不得含 %q：%v", key, item)
		}
	}

	meta := finMeta(t, body)
	if got := finInt(t, meta, "page_size"); got != adminLedgerDefaultPageSize {
		t.Fatalf("admin 默认每页应为 %d，得到 %d", adminLedgerDefaultPageSize, got)
	}
}

// TestFinanceAdminLedgerNoUserFilter 缺省 user_id 表示不限用户。
//
// Q4 的 ack_pending / 对账差异只能靠全站流水核查，因此 0 必须原样传下去。
func TestFinanceAdminLedgerNoUserFilter(t *testing.T) {
	f := newFinFixture(t)
	f.asAdmin()

	if w := f.do(t, "/admin/finance/ledger"); w.Code != http.StatusOK {
		t.Fatalf("期望 200，得到 %d", w.Code)
	}
	if f.ledger.gotAdminQuery.UserID != 0 {
		t.Fatalf("缺省 user_id 应为 0（不限用户），得到 %d", f.ledger.gotAdminQuery.UserID)
	}
	if f.ledger.adminCalls != 1 || f.ledger.clientCalls != 0 {
		t.Fatalf("只应调用 QueryAdmin 一次，实际 client=%d admin=%d",
			f.ledger.clientCalls, f.ledger.adminCalls)
	}
}

// TestFinanceAdminLedgerUserFilter 管理端 user_id 合法时按用户筛选。
func TestFinanceAdminLedgerUserFilter(t *testing.T) {
	f := newFinFixture(t)
	f.asAdmin()

	if w := f.do(t, "/admin/finance/ledger?user_id=508"); w.Code != http.StatusOK {
		t.Fatalf("期望 200，得到 %d（body=%s）", w.Code, w.Body.String())
	}
	if f.ledger.gotAdminQuery.UserID != 508 {
		t.Fatalf("user_id 未透传，得到 %d", f.ledger.gotAdminQuery.UserID)
	}
}

// TestFinanceAdminLedgerInvalidUserID 管理端 user_id 非法是 422（不是静默忽略）。
func TestFinanceAdminLedgerInvalidUserID(t *testing.T) {
	for _, raw := range []string{"0", "abc", "-5"} {
		f := newFinFixture(t)
		f.asAdmin()

		w := f.do(t, "/admin/finance/ledger?user_id="+url.QueryEscape(raw))
		if w.Code != http.StatusUnprocessableEntity {
			t.Fatalf("user_id=%q：期望 422，得到 %d（body=%s）", raw, w.Code, w.Body.String())
		}
		p := finProblem(t, w)
		if len(p.Errors) != 1 || p.Errors[0].Field != fieldUserID {
			t.Fatalf("user_id=%q：必须带 user_id 字段级错误，得到 %+v", raw, p.Errors)
		}
		if f.ledger.adminCalls != 0 {
			t.Fatalf("user_id=%q：参数非法时不得触达服务层", raw)
		}
	}
}

// TestFinanceAdminLedgerInvalidParams 管理端与客户端共用同一套分页/过滤校验。
//
// 管理端的参数解析是独立代码路径（handleAdminLedger 自己调 ParsePage 与
// parseLedgerQuery），只测客户端会漏掉这里的回归。
func TestFinanceAdminLedgerInvalidParams(t *testing.T) {
	cases := []struct{ name, query, field string }{
		{"page 非数字", "?page=abc", "page"},
		{"page_size 越界", "?page_size=0", "page_size"},
		{"sort 不在白名单", "?sort=amount", "sort"},
		{"event_type 未登记", "?event_type=typo", "event_type"},
		{"account_type 非法", "?account_type=CASH", "account_type"},
		{"时间颠倒", "?from=2026-11-18T00:00:00Z&to=2026-11-01T00:00:00Z", "from"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFinFixture(t)
			f.asAdmin()

			w := f.do(t, "/admin/finance/ledger"+tc.query)
			if w.Code != http.StatusUnprocessableEntity {
				t.Fatalf("%s：期望 422，得到 %d（body=%s）", tc.name, w.Code, w.Body.String())
			}
			p := finProblem(t, w)
			if len(p.Errors) != 1 || p.Errors[0].Field != tc.field {
				t.Fatalf("%s：应带 %s 字段级错误，得到 %+v", tc.name, tc.field, p.Errors)
			}
			if f.ledger.adminCalls != 0 {
				t.Fatalf("%s：参数非法时不得触达服务层", tc.name)
			}
		})
	}
}

// TestFinanceAdminLedgerServiceError 仓储故障是 500，不是空列表。
func TestFinanceAdminLedgerServiceError(t *testing.T) {
	f := newFinFixture(t)
	f.asAdmin()
	f.ledger.err = errors.New("db down")

	w := f.do(t, "/admin/finance/ledger")
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("期望 500，得到 %d", w.Code)
	}
	if code := finProblem(t, w).Code; code != errs.CodePLTInternal {
		t.Fatalf("期望 PLT_INTERNAL，得到 %s", code)
	}
}

// TestFinanceAdminLedgerNegativeTotal int64 负数/超大 total 必须安全收敛到 int。
//
// 仓储一旦返回负数或超过 int32 的总数，NewPage 的除法会算出错误的 total_pages，
// 甚至在不同平台上 int 宽度不同导致截断。
func TestFinanceAdminLedgerNegativeTotal(t *testing.T) {
	cases := []struct {
		name  string
		total int64
		want  int64
	}{
		{"负数", -5, 0},
		{"超大", 1 << 40, int64(1<<31 - 1)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFinFixture(t)
			f.asAdmin()
			f.ledger.total = tc.total

			w := f.do(t, "/admin/finance/ledger")
			if w.Code != http.StatusOK {
				t.Fatalf("期望 200，得到 %d（body=%s）", w.Code, w.Body.String())
			}
			meta := finMeta(t, finDecode(t, w))
			if got := finInt(t, meta, "total"); got != tc.want {
				t.Fatalf("total = %d，期望 %d", got, tc.want)
			}
		})
	}
}

// ── 映射单元 ────────────────────────────────────────────────────────────

// TestFinanceFormatHelpers ID 字符串化、可空 ID、时间与空值渲染。
//
// 这些函数被所有 DTO 复用，单点漂移会让整个域的响应形状一起坏掉。
func TestFinanceFormatHelpers(t *testing.T) {
	if got := formatID(0); got != "0" {
		t.Fatalf("formatID(0) = %q", got)
	}
	if got := formatID(9007199254740993); got != "9007199254740993" {
		t.Fatalf("formatID 丢精度：%q", got)
	}

	if formatOptID(nil) != nil {
		t.Fatal("nil ID 必须渲染为 null")
	}
	if got := formatOptID(finUintPtr(42)); got == nil || *got != "42" {
		t.Fatalf("可空 ID 必须渲染成字符串，得到 %v", got)
	}

	at := time.Date(2026, 11, 18, 3, 4, 5, 0, time.UTC)
	if got := formatTime(at); got != "2026-11-18T03:04:05Z" {
		t.Fatalf("时间格式错误：%q", got)
	}
	// 非 UTC 输入必须先转 UTC 再格式化：否则同一时刻会出现两种字符串。
	cst := time.FixedZone("CST", 8*3600)
	if got := formatTime(at.In(cst)); got != "2026-11-18T03:04:05Z" {
		t.Fatalf("必须统一到 UTC，得到 %q", got)
	}

	if optString("") != nil || optString("   ") != nil {
		t.Fatal("空串/空白串必须渲染为 null")
	}
	if got := optString("x"); got == nil || *got != "x" {
		t.Fatalf("非空串必须原样保留，得到 %v", got)
	}
}

// TestFinanceBalanceDTOHasNoInternals 余额 DTO 不得带乐观锁与账户主键。
func TestFinanceBalanceDTOHasNoInternals(t *testing.T) {
	dto := newBalanceDTO(&Account{
		ID: 61, UserID: 508, Currency: CurrencyCNY,
		AvailableCents: 100, FrozenCents: 20, Version: 9,
	})
	raw, err := json.Marshal(dto)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	want := map[string]bool{"currency": true, "available_cents": true, "frozen_cents": true}
	if len(m) != len(want) {
		t.Fatalf("balanceDTO 字段集漂移：%v", m)
	}
	for k := range m {
		if !want[k] {
			t.Fatalf("balanceDTO 不应含 %q：%v", k, m)
		}
	}
}

// TestFinancePageHelpers clampPage 与 pageTotal 的边界。
func TestFinancePageHelpers(t *testing.T) {
	if got := clampPage(httpxPage(1)).Page; got != 1 {
		t.Fatalf("正常页码不应被改写，得到 %d", got)
	}
	if got := clampPage(httpxPage(maxPageParam + 1000)).Page; got != maxPageParam {
		t.Fatalf("page 应钳到 %d，得到 %d", maxPageParam, got)
	}
	// 钳制后 (page-1)*page_size 不得溢出 int32。
	clamped := clampPage(httpxPage(maxPageParam)).Offset()
	if clamped < 0 || clamped > int(^uint32(0)>>1) {
		t.Fatalf("钳制后 offset 溢出：%d", clamped)
	}

	if pageTotal(-1) != 0 || pageTotal(5) != 5 {
		t.Fatal("pageTotal 收敛错误")
	}
	if pageTotal(1<<40) != int(1<<31-1) {
		t.Fatalf("超大 total 应收敛到 MaxInt32，得到 %d", pageTotal(1<<40))
	}
}

// httpxPage 构造一个分页请求（测试用）。
func httpxPage(page int) httpx.PageRequest {
	return httpx.PageRequest{Page: page, PageSize: 100}
}

// TestFinanceWriteErrorMapsSentinels 错误映射顺序：
// 业务错误 → 原码；域哨兵 → 404；其余 → 500。
func TestFinanceWriteErrorMapsSentinels(t *testing.T) {
	f := newFinFixture(t)
	r := httptest.NewRequest(http.MethodGet, "/client/finance/balance", http.NoBody)

	cases := []struct {
		name     string
		err      error
		wantCode int
		wantBiz  errs.Code
	}{
		{"哨兵", ErrAccountNotFound, http.StatusNotFound, errs.CodePLTNotFound},
		{"包装后的哨兵", fmt.Errorf("x: %w", ErrAccountNotFound), http.StatusNotFound, errs.CodePLTNotFound},
		{"未知错误", errors.New("boom"), http.StatusInternalServerError, errs.CodePLTInternal},
	}
	for _, tc := range cases {
		w := httptest.NewRecorder()
		f.handler.writeError(w, r, tc.err)
		if w.Code != tc.wantCode {
			t.Fatalf("%s：期望 %d，得到 %d", tc.name, tc.wantCode, w.Code)
		}
		if code := finProblem(t, w).Code; code != tc.wantBiz {
			t.Fatalf("%s：期望 %s，得到 %s", tc.name, tc.wantBiz, code)
		}
	}
}

// TestFinancePositiveUint64 正整数解析：0、负数、非数字、溢出都必须拒绝。
func TestFinancePositiveUint64(t *testing.T) {
	cases := map[string]bool{
		"1": true, "508": true, " 77 ": true,
		"0": false, "-1": false, "": false, " ": false,
		"abc": false, "1.5": false, "99999999999999999999999999": false,
	}
	for raw, wantOK := range cases {
		v, err := positiveUint64(raw, "f")
		if wantOK && (err != nil || v == 0) {
			t.Fatalf("%q 应解析成功，得到 v=%d err=%v", raw, v, err)
		}
		if !wantOK && err == nil {
			t.Fatalf("%q 应被拒绝，得到 v=%d", raw, v)
		}
	}
}

// TestFinanceParseCurrency 币种解析：空串缺省 CNY，其余只认 CNY。
func TestFinanceParseCurrency(t *testing.T) {
	cases := map[string]bool{
		"": true, "  ": true, "CNY": true, " CNY ": true,
		"USD": false, "cny": false, "CN": false,
	}
	for raw, wantOK := range cases {
		c, err := parseCurrency(raw)
		if wantOK {
			if err != nil || c != CurrencyCNY {
				t.Fatalf("%q 应解析为 CNY，得到 %q err=%v", raw, c, err)
			}
			continue
		}
		if err == nil {
			t.Fatalf("%q 应被拒绝，得到 %q", raw, c)
		}
		if code := errs.As(err); code == nil || code.Code != errs.CodePLTValidationFailed {
			t.Fatalf("%q 应为 PLT_VALIDATION_FAILED，得到 %v", raw, err)
		}
	}
}
