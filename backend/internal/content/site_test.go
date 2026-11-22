package content

// 站点端点的 HTTP 层单测（覆盖 site.go）。
//
// # 覆盖矩阵
//
// 每个公开端点至少五类：
//
//	成功     正常数据 → 200 + 契约字段
//	匿名可读 用「一读就 panic」的 claims 读取器证明不读 claims（公开端的 401/403
//	         不存在，这条等价于「不得 401/403」）
//	404      不存在 / 在契约闭集外
//	422      参数非法（slug、product_id、数量、config 键）
//	500      仓储故障 → problem+json，且 detail 不泄露内部错误原文
//
// 管理端 Hero 另外覆盖 401（缺 claims）/ 403（client 令牌）/ 403（主体非法）。
//
// # 为什么必须钉住「公开端不读 claims」
//
// `/site/*` 在装配层被挂在**无鉴权**的公开组里。若某个 handler 调用
// ClaimsFrom，匿名请求会得到 401，官网在构建期直接失败（表现为整站空白）。
// 这里用 panic 版读取器：一旦被调用，测试立即失败并指出是哪个端点。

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
	"caiwu/reconstruction/internal/platform/ratelimit"
)

// ── 替身 ────────────────────────────────────────────────────────────────

// memSettings 是 SiteSettingsStore 的内存替身。
type memSettings struct {
	groups map[string]map[string]SiteSetting
	// listErr / upsertErr 用于注入故障。
	listErr   error
	upsertErr error
	// upserts 记录每次写入（分组 → 键值），供断言「写的是哪个键」。
	upserts map[string]map[string]string
}

func newMemSettings() *memSettings {
	return &memSettings{
		groups:  map[string]map[string]SiteSetting{},
		upserts: map[string]map[string]string{},
	}
}

func (m *memSettings) ListGroup(_ context.Context, group string) (map[string]SiteSetting, error) {
	if m.listErr != nil {
		return nil, m.listErr
	}
	out := map[string]SiteSetting{}
	for k, v := range m.groups[group] {
		out[k] = v
	}
	return out, nil
}

func (m *memSettings) UpsertGroup(_ context.Context, group string, values map[string]string) error {
	if m.upsertErr != nil {
		return m.upsertErr
	}
	if m.upserts[group] == nil {
		m.upserts[group] = map[string]string{}
	}
	if m.groups[group] == nil {
		m.groups[group] = map[string]SiteSetting{}
	}
	for k, v := range values {
		m.upserts[group][k] = v
		m.groups[group][k] = SiteSetting{Value: v}
	}
	return nil
}

// memCatalog 是 SiteCatalogReader 的内存替身。
type memCatalog struct {
	products  map[uint64]*SiteProduct
	groups    []SiteProductGroup
	schemas   map[string]json.RawMessage
	getErr    error
	listErr   error
	schemaErr error
	// schemaCalls 记录按类型读取 schema 的次数。
	schemaCalls int
}

func newMemCatalog() *memCatalog {
	return &memCatalog{
		products: map[uint64]*SiteProduct{},
		schemas:  map[string]json.RawMessage{},
	}
}

func (m *memCatalog) GetSiteProduct(_ context.Context, id uint64) (*SiteProduct, error) {
	if m.getErr != nil {
		return nil, m.getErr
	}
	p, ok := m.products[id]
	if !ok {
		return nil, ErrSiteProductNotFound
	}
	cp := *p
	return &cp, nil
}

func (m *memCatalog) ListVisibleRootGroups(context.Context) ([]SiteProductGroup, error) {
	if m.listErr != nil {
		return nil, m.listErr
	}
	return m.groups, nil
}

func (m *memCatalog) GetActiveAttributeSchema(_ context.Context, code string) (json.RawMessage, error) {
	m.schemaCalls++
	if m.schemaErr != nil {
		return nil, m.schemaErr
	}
	return m.schemas[code], nil
}

var (
	_ SiteSettingsStore = (*memSettings)(nil)
	_ SiteCatalogReader = (*memCatalog)(nil)
)

// memSmsPacks 是 SiteSmsPackageReader 的内存替身。
type memSmsPacks struct {
	skus []SiteSmsPackageSKU
	err  error
	// calls 记录被调用的次数（用于钉住「public 端点仍会查货架」）。
	calls int
}

func (m *memSmsPacks) ListOnSale(context.Context) ([]SiteSmsPackageSKU, error) {
	m.calls++
	if m.err != nil {
		return nil, m.err
	}
	out := make([]SiteSmsPackageSKU, len(m.skus))
	copy(out, m.skus)
	return out, nil
}

var _ SiteSmsPackageReader = (*memSmsPacks)(nil)

// ── 装配 ────────────────────────────────────────────────────────────────

// siteDeps 返回一套可用的最小依赖。
func siteDeps(t *testing.T) SiteDeps {
	t.Helper()
	return SiteDeps{
		Articles:   mustArticleService(t, newMemArticles(), &memCategories{}),
		Settings:   newMemSettings(),
		Catalog:    newMemCatalog(),
		ClaimsFrom: claimsFromCtx,
		Limiter:    ratelimit.NewMemoryChecker(ratelimit.NewLimiter(fixedNow)),
		Now:        fixedNow,
	}
}

// newSiteRouter 用生产装配方式挂载站点与管理端 Hero 两段路由。
func newSiteRouter(t *testing.T, deps SiteDeps) chi.Router {
	t.Helper()
	h, err := NewSiteHandler(deps)
	if err != nil {
		t.Fatalf("构造 SiteHandler 失败: %v", err)
	}
	r := chi.NewRouter()
	h.MountSite(r)
	// 商品交易两条走独立挂载点（见 MountSite 的注释：本批不得改 routes.go）。
	h.MountSiteProductCommerce(r)
	h.MountAdmin(r)
	return r
}

// newSmsPackageRouter 挂载站点短信货架的独立 handler（见 SiteSmsPackageHandler）。
func newSmsPackageRouter(t *testing.T, packs SiteSmsPackageReader) chi.Router {
	t.Helper()
	h, err := NewSiteSmsPackageHandler(packs)
	if err != nil {
		t.Fatalf("构造 SiteSmsPackageHandler 失败: %v", err)
	}
	r := chi.NewRouter()
	h.MountSiteSmsPackages(r)
	return r
}

// newAnonymousSiteRouter 返回一个「claims 读取器一被调用就 panic」的 router。
func newAnonymousSiteRouter(t *testing.T) (chi.Router, *int) {
	t.Helper()
	deps := siteDeps(t)
	calls := 0
	deps.ClaimsFrom = func(context.Context) (*authz.Claims, bool) {
		calls++
		return nil, false
	}
	h, err := NewSiteHandler(deps)
	if err != nil {
		t.Fatalf("构造 SiteHandler 失败: %v", err)
	}
	r := chi.NewRouter()
	h.MountSite(r)
	h.MountSiteProductCommerce(r)
	packs, perr := NewSiteSmsPackageHandler(&memSmsPacks{})
	if perr != nil {
		t.Fatalf("构造 SiteSmsPackageHandler 失败: %v", perr)
	}
	packs.MountSiteSmsPackages(r)
	return r, &calls
}

// siteProduct 构造一个可售商品（月付 9900、年付 99000、库存不限）。
func siteProduct(id uint64) *SiteProduct {
	return &SiteProduct{
		ID:            id,
		ProductType:   "cloud_server",
		BillingMode:   "recurring",
		PricingCents:  map[string]int64{"monthly": 9900, "annually": 99000},
		SetupFeeCents: 1000,
		Stock:         -1,
		Status:        "on_sale",
	}
}

// ── /site/config ────────────────────────────────────────────────────────

func TestSiteGetConfigSuccess(t *testing.T) {
	deps := siteDeps(t)
	settings := deps.Settings.(*memSettings)
	settings.groups[siteSettingGroupBasic] = map[string]SiteSetting{
		siteKeySiteName:    {Value: "创欧云"},
		siteKeyLocale:      {Value: "zh-CN"},
		siteKeySiteLogo:    {Value: "/branding/logo.svg"},
		siteKeyServiceTel:  {Value: "400-000-0000"},
		siteKeyServiceMail: {Value: "ops@example.com"},
		siteKeyAddress:     {Value: "香港"},
		siteKeyICP:         {Value: "京ICP备00000000号"},
		siteKeySocialLinks: {Value: `{"weibo":"https://weibo.example.com/x","num":1}`},
	}
	r := newSiteRouter(t, deps)

	rec := serve(t, r, httptest.NewRequest(http.MethodGet, "/site/config", http.NoBody))
	if rec.Code != http.StatusOK {
		t.Fatalf("应 200，实际 %d（body=%s）", rec.Code, rec.Body.String())
	}
	if cc := rec.Header().Get(testCacheControlHeader); cc == "" {
		t.Fatal("站点配置必须带 Cache-Control")
	}
	cfg := decodeExtraData[siteConfigDTO](t, rec)
	if cfg.SiteName != "创欧云" || cfg.Locale != "zh-CN" {
		t.Fatalf("站点名/locale 不正确: %+v", cfg)
	}
	if cfg.Contact.Phone != "400-000-0000" || cfg.Contact.Email != "ops@example.com" {
		t.Fatalf("联系方式不正确: %+v", cfg.Contact)
	}
	if cfg.ICP == nil || *cfg.ICP != "京ICP备00000000号" {
		t.Fatalf("ICP 应为配置值: %+v", cfg.ICP)
	}
	// 非字符串值必须被丢弃（additionalProperties: string）。
	if _, ok := cfg.SocialLinks["num"]; ok {
		t.Fatal("social_links 里的非字符串值必须被丢弃")
	}
	if cfg.SocialLinks["weibo"] == "" {
		t.Fatal("social_links 的字符串值应保留")
	}
}

func TestSiteGetConfigDefaultsWhenUnconfigured(t *testing.T) {
	r := newSiteRouter(t, siteDeps(t))

	rec := serve(t, r, httptest.NewRequest(http.MethodGet, "/site/config", http.NoBody))
	cfg := decodeExtraData[siteConfigDTO](t, rec)
	if cfg.SiteName != defaultSiteName {
		t.Fatalf("未配置时应回落默认站点名 %q，实际 %q", defaultSiteName, cfg.SiteName)
	}
	if cfg.Locale != defaultLocale {
		t.Fatalf("未配置时应回落默认 locale %q，实际 %q", defaultLocale, cfg.Locale)
	}
}

func TestSiteGetConfigSettingsTableMissingDegrades(t *testing.T) {
	deps := siteDeps(t)
	deps.Settings.(*memSettings).listErr = ErrSiteSettingsUnavailable
	r := newSiteRouter(t, deps)

	rec := serve(t, r, httptest.NewRequest(http.MethodGet, "/site/config", http.NoBody))
	if rec.Code != http.StatusOK {
		t.Fatalf("设置表未迁移时应降级为默认值（200），实际 %d", rec.Code)
	}
	if cfg := decodeExtraData[siteConfigDTO](t, rec); cfg.SiteName != defaultSiteName {
		t.Fatalf("降级后应返回默认站点名，实际 %q", cfg.SiteName)
	}
}

func TestSiteGetConfigRepoFailureIs500(t *testing.T) {
	deps := siteDeps(t)
	deps.Settings.(*memSettings).listErr = errors.New("boom: 内部细节不可外泄")
	r := newSiteRouter(t, deps)

	rec := serve(t, r, httptest.NewRequest(http.MethodGet, "/site/config", http.NoBody))
	requireProblem(t, rec, http.StatusInternalServerError, errs.CodePLTInternal, "设置读失败应 500")
	if strings.Contains(rec.Body.String(), "boom") {
		t.Fatal("内部错误原文不得出现在响应体里")
	}
}

func TestSiteGetConfigETag(t *testing.T) {
	r := newSiteRouter(t, siteDeps(t))
	first := serve(t, r, httptest.NewRequest(http.MethodGet, "/site/config", http.NoBody))
	etag := first.Header().Get("ETag")
	if etag == "" {
		t.Fatal("站点端点必须返回 ETag")
	}

	req := httptest.NewRequest(http.MethodGet, "/site/config", http.NoBody)
	req.Header.Set("If-None-Match", etag)
	second := serve(t, r, req)
	if second.Code != http.StatusNotModified {
		t.Fatalf("ETag 命中应 304，实际 %d", second.Code)
	}
}

// ── /site/home ──────────────────────────────────────────────────────────

func TestSiteGetHomeSuccess(t *testing.T) {
	deps := siteDeps(t)
	catalog := deps.Catalog.(*memCatalog)
	catalog.groups = []SiteProductGroup{
		{ID: 7, Name: "云服务器", Slug: "cloud", ProductType: "cloud_server"},
	}
	articles := newMemArticles()
	pub := articleRow(1, TypeNotice, ArticlePublished)
	pub.PublishAt = ptrTime(fixedNow().Add(-time.Hour))
	help := articleRow(2, TypeHelp, ArticlePublished)
	help.PublishAt = ptrTime(fixedNow().Add(-time.Hour))
	articles.rows[pub.ID] = &pub
	articles.rows[help.ID] = &help
	deps.Articles = mustArticleService(t, articles, &memCategories{})
	r := newSiteRouter(t, deps)

	rec := serve(t, r, httptest.NewRequest(http.MethodGet, "/site/home", http.NoBody))
	if rec.Code != http.StatusOK {
		t.Fatalf("应 200，实际 %d（body=%s）", rec.Code, rec.Body.String())
	}
	home := decodeExtraData[siteHomeDTO](t, rec)
	if home.Hero.Title == "" || len(home.Hero.Slides) == 0 {
		t.Fatalf("未配置 Hero 时应返回默认内容: %+v", home.Hero)
	}
	if len(home.Sections) != 3 {
		t.Fatalf("首页应有 3 个区块，实际 %d", len(home.Sections))
	}
	if home.Sections[0].Type != "product_groups" || len(home.Sections[0].Items) != 1 {
		t.Fatalf("商品分组区块不正确: %+v", home.Sections[0])
	}
	if home.GeneratedAt == "" {
		t.Fatal("generated_at 必须非空")
	}
}

func TestSiteGetHomeGroupFailureIs500(t *testing.T) {
	deps := siteDeps(t)
	deps.Catalog.(*memCatalog).listErr = errors.New("db down")
	r := newSiteRouter(t, deps)

	rec := serve(t, r, httptest.NewRequest(http.MethodGet, "/site/home", http.NoBody))
	requireProblem(t, rec, http.StatusInternalServerError, errs.CodePLTInternal, "分组读失败应 500")
}

func TestSiteGetHomeCorruptHeroIs500(t *testing.T) {
	deps := siteDeps(t)
	deps.Settings.(*memSettings).groups[siteSettingGroupHero] = map[string]SiteSetting{
		siteHeroItemKey: {Value: "{not-json"},
	}
	r := newSiteRouter(t, deps)

	rec := serve(t, r, httptest.NewRequest(http.MethodGet, "/site/home", http.NoBody))
	requireProblem(t, rec, http.StatusInternalServerError, errs.CodePLTInternal,
		"Hero JSON 损坏不得静默回落默认值")
}

// ── /site/seo/landing_pages/{slug} ──────────────────────────────────────

func TestSiteGetSeoLandingPageDefault(t *testing.T) {
	r := newSiteRouter(t, siteDeps(t))
	rec := serve(t, r, httptest.NewRequest(
		http.MethodGet, "/site/seo/landing_pages/cloud-server", http.NoBody))
	if rec.Code != http.StatusOK {
		t.Fatalf("应 200，实际 %d", rec.Code)
	}
	page := decodeExtraData[seoLandingPageDTO](t, rec)
	if page.Slug != "cloud-server" || page.Title == "" || len(page.Sections) == 0 {
		t.Fatalf("内置落地页内容不完整: %+v", page)
	}
}

func TestSiteGetSeoLandingPageOverride(t *testing.T) {
	deps := siteDeps(t)
	deps.Settings.(*memSettings).groups[siteSettingGroupSEO] = map[string]SiteSetting{
		"usa": {Value: `{"slug":"usa","title":"自定义标题","description":"d",
			"sections":[{"type":"intro","title":"T","body":"B"}]}`},
	}
	r := newSiteRouter(t, deps)

	rec := serve(t, r, httptest.NewRequest(http.MethodGet, "/site/seo/landing_pages/usa", http.NoBody))
	page := decodeExtraData[seoLandingPageDTO](t, rec)
	if page.Title != "自定义标题" {
		t.Fatalf("应使用运营配置的标题，实际 %q", page.Title)
	}
}

func TestSiteGetSeoLandingPageSlugMismatchFallsBack(t *testing.T) {
	deps := siteDeps(t)
	// 配置被拷到错误的键：slug 字段与路径不一致 → 必须回落到内置内容。
	deps.Settings.(*memSettings).groups[siteSettingGroupSEO] = map[string]SiteSetting{
		"usa": {Value: `{"slug":"hongkong","title":"串页","description":"d","sections":[]}`},
	}
	r := newSiteRouter(t, deps)

	rec := serve(t, r, httptest.NewRequest(http.MethodGet, "/site/seo/landing_pages/usa", http.NoBody))
	page := decodeExtraData[seoLandingPageDTO](t, rec)
	if page.Title == "串页" || page.Slug != "usa" {
		t.Fatalf("slug 不一致时必须回落内置内容: %+v", page)
	}
}

func TestSiteGetSeoLandingPageUnknownSlugIs404(t *testing.T) {
	r := newSiteRouter(t, siteDeps(t))
	rec := serve(t, r, httptest.NewRequest(
		http.MethodGet, "/site/seo/landing_pages/not-a-slug", http.NoBody))
	requireProblem(t, rec, http.StatusNotFound, errs.CodePLTNotFound, "闭集外 slug 应 404")
}

// ── /site/products/{id}/stock ───────────────────────────────────────────

func TestSiteGetProductStockUnlimited(t *testing.T) {
	deps := siteDeps(t)
	deps.Catalog.(*memCatalog).products[5] = siteProduct(5)
	r := newSiteRouter(t, deps)

	rec := serve(t, r, httptest.NewRequest(http.MethodGet, "/site/products/5/stock", http.NoBody))
	if rec.Code != http.StatusOK {
		t.Fatalf("应 200，实际 %d", rec.Code)
	}
	if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
		t.Fatalf("库存必须 no-store，实际 %q", cc)
	}
	stock := decodeExtraData[productStockDTO](t, rec)
	if !stock.Unlimited || stock.ProductID != "5" {
		t.Fatalf("不限库存应 unlimited=true: %+v", stock)
	}
	if stock.CheckedAt == "" {
		t.Fatal("checked_at 必须非空")
	}
}

func TestSiteGetProductStockZeroIsNotUnlimited(t *testing.T) {
	deps := siteDeps(t)
	p := siteProduct(6)
	p.Stock = 0
	p.Status = "sold_out"
	deps.Catalog.(*memCatalog).products[6] = p
	r := newSiteRouter(t, deps)

	rec := serve(t, r, httptest.NewRequest(http.MethodGet, "/site/products/6/stock", http.NoBody))
	stock := decodeExtraData[productStockDTO](t, rec)
	if stock.Unlimited {
		t.Fatal("库存 0 不得被报成不限库存")
	}
	if stock.Available != 0 {
		t.Fatalf("库存 0 应报 available=0，实际 %d", stock.Available)
	}
}

func TestSiteGetProductStockNotFound(t *testing.T) {
	r := newSiteRouter(t, siteDeps(t))
	rec := serve(t, r, httptest.NewRequest(http.MethodGet, "/site/products/99/stock", http.NoBody))
	requireProblem(t, rec, http.StatusNotFound, errs.CodePLTNotFound, "商品不存在应 404")
}

func TestSiteGetProductStockBadIDIs422(t *testing.T) {
	r := newSiteRouter(t, siteDeps(t))
	rec := serve(t, r, httptest.NewRequest(http.MethodGet, "/site/products/abc/stock", http.NoBody))
	requireProblem(t, rec, http.StatusUnprocessableEntity, errs.CodePLTValidationFailed, "非法 ID 应 422")
}

func TestSiteGetProductStockRepoFailureIs500(t *testing.T) {
	deps := siteDeps(t)
	deps.Catalog.(*memCatalog).getErr = errors.New("db down")
	r := newSiteRouter(t, deps)

	rec := serve(t, r, httptest.NewRequest(http.MethodGet, "/site/products/5/stock", http.NoBody))
	requireProblem(t, rec, http.StatusInternalServerError, errs.CodePLTInternal, "仓储故障应 500")
}

// ── /site/products/{id}/quotes ──────────────────────────────────────────

func TestSiteCreateProductQuoteSuccess(t *testing.T) {
	deps := siteDeps(t)
	deps.Catalog.(*memCatalog).products[5] = siteProduct(5)
	r := newSiteRouter(t, deps)

	req := jsonRequest(t, http.MethodPost, "/site/products/5/quotes", map[string]any{
		"billing_cycle": "annually",
		"quantity":      1,
	})
	rec := serve(t, r, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("应 200，实际 %d（body=%s）", rec.Code, rec.Body.String())
	}
	quote := decodeExtraData[priceQuoteDTO](t, rec)
	if quote.Currency != "CNY" || quote.BillingCycle != "annually" {
		t.Fatalf("报价字段不正确: %+v", quote)
	}
	// 99000（年付）+ 1000（初装费）
	if quote.ListPriceCents != 100000 || quote.AmountCents != 100000 {
		t.Fatalf("金额应为 100000 分，实际 list=%d amount=%d",
			quote.ListPriceCents, quote.AmountCents)
	}
	if quote.DiscountCents != 0 || quote.MemberDiscountCents != 0 {
		t.Fatalf("匿名端折扣必须为 0: %+v", quote)
	}
	if !strings.HasPrefix(quote.QuoteID, "q_") {
		t.Fatalf("quote_id 形状不正确: %q", quote.QuoteID)
	}
	if quote.ExpiresAt == "" {
		t.Fatal("expires_at 必须非空")
	}
}

func TestSiteCreateProductQuoteDefaultCycleAndQuantity(t *testing.T) {
	deps := siteDeps(t)
	deps.Catalog.(*memCatalog).products[5] = siteProduct(5)
	r := newSiteRouter(t, deps)

	rec := serve(t, r, jsonRequest(t, http.MethodPost, "/site/products/5/quotes", map[string]any{}))
	quote := decodeExtraData[priceQuoteDTO](t, rec)
	if quote.BillingCycle != "monthly" {
		t.Fatalf("默认周期应为 monthly，实际 %q", quote.BillingCycle)
	}
	if quote.AmountCents != 9900+1000 {
		t.Fatalf("默认数量 1 的金额应为 10900，实际 %d", quote.AmountCents)
	}
}

func TestSiteCreateProductQuoteOneTimeAllowsMultiple(t *testing.T) {
	deps := siteDeps(t)
	p := siteProduct(5)
	p.BillingMode = "one_time"
	deps.Catalog.(*memCatalog).products[5] = p
	r := newSiteRouter(t, deps)

	rec := serve(t, r, jsonRequest(t, http.MethodPost, "/site/products/5/quotes", map[string]any{
		"quantity": 3,
	}))
	quote := decodeExtraData[priceQuoteDTO](t, rec)
	if quote.AmountCents != 9900*3+1000 {
		t.Fatalf("一次性商品允许 1..10 件，3 件金额应为 %d，实际 %d", 9900*3+1000, quote.AmountCents)
	}
}

func TestSiteCreateProductQuoteRejectsRecurringMultiQuantity(t *testing.T) {
	deps := siteDeps(t)
	deps.Catalog.(*memCatalog).products[5] = siteProduct(5)
	r := newSiteRouter(t, deps)

	rec := serve(t, r, jsonRequest(t, http.MethodPost, "/site/products/5/quotes", map[string]any{
		"quantity": 2,
	}))
	requireProblem(t, rec, http.StatusUnprocessableEntity, errs.CodePLTValidationFailed,
		"实例型商品购买 2 件应 422")
}

func TestSiteCreateProductQuoteUnknownCycleIs422(t *testing.T) {
	deps := siteDeps(t)
	deps.Catalog.(*memCatalog).products[5] = siteProduct(5)
	r := newSiteRouter(t, deps)

	rec := serve(t, r, jsonRequest(t, http.MethodPost, "/site/products/5/quotes", map[string]any{
		"billing_cycle": "weekly",
	}))
	requireProblem(t, rec, http.StatusUnprocessableEntity, errs.CodePLTValidationFailed,
		"未定价周期应 422")
	if !strings.Contains(rec.Body.String(), "monthly") {
		t.Fatal("422 的 detail 应列出可选周期，便于客户端纠正")
	}
}

func TestSiteCreateProductQuoteOffSaleIs409(t *testing.T) {
	deps := siteDeps(t)
	p := siteProduct(5)
	p.Status = "off_sale"
	deps.Catalog.(*memCatalog).products[5] = p
	r := newSiteRouter(t, deps)

	rec := serve(t, r, jsonRequest(t, http.MethodPost, "/site/products/5/quotes", map[string]any{}))
	requireProblem(t, rec, http.StatusConflict, errs.CodeCATProductOffSale,
		"下架商品报价应 409（与「不存在」区分）")
}

func TestSiteCreateProductQuoteSoldOutIs409(t *testing.T) {
	deps := siteDeps(t)
	p := siteProduct(5)
	p.Status = "sold_out"
	p.Stock = 0
	deps.Catalog.(*memCatalog).products[5] = p
	r := newSiteRouter(t, deps)

	rec := serve(t, r, jsonRequest(t, http.MethodPost, "/site/products/5/quotes", map[string]any{}))
	requireProblem(t, rec, http.StatusConflict, errs.CodeCATProductOffSale, "售罄商品报价应 409")
	if !strings.Contains(rec.Body.String(), "售罄") {
		t.Fatal("detail 应指出是售罄（与下架区分）")
	}
}

func TestSiteCreateProductQuoteNotFound(t *testing.T) {
	r := newSiteRouter(t, siteDeps(t))
	rec := serve(t, r, jsonRequest(t, http.MethodPost, "/site/products/99/quotes", map[string]any{}))
	requireProblem(t, rec, http.StatusNotFound, errs.CodePLTNotFound, "商品不存在应 404")
}

func TestSiteCreateProductQuoteConfigKeyRejected(t *testing.T) {
	deps := siteDeps(t)
	catalog := deps.Catalog.(*memCatalog)
	catalog.products[5] = siteProduct(5)
	catalog.schemas["cloud_server"] = json.RawMessage(`[{"key":"cpu"},{"key":"memory"}]`)
	r := newSiteRouter(t, deps)

	rec := serve(t, r, jsonRequest(t, http.MethodPost, "/site/products/5/quotes", map[string]any{
		"config": map[string]any{"cpuu": "2"},
	}))
	requireProblem(t, rec, http.StatusUnprocessableEntity, errs.CodePLTValidationFailed,
		"商品未声明的配置键应 422（拼错的键不能按基础价报出去）")
	if !strings.Contains(rec.Body.String(), "cpuu") {
		t.Fatal("422 应定位到具体的配置键")
	}
}

func TestSiteCreateProductQuoteConfigKeyAccepted(t *testing.T) {
	deps := siteDeps(t)
	catalog := deps.Catalog.(*memCatalog)
	catalog.products[5] = siteProduct(5)
	catalog.schemas["cloud_server"] = json.RawMessage(`[{"key":"cpu"}]`)
	r := newSiteRouter(t, deps)

	rec := serve(t, r, jsonRequest(t, http.MethodPost, "/site/products/5/quotes", map[string]any{
		"config": map[string]any{"cpu": "2"},
	}))
	if rec.Code != http.StatusOK {
		t.Fatalf("已声明的配置键应放行，实际 %d（body=%s）", rec.Code, rec.Body.String())
	}
}

func TestSiteCreateProductQuoteRateLimited(t *testing.T) {
	deps := siteDeps(t)
	deps.Catalog.(*memCatalog).products[5] = siteProduct(5)
	deps.Limiter = ratelimit.NewMemoryChecker(ratelimit.NewLimiter(func() time.Time { return fixedNow() }))
	r := newSiteRouter(t, deps)

	// SiteIP 的 Burst 是 60：连打 61 次，最后一次必须 429。
	var last *httptest.ResponseRecorder
	for i := 0; i < 61; i++ {
		last = serve(t, r, jsonRequest(t, http.MethodPost, "/site/products/5/quotes", map[string]any{}))
	}
	requireProblem(t, last, http.StatusTooManyRequests, errs.CodePLTRateLimited, "超限应 429")
	if last.Header().Get("Retry-After") == "" {
		t.Fatal("429 必须带 Retry-After")
	}
}

func TestSiteCreateProductQuoteRepoFailureIs500(t *testing.T) {
	deps := siteDeps(t)
	deps.Catalog.(*memCatalog).getErr = errors.New("db down")
	r := newSiteRouter(t, deps)

	rec := serve(t, r, jsonRequest(t, http.MethodPost, "/site/products/5/quotes", map[string]any{}))
	requireProblem(t, rec, http.StatusInternalServerError, errs.CodePLTInternal, "仓储故障应 500")
}

// ── /site/purchase_context ──────────────────────────────────────────────

func TestSiteGetPurchaseContextSuccess(t *testing.T) {
	deps := siteDeps(t)
	catalog := deps.Catalog.(*memCatalog)
	catalog.products[5] = siteProduct(5)
	catalog.schemas["cloud_server"] = json.RawMessage(`[{"key":"cpu"}]`)
	r := newSiteRouter(t, deps)

	rec := serve(t, r, httptest.NewRequest(
		http.MethodGet, "/site/purchase_context?product_id=5", http.NoBody))
	if rec.Code != http.StatusOK {
		t.Fatalf("应 200，实际 %d（body=%s）", rec.Code, rec.Body.String())
	}
	ctx := decodeExtraData[purchaseContextDTO](t, rec)
	if ctx.Authenticated {
		t.Fatal("公开端点不得报告已登录（它根本不读 claims）")
	}
	if ctx.ProductID != "5" || ctx.DefaultCycle != "monthly" {
		t.Fatalf("购买上下文不正确: %+v", ctx)
	}
	if len(ctx.ConfigSchema) == 0 {
		t.Fatal("config_schema 必须非空（无 schema 时应为 {}）")
	}
	if ctx.Limits == nil || ctx.Limits.MaxQuantityPerOrder != 1 {
		t.Fatalf("实例型商品单次上限应为 1: %+v", ctx.Limits)
	}
}

func TestSiteGetPurchaseContextMissingProductID(t *testing.T) {
	r := newSiteRouter(t, siteDeps(t))
	rec := serve(t, r, httptest.NewRequest(http.MethodGet, "/site/purchase_context", http.NoBody))
	requireProblem(t, rec, http.StatusUnprocessableEntity, errs.CodePLTValidationFailed,
		"缺 product_id 应 422")
}

func TestSiteGetPurchaseContextNotFound(t *testing.T) {
	r := newSiteRouter(t, siteDeps(t))
	rec := serve(t, r, httptest.NewRequest(
		http.MethodGet, "/site/purchase_context?product_id=99", http.NoBody))
	requireProblem(t, rec, http.StatusNotFound, errs.CodePLTNotFound, "商品不存在应 404")
}

func TestSiteGetPurchaseContextSchemaFailureIs500(t *testing.T) {
	deps := siteDeps(t)
	catalog := deps.Catalog.(*memCatalog)
	catalog.products[5] = siteProduct(5)
	catalog.schemaErr = errors.New("db down")
	r := newSiteRouter(t, deps)

	rec := serve(t, r, httptest.NewRequest(
		http.MethodGet, "/site/purchase_context?product_id=5", http.NoBody))
	requireProblem(t, rec, http.StatusInternalServerError, errs.CodePLTInternal, "schema 读失败应 500")
}

// ── /site/sms_packages ──────────────────────────────────────────────────

// TestSiteListSmsPackagesSuccess 成功路径：字段集与契约逐字对应。
func TestSiteListSmsPackagesSuccess(t *testing.T) {
	r := newSmsPackageRouter(t, &memSmsPacks{skus: []SiteSmsPackageSKU{
		{ID: 31, Name: "1000 条包", Messages: 1000, PriceCents: 9900, ValidityDays: 365, Enabled: true},
		{ID: 32, Name: "5000 条包", Messages: 5000, PriceCents: 45000, ValidityDays: 365, Enabled: true},
	}})

	rec := serve(t, r, httptest.NewRequest(http.MethodGet, "/site/sms_packages", http.NoBody))
	if rec.Code != http.StatusOK {
		t.Fatalf("应 200，实际 %d（body=%s）", rec.Code, rec.Body.String())
	}
	items := decodeExtraData[[]smsPackageSKUDTO](t, rec)
	if len(items) != 2 {
		t.Fatalf("应返回 2 个规格，实际 %d（body=%s）", len(items), rec.Body.String())
	}
	first := items[0]
	// ID 对外恒为十进制字符串：前端不得收到数字（超过 2^53 会静默失真）。
	if first.ID != "31" {
		t.Fatalf("id 必须是字符串 \"31\"，实际 %q", first.ID)
	}
	if first.Name != "1000 条包" || first.Messages != 1000 ||
		first.PriceCents != 9900 || first.ValidityDays != 365 || !first.Enabled {
		t.Fatalf("字段映射不正确: %+v", first)
	}
}

// TestSiteListSmsPackagesEmptyIsEmptyArray 空货架必须是 `data: []` 而不是 null。
func TestSiteListSmsPackagesEmptyIsEmptyArray(t *testing.T) {
	r := newSmsPackageRouter(t, &memSmsPacks{})

	rec := serve(t, r, httptest.NewRequest(http.MethodGet, "/site/sms_packages", http.NoBody))
	if rec.Code != http.StatusOK {
		t.Fatalf("空货架应 200，实际 %d", rec.Code)
	}
	body := rec.Body.String()
	if strings.Contains(body, `"data":null`) {
		t.Fatalf("空货架必须输出 []，不得输出 null: %s", body)
	}
	items := decodeExtraData[[]smsPackageSKUDTO](t, rec)
	if len(items) != 0 {
		t.Fatalf("应返回空数组，实际 %+v", items)
	}
}

// TestSiteListSmsPackagesHidesDisabledSKU 出口处再过滤一次未上架项。
//
// 仓储契约要求只返回上架项；真出现未上架项说明实现违约。此时**绝不能让
// 官网看到隐藏货架的价格**——这条防线在 handler 出口，不依赖适配器自觉。
func TestSiteListSmsPackagesHidesDisabledSKU(t *testing.T) {
	r := newSmsPackageRouter(t, &memSmsPacks{skus: []SiteSmsPackageSKU{
		{ID: 31, Name: "在售", Messages: 100, PriceCents: 1000, ValidityDays: 30, Enabled: true},
		{ID: 32, Name: "已下架", Messages: 200, PriceCents: 2000, ValidityDays: 30, Enabled: false},
	}})

	rec := serve(t, r, httptest.NewRequest(http.MethodGet, "/site/sms_packages", http.NoBody))
	items := decodeExtraData[[]smsPackageSKUDTO](t, rec)
	if len(items) != 1 || items[0].ID != "31" {
		t.Fatalf("未上架规格必须被过滤掉，实际 %+v", items)
	}
	if strings.Contains(rec.Body.String(), "已下架") {
		t.Fatalf("未上架规格的名称/价格不得出现在响应里: %s", rec.Body.String())
	}
}

// TestSiteListSmsPackagesRepoFailureIs500 仓储故障 → 500，且不泄露内部原文。
func TestSiteListSmsPackagesRepoFailureIs500(t *testing.T) {
	r := newSmsPackageRouter(t, &memSmsPacks{err: errors.New("boom: 内部细节不可外泄")})

	rec := serve(t, r, httptest.NewRequest(http.MethodGet, "/site/sms_packages", http.NoBody))
	requireProblem(t, rec, http.StatusInternalServerError, errs.CodePLTInternal, "仓储故障应 500")
	if strings.Contains(rec.Body.String(), "boom") {
		t.Fatal("内部错误原文不得出现在响应体里")
	}
}

// TestNewSiteSmsPackageHandlerRejectsNilRepo 漏注入货架依赖必须 fail-closed。
func TestNewSiteSmsPackageHandlerRejectsNilRepo(t *testing.T) {
	if _, err := NewSiteSmsPackageHandler(nil); err == nil {
		t.Fatal("SiteSmsPackageReader 为 nil 时必须拒绝构造")
	}
}

// TestSmsPackagesNotInMountSite 短信货架**不得**出现在 MountSite 里。
//
// `cmd/api/routes.go` 的 `verifyRouteTable` 在装配期双向核对：已注册但不在
// `apiRoutes` 表里的路由会让服务启动即 panic。本批不得改 routes.go，因此
// 货架走独立挂载点 `MountSiteSmsPackages`（见其注释）。协调者接线时若误把
// 它并回去，这条用例会先红——比生产启动 panic 便宜得多。
func TestSmsPackagesNotInMountSite(t *testing.T) {
	h, err := NewSiteHandler(siteDeps(t))
	if err != nil {
		t.Fatalf("构造 SiteHandler 失败: %v", err)
	}
	r := chi.NewRouter()
	h.MountSite(r)

	rec := serve(t, r, httptest.NewRequest(http.MethodGet, "/site/sms_packages", http.NoBody))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("MountSite 不得注册 /site/sms_packages（会触发 verifyRouteTable panic），实际 %d",
			rec.Code)
	}
}

// TestMountSiteRoutesAreStable 钉住 MountSite 的路径清单，防止无意改动漂移。
//
// MountSite 里**只能**放已经出现在 `apiRoutes` 表中的路由：多一行会让
// `verifyRouteTable` 在装配期 panic（实测复现）。stock / quotes 与 sms 货架
// 因此各走独立挂载点（`MountSiteProductCommerce` / `MountSiteSmsPackages`）。
func TestMountSiteRoutesAreStable(t *testing.T) {
	h, err := NewSiteHandler(siteDeps(t))
	if err != nil {
		t.Fatalf("构造 SiteHandler 失败: %v", err)
	}
	r := chi.NewRouter()
	h.MountSite(r)

	want := map[string]bool{
		"GET /site/config":                   true,
		"GET /site/home":                     true,
		"GET /site/purchase_context":         true,
		"GET /site/seo/landing_pages/{slug}": true,
	}
	got := map[string]bool{}
	if err := chi.Walk(r, func(method, route string, _ http.Handler,
		_ ...func(http.Handler) http.Handler) error {
		got[method+" "+route] = true
		return nil
	}); err != nil {
		t.Fatalf("chi.Walk: %v", err)
	}
	for key := range want {
		if !got[key] {
			t.Errorf("MountSite 缺少路由 %s", key)
		}
	}
	for key := range got {
		if !want[key] {
			t.Errorf("MountSite 多出路由 %s（未进 apiRoutes 表的路由会让装配期 panic）", key)
		}
	}
}

// TestMountSiteProductCommerceIsSeparate stock / quotes 必须走独立挂载点。
//
// 这两条 handler 已实现并有四类测试，但 `apiRoutes` 表里还没有它们。
// 一旦被并回 `MountSite`，生产装配会 panic（见 MountSite 注释）。
// 而且 `api/openapi.yaml` 里它们仍是 `x-implemented: false`，spectest
// 也会因此变红——两条门禁一起把「接线遗漏」拦在启动前。
func TestMountSiteProductCommerceIsSeparate(t *testing.T) {
	h, err := NewSiteHandler(siteDeps(t))
	if err != nil {
		t.Fatalf("构造 SiteHandler 失败: %v", err)
	}

	// 用 chi.Walk 看「注册了哪些路由」而不是看响应码：handler 自身也会对
	// 不存在的商品回 404，用状态码区分不了「没注册」与「商品不存在」。
	routesOf := func(mount func(chi.Router)) map[string]bool {
		r := chi.NewRouter()
		mount(r)
		got := map[string]bool{}
		if werr := chi.Walk(r, func(method, route string, _ http.Handler,
			_ ...func(http.Handler) http.Handler) error {
			got[method+" "+route] = true
			return nil
		}); werr != nil {
			t.Fatalf("chi.Walk: %v", werr)
		}
		return got
	}

	onlySite := routesOf(h.MountSite)
	for _, key := range []string{
		"GET /site/products/{id}/stock",
		"POST /site/products/{id}/quotes",
	} {
		if onlySite[key] {
			t.Fatalf("MountSite 不得注册 %s（会触发 verifyRouteTable panic）", key)
		}
	}

	commerce := routesOf(h.MountSiteProductCommerce)
	for _, key := range []string{
		"GET /site/products/{id}/stock",
		"POST /site/products/{id}/quotes",
	} {
		if !commerce[key] {
			t.Fatalf("MountSiteProductCommerce 必须注册 %s", key)
		}
	}
}

// ── 公开端点不得读 claims ───────────────────────────────────────────────

// TestSiteHandlersDoNotReadClaims 锁定 /site/* 的匿名可读边界。
func TestSiteHandlersDoNotReadClaims(t *testing.T) {
	deps := siteDeps(t)
	catalog := deps.Catalog.(*memCatalog)
	catalog.products[5] = siteProduct(5)
	calls := 0
	deps.ClaimsFrom = func(context.Context) (*authz.Claims, bool) {
		calls++
		return nil, false
	}
	h, err := NewSiteHandler(deps)
	if err != nil {
		t.Fatalf("构造 SiteHandler 失败: %v", err)
	}
	r := chi.NewRouter()
	h.MountSite(r)
	h.MountSiteProductCommerce(r)
	// 货架是独立 handler；它是 `security: []` 的公开端点，匿名边界必须一并覆盖。
	packs, perr := NewSiteSmsPackageHandler(&memSmsPacks{})
	if perr != nil {
		t.Fatalf("构造 SiteSmsPackageHandler 失败: %v", perr)
	}
	packs.MountSiteSmsPackages(r)

	targets := []struct{ method, path string }{
		{http.MethodGet, "/site/config"},
		{http.MethodGet, "/site/home"},
		{http.MethodGet, "/site/seo/landing_pages/usa"},
		{http.MethodGet, "/site/products/5/stock"},
		{http.MethodGet, "/site/purchase_context?product_id=5"},
		{http.MethodGet, "/site/sms_packages"},
	}
	for _, target := range targets {
		rec := serve(t, r, httptest.NewRequest(target.method, target.path, http.NoBody))
		if rec.Code != http.StatusOK {
			t.Fatalf("%s 匿名应可读，实际 %d（body=%s）", target.path, rec.Code, rec.Body.String())
		}
	}
	rec := serve(t, r, jsonRequest(t, http.MethodPost, "/site/products/5/quotes", map[string]any{}))
	if rec.Code != http.StatusOK {
		t.Fatalf("报价端点匿名应可读，实际 %d（body=%s）", rec.Code, rec.Body.String())
	}
	if calls != 0 {
		t.Fatalf("/site/* 不得读取 claims，实际调用 %d 次", calls)
	}
}

// ── /admin/site/hero ────────────────────────────────────────────────────

func TestAdminGetSiteHeroRequiresAdmin(t *testing.T) {
	r := newSiteRouter(t, siteDeps(t))

	rec := serve(t, r, httptest.NewRequest(http.MethodGet, "/admin/site/hero", http.NoBody))
	requireProblem(t, rec, http.StatusUnauthorized, errs.CodeIDNUnauthenticated, "缺 claims 应 401")
}

func TestAdminGetSiteHeroRejectsClientToken(t *testing.T) {
	r := newSiteRouter(t, siteDeps(t))
	req := withClaims(httptest.NewRequest(http.MethodGet, "/admin/site/hero", http.NoBody),
		&authz.Claims{Subject: "7", Type: authz.TypClient})

	rec := serve(t, r, req)
	requireProblem(t, rec, http.StatusForbidden, errs.CodeIDNForbidden, "client 令牌应 403")
}

func TestAdminGetSiteHeroReturnsDefaults(t *testing.T) {
	r := newSiteRouter(t, siteDeps(t))
	rec := serve(t, r, adminRequest(http.MethodGet, "/admin/site/hero"))
	if rec.Code != http.StatusOK {
		t.Fatalf("应 200，实际 %d", rec.Code)
	}
	hero := decodeExtraData[homeHeroDTO](t, rec)
	if hero.Title == "" || len(hero.Slides) == 0 {
		t.Fatalf("管理端必须看到生效值（含默认值）: %+v", hero)
	}
}

func TestAdminGetSiteHeroRepoFailureIs500(t *testing.T) {
	deps := siteDeps(t)
	deps.Settings.(*memSettings).listErr = errors.New("db down")
	r := newSiteRouter(t, deps)

	rec := serve(t, r, adminRequest(http.MethodGet, "/admin/site/hero"))
	requireProblem(t, rec, http.StatusInternalServerError, errs.CodePLTInternal, "读失败应 500")
}

func TestAdminUpdateSiteHeroSuccess(t *testing.T) {
	deps := siteDeps(t)
	settings := deps.Settings.(*memSettings)
	r := newSiteRouter(t, deps)

	body := map[string]any{
		"title":    "新标题",
		"subtitle": "新副标题",
		"cta_text": "去购买",
		"cta_url":  "/products",
		"slides": []map[string]any{
			{"image_url": "/branding/a.svg", "title": "A", "link": "/products"},
		},
	}
	rec := serve(t, r, withClaims(jsonRequest(t, http.MethodPut, "/admin/site/hero", body),
		adminClaims(testAdminSubject)))
	if rec.Code != http.StatusOK {
		t.Fatalf("应 200，实际 %d（body=%s）", rec.Code, rec.Body.String())
	}
	hero := decodeExtraData[homeHeroDTO](t, rec)
	if hero.Title != "新标题" || len(hero.Slides) != 1 {
		t.Fatalf("响应应为保存后的 Hero: %+v", hero)
	}
	stored := settings.upserts[siteSettingGroupHero][siteHeroItemKey]
	if stored == "" {
		t.Fatal("必须写入 home_hero.hero 键")
	}
	var decoded homeHeroDTO
	if err := json.Unmarshal([]byte(stored), &decoded); err != nil {
		t.Fatalf("落库值必须是合法 JSON: %v", err)
	}
	if decoded.Title != "新标题" {
		t.Fatalf("落库标题不正确: %q", decoded.Title)
	}
}

func TestAdminUpdateSiteHeroRejectsBadURL(t *testing.T) {
	r := newSiteRouter(t, siteDeps(t))
	body := map[string]any{
		"title":    "t",
		"subtitle": "s",
		"cta_url":  "javascript:alert(1)",
		"slides":   []map[string]any{},
	}
	rec := serve(t, r, withClaims(jsonRequest(t, http.MethodPut, "/admin/site/hero", body),
		adminClaims(testAdminSubject)))
	requireProblem(t, rec, http.StatusUnprocessableEntity, errs.CodePLTValidationFailed,
		"可执行协议 URL 必须被拒（XSS 载体）")
}

func TestAdminUpdateSiteHeroRequiresTitle(t *testing.T) {
	r := newSiteRouter(t, siteDeps(t))
	rec := serve(t, r, withClaims(jsonRequest(t, http.MethodPut, "/admin/site/hero", map[string]any{
		"title":    "",
		"subtitle": "s",
	}), adminClaims(testAdminSubject)))
	requireProblem(t, rec, http.StatusUnprocessableEntity, errs.CodePLTValidationFailed, "空标题应 422")
}

func TestAdminUpdateSiteHeroRejectsBadSubject(t *testing.T) {
	r := newSiteRouter(t, siteDeps(t))
	body := map[string]any{"title": "t", "subtitle": "s", "slides": []map[string]any{}}
	rec := serve(t, r, withClaims(jsonRequest(t, http.MethodPut, "/admin/site/hero", body),
		adminClaims("not-a-number")))
	requireProblem(t, rec, http.StatusForbidden, errs.CodeIDNForbidden, "主体非法应 403")
}

func TestAdminUpdateSiteHeroWriteFailureIs500(t *testing.T) {
	deps := siteDeps(t)
	deps.Settings.(*memSettings).upsertErr = errors.New("db down")
	r := newSiteRouter(t, deps)

	body := map[string]any{"title": "t", "subtitle": "s", "slides": []map[string]any{}}
	rec := serve(t, r, withClaims(jsonRequest(t, http.MethodPut, "/admin/site/hero", body),
		adminClaims(testAdminSubject)))
	requireProblem(t, rec, http.StatusInternalServerError, errs.CodePLTInternal, "写失败应 500")
}

func TestAdminUpdateSiteHeroSettingsMissingIs500(t *testing.T) {
	deps := siteDeps(t)
	deps.Settings.(*memSettings).upsertErr = ErrSiteSettingsUnavailable
	r := newSiteRouter(t, deps)

	body := map[string]any{"title": "t", "subtitle": "s", "slides": []map[string]any{}}
	rec := serve(t, r, withClaims(jsonRequest(t, http.MethodPut, "/admin/site/hero", body),
		adminClaims(testAdminSubject)))
	requireProblem(t, rec, http.StatusInternalServerError, errs.CodePLTInternal,
		"写路径不得降级为「假装成功」")
}

// ── 纯函数 ──────────────────────────────────────────────────────────────

func TestPurchaseMaxQuantity(t *testing.T) {
	cases := []struct {
		name    string
		product *SiteProduct
		want    int32
	}{
		{"recurring 只能买一个", &SiteProduct{BillingMode: "recurring"}, recurringMaxQuantity},
		{"one_time 允许 1..10", &SiteProduct{BillingMode: "one_time"}, maxQuoteQuantity},
		{"usage 按 recurring 从严", &SiteProduct{BillingMode: "usage"}, recurringMaxQuantity},
		{"未登记类型按 recurring 从严", nil, recurringMaxQuantity},
	}
	for _, tc := range cases {
		if got := purchaseMaxQuantity(tc.product); got != tc.want {
			t.Fatalf("%s：期望 %d，实际 %d", tc.name, tc.want, got)
		}
	}
}

func TestResolveQuoteCycle(t *testing.T) {
	p := siteProduct(1)
	if cycle, err := resolveQuoteCycle("", p); err != nil || cycle != "monthly" {
		t.Fatalf("空周期应回落 monthly，得到 %q（err=%v）", cycle, err)
	}
	if _, err := resolveQuoteCycle("weekly", p); err == nil {
		t.Fatal("未定价周期必须报错")
	}
	empty := &SiteProduct{PricingCents: map[string]int64{}}
	if _, err := resolveQuoteCycle("", empty); err == nil {
		t.Fatal("一个周期都没定价时必须报错")
	}
}

func TestAttributeSchemaKeys(t *testing.T) {
	keys := attributeSchemaKeys(json.RawMessage(`[{"key":"cpu"},{"key":""},{"other":1}]`))
	if len(keys) != 1 || !keys["cpu"] {
		t.Fatalf("应只取出非空 key，实际 %+v", keys)
	}
	if got := attributeSchemaKeys(json.RawMessage(`{bad`)); len(got) != 0 {
		t.Fatalf("非法 JSON 必须返回空集（fail-closed），实际 %+v", got)
	}
}

func TestMatchesETag(t *testing.T) {
	cases := []struct {
		header, etag string
		want         bool
	}{
		{"", `W/"abc"`, false},
		{`W/"abc"`, `W/"abc"`, true},
		{`W/"x", W/"abc"`, `W/"abc"`, true},
		{"*", `W/"abc"`, true},
		{`W/"other"`, `W/"abc"`, false},
	}
	for _, tc := range cases {
		if got := matchesETag(tc.header, tc.etag); got != tc.want {
			t.Fatalf("matchesETag(%q,%q)=%v，期望 %v", tc.header, tc.etag, got, tc.want)
		}
	}
}

func TestNewSiteHandlerFailClosed(t *testing.T) {
	cases := map[string]SiteDeps{
		"缺 Articles": {Settings: newMemSettings(), Catalog: newMemCatalog(), Limiter: ratelimit.NewMemoryChecker(ratelimit.NewLimiter(nil))},
		"缺 Settings": {Articles: mustArticleService(t, newMemArticles(), &memCategories{}), Catalog: newMemCatalog(), Limiter: ratelimit.NewMemoryChecker(ratelimit.NewLimiter(nil))},
		"缺 Catalog":  {Articles: mustArticleService(t, newMemArticles(), &memCategories{}), Settings: newMemSettings(), Limiter: ratelimit.NewMemoryChecker(ratelimit.NewLimiter(nil))},
		"缺 Limiter":  {Articles: mustArticleService(t, newMemArticles(), &memCategories{}), Settings: newMemSettings(), Catalog: newMemCatalog()},
	}
	for name, deps := range cases {
		if _, err := NewSiteHandler(deps); err == nil {
			t.Fatalf("%s：构造器必须 fail-closed", name)
		}
	}
}

// ptrTime 返回时间指针（测试用）。
func ptrTime(t time.Time) *time.Time { return &t }
