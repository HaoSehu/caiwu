package billing

// 优惠券 HTTP 层的测试：契约字段翻译、状态码映射、越权边界。
//
// 重点（每一项都对应过真实事故形态）：
//
//  1. **scope ≠ discount_scope**：契约的 scope 是适用范围，库列 discount_scope
//     是优惠阶段；两者同名不同义，接错会把「仅指定商品」的券变成全站可用。
//  2. **percent 的 value 是万分比**：9000 落库必须是 9000，不是 90。
//  3. **claim_limit_per_user > 1 显式 422**：静默钳到 1 会让运营以为配置生效。
//  4. **领取失败的状态码**：资格不足 403，其余可领性失败 409。
//  5. **身份只取 claims**：query/path 里的 user_id 一律不被采信。
//  6. **响应里的 id 是字符串、金额是整数**。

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
	"caiwu/reconstruction/internal/platform/ratelimit"
)

// couponTestClaims 返回一个 client 端 claims。
func couponTestClaims(sub string) *authz.Claims {
	return &authz.Claims{Subject: sub, Type: authz.TypClient}
}

// newCouponTestRouter 构造挂好路由的测试路由器。
func newCouponTestRouter(t *testing.T, svc *CouponService, claims *authz.Claims) *chi.Mux {
	t.Helper()
	h, err := NewCouponHandler(CouponDeps{
		Coupons: svc,
		ClaimsFrom: func(ctx context.Context) (*authz.Claims, bool) {
			if claims == nil {
				return nil, false
			}
			return claims, true
		},
		Now: func() time.Time { return couponTestNow },
		// 每个路由器一个独立限流器：用例互不影响（同包其它用例可能已用掉令牌）。
		Limiter: ratelimit.NewMemoryChecker(ratelimit.NewLimiter(nil)),
	})
	if err != nil {
		t.Fatalf("NewCouponHandler: %v", err)
	}
	r := chi.NewRouter()
	h.MountClient(r)
	h.MountAdmin(r)
	return r
}

// decodePage 解出分页信封。
func decodePage(t *testing.T, body []byte) httpxPage {
	t.Helper()
	var out httpxPage
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatalf("解析响应失败: %v\n%s", err, body)
	}
	return out
}

// httpxPage 是分页响应的解码形状。
type httpxPage struct {
	Code int `json:"code"`
	Data struct {
		List  []map[string]any `json:"list"`
		Total int              `json:"total"`
	} `json:"data"`
}

// newCouponServiceForHTTP 构造一个全假依赖的服务（HTTP 层只关心翻译与状态码）。
func newCouponServiceForHTTP(t *testing.T, repo CouponRepository, claims *fakeClaims, owned OwnedCouponRepository, auditor Auditor) *CouponService {
	t.Helper()
	svc, err := NewCouponService(CouponServiceDeps{
		Repo:    repo,
		Claims:  claims,
		Owned:   owned,
		Tx:      &fakeTx{},
		Auditor: auditor,
		Clock:   func() time.Time { return couponTestNow },
	})
	if err != nil {
		t.Fatalf("NewCouponService: %v", err)
	}
	return svc
}

// ─────────────────────────────────────────────────────────────
// 客户端：列表
// ─────────────────────────────────────────────────────────────

// TestHTTPListOwnedRequiresClaims 没有 claims → 401。
func TestHTTPListOwnedRequiresClaims(t *testing.T) {
	svc := newCouponServiceForHTTP(t, &fakeRepo{}, &fakeClaims{tpl: claimableTemplate()}, &fakeOwned{}, nil)
	router := newCouponTestRouter(t, svc, nil)

	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/client/coupons", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("期望 401，实际 %d", rec.Code)
	}
}

// TestHTTPListOwnedStatusEnum 非法 status → 422。
func TestHTTPListOwnedStatusEnum(t *testing.T) {
	svc := newCouponServiceForHTTP(t, &fakeRepo{}, &fakeClaims{tpl: claimableTemplate()}, &fakeOwned{}, nil)
	router := newCouponTestRouter(t, svc, couponTestClaims("508"))

	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/client/coupons?status=bogus", nil))
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("期望 422，实际 %d：%s", rec.Code, rec.Body.String())
	}
}

// TestHTTPListOwnedUsesClaimsUserID 无行时返回空列表（且不信任 query 里的 user_id）。
func TestHTTPListOwnedUsesClaimsUserID(t *testing.T) {
	owned := &recordingOwned{}
	svc := newCouponServiceForHTTP(t, &fakeRepo{}, &fakeClaims{tpl: claimableTemplate()}, owned, nil)
	router := newCouponTestRouter(t, svc, couponTestClaims("508"))

	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/client/coupons?user_id=999", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("期望 200，实际 %d：%s", rec.Code, rec.Body.String())
	}
	if owned.lastUserID != 508 {
		t.Fatalf("用户 ID 必须取自 claims(508)，实际 %d（是否采信了 query？）", owned.lastUserID)
	}
	body := decodePage(t, rec.Body.Bytes())
	if body.Data.List == nil {
		t.Fatal("空列表必须序列化成 [] 而不是 null")
	}
}

// TestHTTPListOwnedRepoFailure 持券查询故障 → 500，且不泄露内部原因。
func TestHTTPListOwnedRepoFailure(t *testing.T) {
	owned := &failingOwned{err: errors.New("db: connection reset by peer")}
	svc := newCouponServiceForHTTP(t, &fakeRepo{}, &fakeClaims{tpl: claimableTemplate()}, owned, nil)
	router := newCouponTestRouter(t, svc, couponTestClaims("508"))

	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/client/coupons", nil))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("期望 500，实际 %d：%s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "connection reset") {
		t.Fatalf("500 响应泄露了内部原因：%s", rec.Body.String())
	}
}

// failingOwned 让持券/公开券读取都返回依赖故障。
//
// **必须两个方法都覆盖**：只覆盖 `ListOwned` 时，公开券端点会落到内嵌的
// `fakeOwned`（返回空列表），用例就变成「200 空列表」而不是「500」，
// 反而掩盖了真实行为。
type failingOwned struct {
	fakeOwned
	err error
}

func (f *failingOwned) ListOwned(context.Context, uint64, OwnedCouponFilter, int32, int32) ([]UserCoupon, int64, error) {
	return nil, 0, f.err
}

func (f *failingOwned) ListPublicClaimable(context.Context, uint64, time.Time, int32) ([]CouponTemplate, error) {
	return nil, f.err
}

// TestHTTPListOwnedPageParamInvalid page 非法（0/负数/非整数）→ 422。
func TestHTTPListOwnedPageParamInvalid(t *testing.T) {
	svc := newCouponServiceForHTTP(t, &fakeRepo{}, &fakeClaims{tpl: claimableTemplate()}, &fakeOwned{}, nil)
	router := newCouponTestRouter(t, svc, couponTestClaims("508"))

	for _, q := range []string{"page=0", "page=-1", "page=abc", "page_size=0", "page_size=101", "sort=unknown"} {
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/client/coupons?"+q, nil))
		if rec.Code != http.StatusUnprocessableEntity {
			t.Fatalf("%s 期望 422，实际 %d：%s", q, rec.Code, rec.Body.String())
		}
	}
}

// recordingOwned 记录 ListOwned 收到的 userID。
type recordingOwned struct {
	fakeOwned
	lastUserID uint64
}

func (r *recordingOwned) ListOwned(_ context.Context, userID uint64, _ OwnedCouponFilter, _, _ int32) ([]UserCoupon, int64, error) {
	r.lastUserID = userID
	return nil, 0, nil
}

// TestHTTPListOwnedDTO 字段翻译：percent 的 value 是万分比、id 是字符串。
func TestHTTPListOwnedDTO(t *testing.T) {
	bp := int32(9000)
	owned := &listOwnedStub{items: []UserCoupon{{
		ID: 11, CouponID: 42, UserID: 508, DBStatus: 1,
		Name: "九折券", DiscountType: "percentage", DiscountPercentBp: &bp,
		CouponDBStatus: 1, ClaimedAt: tp(couponTestNow),
	}}}
	svc := newCouponServiceForHTTP(t, &fakeRepo{}, &fakeClaims{tpl: claimableTemplate()}, owned, nil)
	router := newCouponTestRouter(t, svc, couponTestClaims("508"))

	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/client/coupons", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("期望 200，实际 %d：%s", rec.Code, rec.Body.String())
	}
	body := decodePage(t, rec.Body.Bytes())
	if len(body.Data.List) != 1 {
		t.Fatalf("期望 1 条，实际 %d", len(body.Data.List))
	}
	row := body.Data.List[0]
	if row["discount_type"] != "percent" {
		t.Fatalf("库值 percentage 应翻成 percent，实际 %v", row["discount_type"])
	}
	if v, ok := row["value"].(float64); !ok || v != 9000 {
		t.Fatalf("percent 的 value 必须是万分比 9000，实际 %v（是否误做了 /100？）", row["value"])
	}
	if row["id"] != "11" {
		t.Fatalf("id 必须是字符串，实际 %T %v", row["id"], row["id"])
	}
	if row["status"] != "available" {
		t.Fatalf("状态应为 available，实际 %v", row["status"])
	}
}

// listOwnedStub 返回固定持券列表。
type listOwnedStub struct {
	fakeOwned
	items []UserCoupon
}

func (s *listOwnedStub) ListOwned(context.Context, uint64, OwnedCouponFilter, int32, int32) ([]UserCoupon, int64, error) {
	return s.items, int64(len(s.items)), nil
}

// ─────────────────────────────────────────────────────────────
// 客户端：公开可领与领取
// ─────────────────────────────────────────────────────────────

// TestHTTPListPublicShape 公开可领列表是 `{data: [...]}`（不分页信封）。
func TestHTTPListPublicShape(t *testing.T) {
	owned := &publicStub{items: []CouponTemplate{{
		ID: 42, Name: "立减 5 元", DistributionType: "public",
		DiscountType: "fixed", DiscountValueCents: 500, DBStatus: 1,
	}}}
	svc := newCouponServiceForHTTP(t, &fakeRepo{}, &fakeClaims{tpl: claimableTemplate()}, owned, nil)
	router := newCouponTestRouter(t, svc, couponTestClaims("508"))

	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/client/coupons/public", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("期望 200，实际 %d：%s", rec.Code, rec.Body.String())
	}
	// 契约的响应 schema 是 `{data: [...]}`（不分页），经统一成功信封后
	// 最终为 `{code, message, data: {data: [...]}}`——与 sms 的「平台模板」
	// 同一形状（见 internal/sms/http_read.go 的 listPlatformTemplates）。
	var out struct {
		Code int `json:"code"`
		Data struct {
			Data []map[string]any `json:"data"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("解析失败: %v\n%s", err, rec.Body.String())
	}
	if out.Code != 0 || len(out.Data.Data) != 1 {
		t.Fatalf("期望 code=0 且 1 条，实际 %+v", out)
	}
	if out.Data.Data[0]["claim_limit_per_user"] != float64(1) {
		t.Fatalf("claim_limit_per_user 必须固定回 1，实际 %v", out.Data.Data[0]["claim_limit_per_user"])
	}
	if out.Data.Data[0]["status"] != "active" {
		t.Fatalf("启用且在窗口内应为 active，实际 %v", out.Data.Data[0]["status"])
	}
}

// publicStub 返回固定可领列表。
type publicStub struct {
	fakeOwned
	items []CouponTemplate
}

func (s *publicStub) ListPublicClaimable(context.Context, uint64, time.Time, int32) ([]CouponTemplate, error) {
	return s.items, nil
}

// TestHTTPListPublicRepoFailure 公开券查询故障 → 500。
func TestHTTPListPublicRepoFailure(t *testing.T) {
	owned := &failingOwned{err: errors.New("db: too many connections")}
	svc := newCouponServiceForHTTP(t, &fakeRepo{}, &fakeClaims{tpl: claimableTemplate()}, owned, nil)
	router := newCouponTestRouter(t, svc, couponTestClaims("508"))

	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/client/coupons/public", nil))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("期望 500，实际 %d：%s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "too many connections") {
		t.Fatalf("500 响应泄露了内部原因：%s", rec.Body.String())
	}
}

// TestHTTPClaimStatusCodes 领取失败的状态码映射。
func TestHTTPClaimStatusCodes(t *testing.T) {
	cases := []struct {
		name     string
		mutate   func(*fakeClaims)
		wantCode int
	}{
		{"重复领取 → 409", func(c *fakeClaims) { c.claimedByU = 1 }, http.StatusConflict},
		{"已领完 → 409", func(c *fakeClaims) {
			c.tpl.TotalUsageLimit = ip(1)
			c.claimed = 1
		}, http.StatusConflict},
		{"已停用 → 409", func(c *fakeClaims) { c.tpl.DBStatus = 0 }, http.StatusConflict},
		{"仅老客不满足 → 403", func(c *fakeClaims) { c.tpl.OnlyOldClient = true }, http.StatusForbidden},
		{"需持有产品不满足 → 403", func(c *fakeClaims) { c.tpl.RequiresProductIDs = []uint64{5} }, http.StatusForbidden},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			claims := &fakeClaims{tpl: claimableTemplate()}
			tc.mutate(claims)
			svc := newCouponServiceForHTTP(t, &fakeRepo{tpl: claims.tpl}, claims, &fakeOwned{}, nil)
			router := newCouponTestRouter(t, svc, couponTestClaims("508"))

			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/client/coupons/42/claim", nil))
			if rec.Code != tc.wantCode {
				t.Fatalf("期望 %d，实际 %d：%s", tc.wantCode, rec.Code, rec.Body.String())
			}
			if ct := rec.Header().Get("Content-Type"); ct != "application/problem+json" {
				t.Fatalf("错误响应必须是 problem+json，实际 %q", ct)
			}
		})
	}
}

// TestHTTPClaimCreated 成功路径：201 + Location。
func TestHTTPClaimCreated(t *testing.T) {
	claims := &fakeClaims{tpl: claimableTemplate()}
	svc := newCouponServiceForHTTP(t, &fakeRepo{tpl: claims.tpl}, claims, &fakeOwned{}, nil)
	router := newCouponTestRouter(t, svc, couponTestClaims("508"))

	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/client/coupons/42/claim", nil))
	if rec.Code != http.StatusCreated {
		t.Fatalf("期望 201，实际 %d：%s", rec.Code, rec.Body.String())
	}
	if loc := rec.Header().Get("Location"); loc == "" {
		t.Fatal("201 必须带 Location")
	}
	var out struct {
		Data map[string]any `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("解析失败: %v\n%s", err, rec.Body.String())
	}
	if out.Data["id"] != "99" || out.Data["coupon_id"] != "42" {
		t.Fatalf("ID 必须是字符串，实际 %+v", out.Data)
	}
}

// TestHTTPClaimRejectsNonNumericID 非数字 ID → 422。
func TestHTTPClaimRejectsNonNumericID(t *testing.T) {
	svc := newCouponServiceForHTTP(t, &fakeRepo{}, &fakeClaims{tpl: claimableTemplate()}, &fakeOwned{}, nil)
	router := newCouponTestRouter(t, svc, couponTestClaims("508"))

	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/client/coupons/abc/claim", nil))
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("期望 422，实际 %d", rec.Code)
	}
}

// ─────────────────────────────────────────────────────────────
// 管理端：创建 / 更新
// ─────────────────────────────────────────────────────────────

// TestHTTPAdminCreateTranslatesInput 契约字段 → 库列的翻译。
func TestHTTPAdminCreateTranslatesInput(t *testing.T) {
	repo := &capturingRepo{fakeRepo: fakeRepo{tpl: &CouponTemplate{ID: 7, Name: "立减", DiscountType: "fixed", DiscountValueCents: 1500, DBStatus: 1}}}
	svc := newCouponServiceForHTTP(t, repo, &fakeClaims{tpl: claimableTemplate()}, &fakeOwned{}, &couponAuditor{})
	router := newCouponTestRouter(t, svc, &authz.Claims{Subject: "1", Type: authz.TypAdmin})

	body := `{
	  "name": "立减 15 元",
	  "discount_type": "fixed",
	  "value": 1500,
	  "scope": "product",
	  "scope_ids": ["12", "9", "12"],
	  "min_amount_cents": 5000,
	  "max_discount_cents": 1500,
	  "total_quantity": 100,
	  "claim_limit_per_user": 1,
	  "valid_from": "2026-11-01T00:00:00Z",
	  "valid_to": "2026-12-01T00:00:00Z"
	}`
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/admin/coupons", strings.NewReader(body)))
	if rec.Code != http.StatusCreated {
		t.Fatalf("期望 201，实际 %d：%s", rec.Code, rec.Body.String())
	}
	d := repo.lastDraft
	if d.DiscountType != "fixed" || d.ValueCents != 1500 || d.ValuePercentBp != nil {
		t.Fatalf("面额券翻译错误：%+v", d)
	}
	if d.Scope != CouponScopeProduct {
		t.Fatalf("scope 应为 product，实际 %q", d.Scope)
	}
	if len(d.ScopeIDs) != 2 || d.ScopeIDs[0] != 9 || d.ScopeIDs[1] != 12 {
		t.Fatalf("scope_ids 应去重排序为 [9 12]，实际 %v", d.ScopeIDs)
	}
	if d.TotalQuantity == nil || *d.TotalQuantity != 100 {
		t.Fatalf("total_quantity 应落 TotalQuantity=100，实际 %v", d.TotalQuantity)
	}
	if d.StartsAt == nil || d.ExpiresAt == nil {
		t.Fatalf("valid_from/valid_to 应落到 StartsAt/ExpiresAt，实际 %+v", d)
	}
}

// TestHTTPAdminCreatePercentKeepsBasisPoints percent 的 value 不做 /100。
func TestHTTPAdminCreatePercentKeepsBasisPoints(t *testing.T) {
	repo := &capturingRepo{fakeRepo: fakeRepo{tpl: &CouponTemplate{ID: 7, DiscountType: "percentage", DiscountPercentBp: ip(9000), DBStatus: 1}}}
	svc := newCouponServiceForHTTP(t, repo, &fakeClaims{tpl: claimableTemplate()}, &fakeOwned{}, nil)
	router := newCouponTestRouter(t, svc, &authz.Claims{Subject: "1", Type: authz.TypAdmin})

	body := `{"name":"九折","discount_type":"percent","value":9000,"scope":"all"}`
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/admin/coupons", strings.NewReader(body)))
	if rec.Code != http.StatusCreated {
		t.Fatalf("期望 201，实际 %d：%s", rec.Code, rec.Body.String())
	}
	if repo.lastDraft.DiscountType != "percentage" {
		t.Fatalf("契约 percent 应落库 percentage，实际 %q", repo.lastDraft.DiscountType)
	}
	if repo.lastDraft.ValuePercentBp == nil || *repo.lastDraft.ValuePercentBp != 9000 {
		t.Fatalf("9000 必须原样落 discount_percent_bp，实际 %v", repo.lastDraft.ValuePercentBp)
	}
	if repo.lastDraft.ValueCents != 0 {
		t.Fatalf("折扣券的 discount_value_cents 必须为 0，实际 %d", repo.lastDraft.ValueCents)
	}
}

// TestHTTPAdminCreateRejectsClaimLimitAboveOne 领取上限 >1 显式 422。
func TestHTTPAdminCreateRejectsClaimLimitAboveOne(t *testing.T) {
	repo := &capturingRepo{}
	svc := newCouponServiceForHTTP(t, repo, &fakeClaims{tpl: claimableTemplate()}, &fakeOwned{}, nil)
	router := newCouponTestRouter(t, svc, &authz.Claims{Subject: "1", Type: authz.TypAdmin})

	body := `{"name":"多次领取","discount_type":"fixed","value":100,"scope":"all","claim_limit_per_user":3}`
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/admin/coupons", strings.NewReader(body)))
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("期望 422，实际 %d：%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "claim_limit_per_user") {
		t.Fatalf("problem 的 errors 应指名 claim_limit_per_user：%s", rec.Body.String())
	}
}

// TestHTTPAdminCreateRejectsMissingRequired 缺必填字段 → 422。
func TestHTTPAdminCreateRejectsMissingRequired(t *testing.T) {
	svc := newCouponServiceForHTTP(t, &capturingRepo{}, &fakeClaims{tpl: claimableTemplate()}, &fakeOwned{}, nil)
	router := newCouponTestRouter(t, svc, &authz.Claims{Subject: "1", Type: authz.TypAdmin})

	// 缺 scope
	body := `{"name":"券","discount_type":"fixed","value":100}`
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/admin/coupons", strings.NewReader(body)))
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("期望 422，实际 %d：%s", rec.Code, rec.Body.String())
	}
}

// TestHTTPAdminCreateRejectsFractionalValue 小数金额 → 422（金额是整数分）。
func TestHTTPAdminCreateRejectsFractionalValue(t *testing.T) {
	svc := newCouponServiceForHTTP(t, &capturingRepo{}, &fakeClaims{tpl: claimableTemplate()}, &fakeOwned{}, nil)
	router := newCouponTestRouter(t, svc, &authz.Claims{Subject: "1", Type: authz.TypAdmin})

	body := `{"name":"券","discount_type":"fixed","value":10.5,"scope":"all"}`
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/admin/coupons", strings.NewReader(body)))
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("期望 422，实际 %d：%s", rec.Code, rec.Body.String())
	}
}

// TestHTTPAdminCreateRejectsUnknownField 未知字段 → 422（拼错字段名要立刻暴露）。
func TestHTTPAdminCreateRejectsUnknownField(t *testing.T) {
	svc := newCouponServiceForHTTP(t, &capturingRepo{}, &fakeClaims{tpl: claimableTemplate()}, &fakeOwned{}, nil)
	router := newCouponTestRouter(t, svc, &authz.Claims{Subject: "1", Type: authz.TypAdmin})

	body := `{"name":"券","discount_type":"fixed","value":100,"scope":"all","discount_scope":"renew"}`
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/admin/coupons", strings.NewReader(body)))
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("期望 422（discount_scope 不是本契约的字段），实际 %d：%s", rec.Code, rec.Body.String())
	}
}

// capturingRepo 记录写入草稿。
type capturingRepo struct {
	fakeRepo
	lastDraft CouponDraft
}

func (r *capturingRepo) InsertCoupon(_ context.Context, d CouponDraft, _ string, _, _ string) (uint64, error) {
	r.lastDraft = d
	return 7, nil
}
func (r *capturingRepo) Get(context.Context, uint64) (*CouponTemplate, error) {
	return r.tpl, nil
}

// ─────────────────────────────────────────────────────────────
// 管理端：列表与状态
// ─────────────────────────────────────────────────────────────

// TestHTTPAdminListDTO scope 由 product_ids 反推、high_value 由面额派生。
func TestHTTPAdminListDTO(t *testing.T) {
	repo := &adminListStub{items: []CouponTemplate{{
		ID: 7, Name: "大额券", DistributionType: "public",
		Scope: CouponScopeProduct, ProductIDs: []uint64{3, 4},
		DiscountType: "fixed", DiscountValueCents: 200_000, DBStatus: 1,
	}}, total: 1}
	svc := newCouponServiceForHTTP(t, repo, &fakeClaims{tpl: claimableTemplate()}, &fakeOwned{}, nil)
	router := newCouponTestRouter(t, svc, &authz.Claims{Subject: "1", Type: authz.TypAdmin})

	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/admin/coupons", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("期望 200，实际 %d：%s", rec.Code, rec.Body.String())
	}
	body := decodePage(t, rec.Body.Bytes())
	row := body.Data.List[0]
	if row["scope"] != "product" {
		t.Fatalf("scope 应由 product_ids 反推为 product，实际 %v", row["scope"])
	}
	ids, _ := row["scope_ids"].([]any)
	if len(ids) != 2 || ids[0] != "3" || ids[1] != "4" {
		t.Fatalf("scope_ids 应是字符串数组，实际 %v", row["scope_ids"])
	}
	if row["high_value"] != true {
		t.Fatalf("面额 20 万元应判为高价值，实际 %v", row["high_value"])
	}
	if row["max_discount_cents"] != nil {
		t.Fatalf("未配置封顶应为 null，实际 %v", row["max_discount_cents"])
	}
}

// adminListStub 返回固定管理端列表。
type adminListStub struct {
	fakeRepo
	items []CouponTemplate
	total int64
}

func (s *adminListStub) List(context.Context, CouponFilter, int32, int32) ([]CouponTemplate, int64, error) {
	return s.items, s.total, nil
}

// TestHTTPAdminListParamInvalid 管理端列表参数校验与依赖故障。
func TestHTTPAdminListParamInvalid(t *testing.T) {
	svc := newCouponServiceForHTTP(t, &fakeRepo{}, &fakeClaims{tpl: claimableTemplate()}, &fakeOwned{}, nil)
	router := newCouponTestRouter(t, svc, &authz.Claims{Subject: "1", Type: authz.TypAdmin})

	for _, q := range []string{"status=bogus", "page=0", "page_size=101"} {
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/admin/coupons?"+q, nil))
		if rec.Code != http.StatusUnprocessableEntity {
			t.Fatalf("%s 期望 422，实际 %d：%s", q, rec.Code, rec.Body.String())
		}
	}
	// `q` 超长也必须拒绝（防止把超长 LIKE 模式打到库上）。
	long := strings.Repeat("券", adminExtraMaxQueryLen+1)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/admin/coupons?q="+long, nil))
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("超长 q 期望 422，实际 %d：%s", rec.Code, rec.Body.String())
	}
}

// TestHTTPAdminListRepoFailure 列表查询故障 → 500。
func TestHTTPAdminListRepoFailure(t *testing.T) {
	repo := &failingRepo{err: errors.New("db: lock wait timeout")}
	svc := newCouponServiceForHTTP(t, repo, &fakeClaims{tpl: claimableTemplate()}, &fakeOwned{}, nil)
	router := newCouponTestRouter(t, svc, &authz.Claims{Subject: "1", Type: authz.TypAdmin})

	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/admin/coupons", nil))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("期望 500，实际 %d：%s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "lock wait timeout") {
		t.Fatalf("500 响应泄露了内部原因：%s", rec.Body.String())
	}
}

// failingRepo 让 List 返回依赖故障。
type failingRepo struct {
	fakeRepo
	err error
}

func (f *failingRepo) List(context.Context, CouponFilter, int32, int32) ([]CouponTemplate, int64, error) {
	return nil, 0, f.err
}

// TestHTTPAdminUpdateStatusNoContent 204 且把 expired 翻译成「status=1 + 压 expires_at」。
func TestHTTPAdminUpdateStatusNoContent(t *testing.T) {
	repo := &fakeRepo{tpl: &CouponTemplate{ID: 7, DBStatus: 1}}
	svc := newCouponServiceForHTTP(t, repo, &fakeClaims{tpl: claimableTemplate()}, &fakeOwned{}, nil)
	router := newCouponTestRouter(t, svc, &authz.Claims{Subject: "1", Type: authz.TypAdmin})

	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, "/admin/coupons/7/status",
		strings.NewReader(`{"status":"expired"}`)))
	if rec.Code != http.StatusNoContent {
		t.Fatalf("期望 204，实际 %d：%s", rec.Code, rec.Body.String())
	}
	if repo.expiresSet == nil {
		t.Fatal("expired 必须把 expires_at 压到当前时刻")
	}
}

// TestHTTPAdminUpdateStatusRejectsDraft draft → 422。
func TestHTTPAdminUpdateStatusRejectsDraft(t *testing.T) {
	svc := newCouponServiceForHTTP(t, &fakeRepo{tpl: &CouponTemplate{ID: 7}}, &fakeClaims{tpl: claimableTemplate()}, &fakeOwned{}, nil)
	router := newCouponTestRouter(t, svc, &authz.Claims{Subject: "1", Type: authz.TypAdmin})

	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, "/admin/coupons/7/status",
		strings.NewReader(`{"status":"draft"}`)))
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("期望 422，实际 %d：%s", rec.Code, rec.Body.String())
	}
}

// TestHTTPAdminUpdateNotFound 更新不存在的券 → 404（不是 500）。
func TestHTTPAdminUpdateNotFound(t *testing.T) {
	// fakeRepo.tpl 为 nil：Update 成功后回读会返回 ErrCouponNotFound。
	repo := &fakeRepo{}
	svc := newCouponServiceForHTTP(t, repo, &fakeClaims{tpl: claimableTemplate()}, &fakeOwned{}, nil)
	router := newCouponTestRouter(t, svc, &authz.Claims{Subject: "1", Type: authz.TypAdmin})

	body := `{"name":"券","discount_type":"fixed","value":100,"scope":"all"}`
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodPatch, "/admin/coupons/999", strings.NewReader(body)))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("期望 404，实际 %d：%s", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/problem+json" {
		t.Fatalf("错误响应必须是 problem+json，实际 %q", ct)
	}
}

// TestHTTPAdminUpdateSuccess 全量更新的成功路径：200 + 更新后的 DTO。
func TestHTTPAdminUpdateSuccess(t *testing.T) {
	repo := &fakeRepo{tpl: &CouponTemplate{
		ID: 7, Name: "改后的券", DiscountType: "fixed", DiscountValueCents: 800, DBStatus: 1,
	}}
	svc := newCouponServiceForHTTP(t, repo, &fakeClaims{tpl: claimableTemplate()}, &fakeOwned{}, nil)
	router := newCouponTestRouter(t, svc, &authz.Claims{Subject: "1", Type: authz.TypAdmin})

	body := `{"name":"改后的券","discount_type":"fixed","value":800,"scope":"all"}`
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodPatch, "/admin/coupons/7", strings.NewReader(body)))
	if rec.Code != http.StatusOK {
		t.Fatalf("期望 200，实际 %d：%s", rec.Code, rec.Body.String())
	}
	if repo.updated != 1 {
		t.Fatalf("应调用一次仓储更新，实际 %d", repo.updated)
	}
	var out struct {
		Data map[string]any `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("解析失败: %v\n%s", err, rec.Body.String())
	}
	if out.Data["id"] != "7" || out.Data["value"] != float64(800) {
		t.Fatalf("响应字段错误：%+v", out.Data)
	}
}

// TestHTTPAdminCreateRepoFailure 仓储故障 → 500，且响应体不泄露内部原因。
//
// 依赖故障必须与「业务拒绝」区分开：业务拒绝是 4xx 带可读原因，
// 依赖故障是 500 且 detail 为空（原因只进日志）。
func TestHTTPAdminCreateRepoFailure(t *testing.T) {
	repo := &fakeRepo{insertErr: errors.New("connection refused: 10.0.0.7:3306")}
	svc := newCouponServiceForHTTP(t, repo, &fakeClaims{tpl: claimableTemplate()}, &fakeOwned{}, nil)
	router := newCouponTestRouter(t, svc, &authz.Claims{Subject: "1", Type: authz.TypAdmin})

	body := `{"name":"券","discount_type":"fixed","value":100,"scope":"all"}`
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/admin/coupons", strings.NewReader(body)))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("期望 500，实际 %d：%s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "10.0.0.7") {
		t.Fatalf("500 响应泄露了内部地址：%s", rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "connection refused") {
		t.Fatalf("500 响应泄露了驱动原因：%s", rec.Body.String())
	}
}

// TestHTTPListOwnedPageBeyondTotal 分页越界 → 200 + 空列表（不是错误）。
func TestHTTPListOwnedPageBeyondTotal(t *testing.T) {
	svc := newCouponServiceForHTTP(t, &fakeRepo{}, &fakeClaims{tpl: claimableTemplate()}, &fakeOwned{}, nil)
	router := newCouponTestRouter(t, svc, couponTestClaims("508"))

	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/client/coupons?page=9999&page_size=100", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("期望 200，实际 %d：%s", rec.Code, rec.Body.String())
	}
	body := decodePage(t, rec.Body.Bytes())
	if body.Data.List == nil || len(body.Data.List) != 0 {
		t.Fatalf("越界页应返回空列表（非 null），实际 %v", body.Data.List)
	}
	if body.Data.Total != 0 {
		t.Fatalf("期望 total=0，实际 %d", body.Data.Total)
	}
}

// TestHTTPClaimConcurrentDuplicate409 并发重复领取（INSERT 撞唯一键）→ 409。
//
// 回归用例：仓储撞 `uk_coupon_user` 时返回的是**裸哨兵**
// `ErrCouponAlreadyClaimed`（没有 ClaimError 的用户文案）。若服务层直接把它
// 透给 handler，`claimProblem` 只认 ClaimError，会兜成 500——用户看到
// 「内部错误」，重试还是 500。这条用例钉死「哨兵 → ClaimError → 409」的链路。
func TestHTTPClaimConcurrentDuplicate409(t *testing.T) {
	// 资格判定全部通过（claimedByU=0），只有 INSERT 撞键。
	claims := &fakeClaims{tpl: claimableTemplate(), insertErr: ErrCouponAlreadyClaimed}
	svc := newCouponServiceForHTTP(t, &fakeRepo{tpl: claims.tpl}, claims, &fakeOwned{}, nil)
	router := newCouponTestRouter(t, svc, couponTestClaims("508"))

	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/client/coupons/42/claim", nil))
	if rec.Code != http.StatusConflict {
		t.Fatalf("并发重复领取期望 409，实际 %d：%s", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/problem+json" {
		t.Fatalf("错误响应必须是 problem+json，实际 %q", ct)
	}
	if !strings.Contains(rec.Body.String(), "领取") {
		t.Fatalf("409 应带可读原因，实际 %s", rec.Body.String())
	}
}

// TestHTTPClaimRepoFailure500 依赖故障不能被翻译成 409。
//
// 与上一条成对：服务层只翻译 `ErrCouponAlreadyClaimed` 这一个哨兵，
// 其它错误必须原样上抛（→ 500 且不泄露内部原因）。
func TestHTTPClaimRepoFailure500(t *testing.T) {
	claims := &fakeClaims{tpl: claimableTemplate(), insertErr: errors.New("write timeout")}
	svc := newCouponServiceForHTTP(t, &fakeRepo{tpl: claims.tpl}, claims, &fakeOwned{}, nil)
	router := newCouponTestRouter(t, svc, couponTestClaims("508"))

	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/client/coupons/42/claim", nil))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("依赖故障期望 500，实际 %d：%s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "write timeout") {
		t.Fatalf("500 响应泄露了内部原因：%s", rec.Body.String())
	}
}

// TestHTTPClaimRateLimited429 超过领取限流 → 429 + Retry-After。
//
// 契约 clientClaimCoupon 声明了 429。限流按 userID（不是 IP）：同一出口 IP
// 后面可能有整栋楼的会员。这里把桶打空后断言状态码与响应头。
func TestHTTPClaimRateLimited429(t *testing.T) {
	claims := &fakeClaims{tpl: claimableTemplate()}
	svc := newCouponServiceForHTTP(t, &fakeRepo{tpl: claims.tpl}, claims, &fakeOwned{}, nil)

	// 独立限流器，且时钟固定在 couponTestNow：桶不会被时间推移自行补满。
	limiter := ratelimit.NewLimiter(func() time.Time { return couponTestNow })
	h, err := NewCouponHandler(CouponDeps{
		Coupons:    svc,
		ClaimsFrom: func(context.Context) (*authz.Claims, bool) { return couponTestClaims("508"), true },
		Now:        func() time.Time { return couponTestNow },
		Limiter:    ratelimit.NewMemoryChecker(limiter),
	})
	if err != nil {
		t.Fatalf("NewCouponHandler: %v", err)
	}
	router := chi.NewRouter()
	h.MountClient(router)

	// 把桶打空：ClientWrite 的 Burst 次放行，第 Burst+1 次必须 429。
	// 每次领取都会成功（fakeClaims 无上限），因此每次只消耗一个令牌。
	var got429 bool
	var rec *httptest.ResponseRecorder
	for i := 0; i < ratelimit.ClientWrite.Burst+2; i++ {
		rec = httptest.NewRecorder()
		router.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/client/coupons/42/claim", nil))
		if rec.Code == http.StatusTooManyRequests {
			got429 = true
			break
		}
		if rec.Code != http.StatusCreated {
			t.Fatalf("第 %d 次期望 201，实际 %d：%s", i+1, rec.Code, rec.Body.String())
		}
	}
	if !got429 {
		t.Fatalf("连续领取 %d 次后仍未触发 429（限流形同虚设）", ratelimit.ClientWrite.Burst+2)
	}
	if got := rec.Header().Get("Retry-After"); got == "" {
		t.Fatal("429 必须带 Retry-After")
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/problem+json" {
		t.Fatalf("429 必须是 problem+json，实际 %q", ct)
	}
}

// TestHTTPAdminRoutesRequireClaims 管理端写端点无 claims → 401。
func TestHTTPAdminRoutesRequireClaims(t *testing.T) {
	svc := newCouponServiceForHTTP(t, &fakeRepo{}, &fakeClaims{tpl: claimableTemplate()}, &fakeOwned{}, nil)
	router := newCouponTestRouter(t, svc, nil)

	for _, req := range []*http.Request{
		httptest.NewRequest(http.MethodPost, "/admin/coupons", strings.NewReader(`{}`)),
		httptest.NewRequest(http.MethodPut, "/admin/coupons/7/status", strings.NewReader(`{"status":"paused"}`)),
	} {
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("%s %s 期望 401，实际 %d", req.Method, req.URL.Path, rec.Code)
		}
	}
}

// TestHTTPAdminRoutesRegistered 路由表与本文件声称的 7 条一致（防漏挂）。
func TestHTTPAdminRoutesRegistered(t *testing.T) {
	svc := newCouponServiceForHTTP(t, &fakeRepo{}, &fakeClaims{tpl: claimableTemplate()}, &fakeOwned{}, nil)
	router := newCouponTestRouter(t, svc, couponTestClaims("508"))

	want := map[string]bool{
		"GET /client/coupons":             true,
		"GET /client/coupons/public":      true,
		"POST /client/coupons/{id}/claim": true,
		"GET /admin/coupons":              true,
		"POST /admin/coupons":             true,
		"PATCH /admin/coupons/{id}":       true,
		"PUT /admin/coupons/{id}/status":  true,
	}
	got := map[string]bool{}
	_ = chi.Walk(router, func(method, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		key := method + " " + route
		if want[key] {
			got[key] = true
		}
		return nil
	})
	for k := range want {
		if !got[k] {
			t.Fatalf("路由未注册: %s", k)
		}
	}
}
