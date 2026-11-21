package services

// 流量包与升降配的 HTTP 层测试（5 条端点 × 四类必测路径）。
//
// 每条路由覆盖：成功 / 401（无 claims）/ 403（令牌类型错）/ 越权 404 /
// 500（仓储或上游故障）。另加本批特有的：
//
//   - 缺 Idempotency-Key → 422（且**先于** body 校验）；
//   - 上游未配置 → 503；上游不可达 → 502；上游拒绝 → 422；
//   - 档位不可售 → 422（不是 404/500）；
//   - 请求体不得出现凭据字段。

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"caiwu/reconstruction/internal/platform/authz"
	"caiwu/reconstruction/internal/platform/errs"
	"caiwu/reconstruction/internal/platform/plugincall"
)

// billingFixture 是 5 条端点的测试装配。
type billingFixture struct {
	handler *BillingHandler
	router  chi.Router
	traffic *TrafficUseCase
	upgrade *UpgradeUseCase
}

// newBillingFixture 用给定的用例构造 handler。
func newBillingFixture(t *testing.T, traffic *TrafficUseCase, upgrade *UpgradeUseCase) *billingFixture {
	t.Helper()
	h, err := NewBillingHandler(BillingHandlerDeps{
		Traffic:    traffic,
		Upgrade:    upgrade,
		ClaimsFrom: stubClaimsFrom,
	})
	if err != nil {
		t.Fatalf("构造 handler: %v", err)
	}
	r := chi.NewRouter()
	h.MountClientBilling(r)
	return &billingFixture{handler: h, router: r, traffic: traffic, upgrade: upgrade}
}

// do 发一次请求。
func (f *billingFixture) do(
	method, path, body string, claims *authz.Claims, headers map[string]string,
) *httptest.ResponseRecorder {
	var r *http.Request
	if body == "" {
		r = httptest.NewRequest(method, path, http.NoBody)
	} else {
		r = httptest.NewRequest(method, path, strings.NewReader(body))
	}
	r.Header.Set("Content-Type", "application/json")
	for k, v := range headers {
		r.Header.Set(k, v)
	}
	if claims != nil {
		r = r.WithContext(ctxWithClaims(r.Context(), claims))
	}
	rec := httptest.NewRecorder()
	f.router.ServeHTTP(rec, r)
	return rec
}

// trafficUpstream 是流量包上游的固定响应（一个 100..2000 的范围型流量项）。
const trafficUpstreamBody = `{
  "status": 200,
  "data": {
    "host": {"bwusage": "10", "bwlimit": "100"},
    "options": [
      {"id": 31, "field": "flow_limit", "name": "流量", "option_type": 9,
       "qty_minimum": 10, "qty_maximum": 2000, "current_qty": 100}
    ]
  }
}`

// newTrafficFixture 构造「真实用例 + 真实 plugincall + 假上游」的流量包装配。
func newTrafficFixture(t *testing.T, status int, body string,
	entries []TrafficPackageCatalogEntry,
) (*billingFixture, *upstreamStub, *stubTrafficCatalog) {
	t.Helper()
	up := newUpstreamStubWithBody(t, status, body)
	trafficUC, _, cat := newTrafficUC(t, func(d *TrafficDeps) {
		d.Targets = &stubTargets{target: targetFor(up)}
		d.Catalog = &stubTrafficCatalog{config: DefaultTrafficPackageConfig(), entries: entries}
	})
	upgradeUC, _ := newUpgradeUC(t)
	return newBillingFixture(t, trafficUC, upgradeUC), up, cat
}

// defaultTrafficEntries 是两个可售档位（500G / 1T）。
func defaultTrafficEntries() []TrafficPackageCatalogEntry {
	return []TrafficPackageCatalogEntry{
		{TargetGB: 500, PriceCents: 5000, Enabled: true, SortOrder: 1},
		{TargetGB: 1024, PriceCents: 9000, Enabled: true, SortOrder: 2},
	}
}

// newUpstreamStubWithBody 启动一个返回固定 body 的假上游。
func newUpstreamStubWithBody(t *testing.T, status int, body string) *upstreamStub {
	t.Helper()
	u := newUpstreamStub(t, status)
	// newUpstreamStub 的 handler 固定写 `{"code":0,...}`；这里把它换掉：
	// 直接关闭旧 server 会与 t.Cleanup 冲突，因此改用新 server 覆盖字段。
	u.Server.Close()
	u.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		buf := make([]byte, 4096)
		n, _ := r.Body.Read(buf)
		u.mu.Lock()
		u.gotPath = r.URL.Path
		u.gotKeys = append(u.gotKeys, r.Header.Get("Idempotency-Key"))
		u.gotBody = append(u.gotBody, string(buf[:n]))
		u.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(u.status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(u.Server.Close)
	return u
}

// ── 挂载 ───────────────────────────────────────────────────────────────

// TestMountClientBillingRegistersAllRoutes 5 条路由都必须挂在约定路径上。
func TestMountClientBillingRegistersAllRoutes(t *testing.T) {
	f, _, _ := newTrafficFixture(t, http.StatusOK, trafficUpstreamBody, defaultTrafficEntries())
	cases := []struct{ method, path string }{
		{http.MethodGet, "/client/services/1/traffic_packages"},
		{http.MethodPost, "/client/services/1/traffic_packages/quotes"},
		{http.MethodPost, "/client/services/1/traffic_packages"},
		{http.MethodGet, "/client/services/1/upgrades"},
		{http.MethodPost, "/client/services/1/upgrades"},
	}
	for _, c := range cases {
		rec := f.do(c.method, c.path, "", nil, nil)
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("%s %s 应已挂载（401），实际 %d", c.method, c.path, rec.Code)
		}
	}
}

// TestNewBillingHandlerRejectsNilDeps fail-closed。
func TestNewBillingHandlerRejectsNilDeps(t *testing.T) {
	if _, err := NewBillingHandler(BillingHandlerDeps{}); err == nil {
		t.Fatal("全 nil 依赖必须拒绝")
	}
	trafficUC, _, _ := newTrafficUC(t)
	upgradeUC, _ := newUpgradeUC(t)
	cases := map[string]BillingHandlerDeps{
		"traffic":    {Upgrade: upgradeUC, ClaimsFrom: stubClaimsFrom},
		"upgrade":    {Traffic: trafficUC, ClaimsFrom: stubClaimsFrom},
		"claimsFrom": {Traffic: trafficUC, Upgrade: upgradeUC},
	}
	for name, deps := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := NewBillingHandler(deps); err == nil {
				t.Fatalf("缺 %s 必须拒绝", name)
			}
		})
	}
}

// TestUseCaseConstructorsRejectNilBilling 两个新用例构造器的 fail-closed。
func TestUseCaseConstructorsRejectNilBilling(t *testing.T) {
	if _, err := NewTrafficUseCase(nil); err == nil {
		t.Error("NewTrafficUseCase(nil) 应失败")
	}
	if _, err := NewUpgradeUseCase(nil); err == nil {
		t.Error("NewUpgradeUseCase(nil) 应失败")
	}
	// 券读取与券计算只注入一个必须拒绝。
	if _, err := NewTrafficUseCase(&TrafficDeps{
		Services: newMemServices(testService(1)), Targets: &stubTargets{},
		Client: newTestPluginClient(t), Catalog: &stubTrafficCatalog{},
		Placer: &stubPlacer{}, Coupons: &stubCoupons{},
	}); err == nil {
		t.Error("只注入 Coupons 应失败")
	}
	if _, err := NewUpgradeUseCase(&UpgradeDeps{
		Services: newMemServices(testService(1)), Targets: &stubTargets{},
		UpgradeSpecs: &stubUpgradeSpecs{}, Pricing: &stubPricing{},
		Client: newTestPluginClient(t), Placer: &stubPlacer{}, Discounts: &stubCoupons{},
	}); err == nil {
		t.Error("只注入 Discounts 应失败")
	}
}

// ── 流量包列表 ─────────────────────────────────────────────────────────

// TestHTTPListTrafficPackagesSuccess 200 + 档位清单（空列表也是 []）。
func TestHTTPListTrafficPackagesSuccess(t *testing.T) {
	f, up, _ := newTrafficFixture(t, http.StatusOK, trafficUpstreamBody, defaultTrafficEntries())
	rec := f.do(http.MethodGet, "/client/services/1/traffic_packages", "", clientClaims("7"), nil)
	got := decodeEnvelope[[]trafficPackageDTO](t, rec)
	if len(got) != 2 {
		t.Fatalf("应有 2 个档位，实际 %d（body=%s）", len(got), rec.Body.String())
	}
	if got[0].ID != "tp_500" || got[0].AmountCents != 5000 || got[0].TrafficGB != 500 {
		t.Errorf("档位字段错误: %+v", got[0])
	}
	if got[0].BillingCycle != cycleOnetime {
		t.Errorf("流量包应为一次性计费，实际 %q", got[0].BillingCycle)
	}
	// 契约 `TrafficPackageOption` 不含当前用量：不得下发未在 spec 声明的字段。
	if strings.Contains(rec.Body.String(), "usage") {
		t.Errorf("响应不应含 spec 之外的字段: %s", rec.Body.String())
	}
	if up.gotPath != "/v1/hosts/9001/actions/upgradeconfig" {
		t.Errorf("上游路径不符: %s", up.gotPath)
	}
	// 列表是只读端点：不得带任何凭据字段。
	if strings.Contains(rec.Body.String(), "secret") {
		t.Errorf("响应不应含凭据字段: %s", rec.Body.String())
	}
}

// TestHTTPListTrafficPackagesEmpty 没有可售档位时返回 [] 而不是错误。
func TestHTTPListTrafficPackagesEmpty(t *testing.T) {
	f, _, _ := newTrafficFixture(t, http.StatusOK, trafficUpstreamBody, nil)
	rec := f.do(http.MethodGet, "/client/services/1/traffic_packages", "", clientClaims("7"), nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("应 200，实际 %d", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), `"data":[]`) {
		t.Errorf("空列表应为 []，实际 %s", rec.Body.String())
	}
}

// TestHTTPListTrafficPackagesUnauthorized 401。
func TestHTTPListTrafficPackagesUnauthorized(t *testing.T) {
	f, _, _ := newTrafficFixture(t, http.StatusOK, trafficUpstreamBody, defaultTrafficEntries())
	rec := f.do(http.MethodGet, "/client/services/1/traffic_packages", "", nil, nil)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("应 401，实际 %d", rec.Code)
	}
}

// TestHTTPListTrafficPackagesWrongTokenType 403。
func TestHTTPListTrafficPackagesWrongTokenType(t *testing.T) {
	f, _, _ := newTrafficFixture(t, http.StatusOK, trafficUpstreamBody, defaultTrafficEntries())
	rec := f.do(http.MethodGet, "/client/services/1/traffic_packages", "", adminClaims("9"), nil)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("应 403，实际 %d", rec.Code)
	}
}

// TestHTTPListTrafficPackagesNotOwned 越权 → 404。
func TestHTTPListTrafficPackagesNotOwned(t *testing.T) {
	f, _, _ := newTrafficFixture(t, http.StatusOK, trafficUpstreamBody, defaultTrafficEntries())
	rec := f.do(http.MethodGet, "/client/services/1/traffic_packages", "", clientClaims("99"), nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("越权应 404，实际 %d（body=%s）", rec.Code, rec.Body.String())
	}
}

// TestHTTPListTrafficPackagesUpstreamUnavailable 502。
func TestHTTPListTrafficPackagesUpstreamUnavailable(t *testing.T) {
	f, _, _ := newTrafficFixture(t, http.StatusInternalServerError, trafficUpstreamBody, defaultTrafficEntries())
	rec := f.do(http.MethodGet, "/client/services/1/traffic_packages", "", clientClaims("7"), nil)
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("应 502，实际 %d（body=%s）", rec.Code, rec.Body.String())
	}
	if p := decodeProblem(t, rec); p.Code != CodeSVCUpstreamUnavailable {
		t.Fatalf("错误码应为 %s，实际 %s", CodeSVCUpstreamUnavailable, p.Code)
	}
}

// TestHTTPListTrafficPackagesUpstreamNotConfigured 503。
func TestHTTPListTrafficPackagesUpstreamNotConfigured(t *testing.T) {
	trafficUC, _, _ := newTrafficUC(t, func(d *TrafficDeps) {
		d.Targets = &stubTargets{err: ErrUpstreamNotConfigured}
	})
	upgradeUC, _ := newUpgradeUC(t)
	f := newBillingFixture(t, trafficUC, upgradeUC)
	rec := f.do(http.MethodGet, "/client/services/1/traffic_packages", "", clientClaims("7"), nil)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("应 503，实际 %d（body=%s）", rec.Code, rec.Body.String())
	}
	if p := decodeProblem(t, rec); p.Code != CodeSVCUpstreamNotConfigured {
		t.Fatalf("错误码应为 %s，实际 %s", CodeSVCUpstreamNotConfigured, p.Code)
	}
}

// TestHTTPListTrafficPackagesRepoFailure 仓储故障 → 500。
func TestHTTPListTrafficPackagesRepoFailure(t *testing.T) {
	repo := newMemServices(testService(1))
	repo.getErr = errors.New("db down")
	trafficUC, _, _ := newTrafficUC(t, func(d *TrafficDeps) { d.Services = repo })
	upgradeUC, _ := newUpgradeUC(t)
	f := newBillingFixture(t, trafficUC, upgradeUC)
	rec := f.do(http.MethodGet, "/client/services/1/traffic_packages", "", clientClaims("7"), nil)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("应 500，实际 %d", rec.Code)
	}
	if p := decodeProblem(t, rec); p.Code != errs.CodePLTInternal {
		t.Fatalf("错误码应为 PLT_INTERNAL，实际 %s", p.Code)
	}
	if p := decodeProblem(t, rec); p.Detail != "" {
		t.Errorf("内部错误 detail 应为空，实际 %q", p.Detail)
	}
}

// TestHTTPListTrafficPackagesTerminated 终止态 → 409。
func TestHTTPListTrafficPackagesTerminated(t *testing.T) {
	svc := testService(1)
	svc.Status = StatusTerminated
	trafficUC, _, _ := newTrafficUC(t, func(d *TrafficDeps) {
		d.Services = newMemServices(svc)
	})
	upgradeUC, _ := newUpgradeUC(t)
	f := newBillingFixture(t, trafficUC, upgradeUC)
	rec := f.do(http.MethodGet, "/client/services/1/traffic_packages", "", clientClaims("7"), nil)
	if rec.Code != http.StatusConflict {
		t.Fatalf("终止态应 409，实际 %d", rec.Code)
	}
}

// ── 流量包报价 ─────────────────────────────────────────────────────────

// TestHTTPQuoteTrafficPackageSuccess 200 + 金额恒等式。
func TestHTTPQuoteTrafficPackageSuccess(t *testing.T) {
	f, _, _ := newTrafficFixture(t, http.StatusOK, trafficUpstreamBody, defaultTrafficEntries())
	rec := f.do(http.MethodPost, "/client/services/1/traffic_packages/quotes",
		`{"traffic_package_id":"tp_500"}`, clientClaims("7"), nil)
	got := decodeEnvelope[priceQuoteDTO](t, rec)
	if got.AmountCents != 5000 || got.ListPriceCents != 5000 {
		t.Fatalf("报价字段错误: %+v", got)
	}
	if got.QuoteID == "" || got.ExpiresAt == "" {
		t.Errorf("报价必须带 quote_id 与 expires_at: %+v", got)
	}
	if got.AmountCents != got.ListPriceCents-got.MemberDiscountCents-got.DiscountCents {
		t.Errorf("金额恒等式不成立: %+v", got)
	}
}

// TestHTTPQuoteTrafficPackageUnknownTier 档位不可售 → 422（不是 404）。
func TestHTTPQuoteTrafficPackageUnknownTier(t *testing.T) {
	f, _, _ := newTrafficFixture(t, http.StatusOK, trafficUpstreamBody, defaultTrafficEntries())
	rec := f.do(http.MethodPost, "/client/services/1/traffic_packages/quotes",
		`{"traffic_package_id":"tp_999"}`, clientClaims("7"), nil)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("不可售档位应 422，实际 %d（body=%s）", rec.Code, rec.Body.String())
	}
	if p := decodeProblem(t, rec); p.Code != errs.CodePLTValidationFailed {
		t.Fatalf("错误码应为 PLT_VALIDATION_FAILED，实际 %s", p.Code)
	}
}

// TestHTTPQuoteTrafficPackageBadID 非法档位 ID → 422。
func TestHTTPQuoteTrafficPackageBadID(t *testing.T) {
	f, _, _ := newTrafficFixture(t, http.StatusOK, trafficUpstreamBody, defaultTrafficEntries())
	rec := f.do(http.MethodPost, "/client/services/1/traffic_packages/quotes",
		`{"traffic_package_id":"tp_abc"}`, clientClaims("7"), nil)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("非法 ID 应 422，实际 %d", rec.Code)
	}
}

// TestHTTPQuoteTrafficPackageUnauthorized 401。
func TestHTTPQuoteTrafficPackageUnauthorized(t *testing.T) {
	f, _, _ := newTrafficFixture(t, http.StatusOK, trafficUpstreamBody, defaultTrafficEntries())
	rec := f.do(http.MethodPost, "/client/services/1/traffic_packages/quotes",
		`{"traffic_package_id":"tp_500"}`, nil, nil)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("应 401，实际 %d", rec.Code)
	}
}

// TestHTTPQuoteTrafficPackageWrongTokenType 403。
func TestHTTPQuoteTrafficPackageWrongTokenType(t *testing.T) {
	f, _, _ := newTrafficFixture(t, http.StatusOK, trafficUpstreamBody, defaultTrafficEntries())
	rec := f.do(http.MethodPost, "/client/services/1/traffic_packages/quotes",
		`{"traffic_package_id":"tp_500"}`, adminClaims("9"), nil)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("应 403，实际 %d", rec.Code)
	}
}

// TestHTTPQuoteTrafficPackageNotOwned 404。
func TestHTTPQuoteTrafficPackageNotOwned(t *testing.T) {
	f, _, _ := newTrafficFixture(t, http.StatusOK, trafficUpstreamBody, defaultTrafficEntries())
	rec := f.do(http.MethodPost, "/client/services/1/traffic_packages/quotes",
		`{"traffic_package_id":"tp_500"}`, clientClaims("99"), nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("越权应 404，实际 %d", rec.Code)
	}
}

// TestHTTPQuoteTrafficPackageUpstreamRejected 上游拒绝（4xx）→ 422。
func TestHTTPQuoteTrafficPackageUpstreamRejected(t *testing.T) {
	f, _, _ := newTrafficFixture(t, http.StatusBadRequest, `{"status":400,"msg":"bad"}`, defaultTrafficEntries())
	rec := f.do(http.MethodPost, "/client/services/1/traffic_packages/quotes",
		`{"traffic_package_id":"tp_500"}`, clientClaims("7"), nil)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("上游 4xx 应 422，实际 %d（body=%s）", rec.Code, rec.Body.String())
	}
}

// TestHTTPQuoteTrafficPackageUpstreamBusinessFailure 上游 HTTP 200 但业务状态失败 → 422。
func TestHTTPQuoteTrafficPackageUpstreamBusinessFailure(t *testing.T) {
	f, _, _ := newTrafficFixture(t, http.StatusOK, `{"status":400,"msg":"不支持"}`, defaultTrafficEntries())
	rec := f.do(http.MethodPost, "/client/services/1/traffic_packages/quotes",
		`{"traffic_package_id":"tp_500"}`, clientClaims("7"), nil)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("业务状态失败应 422，实际 %d（body=%s）", rec.Code, rec.Body.String())
	}
}

// TestHTTPQuoteTrafficPackageCatalogFailure 目录读取失败 → 500。
func TestHTTPQuoteTrafficPackageCatalogFailure(t *testing.T) {
	up := newUpstreamStubWithBody(t, http.StatusOK, trafficUpstreamBody)
	trafficUC, _, _ := newTrafficUC(t, func(d *TrafficDeps) {
		d.Targets = &stubTargets{target: targetFor(up)}
		d.Catalog = &stubTrafficCatalog{cfgErr: errors.New("settings down")}
	})
	upgradeUC, _ := newUpgradeUC(t)
	f := newBillingFixture(t, trafficUC, upgradeUC)
	rec := f.do(http.MethodPost, "/client/services/1/traffic_packages/quotes",
		`{"traffic_package_id":"tp_500"}`, clientClaims("7"), nil)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("应 500，实际 %d", rec.Code)
	}
}

// ── 流量包下单 ─────────────────────────────────────────────────────────

// TestHTTPCreateTrafficPackageOrderSuccess 201 + Location + 账单 DTO。
func TestHTTPCreateTrafficPackageOrderSuccess(t *testing.T) {
	f, _, _ := newTrafficFixture(t, http.StatusOK, trafficUpstreamBody, defaultTrafficEntries())
	rec := f.do(http.MethodPost, "/client/services/1/traffic_packages",
		`{"traffic_package_id":"tp_500"}`,
		clientClaims("7"), map[string]string{"Idempotency-Key": "idem-key-0123456789"})
	if rec.Code != http.StatusCreated {
		t.Fatalf("应 201，实际 %d（body=%s）", rec.Code, rec.Body.String())
	}
	if loc := rec.Header().Get("Location"); !strings.Contains(loc, "/billing/invoices/9001") {
		t.Errorf("Location 错误: %q", loc)
	}
	got := decodeEnvelope[invoiceDTO](t, rec)
	if got.Type != "upgrade" || got.PayableCents != 5000 {
		t.Errorf("账单 DTO 错误: %+v", got)
	}
}

// TestHTTPCreateTrafficPackageOrderMissingIdempotencyKey 缺键 → 422。
func TestHTTPCreateTrafficPackageOrderMissingIdempotencyKey(t *testing.T) {
	f, _, _ := newTrafficFixture(t, http.StatusOK, trafficUpstreamBody, defaultTrafficEntries())
	rec := f.do(http.MethodPost, "/client/services/1/traffic_packages",
		`{"traffic_package_id":"tp_500"}`, clientClaims("7"), nil)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("缺幂等键应 422，实际 %d（body=%s）", rec.Code, rec.Body.String())
	}
	if p := decodeProblem(t, rec); p.Code != errs.CodePLTIdempotencyKeyInvalid {
		t.Fatalf("错误码应为 PLT_IDEMPOTENCY_KEY_INVALID，实际 %s", p.Code)
	}
}

// TestHTTPCreateTrafficPackageOrderIdempotencyKeyBeforeBody 缺键先于 body 校验。
func TestHTTPCreateTrafficPackageOrderIdempotencyKeyBeforeBody(t *testing.T) {
	f, _, _ := newTrafficFixture(t, http.StatusOK, trafficUpstreamBody, defaultTrafficEntries())
	rec := f.do(http.MethodPost, "/client/services/1/traffic_packages",
		`not-json`, clientClaims("7"), nil)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("应 422，实际 %d", rec.Code)
	}
	if p := decodeProblem(t, rec); p.Code != errs.CodePLTIdempotencyKeyInvalid {
		t.Fatalf("body 坏时仍应报缺键，实际 %s", p.Code)
	}
}

// TestHTTPCreateTrafficPackageOrderUnauthorized 401。
func TestHTTPCreateTrafficPackageOrderUnauthorized(t *testing.T) {
	f, _, _ := newTrafficFixture(t, http.StatusOK, trafficUpstreamBody, defaultTrafficEntries())
	rec := f.do(http.MethodPost, "/client/services/1/traffic_packages",
		`{"traffic_package_id":"tp_500"}`, nil,
		map[string]string{"Idempotency-Key": "idem-key-0123456789"})
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("应 401，实际 %d", rec.Code)
	}
}

// TestHTTPCreateTrafficPackageOrderWrongTokenType 403。
func TestHTTPCreateTrafficPackageOrderWrongTokenType(t *testing.T) {
	f, _, _ := newTrafficFixture(t, http.StatusOK, trafficUpstreamBody, defaultTrafficEntries())
	rec := f.do(http.MethodPost, "/client/services/1/traffic_packages",
		`{"traffic_package_id":"tp_500"}`, adminClaims("9"),
		map[string]string{"Idempotency-Key": "idem-key-0123456789"})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("应 403，实际 %d", rec.Code)
	}
}

// TestHTTPCreateTrafficPackageOrderNotOwned 404。
func TestHTTPCreateTrafficPackageOrderNotOwned(t *testing.T) {
	f, _, _ := newTrafficFixture(t, http.StatusOK, trafficUpstreamBody, defaultTrafficEntries())
	rec := f.do(http.MethodPost, "/client/services/1/traffic_packages",
		`{"traffic_package_id":"tp_500"}`, clientClaims("99"),
		map[string]string{"Idempotency-Key": "idem-key-0123456789"})
	if rec.Code != http.StatusNotFound {
		t.Fatalf("越权应 404，实际 %d", rec.Code)
	}
}

// TestHTTPCreateTrafficPackageOrderPlacerFailure 落单失败 → 500。
func TestHTTPCreateTrafficPackageOrderPlacerFailure(t *testing.T) {
	up := newUpstreamStubWithBody(t, http.StatusOK, trafficUpstreamBody)
	trafficUC, placer, _ := newTrafficUC(t, func(d *TrafficDeps) {
		d.Targets = &stubTargets{target: targetFor(up)}
		d.Catalog = &stubTrafficCatalog{config: DefaultTrafficPackageConfig(), entries: defaultTrafficEntries()}
	})
	placer.err = errors.New("tx failed")
	upgradeUC, _ := newUpgradeUC(t)
	f := newBillingFixture(t, trafficUC, upgradeUC)
	rec := f.do(http.MethodPost, "/client/services/1/traffic_packages",
		`{"traffic_package_id":"tp_500"}`, clientClaims("7"),
		map[string]string{"Idempotency-Key": "idem-key-0123456789"})
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("应 500，实际 %d", rec.Code)
	}
}

// TestHTTPCreateTrafficPackageOrderRejectsUnknownField 未知字段 → 422。
func TestHTTPCreateTrafficPackageOrderRejectsUnknownField(t *testing.T) {
	f, _, _ := newTrafficFixture(t, http.StatusOK, trafficUpstreamBody, defaultTrafficEntries())
	rec := f.do(http.MethodPost, "/client/services/1/traffic_packages",
		`{"traffic_package_id":"tp_500","extra":1}`, clientClaims("7"),
		map[string]string{"Idempotency-Key": "idem-key-0123456789"})
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("未知字段应 422，实际 %d（body=%s）", rec.Code, rec.Body.String())
	}
}

// ── 升级预览 ───────────────────────────────────────────────────────────

// upgradeUpstreamBody 是升级预览的固定响应。
const upgradeUpstreamBody = `{"status":200,"data":{"total":"199.00"}}`

// newUpgradeFixture 构造「真实用例 + 真实 plugincall + 假上游」的升降配装配。
func newUpgradeFixture(t *testing.T, status int, body string) (*billingFixture, *upstreamStub) {
	t.Helper()
	up := newUpstreamStubWithBody(t, status, body)
	upgradeUC, _ := newUpgradeUC(t, func(d *UpgradeDeps) {
		d.Targets = &stubTargets{target: targetFor(up)}
	})
	trafficUC, _, _ := newTrafficUC(t)
	return newBillingFixture(t, trafficUC, upgradeUC), up
}

// TestHTTPPreviewUpgradeSuccess 200 + 报价字段。
func TestHTTPPreviewUpgradeSuccess(t *testing.T) {
	f, up := newUpgradeFixture(t, http.StatusOK, upgradeUpstreamBody)
	rec := f.do(http.MethodGet, "/client/services/1/upgrades?target_spec_id=9", "",
		clientClaims("7"), nil)
	got := decodeEnvelope[upgradeQuoteDTO](t, rec)
	if got.AmountCents != 19900 || got.TargetSpecID != "9" {
		t.Fatalf("报价字段错误: %+v", got)
	}
	if got.ServiceID != "1" || got.ProratedCreditCents != 0 {
		t.Errorf("service_id/prorated 错误: %+v", got)
	}
	if up.gotPath != "/v1/hosts/9001/actions/upgrade" {
		t.Errorf("上游路径不符: %s", up.gotPath)
	}
	if !strings.Contains(up.gotBody[0], `"product_id":"up-9"`) {
		t.Errorf("上游请求体应含目标上游商品 ID: %s", up.gotBody[0])
	}
}

// TestHTTPPreviewUpgradeMissingTargetSpec target_spec_id 缺失 → 422。
func TestHTTPPreviewUpgradeMissingTargetSpec(t *testing.T) {
	f, _ := newUpgradeFixture(t, http.StatusOK, upgradeUpstreamBody)
	rec := f.do(http.MethodGet, "/client/services/1/upgrades", "", clientClaims("7"), nil)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("缺 target_spec_id 应 422，实际 %d（body=%s）", rec.Code, rec.Body.String())
	}
}

// TestHTTPPreviewUpgradeTargetNotFound 目标规格不存在 → 422。
func TestHTTPPreviewUpgradeTargetNotFound(t *testing.T) {
	up := newUpstreamStubWithBody(t, http.StatusOK, upgradeUpstreamBody)
	upgradeUC, _ := newUpgradeUC(t, func(d *UpgradeDeps) {
		d.Targets = &stubTargets{target: targetFor(up)}
		d.UpgradeSpecs = &stubUpgradeSpecs{err: ErrUpgradeTargetNotFound}
	})
	trafficUC, _, _ := newTrafficUC(t)
	f := newBillingFixture(t, trafficUC, upgradeUC)
	rec := f.do(http.MethodGet, "/client/services/1/upgrades?target_spec_id=404", "",
		clientClaims("7"), nil)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("目标不存在应 422，实际 %d（body=%s）", rec.Code, rec.Body.String())
	}
	if p := decodeProblem(t, rec); p.Code != errs.CodePLTValidationFailed {
		t.Fatalf("错误码应为 PLT_VALIDATION_FAILED，实际 %s", p.Code)
	}
}

// TestHTTPPreviewUpgradeSameSpec 目标与当前相同 → 409。
func TestHTTPPreviewUpgradeSameSpec(t *testing.T) {
	up := newUpstreamStubWithBody(t, http.StatusOK, upgradeUpstreamBody)
	upgradeUC, _ := newUpgradeUC(t, func(d *UpgradeDeps) {
		d.Targets = &stubTargets{target: targetFor(up)}
		d.UpgradeSpecs = &stubUpgradeSpecs{spec: &UpgradeTarget{
			ProductID: 3, Name: "same", UpstreamProductID: "up-3",
		}}
	})
	trafficUC, _, _ := newTrafficUC(t)
	f := newBillingFixture(t, trafficUC, upgradeUC)
	rec := f.do(http.MethodGet, "/client/services/1/upgrades?target_spec_id=3", "",
		clientClaims("7"), nil)
	if rec.Code != http.StatusConflict {
		t.Fatalf("同规格应 409，实际 %d（body=%s）", rec.Code, rec.Body.String())
	}
}

// TestHTTPPreviewUpgradeCycleUnpriced 目标商品在该周期无定价 → 422。
func TestHTTPPreviewUpgradeCycleUnpriced(t *testing.T) {
	up := newUpstreamStubWithBody(t, http.StatusOK, upgradeUpstreamBody)
	upgradeUC, _ := newUpgradeUC(t, func(d *UpgradeDeps) {
		d.Targets = &stubTargets{target: targetFor(up)}
		d.Pricing = &stubPricing{pricing: &ProductPricing{
			ProductID: 9, PricingCents: map[string]int64{"annually": 199000},
		}}
	})
	trafficUC, _, _ := newTrafficUC(t)
	f := newBillingFixture(t, trafficUC, upgradeUC)
	rec := f.do(http.MethodGet, "/client/services/1/upgrades?target_spec_id=9", "",
		clientClaims("7"), nil)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("周期无定价应 422，实际 %d（body=%s）", rec.Code, rec.Body.String())
	}
}

// TestHTTPPreviewUpgradeUnauthorized 401。
func TestHTTPPreviewUpgradeUnauthorized(t *testing.T) {
	f, _ := newUpgradeFixture(t, http.StatusOK, upgradeUpstreamBody)
	rec := f.do(http.MethodGet, "/client/services/1/upgrades?target_spec_id=9", "", nil, nil)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("应 401，实际 %d", rec.Code)
	}
}

// TestHTTPPreviewUpgradeWrongTokenType 403。
func TestHTTPPreviewUpgradeWrongTokenType(t *testing.T) {
	f, _ := newUpgradeFixture(t, http.StatusOK, upgradeUpstreamBody)
	rec := f.do(http.MethodGet, "/client/services/1/upgrades?target_spec_id=9", "",
		adminClaims("9"), nil)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("应 403，实际 %d", rec.Code)
	}
}

// TestHTTPPreviewUpgradeNotOwned 404。
func TestHTTPPreviewUpgradeNotOwned(t *testing.T) {
	f, _ := newUpgradeFixture(t, http.StatusOK, upgradeUpstreamBody)
	rec := f.do(http.MethodGet, "/client/services/1/upgrades?target_spec_id=9", "",
		clientClaims("99"), nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("越权应 404，实际 %d", rec.Code)
	}
}

// TestHTTPPreviewUpgradeUpstreamUnavailable 502。
func TestHTTPPreviewUpgradeUpstreamUnavailable(t *testing.T) {
	f, _ := newUpgradeFixture(t, http.StatusInternalServerError, upgradeUpstreamBody)
	rec := f.do(http.MethodGet, "/client/services/1/upgrades?target_spec_id=9", "",
		clientClaims("7"), nil)
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("应 502，实际 %d（body=%s）", rec.Code, rec.Body.String())
	}
}

// TestHTTPPreviewUpgradeUpstreamRejected 上游业务失败 → 422。
func TestHTTPPreviewUpgradeUpstreamRejected(t *testing.T) {
	f, _ := newUpgradeFixture(t, http.StatusOK, `{"status":400,"msg":"库存不足"}`)
	rec := f.do(http.MethodGet, "/client/services/1/upgrades?target_spec_id=9", "",
		clientClaims("7"), nil)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("上游拒绝应 422，实际 %d（body=%s）", rec.Code, rec.Body.String())
	}
}

// TestHTTPPreviewUpgradeRepoFailure 仓储故障 → 500。
func TestHTTPPreviewUpgradeRepoFailure(t *testing.T) {
	repo := newMemServices(testService(1))
	repo.getErr = errors.New("db down")
	upgradeUC, _ := newUpgradeUC(t, func(d *UpgradeDeps) { d.Services = repo })
	trafficUC, _, _ := newTrafficUC(t)
	f := newBillingFixture(t, trafficUC, upgradeUC)
	rec := f.do(http.MethodGet, "/client/services/1/upgrades?target_spec_id=9", "",
		clientClaims("7"), nil)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("应 500，实际 %d", rec.Code)
	}
}

// ── 升级下单 ───────────────────────────────────────────────────────────

// TestHTTPCreateUpgradeSuccess 201 + 账单类型 upgrade。
func TestHTTPCreateUpgradeSuccess(t *testing.T) {
	f, _ := newUpgradeFixture(t, http.StatusOK, upgradeUpstreamBody)
	rec := f.do(http.MethodPost, "/client/services/1/upgrades",
		`{"target_spec_id":"9"}`, clientClaims("7"),
		map[string]string{"Idempotency-Key": "idem-key-0123456789"})
	if rec.Code != http.StatusCreated {
		t.Fatalf("应 201，实际 %d（body=%s）", rec.Code, rec.Body.String())
	}
	got := decodeEnvelope[invoiceDTO](t, rec)
	if got.Type != "upgrade" || got.PayableCents != 19900 {
		t.Errorf("账单 DTO 错误: %+v", got)
	}
}

// TestHTTPCreateUpgradeMissingIdempotencyKey 缺键 → 422。
func TestHTTPCreateUpgradeMissingIdempotencyKey(t *testing.T) {
	f, _ := newUpgradeFixture(t, http.StatusOK, upgradeUpstreamBody)
	rec := f.do(http.MethodPost, "/client/services/1/upgrades",
		`{"target_spec_id":"9"}`, clientClaims("7"), nil)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("缺幂等键应 422，实际 %d", rec.Code)
	}
	if p := decodeProblem(t, rec); p.Code != errs.CodePLTIdempotencyKeyInvalid {
		t.Fatalf("错误码应为 PLT_IDEMPOTENCY_KEY_INVALID，实际 %s", p.Code)
	}
}

// TestHTTPCreateUpgradeMissingTargetSpec target_spec_id 缺失 → 422。
func TestHTTPCreateUpgradeMissingTargetSpec(t *testing.T) {
	f, _ := newUpgradeFixture(t, http.StatusOK, upgradeUpstreamBody)
	rec := f.do(http.MethodPost, "/client/services/1/upgrades",
		`{}`, clientClaims("7"), map[string]string{"Idempotency-Key": "idem-key-0123456789"})
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("缺 target_spec_id 应 422，实际 %d（body=%s）", rec.Code, rec.Body.String())
	}
}

// TestHTTPCreateUpgradeUnauthorized 401。
func TestHTTPCreateUpgradeUnauthorized(t *testing.T) {
	f, _ := newUpgradeFixture(t, http.StatusOK, upgradeUpstreamBody)
	rec := f.do(http.MethodPost, "/client/services/1/upgrades",
		`{"target_spec_id":"9"}`, nil,
		map[string]string{"Idempotency-Key": "idem-key-0123456789"})
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("应 401，实际 %d", rec.Code)
	}
}

// TestHTTPCreateUpgradeWrongTokenType 403。
func TestHTTPCreateUpgradeWrongTokenType(t *testing.T) {
	f, _ := newUpgradeFixture(t, http.StatusOK, upgradeUpstreamBody)
	rec := f.do(http.MethodPost, "/client/services/1/upgrades",
		`{"target_spec_id":"9"}`, adminClaims("9"),
		map[string]string{"Idempotency-Key": "idem-key-0123456789"})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("应 403，实际 %d", rec.Code)
	}
}

// TestHTTPCreateUpgradeNotOwned 404。
func TestHTTPCreateUpgradeNotOwned(t *testing.T) {
	f, _ := newUpgradeFixture(t, http.StatusOK, upgradeUpstreamBody)
	rec := f.do(http.MethodPost, "/client/services/1/upgrades",
		`{"target_spec_id":"9"}`, clientClaims("99"),
		map[string]string{"Idempotency-Key": "idem-key-0123456789"})
	if rec.Code != http.StatusNotFound {
		t.Fatalf("越权应 404，实际 %d", rec.Code)
	}
}

// TestHTTPCreateUpgradePlacerFailure 落单失败 → 500。
func TestHTTPCreateUpgradePlacerFailure(t *testing.T) {
	up := newUpstreamStubWithBody(t, http.StatusOK, upgradeUpstreamBody)
	upgradeUC, placer := newUpgradeUC(t, func(d *UpgradeDeps) {
		d.Targets = &stubTargets{target: targetFor(up)}
	})
	placer.err = errors.New("tx failed")
	trafficUC, _, _ := newTrafficUC(t)
	f := newBillingFixture(t, trafficUC, upgradeUC)
	rec := f.do(http.MethodPost, "/client/services/1/upgrades",
		`{"target_spec_id":"9"}`, clientClaims("7"),
		map[string]string{"Idempotency-Key": "idem-key-0123456789"})
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("应 500，实际 %d", rec.Code)
	}
}

// TestHTTPCreateUpgradeOnetimeService 一次性计费的服务 → 409。
func TestHTTPCreateUpgradeOnetimeService(t *testing.T) {
	svc := testService(1)
	svc.BillingCycle = cycleOnetime
	up := newUpstreamStubWithBody(t, http.StatusOK, upgradeUpstreamBody)
	upgradeUC, _ := newUpgradeUC(t, func(d *UpgradeDeps) {
		d.Services = newMemServices(svc)
		d.Targets = &stubTargets{target: targetFor(up)}
	})
	trafficUC, _, _ := newTrafficUC(t)
	f := newBillingFixture(t, trafficUC, upgradeUC)
	rec := f.do(http.MethodGet, "/client/services/1/upgrades?target_spec_id=9", "",
		clientClaims("7"), nil)
	if rec.Code != http.StatusConflict {
		t.Fatalf("一次性计费应 409，实际 %d（body=%s）", rec.Code, rec.Body.String())
	}
}

// TestBillingUpstreamErrorClassification 插件哨兵到 HTTP 状态的映射（表驱动）。
func TestBillingUpstreamErrorClassification(t *testing.T) {
	h := &BillingHandler{claimsFrom: stubClaimsFrom}
	cases := []struct {
		err        error
		wantStatus int
		wantCode   errs.Code
	}{
		{plugincall.ErrPluginNotConfigured, http.StatusServiceUnavailable, CodeSVCUpstreamNotConfigured},
		{plugincall.ErrUpstreamUnavailable, http.StatusBadGateway, CodeSVCUpstreamUnavailable},
		{plugincall.ErrUpstreamRejected, http.StatusUnprocessableEntity, errs.CodePLTValidationFailed},
		{plugincall.ErrCredentialUnavailable, http.StatusInternalServerError, errs.CodePLTInternal},
		{ErrUpgradeTargetNotFound, http.StatusUnprocessableEntity, errs.CodePLTValidationFailed},
		{ErrServiceNotFound, http.StatusNotFound, errs.CodePLTNotFound},
		{ErrNotOwned, http.StatusNotFound, errs.CodePLTNotFound},
	}
	for _, c := range cases {
		t.Run(c.err.Error(), func(t *testing.T) {
			rec := httptest.NewRecorder()
			r := httptest.NewRequest(http.MethodGet, "/client/services/1/traffic_packages", http.NoBody)
			h.writeError(rec, r, c.err)
			if rec.Code != c.wantStatus {
				t.Fatalf("状态码应为 %d，实际 %d（body=%s）", c.wantStatus, rec.Code, rec.Body.String())
			}
			if p := decodeProblem(t, rec); p.Code != c.wantCode {
				t.Fatalf("错误码应为 %s，实际 %s", c.wantCode, p.Code)
			}
		})
	}
}
