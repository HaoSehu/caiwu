package sms

// 账户端点（clientGetSmsAccount / clientGetSmsAccessInfo）的用例层与 HTTP 层单测。
//
// # 覆盖重点（每条都对应一条硬规则）
//
//  1. **身份只来自 claims**：无 claims → 401；admin 令牌 → 403；
//     请求里出现 `user_id` → 422（不是静默忽略）。
//  2. **未开通 = 404**：不伪造 0 余额账户；仓储故障 → 500（不返回零值）。
//  3. **按量折算只在允许时发生**：欠费 / 停用 / 未开通按量 / 单价为 0
//     时 payg 可用为 0——不能让欠费账户显示「还能发 X 条」。
//  4. **脱敏**：响应体**不含完整手机号**（本轮账户端点不含手机号，
//     但用户摘要里的脱敏由 signature_test.go 专门断言）。
//  5. **接入信息不含密钥**：只有 api_base / 算法 / scope / 文档地址。
//
// 测试用内存替身而不是 sqlmock：本文件验证领域与传输层语义，
// 适配器 ↔ database/sql 的接缝由 `cmd/adapter/sms_test.go` 钉死。

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"caiwu/reconstruction/internal/platform/authz"
	"caiwu/reconstruction/internal/platform/errs"
)

// ─────────────────────────────────────────────────────────────
// 夹具
// ─────────────────────────────────────────────────────────────

// smsTestNow 是固定时钟（「本月」起点与观察期判定都依赖它）。
var smsTestNow = time.Date(2026, 11, 21, 10, 30, 0, 0, time.UTC)

const (
	smsTestUserID = uint64(508)
	smsTestNowID  = uint64(509)
)

// memAccountRepo 是 AccountRepository 的内存替身。
type memAccountRepo struct {
	account *Account
	// getErr 非 nil 时 GetByUser 直接失败（模拟仓储故障）。
	getErr error
	// pkg 资源包余量；pkgErr 非 nil 时聚合失败。
	pkg    PackageSummary
	pkgErr error
	// used 本月按量条数；usedErr 非 nil 时失败。
	used    int64
	usedErr error
	// price 单价（分）；priceErr 非 nil 时失败。
	price    int64
	priceErr error

	gotPackageUser uint64
	gotPackageNow  time.Time
	gotUsageUser   uint64
	gotUsageStart  time.Time
	gotPriceUser   uint64
	gotPriceQty    int64
}

func (m *memAccountRepo) GetByUser(_ context.Context, userID uint64) (*Account, error) {
	if m.getErr != nil {
		return nil, m.getErr
	}
	if m.account == nil || m.account.UserID != userID {
		return nil, ErrAccountNotFound
	}
	a := *m.account
	return &a, nil
}

func (m *memAccountRepo) PackageSummary(_ context.Context, userID uint64, now time.Time) (PackageSummary, error) {
	m.gotPackageUser, m.gotPackageNow = userID, now
	if m.pkgErr != nil {
		return PackageSummary{}, m.pkgErr
	}
	return m.pkg, nil
}

func (m *memAccountRepo) MonthPaygUsage(_ context.Context, userID uint64, monthStart time.Time) (int64, error) {
	m.gotUsageUser, m.gotUsageStart = userID, monthStart
	if m.usedErr != nil {
		return 0, m.usedErr
	}
	return m.used, nil
}

func (m *memAccountRepo) ResolveUnitPriceCents(_ context.Context, userID uint64, quantity int64, _ time.Time) (int64, error) {
	m.gotPriceUser, m.gotPriceQty = userID, quantity
	if m.priceErr != nil {
		return 0, m.priceErr
	}
	return m.price, nil
}

// memBalanceReader 是 BalanceReader 的替身。
type memBalanceReader struct {
	cents int64
	err   error
	calls int
}

func (m *memBalanceReader) AvailableCents(_ context.Context, _ uint64) (int64, error) {
	m.calls++
	if m.err != nil {
		return 0, m.err
	}
	return m.cents, nil
}

// acctFixture 是一套账户端点的测试夹具（handler + 替身）。
type acctFixture struct {
	repo     *memAccountRepo
	balances *memBalanceReader
	accounts *AccountService
	handler  *Handler
	claims   *authz.Claims
}

// newAcctFixture 构造夹具；默认已登录为 smsTestUserID 的 client。
func newAcctFixture(t *testing.T, repo *memAccountRepo) *acctFixture {
	t.Helper()
	if repo == nil {
		repo = &memAccountRepo{
			account: &Account{ID: 1, UserID: smsTestUserID, Status: AccountStatusActive, BillingStatus: BillingStatusOK},
		}
	}
	balances := &memBalanceReader{cents: 12_345}
	accounts, err := NewAccountService(repo, balances, func() time.Time { return smsTestNow })
	if err != nil {
		t.Fatalf("NewAccountService: %v", err)
	}

	f := &acctFixture{repo: repo, balances: balances, accounts: accounts}
	f.claims = &authz.Claims{Subject: "508", Type: authz.TypClient}

	h, err := NewHandler(Deps{
		Accounts:   accounts,
		Signatures: mustSignatureService(t, &memSignatureRepo{}),
		AccessInfo: NewAccessInfoService(AccessInfoConfig{}),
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
	f.handler = h
	return f
}

// do 发一个带 client 鉴权的 GET 请求。
func (f *acctFixture) do(t *testing.T, path string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, path, nil)
	rec := httptest.NewRecorder()
	f.handler.Routes().ServeHTTP(rec, req)
	return rec
}

// decodeData 解出成功信封里的 data。
func decodeData(t *testing.T, rec *httptest.ResponseRecorder, dst any) {
	t.Helper()
	var env struct {
		Code int             `json:"code"`
		Data json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
		t.Fatalf("解析响应失败: %v（body=%s）", err, rec.Body.String())
	}
	if env.Code != 0 {
		t.Fatalf("成功响应 code 应为 0，实际 %d（body=%s）", env.Code, rec.Body.String())
	}
	if err := json.Unmarshal(env.Data, dst); err != nil {
		t.Fatalf("解析 data 失败: %v（data=%s）", err, string(env.Data))
	}
}

// ─────────────────────────────────────────────────────────────
// 构造与鉴权
// ─────────────────────────────────────────────────────────────

func TestNewAccountService_FailClosed(t *testing.T) {
	if _, err := NewAccountService(nil, &memBalanceReader{}, nil); err == nil {
		t.Fatal("nil 仓储必须拒绝构造")
	}
	if _, err := NewAccountService(&memAccountRepo{}, nil, nil); err == nil {
		t.Fatal("nil BalanceReader 必须拒绝构造")
	}
	if _, err := NewHandler(Deps{}); err == nil {
		t.Fatal("空 Deps 必须拒绝构造")
	}
}

func TestClientAccount_Unauthenticated(t *testing.T) {
	f := newAcctFixture(t, nil)
	f.claims = nil
	if rec := f.do(t, "/client/sms/account"); rec.Code != http.StatusUnauthorized {
		t.Fatalf("无 claims 应 401，实际 %d（%s）", rec.Code, rec.Body.String())
	}
}

func TestClientAccount_AdminTokenForbidden(t *testing.T) {
	f := newAcctFixture(t, nil)
	f.claims = &authz.Claims{Subject: "1", Type: authz.TypAdmin}
	if rec := f.do(t, "/client/sms/account"); rec.Code != http.StatusForbidden {
		t.Fatalf("admin 令牌访问 client 端点应 403，实际 %d", rec.Code)
	}
}

func TestClientAccount_RejectsUserIDParam(t *testing.T) {
	f := newAcctFixture(t, nil)
	rec := f.do(t, "/client/sms/account?user_id=999")
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("出现 user_id 参数应 422，实际 %d（%s）", rec.Code, rec.Body.String())
	}
	if f.repo.gotPackageUser != 0 {
		t.Fatalf("422 后不得触达仓储，实际 userID=%d", f.repo.gotPackageUser)
	}
}

func TestClientAccount_BadSubjectForbidden(t *testing.T) {
	f := newAcctFixture(t, nil)
	f.claims = &authz.Claims{Subject: "not-a-number", Type: authz.TypClient}
	if rec := f.do(t, "/client/sms/account"); rec.Code != http.StatusForbidden {
		t.Fatalf("非法主体应 403，实际 %d", rec.Code)
	}
}

// ─────────────────────────────────────────────────────────────
// 成功路径
// ─────────────────────────────────────────────────────────────

func TestClientAccount_Success(t *testing.T) {
	created := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	obs := time.Date(2026, 11, 28, 0, 0, 0, 0, time.UTC)
	repo := &memAccountRepo{
		account: &Account{
			ID: 7, UserID: smsTestUserID, Status: AccountStatusActive,
			PaygEnabled: true, BillingStatus: BillingStatusOK,
			ObservationUntil: &obs, CreatedAt: &created,
		},
		pkg:   PackageSummary{AvailableRemaining: 800},
		used:  123,
		price: 5,
	}
	f := newAcctFixture(t, repo)
	f.balances.cents = 2_000 // 2000 / 5 = 400 条

	rec := f.do(t, "/client/sms/account")
	if rec.Code != http.StatusOK {
		t.Fatalf("应 200，实际 %d（%s）", rec.Code, rec.Body.String())
	}

	var got accountDTO
	decodeData(t, rec, &got)

	if got.UserID != "508" {
		t.Errorf("user_id = %q，期望 508", got.UserID)
	}
	if !got.PaygEnabled {
		t.Error("payg_enabled 应为 true")
	}
	if got.BillingStatus != "ok" {
		t.Errorf("billing_status = %q，期望 ok", got.BillingStatus)
	}
	if got.PackageMessages != 800 {
		t.Errorf("package_messages = %d，期望 800", got.PackageMessages)
	}
	if got.AvailableMessages != 1200 {
		t.Errorf("available_messages = %d，期望 800+400=1200", got.AvailableMessages)
	}
	if got.UsedMessagesThisMonth != 123 {
		t.Errorf("used_messages_this_month = %d，期望 123", got.UsedMessagesThisMonth)
	}
	if got.PricePerMessageCents != 5 {
		t.Errorf("price_per_message_cents = %d，期望 5", got.PricePerMessageCents)
	}
	if got.BalanceCents != 2_000 {
		t.Errorf("balance_cents = %d，期望 2000", got.BalanceCents)
	}
	if got.ObservationEndsAt == nil || *got.ObservationEndsAt != "2026-11-28T00:00:00Z" {
		t.Errorf("observation_ends_at = %v", got.ObservationEndsAt)
	}
	if got.CreatedAt == nil || *got.CreatedAt != "2026-10-01T00:00:00Z" {
		t.Errorf("created_at = %v", got.CreatedAt)
	}

	// 本月起点必须是 UTC 月初（库里的 DATETIME(3) 按 UTC 存储）。
	wantMonthStart := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	if !repo.gotUsageStart.Equal(wantMonthStart) {
		t.Errorf("本月起点 = %v，期望 %v", repo.gotUsageStart, wantMonthStart)
	}
	if repo.gotPriceQty != 1 {
		t.Errorf("单价解析 quantity = %d，期望 1", repo.gotPriceQty)
	}
}

// TestClientAccount_PaygNotCountedWhenBlocked 欠费/停用/未开通按量时不折算条数。
func TestClientAccount_PaygNotCountedWhenBlocked(t *testing.T) {
	cases := []struct {
		name string
		acc  *Account
	}{
		{"欠费", &Account{UserID: smsTestUserID, Status: AccountStatusActive, PaygEnabled: true, BillingStatus: BillingStatusInsufficient}},
		{"账户停用", &Account{UserID: smsTestUserID, Status: AccountStatusSuspended, PaygEnabled: true, BillingStatus: BillingStatusOK}},
		{"未开通按量", &Account{UserID: smsTestUserID, Status: AccountStatusActive, PaygEnabled: false, BillingStatus: BillingStatusOK}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			repo := &memAccountRepo{account: tc.acc, pkg: PackageSummary{AvailableRemaining: 100}, price: 5}
			f := newAcctFixture(t, repo)
			f.balances.cents = 1_000

			rec := f.do(t, "/client/sms/account")
			if rec.Code != http.StatusOK {
				t.Fatalf("应 200，实际 %d（%s）", rec.Code, rec.Body.String())
			}
			var got accountDTO
			decodeData(t, rec, &got)
			if got.AvailableMessages != 100 {
				t.Fatalf("不可折算时 available_messages 应等于包余量 100，实际 %d", got.AvailableMessages)
			}
			if got.BalanceCents != 1_000 {
				t.Errorf("余额仍应原样展示：%d", got.BalanceCents)
			}
		})
	}
}

// TestClientAccount_NoPriceMeansNoPaygConversion 单价为 0 时不得除以 0。
func TestClientAccount_NoPriceMeansNoPaygConversion(t *testing.T) {
	repo := &memAccountRepo{
		account: &Account{UserID: smsTestUserID, Status: AccountStatusActive, PaygEnabled: true, BillingStatus: BillingStatusOK},
		price:   0,
	}
	f := newAcctFixture(t, repo)
	f.balances.cents = 9_999

	rec := f.do(t, "/client/sms/account")
	if rec.Code != http.StatusOK {
		t.Fatalf("应 200，实际 %d", rec.Code)
	}
	var got accountDTO
	decodeData(t, rec, &got)
	if got.AvailableMessages != 0 || got.PricePerMessageCents != 0 {
		t.Fatalf("无单价时不应折算：%+v", got)
	}
}

// TestClientAccount_NoFullPhoneInBody 响应体不得含完整手机号。
//
// 账户端点目前不含手机号字段；本用例是回归护栏：将来若有人往 DTO 里加
// 手机号字段，必须走 MaskPhone，且完整号码不得出现。
func TestClientAccount_NoFullPhoneInBody(t *testing.T) {
	repo := &memAccountRepo{account: &Account{UserID: smsTestUserID, Status: AccountStatusActive, BillingStatus: BillingStatusOK}}
	f := newAcctFixture(t, repo)
	rec := f.do(t, "/client/sms/account")
	if rec.Code != http.StatusOK {
		t.Fatalf("应 200，实际 %d", rec.Code)
	}
	body := rec.Body.String()
	if strings.Contains(body, "13800005678") || strings.Contains(body, "13812345678") {
		t.Fatalf("响应体出现了完整手机号：%s", body)
	}
}

// ─────────────────────────────────────────────────────────────
// 错误路径
// ─────────────────────────────────────────────────────────────

func TestClientAccount_NotOpenedReturns404(t *testing.T) {
	repo := &memAccountRepo{} // 没有账户
	f := newAcctFixture(t, repo)
	rec := f.do(t, "/client/sms/account")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("未开通应 404，实际 %d（%s）", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "尚未开通") {
		t.Fatalf("404 应说明尚未开通：%s", rec.Body.String())
	}
}

func TestClientAccount_RepoFailureReturns500(t *testing.T) {
	cases := []struct {
		name string
		mut  func(*memAccountRepo)
	}{
		{"读账户失败", func(r *memAccountRepo) { r.getErr = errors.New("db down") }},
		{"聚合余量失败", func(r *memAccountRepo) { r.pkgErr = errors.New("db down") }},
		{"统计本月失败", func(r *memAccountRepo) { r.usedErr = errors.New("db down") }},
		{"解析单价失败", func(r *memAccountRepo) { r.priceErr = errors.New("db down") }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			repo := &memAccountRepo{account: &Account{UserID: smsTestUserID, Status: AccountStatusActive, BillingStatus: BillingStatusOK}}
			tc.mut(repo)
			f := newAcctFixture(t, repo)
			rec := f.do(t, "/client/sms/account")
			if rec.Code != http.StatusInternalServerError {
				t.Fatalf("仓储故障应 500，实际 %d（%s）", rec.Code, rec.Body.String())
			}
		})
	}
}

func TestClientAccount_BalanceFailureReturns500(t *testing.T) {
	f := newAcctFixture(t, nil)
	f.balances.err = errors.New("finance down")
	rec := f.do(t, "/client/sms/account")
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("读余额失败应 500，实际 %d（%s）", rec.Code, rec.Body.String())
	}
}

func TestClientAccount_NegativeAggregatesAre500(t *testing.T) {
	cases := []struct {
		name string
		mut  func(*memAccountRepo)
	}{
		{"负余量", func(r *memAccountRepo) { r.pkg.AvailableRemaining = -1 }},
		{"负用量", func(r *memAccountRepo) { r.used = -5 }},
		{"负单价", func(r *memAccountRepo) { r.price = -100 }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			repo := &memAccountRepo{account: &Account{UserID: smsTestUserID, Status: AccountStatusActive, BillingStatus: BillingStatusOK}}
			tc.mut(repo)
			f := newAcctFixture(t, repo)
			rec := f.do(t, "/client/sms/account")
			if rec.Code != http.StatusInternalServerError {
				t.Fatalf("负值聚合应 500（数据异常），实际 %d（%s）", rec.Code, rec.Body.String())
			}
		})
	}
}

// TestClientAccount_ErrorsCarryCode problem+json 必须带业务码。
func TestClientAccount_ErrorsCarryCode(t *testing.T) {
	repo := &memAccountRepo{getErr: errs.New(errs.CodePLTInternal, "boom")}
	f := newAcctFixture(t, repo)
	rec := f.do(t, "/client/sms/account")
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("应 500，实际 %d", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, "problem+json") {
		t.Fatalf("Content-Type 应为 problem+json，实际 %q", ct)
	}
}

// ─────────────────────────────────────────────────────────────
// 接入信息
// ─────────────────────────────────────────────────────────────

func TestClientAccessInfo_Defaults(t *testing.T) {
	f := newAcctFixture(t, nil)
	rec := f.do(t, "/client/sms/access_info")
	if rec.Code != http.StatusOK {
		t.Fatalf("应 200，实际 %d（%s）", rec.Code, rec.Body.String())
	}
	var got accessInfoDTO
	decodeData(t, rec, &got)
	if got.APIBase != DefaultAPIBase || got.DocsURL != DefaultDocsURL {
		t.Errorf("默认地址不正确：%+v", got)
	}
	if got.SignatureAlgorithm != "CAIWU-HMAC-SHA256" {
		t.Errorf("算法 = %q", got.SignatureAlgorithm)
	}
	if len(got.AvailableScopes) != 2 || got.AvailableScopes[0] != "sms:read" || got.AvailableScopes[1] != "sms:send" {
		t.Errorf("scopes = %v", got.AvailableScopes)
	}
	// 不含任何密钥字段。
	body := rec.Body.String()
	for _, forbidden := range []string{"secret", "api_key", "apikey", "password"} {
		if strings.Contains(strings.ToLower(body), forbidden) {
			t.Fatalf("接入信息不得包含 %q：%s", forbidden, body)
		}
	}
}

func TestClientAccessInfo_RequiresAuth(t *testing.T) {
	f := newAcctFixture(t, nil)
	f.claims = nil
	if rec := f.do(t, "/client/sms/access_info"); rec.Code != http.StatusUnauthorized {
		t.Fatalf("未登录应 401，实际 %d", rec.Code)
	}
}

func TestClientAccessInfo_CustomConfig(t *testing.T) {
	f := newAcctFixture(t, nil)
	// 重新装配一个自定义配置的 handler。
	h, err := NewHandler(Deps{
		Accounts:   f.accounts,
		Signatures: mustSignatureService(t, &memSignatureRepo{}),
		AccessInfo: NewAccessInfoService(AccessInfoConfig{APIBase: "https://sms.example.test", DocsURL: "https://docs.example.test"}),
		ClaimsFrom: func(context.Context) (*authz.Claims, bool) { return f.claims, true },
	})
	if err != nil {
		t.Fatalf("NewHandler: %v", err)
	}
	req := httptest.NewRequest(http.MethodGet, "/client/sms/access_info", nil)
	rec := httptest.NewRecorder()
	h.Routes().ServeHTTP(rec, req)

	var got accessInfoDTO
	decodeData(t, rec, &got)
	if got.APIBase != "https://sms.example.test" || got.DocsURL != "https://docs.example.test" {
		t.Fatalf("自定义配置未生效：%+v", got)
	}
}

// ─────────────────────────────────────────────────────────────
// 脱敏函数
// ─────────────────────────────────────────────────────────────

func TestMaskPhone(t *testing.T) {
	cases := []struct{ in, want string }{
		{"13800005678", "138****5678"},
		{"138****5678", "138****5678"}, // 幂等
		{" 13812345678 ", "138****5678"},
		{"", ""},
		{"1234567", "*******"}, // 长度不足 8：整体打码
		{"12345678", "123****5678"[0:3] + "****" + "12345678"[4:]},
	}
	for _, tc := range cases {
		if got := MaskPhone(tc.in); got != tc.want {
			t.Errorf("MaskPhone(%q) = %q，期望 %q", tc.in, got, tc.want)
		}
	}
	// 任何非空输入都不得原样返回完整号码。
	if got := MaskPhone("13912345678"); strings.Contains(got, "13912345678") {
		t.Fatalf("脱敏后仍含完整号码：%q", got)
	}
}
