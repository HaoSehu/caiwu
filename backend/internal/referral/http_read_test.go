package referral

// HTTP 层测试（第 1 批只读端点）。
//
// # 覆盖重点
//
//   - 身份：缺 claims 401、admin 令牌打 client 端 403、admin 端点用 client 令牌 403
//   - 越权参数：client 端带 `user_id` 必须 422（不能静默忽略）
//   - 筛选：未知 status/type 422，不能静默变成「不过滤」
//   - 分页：page_size 越界 422；正常路径返回 data.list + links
//   - 可空字段：未打款 / 无凭证号必须输出 null，不是空串
//   - 状态映射：DB 2（已拒绝）在响应里必须是 "rejected" 而不是 "paid"
//   - admin 概览：from/to 非空 422（不支持时间范围）；空则不报错
//   - 仓储故障 → 500（不是 404、不是空列表）
//
// # 为什么用假仓储而不是 sqlmock
//
// 本层只验证「装配 → 身份 → 参数 → DTO」这条链；SQL 形状由适配器测试覆盖
// （cmd/adapter/referral_read_test.go）。用假仓储能把「映射错位」与
// 「SQL 写错」两类问题分开定位。

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"caiwu/reconstruction/internal/platform/authz"
)

// ─────────────────────────────────────────────────────────────
// 假仓储
// ─────────────────────────────────────────────────────────────

type fakeRewardRepo struct {
	items []Reward
	total int
	err   error
	// 记录最后一次调用的参数，供断言筛选是否透传
	lastStatus *int8
	lastLimit  int
	lastOffset int
	lastUserID uint64
}

func (f *fakeRewardRepo) ListRewards(_ context.Context, userID uint64, statusDB *int8, limit, offset int) ([]Reward, error) {
	f.lastUserID, f.lastStatus, f.lastLimit, f.lastOffset = userID, statusDB, limit, offset
	if f.err != nil {
		return nil, f.err
	}
	return f.items, nil
}

func (f *fakeRewardRepo) CountRewards(_ context.Context, _ uint64, _ *int8) (int, error) {
	if f.err != nil {
		return 0, f.err
	}
	return f.total, nil
}

type fakeLedgerRepo struct {
	items     []LedgerEntry
	total     int
	err       error
	lastTypes []string
}

func (f *fakeLedgerRepo) ListLedgerEntries(_ context.Context, _ uint64, eventTypes []string, _, _ int) ([]LedgerEntry, error) {
	f.lastTypes = eventTypes
	if f.err != nil {
		return nil, f.err
	}
	return f.items, nil
}

func (f *fakeLedgerRepo) CountLedgerEntries(_ context.Context, _ uint64, _ []string) (int, error) {
	if f.err != nil {
		return 0, f.err
	}
	return f.total, nil
}

type fakeWithdrawalRepo struct {
	items      []Withdrawal
	total      int
	err        error
	lastStatus *int8
}

func (f *fakeWithdrawalRepo) ListWithdrawals(_ context.Context, _ uint64, statusDB *int8, _, _ int) ([]Withdrawal, error) {
	f.lastStatus = statusDB
	if f.err != nil {
		return nil, f.err
	}
	return f.items, nil
}

func (f *fakeWithdrawalRepo) CountWithdrawals(_ context.Context, _ uint64, _ *int8) (int, error) {
	if f.err != nil {
		return 0, f.err
	}
	return f.total, nil
}

type fakeAdminRepo struct {
	rewards     AdminRewardTotals
	withdrawals AdminWithdrawalTotals
	rewardErr   error
	withdrawErr error
}

func (f *fakeAdminRepo) AdminRewardTotals(context.Context) (AdminRewardTotals, error) {
	if f.rewardErr != nil {
		return AdminRewardTotals{}, f.rewardErr
	}
	return f.rewards, nil
}

func (f *fakeAdminRepo) AdminWithdrawalTotals(context.Context) (AdminWithdrawalTotals, error) {
	if f.withdrawErr != nil {
		return AdminWithdrawalTotals{}, f.withdrawErr
	}
	return f.withdrawals, nil
}

// ─────────────────────────────────────────────────────────────
// 装配辅助
// ─────────────────────────────────────────────────────────────

// refFixture 是一组可供各用例覆写的假仓储 + 构造好的路由。
type refFixture struct {
	rewards     *fakeRewardRepo
	ledger      *fakeLedgerRepo
	withdrawals *fakeWithdrawalRepo
	admin       *fakeAdminRepo
	router      chi.Router
}

// newFixture 构造默认全空数据的 fixture，claims 为固定 client 508。
func newFixture(t *testing.T) *refFixture {
	t.Helper()
	return newFixtureWithClaims(t, func(context.Context) (*authz.Claims, bool) {
		return &authz.Claims{Subject: "508", Type: authz.TypClient}, true
	})
}

// newFixtureWithClaims 允许覆盖 claims 访问器（测 401/403 时用）。
func newFixtureWithClaims(t *testing.T, claimsFrom func(context.Context) (*authz.Claims, bool)) *refFixture {
	t.Helper()
	f := &refFixture{
		rewards:     &fakeRewardRepo{},
		ledger:      &fakeLedgerRepo{},
		withdrawals: &fakeWithdrawalRepo{},
		admin:       &fakeAdminRepo{},
	}
	f.router = f.build(t, claimsFrom)
	return f
}

// build 用当前假仓储构造路由（改了仓储后需要重建才能生效？不需要——
// 仓储是指针，改动字段直接可见；但 claims 变更需要重建）。
func (f *refFixture) build(t *testing.T, claimsFrom func(context.Context) (*authz.Claims, bool)) chi.Router {
	t.Helper()
	svc, err := NewService(ServiceDeps{
		Rewards:     f.rewards,
		Ledger:      f.ledger,
		Withdrawals: f.withdrawals,
		Admin:       f.admin,
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	h, err := NewHandler(Deps{Service: svc, ClaimsFrom: claimsFrom})
	if err != nil {
		t.Fatalf("NewHandler: %v", err)
	}
	r := chi.NewRouter()
	h.MountClient(r)
	h.MountAdmin(r)
	return r
}

// do 发一个请求。
func do(r chi.Router, method, path string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, nil)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	return rec
}

// adminClaims 返回 admin 身份访问器。
func adminClaims(subject string) func(context.Context) (*authz.Claims, bool) {
	return func(context.Context) (*authz.Claims, bool) {
		return &authz.Claims{Subject: subject, Type: authz.TypAdmin}, true
	}
}

// ─────────────────────────────────────────────────────────────
// 构造期 fail-closed
// ─────────────────────────────────────────────────────────────

func TestNewHandlerRejectsNilDeps(t *testing.T) {
	if _, err := NewHandler(Deps{}); err == nil {
		t.Fatal("全 nil 依赖应拒绝构造")
	}
	svc, err := NewService(ServiceDeps{
		Rewards: &fakeRewardRepo{}, Ledger: &fakeLedgerRepo{},
		Withdrawals: &fakeWithdrawalRepo{}, Admin: &fakeAdminRepo{},
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	if _, err := NewHandler(Deps{Service: svc}); err == nil {
		t.Fatal("缺 ClaimsFrom 应拒绝构造")
	}
	if _, err := NewHandler(Deps{ClaimsFrom: adminClaims("1")}); err == nil {
		t.Fatal("缺 Service 应拒绝构造")
	}
}

func TestNewServiceRejectsNilRepos(t *testing.T) {
	base := ServiceDeps{
		Rewards: &fakeRewardRepo{}, Ledger: &fakeLedgerRepo{},
		Withdrawals: &fakeWithdrawalRepo{}, Admin: &fakeAdminRepo{},
	}
	if _, err := NewService(base); err != nil {
		t.Fatalf("完整依赖应通过: %v", err)
	}
	for name, mutate := range map[string]func(*ServiceDeps){
		"Rewards":     func(d *ServiceDeps) { d.Rewards = nil },
		"Ledger":      func(d *ServiceDeps) { d.Ledger = nil },
		"Withdrawals": func(d *ServiceDeps) { d.Withdrawals = nil },
		"Admin":       func(d *ServiceDeps) { d.Admin = nil },
	} {
		d := base
		mutate(&d)
		if _, err := NewService(d); err == nil {
			t.Errorf("缺 %s 应拒绝构造", name)
		}
	}
}

// ─────────────────────────────────────────────────────────────
// 身份边界
// ─────────────────────────────────────────────────────────────

// TestClientEndpointsRequireClientClaims 缺 claims 401。
func TestClientEndpointsRequireClientClaims(t *testing.T) {
	f := newFixtureWithClaims(t, func(context.Context) (*authz.Claims, bool) {
		return nil, false
	})
	for _, path := range []string{
		"/client/referral/rewards",
		"/client/referral/ledger_entries",
		"/client/referral/withdrawals",
	} {
		rec := do(f.router, http.MethodGet, path)
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("%s 缺 claims 应 401，实际 %d: %s", path, rec.Code, rec.Body.String())
		}
	}
}

// TestClientEndpointsRejectAdminToken admin 令牌打 client 端 403。
func TestClientEndpointsRejectAdminToken(t *testing.T) {
	f := newFixtureWithClaims(t, adminClaims("1"))
	for _, path := range []string{
		"/client/referral/rewards",
		"/client/referral/ledger_entries",
		"/client/referral/withdrawals",
	} {
		rec := do(f.router, http.MethodGet, path)
		if rec.Code != http.StatusForbidden {
			t.Errorf("%s 用 admin 令牌应 403，实际 %d", path, rec.Code)
		}
	}
}

// TestAdminOverviewRejectsClientToken client 令牌打 admin 端 403。
func TestAdminOverviewRejectsClientToken(t *testing.T) {
	f := newFixture(t) // client claims
	rec := do(f.router, http.MethodGet, "/admin/referral/overview")
	if rec.Code != http.StatusForbidden {
		t.Errorf("client 令牌打 admin 概览应 403，实际 %d: %s", rec.Code, rec.Body.String())
	}
}

// TestClientEndpointsRejectUserIDParam client 端带 user_id 必须 422。
func TestClientEndpointsRejectUserIDParam(t *testing.T) {
	f := newFixture(t)
	for _, path := range []string{
		"/client/referral/rewards?user_id=999",
		"/client/referral/ledger_entries?user_id=999",
		"/client/referral/withdrawals?user_id=999",
	} {
		rec := do(f.router, http.MethodGet, path)
		if rec.Code != http.StatusUnprocessableEntity {
			t.Errorf("%s 应 422（client 端不接受 user_id），实际 %d: %s",
				path, rec.Code, rec.Body.String())
		}
	}
}

// TestBadSubjectIsForbidden sub 非数字 403（不得回退成 0）。
func TestBadSubjectIsForbidden(t *testing.T) {
	f := newFixtureWithClaims(t, func(context.Context) (*authz.Claims, bool) {
		return &authz.Claims{Subject: "not-a-number", Type: authz.TypClient}, true
	})
	rec := do(f.router, http.MethodGet, "/client/referral/rewards")
	if rec.Code != http.StatusForbidden {
		t.Errorf("非法 sub 应 403，实际 %d", rec.Code)
	}
}

// TestZeroSubjectIsForbidden sub="0" 403（0 是系统身份）。
func TestZeroSubjectIsForbidden(t *testing.T) {
	f := newFixtureWithClaims(t, func(context.Context) (*authz.Claims, bool) {
		return &authz.Claims{Subject: "0", Type: authz.TypClient}, true
	})
	rec := do(f.router, http.MethodGet, "/client/referral/ledger_entries")
	if rec.Code != http.StatusForbidden {
		t.Errorf("sub=0 应 403，实际 %d", rec.Code)
	}
}

// ─────────────────────────────────────────────────────────────
// 筛选与分页参数
// ─────────────────────────────────────────────────────────────

// TestUnknownStatusFilterIs422 未知筛选值 422，且仓储未被调用。
func TestUnknownStatusFilterIs422(t *testing.T) {
	f := newFixture(t)
	rec := do(f.router, http.MethodGet, "/client/referral/rewards?status=bogus")
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("未知 status 应 422，实际 %d: %s", rec.Code, rec.Body.String())
	}
	if f.rewards.lastUserID != 0 {
		t.Error("422 时不应调用仓储（参数在服务层就被拒）")
	}

	rec = do(f.router, http.MethodGet, "/client/referral/withdrawals?status=bogus")
	if rec.Code != http.StatusUnprocessableEntity {
		t.Errorf("未知提现 status 应 422，实际 %d", rec.Code)
	}
	rec = do(f.router, http.MethodGet, "/client/referral/ledger_entries?type=bogus")
	if rec.Code != http.StatusUnprocessableEntity {
		t.Errorf("未知流水 type 应 422，实际 %d", rec.Code)
	}
}

// TestStatusFilterPassedThrough 合法筛选值必须透传到仓储（不能丢）。
func TestStatusFilterPassedThrough(t *testing.T) {
	f := newFixture(t)
	rec := do(f.router, http.MethodGet, "/client/referral/rewards?status=cancelled")
	if rec.Code != http.StatusOK {
		t.Fatalf("应 200，实际 %d: %s", rec.Code, rec.Body.String())
	}
	if f.rewards.lastStatus == nil || *f.rewards.lastStatus != rewardStatusCancelledDB {
		t.Errorf("奖励 status 未透传：%v", f.rewards.lastStatus)
	}

	rec = do(f.router, http.MethodGet, "/client/referral/withdrawals?status=paid")
	if rec.Code != http.StatusOK {
		t.Fatalf("应 200，实际 %d", rec.Code)
	}
	if f.withdrawals.lastStatus == nil || *f.withdrawals.lastStatus != withdrawalStatusPaidDB {
		t.Errorf("提现 status 未透传：%v", f.withdrawals.lastStatus)
	}

	rec = do(f.router, http.MethodGet, "/client/referral/ledger_entries?type=adjustment")
	if rec.Code != http.StatusOK {
		t.Fatalf("应 200，实际 %d", rec.Code)
	}
	if len(f.ledger.lastTypes) != 1 || f.ledger.lastTypes[0] != eventRewardReversedDB {
		t.Errorf("流水 type 未透传：%v", f.ledger.lastTypes)
	}
}

// TestPageSizeOutOfRangeIs422 分页越界 422。
func TestPageSizeOutOfRangeIs422(t *testing.T) {
	f := newFixture(t)
	for _, q := range []string{"?page=0", "?page_size=0", "?page_size=101", "?page=abc"} {
		rec := do(f.router, http.MethodGet, "/client/referral/rewards"+q)
		if rec.Code != http.StatusUnprocessableEntity {
			t.Errorf("%s 应 422，实际 %d", q, rec.Code)
		}
	}
}

// ─────────────────────────────────────────────────────────────
// 响应形状
// ─────────────────────────────────────────────────────────────

// TestRewardsResponseShape 分页信封 + 状态映射 + release_at。
func TestRewardsResponseShape(t *testing.T) {
	f := newFixture(t)
	released := time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)
	created := time.Date(2026, 2, 1, 9, 0, 0, 0, time.UTC)
	f.rewards.items = []Reward{
		{
			ID:                42,
			RefereeMasked:     "al***@example.com",
			RewardAmountCents: 1234,
			Status:            RewardStatusReleased,
			ReleasedAt:        &released,
			CreatedAt:         created,
		},
		{
			ID:                43,
			RewardAmountCents: 500,
			Status:            RewardStatusFrozen,
			CreatedAt:         created,
			// AvailableAt / ReleasedAt 都为 nil → release_at 必须是 null
		},
	}
	f.rewards.total = 2

	rec := do(f.router, http.MethodGet, "/client/referral/rewards")
	if rec.Code != http.StatusOK {
		t.Fatalf("应 200，实际 %d: %s", rec.Code, rec.Body.String())
	}

	var body struct {
		Code int `json:"code"`
		Data struct {
			List []struct {
				ID            string  `json:"id"`
				RefereeMasked string  `json:"referee_masked"`
				AmountCents   int64   `json:"amount_cents"`
				Status        string  `json:"status"`
				ReleaseAt     *string `json:"release_at"`
				CreatedAt     string  `json:"created_at"`
			} `json:"list"`
			Total    int `json:"total"`
			Page     int `json:"page"`
			PageSize int `json:"page_size"`
		} `json:"data"`
		Links struct {
			Self string `json:"self"`
		} `json:"links"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("解析响应失败: %v\n%s", err, rec.Body.String())
	}
	if body.Code != 0 {
		t.Errorf("code 应为 0，实际 %d", body.Code)
	}
	if len(body.Data.List) != 2 || body.Data.Total != 2 {
		t.Fatalf("列表形状不符：%+v", body.Data)
	}
	if body.Data.List[0].ID != "42" {
		t.Errorf("ID 必须是十进制字符串，实际 %q", body.Data.List[0].ID)
	}
	if body.Data.List[0].Status != "released" {
		t.Errorf("状态映射错：%q", body.Data.List[0].Status)
	}
	if body.Data.List[0].ReleaseAt == nil || *body.Data.List[0].ReleaseAt != "2026-03-01T10:00:00Z" {
		t.Errorf("released_at 应输出为 release_at，实际 %v", body.Data.List[0].ReleaseAt)
	}
	if body.Data.List[1].ReleaseAt != nil {
		t.Errorf("无释放时间应输出 null，实际 %v", *body.Data.List[1].ReleaseAt)
	}
	if body.Data.List[0].CreatedAt != "2026-02-01T09:00:00Z" {
		t.Errorf("created_at 格式错：%q", body.Data.List[0].CreatedAt)
	}
	if body.Links.Self == "" {
		t.Error("分页响应必须带 links.self")
	}
}

// TestWithdrawalsResponseShape 提现状态按名字映射，可空字段输出 null。
func TestWithdrawalsResponseShape(t *testing.T) {
	f := newFixture(t)
	paidAt := time.Date(2026, 4, 2, 8, 30, 0, 0, time.UTC)
	created := time.Date(2026, 4, 1, 8, 0, 0, 0, time.UTC)
	f.withdrawals.items = []Withdrawal{
		{
			ID:                  7,
			AmountCents:         5000,
			Method:              "alipay",
			AlipayAccountMasked: "ali***@example.com",
			Status:              WithdrawalStatusRejected, // DB 2
			RejectReason:        "账号信息不完整",
			CreatedAt:           created,
		},
		{
			ID:          8,
			AmountCents: 2000,
			Method:      "alipay",
			Status:      WithdrawalStatusPaid, // DB 3
			VoucherNo:   "PAY-20260402",
			PaidAt:      &paidAt,
			CreatedAt:   created,
		},
	}
	f.withdrawals.total = 2

	rec := do(f.router, http.MethodGet, "/client/referral/withdrawals")
	if rec.Code != http.StatusOK {
		t.Fatalf("应 200，实际 %d: %s", rec.Code, rec.Body.String())
	}
	var body struct {
		Data struct {
			List []struct {
				ID           string  `json:"id"`
				Status       string  `json:"status"`
				RejectReason *string `json:"reject_reason"`
				VoucherNo    *string `json:"voucher_no"`
				ReviewerName *string `json:"reviewer_name"`
				PaidAt       *string `json:"paid_at"`
				AlipayMasked *string `json:"alipay_account_masked"`
			} `json:"list"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("解析失败: %v\n%s", err, rec.Body.String())
	}
	if len(body.Data.List) != 2 {
		t.Fatalf("列表长度错：%d", len(body.Data.List))
	}
	// 第一条：已拒绝
	if body.Data.List[0].Status != "rejected" {
		t.Errorf("DB 2 必须映射为 rejected，实际 %q（按序号会得到 paid）", body.Data.List[0].Status)
	}
	if body.Data.List[0].RejectReason == nil || *body.Data.List[0].RejectReason != "账号信息不完整" {
		t.Errorf("reject_reason 应来自 remark，实际 %v", body.Data.List[0].RejectReason)
	}
	// 空值必须 null，不是空串
	if body.Data.List[0].VoucherNo != nil {
		t.Errorf("空 voucher_no 应为 null，实际 %v", *body.Data.List[0].VoucherNo)
	}
	if body.Data.List[0].ReviewerName != nil {
		t.Errorf("空 reviewer_name 应为 null，实际 %v", *body.Data.List[0].ReviewerName)
	}
	if body.Data.List[0].PaidAt != nil {
		t.Errorf("未打款 paid_at 应为 null，实际 %v", *body.Data.List[0].PaidAt)
	}
	// 第二条：已打款
	if body.Data.List[1].Status != "paid" {
		t.Errorf("DB 3 必须映射为 paid，实际 %q（按序号会得到 rejected）", body.Data.List[1].Status)
	}
	if body.Data.List[1].PaidAt == nil || *body.Data.List[1].PaidAt != "2026-04-02T08:30:00Z" {
		t.Errorf("paid_at 格式错：%v", body.Data.List[1].PaidAt)
	}
}

// TestLedgerEntriesResponseShape 流水的 type 与 balance_after。
func TestLedgerEntriesResponseShape(t *testing.T) {
	f := newFixture(t)
	created := time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)
	f.ledger.items = []LedgerEntry{
		{ID: 1, Type: LedgerTypeWithdrawalRequest, ChangeCents: -5000, BalanceAfterCents: 1500, CreatedAt: created},
		{ID: 2, Type: LedgerTypeAdjustment, ChangeCents: -300, BalanceAfterCents: 700, CreatedAt: created},
	}
	f.ledger.total = 2

	rec := do(f.router, http.MethodGet, "/client/referral/ledger_entries")
	if rec.Code != http.StatusOK {
		t.Fatalf("应 200，实际 %d: %s", rec.Code, rec.Body.String())
	}
	var body struct {
		Data struct {
			List []struct {
				ID                string `json:"id"`
				Type              string `json:"type"`
				AmountCents       int64  `json:"amount_cents"`
				BalanceAfterCents int64  `json:"balance_after_cents"`
			} `json:"list"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("解析失败: %v", err)
	}
	if body.Data.List[0].Type != "withdrawal_requested" {
		t.Errorf("type 映射错：%q", body.Data.List[0].Type)
	}
	if body.Data.List[0].AmountCents != -5000 {
		t.Errorf("负变动必须保留符号，实际 %d", body.Data.List[0].AmountCents)
	}
	if body.Data.List[1].Type != "adjustment" {
		t.Errorf("reward_reversed 应呈现为 adjustment，实际 %q", body.Data.List[1].Type)
	}
}

// TestEmptyListIsArrayNotNil 空列表必须序列化成 `[]`，不是 `null`。
func TestEmptyListIsArrayNotNil(t *testing.T) {
	f := newFixture(t)
	rec := do(f.router, http.MethodGet, "/client/referral/rewards")
	if rec.Code != http.StatusOK {
		t.Fatalf("应 200，实际 %d", rec.Code)
	}
	var raw map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &raw); err != nil {
		t.Fatalf("解析失败: %v", err)
	}
	data := raw["data"].(map[string]any)
	list, ok := data["list"].([]any)
	if !ok {
		t.Fatalf("data.list 必须是数组，实际 %T: %v", data["list"], data["list"])
	}
	if len(list) != 0 {
		t.Errorf("空结果列表长度应为 0，实际 %d", len(list))
	}
}

// ─────────────────────────────────────────────────────────────
// 仓储故障
// ─────────────────────────────────────────────────────────────

// TestRepoErrorIs500 仓储故障必须 500，不能变成空列表或 404。
func TestRepoErrorIs500(t *testing.T) {
	f := newFixture(t)
	f.rewards.err = errors.New("db down")
	rec := do(f.router, http.MethodGet, "/client/referral/rewards")
	if rec.Code != http.StatusInternalServerError {
		t.Errorf("仓储故障应 500，实际 %d: %s", rec.Code, rec.Body.String())
	}
}

// ─────────────────────────────────────────────────────────────
// admin 概览
// ─────────────────────────────────────────────────────────────

// TestAdminOverviewShape 全站聚合结果落到四个金额字段。
func TestAdminOverviewShape(t *testing.T) {
	f := newFixtureWithClaims(t, adminClaims("1"))
	f.admin.rewards = AdminRewardTotals{FrozenCents: 1000, ReleasedCents: 5000, ReversedCents: 200}
	f.admin.withdrawals = AdminWithdrawalTotals{
		PendingCents: 300, ApprovedCents: 700, PaidCents: 2000, RejectedCents: 400,
	}
	rec := do(f.router, http.MethodGet, "/admin/referral/overview")
	if rec.Code != http.StatusOK {
		t.Fatalf("应 200，实际 %d: %s", rec.Code, rec.Body.String())
	}

	var body struct {
		Data struct {
			FrozenCents       int64 `json:"frozen_cents"`
			AvailableCents    int64 `json:"available_cents"`
			PendingWithdrawal int64 `json:"pending_withdrawal_cents"`
			WithdrawnCents    int64 `json:"withdrawn_cents"`
			TotalRewardCents  int64 `json:"total_reward_cents"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("解析失败: %v", err)
	}
	if body.Data.FrozenCents != 1000 {
		t.Errorf("frozen 应等于全站冻结奖励 = 1000，实际 %d", body.Data.FrozenCents)
	}
	if body.Data.PendingWithdrawal != 1000 { // 300 + 700
		t.Errorf("pending_withdrawal 应 = 待处理 + 已通过 = 1000，实际 %d", body.Data.PendingWithdrawal)
	}
	if body.Data.WithdrawnCents != 2000 {
		t.Errorf("withdrawn 应 = 已打款 = 2000，实际 %d", body.Data.WithdrawnCents)
	}
	// available = 已释放 5000 - 占用(1000) - 已打款(2000) = 2000
	if body.Data.AvailableCents != 2000 {
		t.Errorf("available 应 = 2000（已释放 − 占用 − 已打款），实际 %d", body.Data.AvailableCents)
	}
	if body.Data.TotalRewardCents != 6200 { // 1000+5000+200
		t.Errorf("total_reward 应 = 6200，实际 %d", body.Data.TotalRewardCents)
	}
}

// TestAdminOverviewAvailableNeverNegative 已释放 < 占用时 available 取 0，不输出负数。
func TestAdminOverviewAvailableNeverNegative(t *testing.T) {
	f := newFixtureWithClaims(t, adminClaims("1"))
	f.admin.rewards = AdminRewardTotals{ReleasedCents: 100}
	f.admin.withdrawals = AdminWithdrawalTotals{PendingCents: 300}
	rec := do(f.router, http.MethodGet, "/admin/referral/overview")
	if rec.Code != http.StatusOK {
		t.Fatalf("应 200，实际 %d", rec.Code)
	}
	var body struct {
		Data struct {
			AvailableCents int64 `json:"available_cents"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("解析失败: %v", err)
	}
	if body.Data.AvailableCents != 0 {
		t.Errorf("数据漂移时 available 应下限 0，实际 %d", body.Data.AvailableCents)
	}
}

// TestAdminOverviewRejectsDateRange from/to 非空必须 422，不能静默忽略。
func TestAdminOverviewRejectsDateRange(t *testing.T) {
	f := newFixtureWithClaims(t, adminClaims("1"))
	for _, q := range []string{"?from=2026-01-01", "?to=2026-01-31", "?from=2026-01-01&to=2026-01-31"} {
		rec := do(f.router, http.MethodGet, "/admin/referral/overview"+q)
		if rec.Code != http.StatusUnprocessableEntity {
			t.Errorf("%s 应 422（不支持时间范围），实际 %d: %s", q, rec.Code, rec.Body.String())
		}
	}
}

// TestAdminOverviewRejectsBadDateFormat 非法日期格式 422。
func TestAdminOverviewRejectsBadDateFormat(t *testing.T) {
	f := newFixtureWithClaims(t, adminClaims("1"))
	for _, q := range []string{"?from=20260101", "?from=2026-13-01", "?from=yesterday"} {
		rec := do(f.router, http.MethodGet, "/admin/referral/overview"+q)
		if rec.Code != http.StatusUnprocessableEntity {
			t.Errorf("%s 应 422，实际 %d", q, rec.Code)
		}
	}
}

// TestAdminOverviewRepoErrorIs500 聚合故障 500。
func TestAdminOverviewRepoErrorIs500(t *testing.T) {
	f := newFixtureWithClaims(t, adminClaims("1"))
	f.admin.rewardErr = errors.New("db down")
	rec := do(f.router, http.MethodGet, "/admin/referral/overview")
	if rec.Code != http.StatusInternalServerError {
		t.Errorf("聚合故障应 500，实际 %d", rec.Code)
	}
}

// TestRoutesIncludeExactlyDocumentedEndpoints 路由集合与契约一致（不多不少）。
//
// 这条用例同时钉住「本批**不**注册 overview 与 POST withdrawals」——
// 若有人顺手加上，它会在 spec 仍为 x-implemented:false 时被 spectest 拦下，
// 这里是第二道防线。
func TestRoutesIncludeExactlyDocumentedEndpoints(t *testing.T) {
	f := newFixture(t)
	got := map[string]bool{}
	_ = chi.Walk(f.router, func(method, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		got[method+" "+route] = true
		return nil
	})
	want := []string{
		"GET /client/referral/rewards",
		"GET /client/referral/ledger_entries",
		"GET /client/referral/withdrawals",
		"GET /admin/referral/overview",
	}
	for _, w := range want {
		if !got[w] {
			t.Errorf("缺少路由 %s", w)
		}
	}
	if len(got) != len(want) {
		t.Errorf("路由数量应为 %d，实际 %d：%v", len(want), len(got), got)
	}
	// 明确的「不该注册」断言
	for _, banned := range []string{
		"GET /client/referral/overview",
		"POST /client/referral/withdrawals",
	} {
		if got[banned] {
			t.Errorf("%s 不应在本批注册（缺 referral_accounts 表）", banned)
		}
	}
}

// TestTraceDigestIncludesUser trace_id 派生必须含用户维度。
//
// 只按幂等键派生时，不同用户用相同键会撞同一条 trace_id（唯一列），
// 第二个用户被误判为重复单（REF-WD-IDEM-03）。
func TestTraceDigestIncludesUser(t *testing.T) {
	a := traceDigest(1, "same-key-abcdefghij")
	b := traceDigest(2, "same-key-abcdefghij")
	if a == b {
		t.Fatalf("不同用户同幂等键应得到不同 trace_id，实际都是 %q", a)
	}
	// 同用户同键必须稳定（重放要命中同一条）。
	if traceDigest(1, "same-key-abcdefghij") != a {
		t.Fatal("同用户同幂等键必须稳定派生")
	}
	if len(a) != 32 {
		t.Fatalf("traceDigest 应为 32 位十六进制，实际 %d", len(a))
	}
}
