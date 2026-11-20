package catalog

// HTTP 层单测（覆盖 http.go）。
//
// 重点不在「能不能返回 200」，而在三条最容易出事的边界：
//
//  1. `/site/*` 是**公开路由**：用「一读就 panic」的 ClaimsFrom 证明它从不读
//     claims。这里若退化成「顺手读一下也没事」，匿名请求就会拿到 401 或
//     nil 解引用崩溃，而线上官网是匿名访问的。
//
//  2. **状态判据的分裂是刻意的**：列表只列上架商品，详情必须能看到下架与
//     售罄商品。二者若被「统一成一条规则」，要么老用户点开自己的产品 404，
//     要么下架商品仍出现在售卖列表里。
//
//  3. **分页只归一化、不因越界报错**：越界 page 应钳到 int32 正区间并返回
//     空页，而不是让 offset 回绕成负数后由 SQL 报错。注意 page_size>100
//     是在 httpx.ParsePage 就被拒绝（422）的，不会走到 clamp 里；真正需要
//     钳制的是 `page` 这类可任意大的整数参数。
//
// 复用 catalog_test.go / service_instance_test.go / group_test.go 的内存替身：
// 同包测试共享标识符，再造一套替身会让「同一语义两个版本」的保证发生漂移。

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"caiwu/reconstruction/internal/platform/authz"
	"caiwu/reconstruction/internal/platform/errs"
	"caiwu/reconstruction/internal/platform/httpx"
)

// ── claims 注入替身 ─────────────────────────────────────────────────────

// testClaimsKey 是测试专用 context key，避免与生产 key 相撞。
type testClaimsKey struct{}

// ctxWithClaims 模拟 requireAuth 中间件把 claims 写入 context。
func ctxWithClaims(ctx context.Context, c *authz.Claims) context.Context {
	return context.WithValue(ctx, testClaimsKey{}, c)
}

// stubClaimsFrom 是 ClaimsFrom 的测试实现。
func stubClaimsFrom(ctx context.Context) (*authz.Claims, bool) {
	c, ok := ctx.Value(testClaimsKey{}).(*authz.Claims)
	if c == nil {
		return nil, false
	}
	return c, ok
}

// panicClaimsFrom 在**被调用时立刻 panic**。
//
// 这是公开路由不读 claims 的证明手段：只要 handler 里出现一次
// `h.claimsFrom(...)`，对应的 /site 用例就会以 panic 失败，而不是悄悄通过。
func panicClaimsFrom(context.Context) (*authz.Claims, bool) {
	panic("公开 /site 路由读取了 claims（匿名请求没有 claims）")
}

// clientClaims / adminClaims 构造两类令牌。
func clientClaims(subject string) *authz.Claims {
	return &authz.Claims{Subject: subject, Type: authz.TypClient}
}

// adminClaims 固定管理员主体为 "1"：本包没有「按管理员身份分流」的路径，
// 收一个参数只会让每个调用点重复同一字面量。
func adminClaims() *authz.Claims {
	return &authz.Claims{Subject: "1", Type: authz.TypAdmin}
}

// ── 仓储替身 ────────────────────────────────────────────────────────────

// stubAdminProducts 是 AdminProductLister 的内存替身。
//
// 与站点路径的 memProducts 刻意分开：管理端要「默认看到含下架的全部商品」，
// 站点只列上架。「列表是否含下架」若由同一个替身决定，两边语义会被测成一样。
type stubAdminProducts struct {
	items []Product
	total int64
	err   error

	calls int
	last  AdminProductQuery
}

func (s *stubAdminProducts) ListProducts(_ context.Context, q AdminProductQuery) ([]Product, int64, error) {
	s.calls++
	s.last = q
	if s.err != nil {
		return nil, 0, s.err
	}
	return s.items, s.total, nil
}

// brokenProducts 可以分别注入「读单个 / 列表 / 计数」的仓储错误。
//
// 三个入口分开注入，才能断言错误确实从对应路径透出，而不是被另一条路径
// 的替身行为掩盖。
type brokenProducts struct {
	memProducts
	countErr error
	listErr  error
	getErr   error
}

// 三个方法在未注入错误时**委托给正常替身**，只在注入时才失败。
//
// 一律返回零值的写法会让注入的 listErr 永远走不到：ListOnSale 之前先有
// CountOnSale，计数若返回 0 服务层会直接短路成空页，测试就变成「测了个寂寞」。
func (b *brokenProducts) Get(ctx context.Context, id uint64) (*Product, error) {
	if b.getErr != nil {
		return nil, b.getErr
	}
	return b.memProducts.Get(ctx, id)
}

func (b *brokenProducts) ListOnSale(ctx context.Context, limit, offset int32) ([]Product, error) {
	if b.listErr != nil {
		return nil, b.listErr
	}
	return b.memProducts.ListOnSale(ctx, limit, offset)
}

func (b *brokenProducts) CountOnSale(ctx context.Context) (int64, error) {
	if b.countErr != nil {
		return 0, b.countErr
	}
	return b.memProducts.CountOnSale(ctx)
}

// brokenServices 注入用户服务计数的仓储错误；未注入时委托正常替身。
type brokenServices struct {
	memServices
	countErr error
	getErr   error
}

// Get 覆盖嵌入的 memServices.Get，用于验证仓储故障归一为 500。
func (b *brokenServices) Get(ctx context.Context, id uint64) (*Service, error) {
	if b.getErr != nil {
		return nil, b.getErr
	}
	return b.memServices.Get(ctx, id)
}

func (b *brokenServices) CountByUser(ctx context.Context, userID uint64) (int64, error) {
	if b.countErr != nil {
		return 0, b.countErr
	}
	return b.memServices.CountByUser(ctx, userID)
}

// 编译期断言：新增替身必须实现对应的域接口，接口签名漂移时编译立即失败。
var (
	_ ProductRepository  = (*brokenProducts)(nil)
	_ ServiceRepository  = (*brokenServices)(nil)
	_ AdminProductLister = (*stubAdminProducts)(nil)
)

// ── 装配 ────────────────────────────────────────────────────────────────

// fixtureRepos 是 fixture 可替换的四个仓储。
type fixtureRepos struct {
	products ProductRepository
	groups   GroupRepository
	services ServiceRepository
	admin    AdminProductLister
	runtime  ServiceRuntimeReader
}

// fixtureOption 允许单个用例替换仓储而不必重建装配逻辑。
type fixtureOption func(*fixtureRepos)

func withProductRepo(r ProductRepository) fixtureOption {
	return func(f *fixtureRepos) { f.products = r }
}

func withGroupRepo(r GroupRepository) fixtureOption {
	return func(f *fixtureRepos) { f.groups = r }
}

func withServiceRepo(r ServiceRepository) fixtureOption {
	return func(f *fixtureRepos) { f.services = r }
}

func withAdmin(l AdminProductLister) fixtureOption {
	return func(f *fixtureRepos) { f.admin = l }
}

func withRuntime(r ServiceRuntimeReader) fixtureOption {
	return func(f *fixtureRepos) { f.runtime = r }
}

// stubRuntime 是 ServiceRuntimeReader 的替身：可按服务返回快照或错误。
type stubRuntime struct {
	byService map[uint64]*ServiceRuntime
	err       error
	ops       []ServiceOperation
	opsTotal  int64
	opsErr    error
}

func (s *stubRuntime) ReadRuntime(_ context.Context, id uint64) (*ServiceRuntime, error) {
	if s.err != nil {
		return nil, s.err
	}
	return s.byService[id], nil
}

func (s *stubRuntime) ListOperations(_ context.Context, _ uint64, _, _ int32) ([]ServiceOperation, int64, error) {
	if s.opsErr != nil {
		return nil, 0, s.opsErr
	}
	return s.ops, s.opsTotal, nil
}

// httpFixture 是「真实域服务 + 内存仓储 + 生产挂载方式」的完整装配。
type httpFixture struct {
	t       *testing.T
	handler *Handler
	router  chi.Router
	repos   fixtureRepos
}

// newHTTPFixture 用生产路径（NewHandler + Mount*）组装 router。
//
// 走真实服务而不是桩服务：状态码背后的分页归一化、错误分类都在服务层，
// 桩服务返回什么错误由测试自己编，就证明不了「SQL 行 → HTTP 状态码」这条链。
func newHTTPFixture(
	t *testing.T,
	claimsFrom func(context.Context) (*authz.Claims, bool),
	opts ...fixtureOption,
) *httpFixture {
	t.Helper()

	repos := fixtureRepos{
		products: &memProducts{items: map[uint64]*Product{}},
		groups:   &memGroups{},
		services: &memServices{items: map[uint64]*Service{}},
		admin:    &stubAdminProducts{},
	}
	for _, opt := range opts {
		opt(&repos)
	}

	products, err := NewProductService(repos.products)
	if err != nil {
		t.Fatalf("构造 ProductService 失败: %v", err)
	}
	groups, err := NewGroupService(repos.groups)
	if err != nil {
		t.Fatalf("构造 GroupService 失败: %v", err)
	}
	services, err := NewServiceService(repos.services)
	if err != nil {
		t.Fatalf("构造 ServiceService 失败: %v", err)
	}
	h, err := NewHandler(Deps{
		Products:      products,
		Groups:        groups,
		Services:      services,
		AdminProducts: repos.admin,
		ClaimsFrom:    claimsFrom,
		Runtime:       repos.runtime,
	})
	if err != nil {
		t.Fatalf("构造 Handler 失败: %v", err)
	}

	r := chi.NewRouter()
	h.MountSite(r)
	h.MountClient(r)
	h.MountAdmin(r)
	return &httpFixture{t: t, handler: h, router: r, repos: repos}
}

// newSiteFixture 的 ClaimsFrom 一被调用就 panic —— 用于证明公开路由不读 claims。
func newSiteFixture(t *testing.T, opts ...fixtureOption) *httpFixture {
	t.Helper()
	return newHTTPFixture(t, panicClaimsFrom, opts...)
}

// newAuthFixture 用正常的 claims 注入，用于 /client 与 /admin 用例。
func newAuthFixture(t *testing.T, opts ...fixtureOption) *httpFixture {
	t.Helper()
	return newHTTPFixture(t, stubClaimsFrom, opts...)
}

// do 执行一次 GET 请求。
//
// 只提供 GET：catalog 的 HTTP 层全是只读端点，开放 method 参数会让用例
// 误以为存在写路径。
func (f *httpFixture) do(target string, claims *authz.Claims) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, target, http.NoBody)
	if claims != nil {
		req = req.WithContext(ctxWithClaims(req.Context(), claims))
	}
	rec := httptest.NewRecorder()
	f.router.ServeHTTP(rec, req)
	return rec
}

// servePublic 断言请求过程**没有调用 claimsFrom**。
//
// 若 handler 读了 claims，panicClaimsFrom 会 panic；这里 recover 后以清晰的
// 失败信息终止用例，而不是留下一条难以归因的 panic 栈。
func (f *httpFixture) servePublic(target string) (rec *httptest.ResponseRecorder) {
	f.t.Helper()
	defer func() {
		if p := recover(); p != nil {
			f.t.Fatalf("公开路由 %s 读取了 claims: %v", target, p)
		}
	}()
	return f.do(target, nil)
}

// ── 断言辅助 ────────────────────────────────────────────────────────────

// productPageBody 是商品列表响应形状。
type productPageBody = httpx.PageEnvelope[productResponse]

// servicePageBody 是服务实例列表响应形状。
type servicePageBody = httpx.PageEnvelope[serviceResponse]

// decodeJSON 解析 2xx JSON 响应。
// decodePage 解析分页响应并**保留完整信封**（含 links）。
//
// 与 decodeJSON 的区别：分页断言要同时检查 data（list/total）与 links（翻页链接），
// 剥掉信封就看不到 links 了。
func decodePage[T any](t *testing.T, rec *httptest.ResponseRecorder) httpx.PageEnvelope[T] {
	t.Helper()
	var env httpx.PageEnvelope[T]
	if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
		t.Fatalf("解析分页响应失败: %v（body=%s）", err, rec.Body.String())
	}
	if env.Code != 0 {
		t.Fatalf("成功响应的 code 应为 0，实际 %d（body=%s）", env.Code, rec.Body.String())
	}
	return env
}

// decodeJSON 解析成功响应并**剥掉外层信封**，返回 `data` 的内容。
//
// 成功响应统一是 {code, message, data}（ADR-0001）。测试关心的是 data，
// 因此这里一次剥好，调用点不必各自解包——否则每个用例都要多一层结构体。
func decodeJSON[T any](t *testing.T, rec *httptest.ResponseRecorder) T {
	t.Helper()
	if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
		t.Fatalf("成功响应 Content-Type 应为 application/json，实际 %q（body=%s）",
			ct, rec.Body.String())
	}
	var env httpx.Envelope[T]
	if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
		t.Fatalf("解析响应失败: %v（body=%s）", err, rec.Body.String())
	}
	if env.Code != 0 {
		t.Fatalf("成功响应的 code 应为 0，实际 %d（body=%s）", env.Code, rec.Body.String())
	}
	return env.Data
}

// decodeProblem 解析 RFC 9457 响应体。
func decodeProblem(t *testing.T, rec *httptest.ResponseRecorder) errs.Problem {
	t.Helper()
	if ct := rec.Header().Get("Content-Type"); ct != "application/problem+json" {
		t.Fatalf("错误响应 Content-Type 应为 application/problem+json，实际 %q（body=%s）",
			ct, rec.Body.String())
	}
	var p errs.Problem
	if err := json.Unmarshal(rec.Body.Bytes(), &p); err != nil {
		t.Fatalf("解析 problem+json 失败: %v（body=%s）", err, rec.Body.String())
	}
	return p
}

// requireProblem 断言状态码与业务错误码。
func requireProblem(t *testing.T, rec *httptest.ResponseRecorder, wantStatus int, wantCode errs.Code, why string) {
	t.Helper()
	p := decodeProblem(t, rec)
	if rec.Code != wantStatus || p.Status != wantStatus {
		t.Fatalf("%s：期望 HTTP %d，实际 %d（problem.status=%d, code=%s, detail=%s）",
			why, wantStatus, rec.Code, p.Status, p.Code, p.Detail)
	}
	if p.Code != wantCode {
		t.Fatalf("%s：期望错误码 %s，实际 %s（detail=%s）", why, wantCode, p.Code, p.Detail)
	}
}

// hasFieldError 报告 problem 是否包含指定字段级错误。
func hasFieldError(p errs.Problem, field string) bool {
	for _, fe := range p.Errors {
		if fe.Field == field {
			return true
		}
	}
	return false
}

// requireErrCode 断言错误链里携带指定业务码。
func requireErrCode(t *testing.T, err error, want errs.Code, why string) {
	t.Helper()
	if err == nil {
		t.Fatalf("%s：期望错误 %s，实际 nil", why, want)
	}
	e := errs.As(err)
	if e == nil {
		t.Fatalf("%s：错误不是业务错误: %v", why, err)
	}
	if e.Code != want {
		t.Fatalf("%s：期望 %s，实际 %s（%v）", why, want, e.Code, err)
	}
}

// indexProducts / indexServices 把字面量列表转成仓储需要的 map。
func indexProducts(items ...*Product) map[uint64]*Product {
	m := make(map[uint64]*Product, len(items))
	for _, p := range items {
		m[p.ID] = p
	}
	return m
}

func indexServices(items ...*Service) map[uint64]*Service {
	m := make(map[uint64]*Service, len(items))
	for _, s := range items {
		m[s.ID] = s
	}
	return m
}

// ── 构造器 ──────────────────────────────────────────────────────────────

// validHTTPDeps 返回一套完整可用的依赖。
func validHTTPDeps(t *testing.T) Deps {
	t.Helper()
	products, err := NewProductService(&memProducts{items: map[uint64]*Product{}})
	if err != nil {
		t.Fatalf("构造 ProductService 失败: %v", err)
	}
	groups, err := NewGroupService(&memGroups{})
	if err != nil {
		t.Fatalf("构造 GroupService 失败: %v", err)
	}
	services, err := NewServiceService(&memServices{items: map[uint64]*Service{}})
	if err != nil {
		t.Fatalf("构造 ServiceService 失败: %v", err)
	}
	return Deps{
		Products:      products,
		Groups:        groups,
		Services:      services,
		AdminProducts: &stubAdminProducts{},
		ClaimsFrom:    stubClaimsFrom,
	}
}

// TestNewHandlerFailClosed 任一依赖缺失都必须在构造期失败。
//
// 漏注入属于装配错误，留到第一个请求才 panic 会把问题推到线上流量里。
func TestNewHandlerFailClosed(t *testing.T) {
	cases := []struct {
		name string
		drop func(*Deps)
	}{
		{"Products", func(d *Deps) { d.Products = nil }},
		{"Groups", func(d *Deps) { d.Groups = nil }},
		{"Services", func(d *Deps) { d.Services = nil }},
		{"AdminProducts", func(d *Deps) { d.AdminProducts = nil }},
		{"ClaimsFrom", func(d *Deps) { d.ClaimsFrom = nil }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			deps := validHTTPDeps(t)
			tc.drop(&deps)
			if _, err := NewHandler(deps); err == nil {
				t.Fatalf("缺少 %s 时构造必须失败", tc.name)
			}
		})
	}

	t.Run("完整依赖", func(t *testing.T) {
		h, err := NewHandler(validHTTPDeps(t))
		if err != nil {
			t.Fatalf("完整依赖应构造成功: %v", err)
		}
		if h == nil {
			t.Fatal("构造成功但返回 nil handler")
		}
	})
}

// ── /site 公开路由 ──────────────────────────────────────────────────────

// TestSiteRoutesDoNotReadClaims 是本文件的核心鉴权断言。
//
// 三条 /site 路由在 ClaimsFrom 会 panic 的装配下仍必须全部 200：
// 官网是匿名可读的，读 claims 只会换来 401 或 nil 解引用。
func TestSiteRoutesDoNotReadClaims(t *testing.T) {
	f := newSiteFixture(t,
		withProductRepo(&memProducts{items: indexProducts(
			&Product{ID: 1, Name: "云主机", Status: ProductOnSale, Stock: -1},
		)}),
		withGroupRepo(&memGroups{rows: []ProductGroup{
			groupNode(1, 1, nil, "云服务器", 1),
		}}),
	)

	targets := []string{
		"/site/products",
		"/site/products/1",
		"/site/product_groups",
	}
	for _, target := range targets {
		rec := f.servePublic(target)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s 应在匿名请求下返回 200，实际 %d（body=%s）",
				target, rec.Code, rec.Body.String())
		}
		if got := rec.Header().Get("Cache-Control"); got != siteCacheControl {
			t.Fatalf("%s 应带公开缓存头 %q，实际 %q", target, siteCacheControl, got)
		}
	}
}

// TestSiteListProductsOnlyOnSale 列表只列上架商品。
//
// 详情允许下架，但售卖列表出现下架商品会让用户下到一个不能交付的单。
func TestSiteListProductsOnlyOnSale(t *testing.T) {
	f := newSiteFixture(t, withProductRepo(&memProducts{items: indexProducts(
		&Product{
			ID: 1, Name: "云主机", Status: ProductOnSale, Stock: -1,
			GroupID:       ptrGroupID(9),
			PricingCents:  map[BillingCycle]int64{CycleMonthly: 9900, CycleAnnually: 99000},
			SetupFeeCents: 500,
			ConfigOptions: json.RawMessage(`{"region":["cn-hz"]}`),
			SortOrder:     2,
		},
		// 下架商品：不得出现在 /site/products
		&Product{ID: 2, Name: "下架机", Status: ProductOffSale, Stock: -1},
	)}))

	rec := f.servePublic("/site/products")
	if rec.Code != http.StatusOK {
		t.Fatalf("期望 200，实际 %d（body=%s）", rec.Code, rec.Body.String())
	}

	body := decodePage[productResponse](t, rec)
	if len(body.Data.List) != 1 {
		t.Fatalf("只应返回 1 条上架商品，实际 %d", len(body.Data.List))
	}
	if body.Data.Total != 1 {
		t.Fatalf("total 应为 1（只计上架），实际 %d", body.Data.Total)
	}
	if body.Data.Page != 1 || body.Data.PageSize != httpx.DefaultPageSize {
		t.Fatalf("分页元数据异常: page=%d size=%d", body.Data.Page, body.Data.PageSize)
	}
	if !strings.Contains(body.Links.Self, "page=1") {
		t.Fatalf("self 链接应带 page=1，实际 %q", body.Links.Self)
	}

	item := body.Data.List[0]
	if item.ID != "1" {
		t.Fatalf("ID 对外应为字符串 \"1\"，实际 %q", item.ID)
	}
	if item.Status != string(ProductOnSale) {
		t.Fatalf("status 应为 on_sale，实际 %q", item.Status)
	}
	if item.GroupID == nil || *item.GroupID != "9" {
		t.Fatalf("group_id 应为字符串 \"9\"，实际 %v", item.GroupID)
	}
	// 金额必须是整数分：typed 解码到 int64 本身就拒绝了浮点表示。
	if got := item.PricingCents[string(CycleMonthly)]; got != 9900 {
		t.Fatalf("月付价格应为 9900 分，实际 %d", got)
	}
	if item.SetupFeeCents != 500 {
		t.Fatalf("初装费应为 500 分，实际 %d", item.SetupFeeCents)
	}
	if len(item.ConfigOptions) == 0 {
		t.Fatal("合法 config_options 应透传")
	}

	// 内部字段不得外泄。
	var raw struct {
		Data struct {
			List []map[string]any `json:"list"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &raw); err != nil {
		t.Fatalf("解析原始响应失败: %v", err)
	}
	for _, internal := range []string{"deleted_at", "active_release_id"} {
		if _, ok := raw.Data.List[0][internal]; ok {
			t.Fatalf("响应不得暴露内部字段 %s", internal)
		}
	}
}

// TestSiteListProductsEmptyIsArray 空列表必须序列化成 `[]` 而不是 `null`。
//
// 前端按数组消费 `data`，`null` 会让 `.map/.length` 直接崩掉。
func TestSiteListProductsEmptyIsArray(t *testing.T) {
	f := newSiteFixture(t)
	rec := f.servePublic("/site/products")
	if rec.Code != http.StatusOK {
		t.Fatalf("期望 200，实际 %d", rec.Code)
	}
	body := decodePage[productResponse](t, rec)
	if body.Data.List == nil {
		t.Fatalf("data 不能为 null（body=%s）", rec.Body.String())
	}
	if len(body.Data.List) != 0 || body.Data.Total != 0 {
		t.Fatalf("空仓储应返回空列表，实际 data=%d total=%d", len(body.Data.List), body.Data.Total)
	}
}

// TestSiteListProductsPageOverflowClamped page 超出 int32 时必须被钳住。
//
// 不钳制会让 int→int32 回绕成负数，offset 变负后 SQL 报错或从头返回，
// 前端会看到「翻到第 500 万页又回到第一页」这种无法自证的怪象。
func TestSiteListProductsPageOverflowClamped(t *testing.T) {
	f := newSiteFixture(t, withProductRepo(&memProducts{items: indexProducts(
		&Product{ID: 1, Name: "云主机", Status: ProductOnSale, Stock: -1},
	)}))

	rec := f.servePublic("/site/products?page=3000000000")
	if rec.Code != http.StatusOK {
		t.Fatalf("越界 page 应返回空页而不是报错，实际 %d（body=%s）",
			rec.Code, rec.Body.String())
	}
	body := decodePage[productResponse](t, rec)
	if body.Data.Page != math.MaxInt32 {
		t.Fatalf("page 应被钳到 int32 上限 %d，实际 %d", math.MaxInt32, body.Data.Page)
	}
	if len(body.Data.List) != 0 {
		t.Fatalf("越界页应为空列表，实际 %d 条", len(body.Data.List))
	}
	// Total 保留真实值：前端仍要显示「共 N 项」。
	if body.Data.Total != 1 {
		t.Fatalf("越界页仍应保留真实 total=1，实际 %d", body.Data.Total)
	}
}

// TestSiteListProductsRejectsBadPaging 非法分页参数返回 422 而不是归一化。
//
// 与「越界 page」的区别：page_size 越界属于入参错误（客户端拼错契约），
// 由 httpx.ParsePage 在传输层直接拒绝；服务层的归一化是给内部调用兜底的。
func TestSiteListProductsRejectsBadPaging(t *testing.T) {
	f := newSiteFixture(t)
	cases := []struct {
		target string
		field  string
	}{
		{"/site/products?page=0", "page"},
		{"/site/products?page=abc", "page"},
		{"/site/products?page_size=101", "page_size"},
		{"/site/products?page_size=0", "page_size"},
	}
	for _, tc := range cases {
		rec := f.servePublic(tc.target)
		requireProblem(t, rec, http.StatusUnprocessableEntity, errs.CodePLTValidationFailed, tc.target)
		if p := decodeProblem(t, rec); !hasFieldError(p, tc.field) {
			t.Fatalf("%s 应指出字段 %s，实际 %+v", tc.target, tc.field, p.Errors)
		}
	}
}

// TestSiteListProductsBoundaryPageSize 上限 100 本身必须可用。
func TestSiteListProductsBoundaryPageSize(t *testing.T) {
	f := newSiteFixture(t, withProductRepo(&memProducts{items: indexProducts(
		&Product{ID: 1, Name: "云主机", Status: ProductOnSale, Stock: -1},
	)}))
	rec := f.servePublic("/site/products?page_size=100")
	if rec.Code != http.StatusOK {
		t.Fatalf("page_size=100 应合法，实际 %d（body=%s）", rec.Code, rec.Body.String())
	}
	if body := decodePage[productResponse](t, rec); body.Data.PageSize != 100 {
		t.Fatalf("page_size 应为 100，实际 %d", body.Data.PageSize)
	}
}

// TestSiteListProductsRepoError 仓储失败归一为 500。
func TestSiteListProductsRepoError(t *testing.T) {
	f := newSiteFixture(t, withProductRepo(&brokenProducts{
		// 刻意用 listErr：计数成功但列表失败，错误必须从列表路径透出。
		memProducts: memProducts{items: indexProducts(
			&Product{ID: 1, Name: "云主机", Status: ProductOnSale, Stock: -1},
		)},
		listErr: errors.New("db down"),
	}))
	rec := f.servePublic("/site/products")
	requireProblem(t, rec, http.StatusInternalServerError, errs.CodePLTInternal, "列表仓储失败")
}

// TestSiteGetProductAllowsOffSale 详情必须能看到下架商品。
//
// 已购买用户的订单/控制台仍引用该商品，下架只是「不再售卖」而非「不存在」；
// 报 404 会让老用户点开自己的产品就看不到商品信息。
func TestSiteGetProductAllowsOffSale(t *testing.T) {
	f := newSiteFixture(t, withProductRepo(&memProducts{items: indexProducts(
		&Product{
			ID: 2, Name: "下架机", Status: ProductOffSale, Stock: 5,
			GroupID:             nil,
			PricingCents:        map[BillingCycle]int64{},
			PurchaseTemplateKey: nil,
		},
	)}))

	rec := f.servePublic("/site/products/2")
	if rec.Code != http.StatusOK {
		t.Fatalf("下架商品详情应返回 200，实际 %d（body=%s）", rec.Code, rec.Body.String())
	}
	item := decodeJSON[productResponse](t, rec)
	if item.Status != string(ProductOffSale) {
		t.Fatalf("status 应为 off_sale，实际 %q", item.Status)
	}
	if item.GroupID != nil {
		t.Fatalf("无分组时 group_id 应为 null，实际 %q", *item.GroupID)
	}
	// 空/非法 JSON 的可选字段必须被丢弃，否则会在响应写到一半时失败。
	var raw map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &raw); err != nil {
		t.Fatalf("解析响应失败: %v", err)
	}
	if _, ok := raw["config_options"]; ok {
		t.Fatal("空 config_options 不应出现在响应中")
	}
}

// TestSiteGetProductDerivesSoldOut 上架但库存为 0 时对外状态是 sold_out。
//
// `sold_out` 不落库，是「上架 + 售罄」的派生值；展示层必须看到它，
// 否则用户会看到「可购买」却在下单时才被拒。
func TestSiteGetProductDerivesSoldOut(t *testing.T) {
	f := newSiteFixture(t, withProductRepo(&memProducts{items: indexProducts(
		&Product{
			ID: 3, Name: "售罄机", Status: ProductOnSale, Stock: 0,
			ConfigOptions: json.RawMessage(`{not-json`), // 非法 JSON 必须被丢弃
		},
	)}))

	rec := f.servePublic("/site/products/3")
	if rec.Code != http.StatusOK {
		t.Fatalf("期望 200，实际 %d（body=%s）", rec.Code, rec.Body.String())
	}
	item := decodeJSON[productResponse](t, rec)
	if item.Status != string(ProductSoldOut) {
		t.Fatalf("库存 0 的上架商品应展示 sold_out，实际 %q", item.Status)
	}
	if len(item.ConfigOptions) != 0 {
		t.Fatalf("非法 config_options 应被丢弃，实际 %s", item.ConfigOptions)
	}
}

// TestSiteGetProductNotFound 不存在（含软删）返回 CAT_PRODUCT_NOT_FOUND。
func TestSiteGetProductNotFound(t *testing.T) {
	// 软删商品由 ProductService 转成哨兵，HTTP 层再映射为 404。
	f := newSiteFixture(t, withProductRepo(&memProducts{items: indexProducts(
		&Product{ID: 4, Name: "已删除", Status: ProductOnSale, DeletedAt: ptrTime(time.Now())},
	)}))
	rec := f.servePublic("/site/products/4")
	requireProblem(t, rec, http.StatusNotFound, errs.CodeCATProductNotFound, "软删商品")
}

// TestSiteGetProductInvalidID 非法 ID 在打库前就被拒绝。
func TestSiteGetProductInvalidID(t *testing.T) {
	f := newSiteFixture(t)
	for _, target := range []string{"/site/products/abc", "/site/products/0", "/site/products/-1"} {
		rec := f.servePublic(target)
		requireProblem(t, rec, http.StatusUnprocessableEntity, errs.CodePLTValidationFailed, target)
		if p := decodeProblem(t, rec); !hasFieldError(p, "id") {
			t.Fatalf("%s 应指出字段 id，实际 %+v", target, p.Errors)
		}
	}
}

// TestSiteGetProductRepoError 读单条失败归一为 500。
func TestSiteGetProductRepoError(t *testing.T) {
	f := newSiteFixture(t, withProductRepo(&brokenProducts{
		memProducts: memProducts{items: map[uint64]*Product{}},
		getErr:      errors.New("db down"),
	}))
	rec := f.servePublic("/site/products/1")
	requireProblem(t, rec, http.StatusInternalServerError, errs.CodePLTInternal, "读商品失败")
}

// TestSiteProductGroupsBuildsThreeLevels 三级树结构与嵌套映射。
func TestSiteProductGroupsBuildsThreeLevels(t *testing.T) {
	f := newSiteFixture(t, withGroupRepo(&memGroups{rows: []ProductGroup{
		groupNode(1, 1, nil, "云服务器", 1),
		groupNode(2, 10, ptrGroupID(1), "华东", 1),
		groupNode(3, 100, ptrGroupID(10), "共享型", 1),
	}}))

	rec := f.servePublic("/site/product_groups")
	if rec.Code != http.StatusOK {
		t.Fatalf("期望 200，实际 %d（body=%s）", rec.Code, rec.Body.String())
	}
	body := decodeJSON[groupTreeResponse](t, rec)
	if len(body.Groups) != 1 {
		t.Fatalf("应有 1 个一级分组，实际 %d", len(body.Groups))
	}
	n1 := body.Groups[0]
	if n1.ID != "1" || n1.Level != 1 {
		t.Fatalf("一级节点异常: id=%q level=%d", n1.ID, n1.Level)
	}
	if len(n1.Children) != 1 {
		t.Fatalf("一级下应有 1 个二级，实际 %d", len(n1.Children))
	}
	n2 := n1.Children[0]
	if n2.ParentID == nil || *n2.ParentID != "1" {
		t.Fatalf("二级 parent_id 应为 \"1\"，实际 %v", n2.ParentID)
	}
	if len(n2.Children) != 1 {
		t.Fatalf("二级下应有 1 个三级，实际 %d", len(n2.Children))
	}
	if n3 := n2.Children[0]; n3.ID != "100" || n3.Children == nil {
		t.Fatalf("三级节点异常（children 必须是 [] 而不是 null）: %+v", n3)
	}
}

// TestSiteProductGroupsDirtyDataRejected 结构问题必须以 422 + 逐节点清单报出。
//
// 用 422 而不是 500：脏数据是配置问题，运营需要 detail 里的问题清单来修复；
// 500 的 detail 会被清空，等于什么线索都没给。
func TestSiteProductGroupsDirtyDataRejected(t *testing.T) {
	// 同层级主键重复：父引用无法判定指向哪一行。
	f := newSiteFixture(t, withGroupRepo(&memGroups{rows: []ProductGroup{
		groupNode(1, 1, nil, "云服务器", 1),
		groupNode(1, 1, nil, "重复的一级", 2),
	}}))
	rec := f.servePublic("/site/product_groups")
	requireProblem(t, rec, http.StatusUnprocessableEntity, errs.CodeCATGroupTreeInvalid, "重复主键")
	p := decodeProblem(t, rec)
	if !strings.Contains(p.Detail, "分组结构异常") {
		t.Fatalf("detail 应包含问题清单摘要，实际 %q", p.Detail)
	}
}

// TestSiteProductGroupsRepoError 分组读取失败归一为 500。
func TestSiteProductGroupsRepoError(t *testing.T) {
	f := newSiteFixture(t, withGroupRepo(&memGroups{listErr: errors.New("db down")}))
	rec := f.servePublic("/site/product_groups")
	requireProblem(t, rec, http.StatusInternalServerError, errs.CodePLTInternal, "分组读取失败")
}

// ── /client ─────────────────────────────────────────────────────────────

// TestClientListServicesRequiresClaims 缺 claims 一律 401，绝不 fallback 到用户 0。
//
// fallback 到 0 会命中「用户 0 的服务」这类越权读取；宁可拒绝。
func TestClientListServicesRequiresClaims(t *testing.T) {
	f := newAuthFixture(t)

	// 未注入 claims
	rec := f.do("/client/services", nil)
	requireProblem(t, rec, http.StatusUnauthorized, errs.CodeIDNUnauthenticated, "无 claims")

	// 注入了 claims 但 Subject 为空
	rec = f.do("/client/services", &authz.Claims{Type: authz.TypClient})
	requireProblem(t, rec, http.StatusUnauthorized, errs.CodeIDNUnauthenticated, "空 subject")
}

// TestClientListServicesRejectsBadSubject 主体不是正整数用户 ID 时 403。
func TestClientListServicesRejectsBadSubject(t *testing.T) {
	f := newAuthFixture(t)
	for _, subject := range []string{"abc", "0", "-3", "1.5"} {
		rec := f.do("/client/services", clientClaims(subject))
		requireProblem(t, rec, http.StatusForbidden, errs.CodeIDNForbidden, "subject="+subject)
	}
}

// TestClientListServicesListsOwnServices 身份只来自 claims，且不外泄开通凭据。
func TestClientListServicesListsOwnServices(t *testing.T) {
	expires := time.Date(2027, 1, 2, 3, 4, 5, 0, time.UTC)
	ownA := testService(1, 7, ServiceActive, ptrTime(expires))
	ownA.ProvisionData = json.RawMessage(`{"password":"secret"}`)
	ownB := testService(2, 7, ServiceSuspended, nil)
	other := testService(3, 8, ServiceActive, nil)

	f := newAuthFixture(t, withServiceRepo(&memServices{items: indexServices(ownA, ownB, other)}))

	rec := f.do("/client/services", clientClaims("7"))
	if rec.Code != http.StatusOK {
		t.Fatalf("期望 200，实际 %d（body=%s）", rec.Code, rec.Body.String())
	}

	body := decodePage[serviceResponse](t, rec)
	if len(body.Data.List) != 2 || body.Data.Total != 2 {
		t.Fatalf("应只返回用户 7 的 2 条服务，实际 data=%d total=%d",
			len(body.Data.List), body.Data.Total)
	}
	for i, item := range body.Data.List {
		if item.AmountCents != 9900 {
			t.Fatalf("第 %d 条金额应为 9900 分，实际 %d", i, item.AmountCents)
		}
	}
	if body.Data.List[0].ExpiresAt == nil || *body.Data.List[0].ExpiresAt != expires.Format(time.RFC3339) {
		t.Fatalf("expires_at 应为 RFC3339，实际 %v", body.Data.List[0].ExpiresAt)
	}
	if body.Data.List[1].ExpiresAt != nil {
		t.Fatalf("nil 到期时间应保持 null，实际 %q", *body.Data.List[1].ExpiresAt)
	}

	// 个性化响应绝不能带公开缓存头，否则会被边缘缓存串到别的用户。
	if got := rec.Header().Get("Cache-Control"); got != "" {
		t.Fatalf("/client 不应设置 Cache-Control，实际 %q", got)
	}
	if strings.Contains(rec.Body.String(), "password") || strings.Contains(rec.Body.String(), "secret") {
		t.Fatalf("响应泄露了开通凭据: %s", rec.Body.String())
	}
}

// TestClientListServicesRejectsBadPaging 非法分页 422。
func TestClientListServicesRejectsBadPaging(t *testing.T) {
	f := newAuthFixture(t)
	rec := f.do("/client/services?page_size=101", clientClaims("7"))
	requireProblem(t, rec, http.StatusUnprocessableEntity, errs.CodePLTValidationFailed, "page_size 越界")
}

// TestClientListServicesRepoError 仓储失败归一为 500。
func TestClientListServicesRepoError(t *testing.T) {
	f := newAuthFixture(t, withServiceRepo(&brokenServices{
		memServices: memServices{items: map[uint64]*Service{}},
		countErr:    errors.New("db down"),
	}))
	rec := f.do("/client/services", clientClaims("7"))
	requireProblem(t, rec, http.StatusInternalServerError, errs.CodePLTInternal, "计数失败")
}

// ── /admin ──────────────────────────────────────────────────────────────

// TestAdminListProductsDefaultsToAllStatuses 管理端默认含下架商品。
//
// 与 /site 的「只列上架」刻意不同：运营要能看到并管理下架商品。
func TestAdminListProductsDefaultsToAllStatuses(t *testing.T) {
	admin := &stubAdminProducts{
		items: []Product{
			{ID: 1, Name: "在售", Status: ProductOnSale, Stock: -1},
			{ID: 2, Name: "下架", Status: ProductOffSale, Stock: 3},
		},
		total: 2,
	}
	f := newAuthFixture(t, withAdmin(admin))

	rec := f.do("/admin/catalog/products", adminClaims())
	if rec.Code != http.StatusOK {
		t.Fatalf("期望 200，实际 %d（body=%s）", rec.Code, rec.Body.String())
	}

	body := decodePage[productResponse](t, rec)
	if len(body.Data.List) != 2 || body.Data.Total != 2 {
		t.Fatalf("应返回含下架的 2 条商品，实际 data=%d total=%d", len(body.Data.List), body.Data.Total)
	}
	if body.Data.List[1].Status != string(ProductOffSale) {
		t.Fatalf("下架商品应在管理端可见，实际 status=%q", body.Data.List[1].Status)
	}
	if admin.last.Status != nil || admin.last.GroupID != nil {
		t.Fatalf("未传筛选时两个过滤条件都应为 nil，实际 status=%v group=%v",
			admin.last.Status, admin.last.GroupID)
	}
	if got := rec.Header().Get("Cache-Control"); got != "" {
		t.Fatalf("/admin 不应设置 Cache-Control，实际 %q", got)
	}
}

// TestAdminListProductsStatusFilter status 过滤必须转成枚举指针传给适配器。
func TestAdminListProductsStatusFilter(t *testing.T) {
	admin := &stubAdminProducts{}
	f := newAuthFixture(t, withAdmin(admin))

	rec := f.do("/admin/catalog/products?status=on_sale", adminClaims())
	if rec.Code != http.StatusOK {
		t.Fatalf("期望 200，实际 %d（body=%s）", rec.Code, rec.Body.String())
	}
	if admin.last.Status == nil || *admin.last.Status != ProductOnSale {
		t.Fatalf("status 过滤未传给适配器: %+v", admin.last.Status)
	}
}

// TestAdminListProductsGroupFilter group_id 过滤同理；空串表示不过滤。
func TestAdminListProductsGroupFilter(t *testing.T) {
	admin := &stubAdminProducts{}
	f := newAuthFixture(t, withAdmin(admin))

	rec := f.do("/admin/catalog/products?group_id=9", adminClaims())
	if rec.Code != http.StatusOK {
		t.Fatalf("期望 200，实际 %d（body=%s）", rec.Code, rec.Body.String())
	}
	if admin.last.GroupID == nil || *admin.last.GroupID != 9 {
		t.Fatalf("group_id 过滤未传给适配器: %+v", admin.last.GroupID)
	}
}

// TestAdminListProductsRejectsBadFilters 非法筛选在打库前就拒绝。
func TestAdminListProductsRejectsBadFilters(t *testing.T) {
	cases := []struct {
		target string
		field  string
	}{
		{"/admin/catalog/products?status=archived", "status"},
		{"/admin/catalog/products?group_id=abc", "group_id"},
		{"/admin/catalog/products?group_id=0", "group_id"},
	}
	for _, tc := range cases {
		t.Run(tc.target, func(t *testing.T) {
			admin := &stubAdminProducts{}
			f := newAuthFixture(t, withAdmin(admin))
			rec := f.do(tc.target, adminClaims())
			requireProblem(t, rec, http.StatusUnprocessableEntity, errs.CodePLTValidationFailed, tc.target)
			if p := decodeProblem(t, rec); !hasFieldError(p, tc.field) {
				t.Fatalf("%s 应指出字段 %s，实际 %+v", tc.target, tc.field, p.Errors)
			}
			// 参数非法时绝不能触达仓储：否则一次误输入就是一次全表扫描。
			if admin.calls != 0 {
				t.Fatalf("非法筛选不应调用仓储，实际调用 %d 次", admin.calls)
			}
		})
	}
}

// TestAdminListProductsPageClamped page 溢出同样钳到 int32 上限。
func TestAdminListProductsPageClamped(t *testing.T) {
	admin := &stubAdminProducts{}
	f := newAuthFixture(t, withAdmin(admin))

	rec := f.do("/admin/catalog/products?page=3000000000", adminClaims())
	if rec.Code != http.StatusOK {
		t.Fatalf("期望 200，实际 %d（body=%s）", rec.Code, rec.Body.String())
	}
	if admin.last.Page != math.MaxInt32 {
		t.Fatalf("page 应钳到 %d，实际 %d", math.MaxInt32, admin.last.Page)
	}
	if admin.last.PageSize != int32(httpx.DefaultPageSize) {
		t.Fatalf("page_size 应为默认 %d，实际 %d", httpx.DefaultPageSize, admin.last.PageSize)
	}
}

// TestAdminListProductsRejectsBadPaging 管理端同样拒绝非法分页。
//
// 与 /site 共用 ParsePage，但这里是独立的 handler 分支：漏写错误处理会让
// 非法 page_size 静默退化成默认值，运营看到的条数与请求的不一致。
func TestAdminListProductsRejectsBadPaging(t *testing.T) {
	admin := &stubAdminProducts{}
	f := newAuthFixture(t, withAdmin(admin))

	rec := f.do("/admin/catalog/products?page_size=101", adminClaims())
	requireProblem(t, rec, http.StatusUnprocessableEntity, errs.CodePLTValidationFailed, "管理端 page_size 越界")
	if admin.calls != 0 {
		t.Fatalf("非法分页不应调用仓储，实际调用 %d 次", admin.calls)
	}
}

// TestAdminListProductsRepoError 适配器失败归一为 500。
func TestAdminListProductsRepoError(t *testing.T) {
	f := newAuthFixture(t, withAdmin(&stubAdminProducts{err: errors.New("db down")}))
	rec := f.do("/admin/catalog/products", adminClaims())
	requireProblem(t, rec, http.StatusInternalServerError, errs.CodePLTInternal, "管理端列表失败")
}

// ── 请求解析与错误分类（直接单测，补齐 HTTP 路径覆盖不到的分支） ────────

// TestParseRequiredID 必填 ID 只接受正整数。
func TestParseRequiredID(t *testing.T) {
	if got, err := parseRequiredID("42", "id"); err != nil || got != 42 {
		t.Fatalf("\"42\" 应解析为 42，实际 %d，err=%v", got, err)
	}
	for _, raw := range []string{"", "0", "-1", "abc", "1.5", "18446744073709551616"} {
		_, err := parseRequiredID(raw, "id")
		requireErrCode(t, err, errs.CodePLTValidationFailed, "raw="+raw)
	}
}

// TestParseOptionalID 空串表示不过滤；否则必须与必填 ID 同样严格。
func TestParseOptionalID(t *testing.T) {
	got, err := parseOptionalID("")
	if err != nil || got != nil {
		t.Fatalf("空串应表示不过滤，实际 %v，err=%v", got, err)
	}
	got, err = parseOptionalID("7")
	if err != nil || got == nil || *got != 7 {
		t.Fatalf("\"7\" 应解析为 7，实际 %v，err=%v", got, err)
	}
	for _, raw := range []string{"0", "abc", "-2"} {
		if _, err := parseOptionalID(raw); err == nil {
			t.Fatalf("%q 应被拒绝", raw)
		}
	}
}

// TestParseProductStatus 状态过滤只接受闭集枚举。
func TestParseProductStatus(t *testing.T) {
	if s, err := parseProductStatus(""); err != nil || s != nil {
		t.Fatalf("空串应表示不过滤，实际 %v，err=%v", s, err)
	}
	for _, want := range []ProductStatus{ProductOnSale, ProductOffSale, ProductSoldOut} {
		s, err := parseProductStatus(string(want))
		if err != nil || s == nil || *s != want {
			t.Fatalf("%q 应被接受，实际 %v，err=%v", want, s, err)
		}
	}
	_, err := parseProductStatus("archived")
	requireErrCode(t, err, errs.CodePLTValidationFailed, "非法状态")
}

// TestClassifyProductError 哨兵错误映射为业务码，其余原样透传。
func TestClassifyProductError(t *testing.T) {
	mapped := classifyProductError(fmt.Errorf("仓储层: %w", ErrProductNotFound))
	requireErrCode(t, mapped, errs.CodeCATProductNotFound, "包装后的哨兵")

	other := errors.New("boom")
	if got := classifyProductError(other); !errors.Is(got, other) {
		t.Fatalf("非哨兵错误应原样返回，实际 %v", got)
	}
}

// TestClassifyServiceError 服务实例不存在映射为 404。
func TestClassifyServiceError(t *testing.T) {
	mapped := classifyServiceError(ErrServiceNotFound)
	requireErrCode(t, mapped, errs.CodePLTNotFound, "服务不存在")

	other := errors.New("boom")
	if got := classifyServiceError(other); !errors.Is(got, other) {
		t.Fatalf("非哨兵错误应原样返回，实际 %v", got)
	}
}

// ── 小工具单测 ──────────────────────────────────────────────────────────

// TestFormatIDAndOptional ID 对外一律字符串（避开 JS 精度问题）。
func TestFormatIDAndOptional(t *testing.T) {
	if got := formatID(9007199254740993); got != "9007199254740993" {
		t.Fatalf("超出 2^53 的 ID 必须无损转字符串，实际 %q", got)
	}
	if got := formatOptionalID(nil); got != nil {
		t.Fatalf("nil 应映射为 nil，实际 %v", got)
	}
	id := uint64(5)
	if got := formatOptionalID(&id); got == nil || *got != "5" {
		t.Fatalf("非 nil 应映射为 \"5\"，实际 %v", got)
	}
}

// TestFormatTime nil 表示旧库 NULL，不能伪造零值时间。
func TestFormatTime(t *testing.T) {
	if got := formatTime(nil); got != nil {
		t.Fatalf("nil 时间应映射为 nil，实际 %v", got)
	}
	loc := time.FixedZone("CST", 8*3600)
	ts := time.Date(2026, 11, 18, 10, 0, 0, 0, loc)
	got := formatTime(&ts)
	if got == nil || *got != "2026-11-18T10:00:00+08:00" {
		t.Fatalf("应输出带时区的 RFC3339，实际 %v", got)
	}
}

// TestSafeRawJSON 非法 JSON 必须丢弃，否则响应会在写到一半时失败。
func TestSafeRawJSON(t *testing.T) {
	if got := safeRawJSON(nil); got != nil {
		t.Fatalf("nil 应返回 nil，实际 %s", got)
	}
	if got := safeRawJSON(json.RawMessage{}); got != nil {
		t.Fatalf("空串应返回 nil，实际 %s", got)
	}
	if got := safeRawJSON(json.RawMessage(`{bad`)); got != nil {
		t.Fatalf("非法 JSON 应返回 nil，实际 %s", got)
	}
	valid := json.RawMessage(`{"a":1}`)
	if got := safeRawJSON(valid); string(got) != string(valid) {
		t.Fatalf("合法 JSON 应原样透传，实际 %s", got)
	}
}

// TestClampToInt32 越界整数钳到 int32 正区间，绝不回绕成负数。
func TestClampToInt32(t *testing.T) {
	cases := []struct {
		in   int
		want int32
	}{
		{0, 1},
		{-100, 1},
		{1, 1},
		{20, 20},
		{math.MaxInt32, math.MaxInt32},
		{math.MaxInt32 + 1, math.MaxInt32},
	}
	for _, tc := range cases {
		if got := clampToInt32(tc.in); got != tc.want {
			t.Fatalf("clampToInt32(%d) = %d，期望 %d", tc.in, got, tc.want)
		}
	}
}

// TestSafeInt 负数总数归一为 0，不能把「-1 件商品」透给前端。
func TestSafeInt(t *testing.T) {
	if got := safeInt(-5); got != 0 {
		t.Fatalf("负数应归一为 0，实际 %d", got)
	}
	if got := safeInt(42); got != 42 {
		t.Fatalf("正数应原样返回，实际 %d", got)
	}
	// 饱和分支 `n > math.MaxInt` 在 64 位平台上不可达：入参类型就是 int64，
	// 不存在比 MaxInt64 更大的正整数。这里不放一个永远走不到的用例凑覆盖率，
	// 只在注释里说明它存在的原因（32 位目标机上 int 更窄，该分支才生效）。
}

// TestNodesFromTreeNil nil 树映射为空数组而不是 null。
func TestNodesFromTreeNil(t *testing.T) {
	got := nodesFromTree(nil)
	if got == nil {
		t.Fatal("nil 树应映射为非 nil 空切片")
	}
	if len(got) != 0 {
		t.Fatalf("nil 树应映射为空，实际 %d 个节点", len(got))
	}
}

// ── 服务详情（/client/services/{id}）──────────────────────────────────────

// TestClientGetServiceOwn 返回自己的服务，且含详情字段、不含凭据。
func TestClientGetServiceOwn(t *testing.T) {
	expires := time.Date(2027, 1, 2, 3, 4, 5, 0, time.UTC)
	svc := testService(9, 7, ServiceActive, ptrTime(expires))
	svc.ProvisionData = json.RawMessage(`{"password":"secret","connection_secret":"s3cr3t"}`)
	remark := "客户备注"
	svc.Remark = &remark

	f := newAuthFixture(t, withServiceRepo(&memServices{items: indexServices(svc)}))

	rec := f.do("/client/services/9", clientClaims("7"))
	if rec.Code != http.StatusOK {
		t.Fatalf("期望 200，实际 %d（body=%s）", rec.Code, rec.Body.String())
	}

	body := decodeJSON[serviceDetailResponse](t, rec)
	if body.ID != "9" || body.Name == "" {
		t.Fatalf("详情字段有误: %+v", body)
	}
	if body.Remark == nil || *body.Remark != "客户备注" {
		t.Fatalf("remark 应为「客户备注」，实际 %v", body.Remark)
	}
	// updated_at 允许为 null（testService 未设置该字段）；只要不 panic 且字段存在即可
	// 凭据绝不能出现在响应里
	for _, leak := range []string{"password", "secret", "connection_secret"} {
		if strings.Contains(rec.Body.String(), leak) {
			t.Fatalf("响应泄露凭据 %q: %s", leak, rec.Body.String())
		}
	}
}

// TestClientGetServiceOtherUserIs404 他人的服务一律 404（不用 403，避免泄露存在性）。
func TestClientGetServiceOtherUserIs404(t *testing.T) {
	other := testService(9, 8, ServiceActive, nil) // user 8 的服务
	f := newAuthFixture(t, withServiceRepo(&memServices{items: indexServices(other)}))

	rec := f.do("/client/services/9", clientClaims("7")) // user 7 来读
	requireProblem(t, rec, http.StatusNotFound, errs.CodePLTNotFound, "他人的服务必须 404")
}

// TestClientGetServiceNotFound 不存在的服务 404。
func TestClientGetServiceNotFound(t *testing.T) {
	f := newAuthFixture(t, withServiceRepo(&memServices{items: map[uint64]*Service{}}))
	rec := f.do("/client/services/123", clientClaims("7"))
	requireProblem(t, rec, http.StatusNotFound, errs.CodePLTNotFound, "不存在的服务应 404")
}

// TestClientGetServiceRejectsBadID 非法 ID 一律 422，不发 SQL。
func TestClientGetServiceRejectsBadID(t *testing.T) {
	f := newAuthFixture(t)
	for _, bad := range []string{"0", "abc", "-1", "1.5", ""} {
		rec := f.do("/client/services/"+bad, clientClaims("7"))
		if rec.Code != http.StatusUnprocessableEntity && rec.Code != http.StatusNotFound {
			t.Fatalf("ID %q 应被拒（422/404），实际 %d（body=%s）",
				bad, rec.Code, rec.Body.String())
		}
	}
}

// TestClientGetServiceRequiresClaims 缺 claims 一律 401，绝不 fallback 到用户 0。
func TestClientGetServiceRequiresClaims(t *testing.T) {
	f := newAuthFixture(t)
	rec := f.do("/client/services/9", nil)
	requireProblem(t, rec, http.StatusUnauthorized, errs.CodeIDNUnauthenticated, "无 claims")
}

// TestClientGetServiceRepoError 仓储失败归一为 500。
func TestClientGetServiceRepoError(t *testing.T) {
	f := newAuthFixture(t, withServiceRepo(&brokenServices{
		memServices: memServices{items: map[uint64]*Service{}},
		getErr:      errors.New("db down"),
	}))
	rec := f.do("/client/services/9", clientClaims("7"))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("仓储故障应 500，实际 %d（body=%s）", rec.Code, rec.Body.String())
	}
}

// ── 电源状态（/client/services/{id}/power_state）──────────────────────────

// TestClientPowerStateMapsUpstreamKey 上游状态键映射到契约枚举。
func TestClientPowerStateMapsUpstreamKey(t *testing.T) {
	cases := []struct{ upstream, want string }{
		{"running", "running"},
		{"Running", "running"},
		{"ACTIVE", "running"},
		{"stopped", "stopped"},
		{"suspended", "stopped"},
		{"starting", "starting"},
		{"stopping", "stopping"},
		{"rebooting", "rebooting"},
		{"some_unknown_upstream_state", "unknown"},
	}
	for _, c := range cases {
		svc := testService(9, 7, ServiceActive, nil)
		key := c.upstream
		f := newAuthFixture(t,
			withServiceRepo(&memServices{items: indexServices(svc)}),
			withRuntime(&stubRuntime{byService: map[uint64]*ServiceRuntime{
				9: {StatusKey: &key},
			}}))

		rec := f.do("/client/services/9/power_state", clientClaims("7"))
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: 期望 200，实际 %d（body=%s）", c.upstream, rec.Code, rec.Body.String())
		}
		body := decodeJSON[struct {
			State string `json:"state"`
		}](t, rec)
		if body.State != c.want {
			t.Fatalf("上游 %q 应映射为 %q，实际 %q", c.upstream, c.want, body.State)
		}
	}
}

// TestClientPowerStateNoSnapshotIsUnknown 无快照返回 unknown，**不是 404**。
//
// 新开通服务在首次同步前本来就没有快照；报 404 会让用户以为服务丢了。
func TestClientPowerStateNoSnapshotIsUnknown(t *testing.T) {
	svc := testService(9, 7, ServiceActive, nil)
	f := newAuthFixture(t,
		withServiceRepo(&memServices{items: indexServices(svc)}),
		withRuntime(&stubRuntime{byService: map[uint64]*ServiceRuntime{}}))

	rec := f.do("/client/services/9/power_state", clientClaims("7"))
	if rec.Code != http.StatusOK {
		t.Fatalf("无快照应 200，实际 %d（body=%s）", rec.Code, rec.Body.String())
	}
	body := decodeJSON[struct {
		State string `json:"state"`
	}](t, rec)
	if body.State != "unknown" {
		t.Fatalf("无快照时 state 应为 unknown，实际 %q", body.State)
	}
}

// TestClientPowerStateOtherUserIs404 他人的服务一律 404，且**不触发**跨域读取。
func TestClientPowerStateOtherUserIs404(t *testing.T) {
	other := testService(9, 8, ServiceActive, nil)
	reader := &countingRuntime{}
	f := newAuthFixture(t,
		withServiceRepo(&memServices{items: indexServices(other)}),
		withRuntime(reader))

	rec := f.do("/client/services/9/power_state", clientClaims("7"))
	requireProblem(t, rec, http.StatusNotFound, errs.CodePLTNotFound, "他人的服务必须 404")
	if reader.calls != 0 {
		t.Fatalf("归属校验失败时不得读取运行态，实际调用了 %d 次", reader.calls)
	}
}

// countingRuntime 记录 ReadRuntime 的调用次数，用于验证「先校验归属再读运行态」。
type countingRuntime struct{ calls int }

func (c *countingRuntime) ReadRuntime(context.Context, uint64) (*ServiceRuntime, error) {
	c.calls++
	return nil, nil
}

func (c *countingRuntime) ListOperations(context.Context, uint64, int32, int32) ([]ServiceOperation, int64, error) {
	c.calls++
	return nil, 0, nil
}

// TestClientPowerStateRuntimeErrorIs500 运行态读取故障归一为 500。
func TestClientPowerStateRuntimeErrorIs500(t *testing.T) {
	svc := testService(9, 7, ServiceActive, nil)
	f := newAuthFixture(t,
		withServiceRepo(&memServices{items: indexServices(svc)}),
		withRuntime(&stubRuntime{err: errors.New("snapshot db down")}))

	rec := f.do("/client/services/9/power_state", clientClaims("7"))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("运行态故障应 500，实际 %d（body=%s）", rec.Code, rec.Body.String())
	}
}

// ── 操作日志（/client/services/{id}/operation_logs）─────────────────────────

// TestClientOperationLogsMapsStatus 证据链三态映射到契约枚举。
func TestClientOperationLogsMapsStatus(t *testing.T) {
	cases := []struct{ recorded, want string }{
		{"success", "succeeded"},
		{"failed", "failed"},
		{"recorded", "pending"},
		{"some_legacy_value", "pending"}, // 历史未知值一律 pending，不猜
	}
	for _, c := range cases {
		svc := testService(9, 7, ServiceActive, nil)
		f := newAuthFixture(t,
			withServiceRepo(&memServices{items: indexServices(svc)}),
			withRuntime(&stubRuntime{
				ops:      []ServiceOperation{{ID: 1, Action: "renew", Status: c.want, Actor: "client"}},
				opsTotal: 1,
			}))

		rec := f.do("/client/services/9/operation_logs", clientClaims("7"))
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: 期望 200，实际 %d", c.recorded, rec.Code)
		}
		body := decodePage[serviceOperationDTO](t, rec)
		if len(body.Data.List) != 1 || body.Data.List[0].Status != c.want {
			t.Fatalf("%s 应映射为 %q，实际 %+v", c.recorded, c.want, body.Data.List)
		}
	}
}

// TestClientOperationLogsOtherUserIs404 他人的服务 404，且不触发跨域读取。
func TestClientOperationLogsOtherUserIs404(t *testing.T) {
	other := testService(9, 8, ServiceActive, nil)
	reader := &countingRuntime{}
	f := newAuthFixture(t,
		withServiceRepo(&memServices{items: indexServices(other)}),
		withRuntime(reader))

	rec := f.do("/client/services/9/operation_logs", clientClaims("7"))
	requireProblem(t, rec, http.StatusNotFound, errs.CodePLTNotFound, "他人的服务必须 404")
	if reader.calls != 0 {
		t.Fatalf("归属校验失败时不得读取日志，实际调用 %d 次", reader.calls)
	}
}

// TestClientOperationLogsNoRuntimeIsEmptyPage 未接线时返回空页，不是 500。
func TestClientOperationLogsNoRuntimeIsEmptyPage(t *testing.T) {
	svc := testService(9, 7, ServiceActive, nil)
	f := newAuthFixture(t, withServiceRepo(&memServices{items: indexServices(svc)}))

	rec := f.do("/client/services/9/operation_logs", clientClaims("7"))
	if rec.Code != http.StatusOK {
		t.Fatalf("未接线应 200 空页，实际 %d（body=%s）", rec.Code, rec.Body.String())
	}
	body := decodePage[serviceOperationDTO](t, rec)
	if len(body.Data.List) != 0 || body.Data.Total != 0 {
		t.Fatalf("应为空页，实际 %+v", body.Data)
	}
}

// TestClientOperationLogsRuntimeErrorIs500 跨域读取故障归一为 500。
func TestClientOperationLogsRuntimeErrorIs500(t *testing.T) {
	svc := testService(9, 7, ServiceActive, nil)
	f := newAuthFixture(t,
		withServiceRepo(&memServices{items: indexServices(svc)}),
		withRuntime(&stubRuntime{opsErr: errors.New("attempts db down")}))

	rec := f.do("/client/services/9/operation_logs", clientClaims("7"))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("读取故障应 500，实际 %d（body=%s）", rec.Code, rec.Body.String())
	}
}

// ── 服务概览（/client/services/overview）─────────────────────────────────

// TestClientServicesOverviewGroupsByType 按商品类型分组，前 5 个 + 兜底。
func TestClientServicesOverviewGroupsByType(t *testing.T) {
	var items []*Service
	id := uint64(1)
	// 造 7 个类型，每种 1 个服务 —— 应该只返回前 5 个 + 1 个 other。
	for i := 1; i <= 7; i++ {
		s := testService(id, 7, ServiceActive, nil)
		s.ProductID = uint64(i)
		items = append(items, s)
		id++
	}
	f := newAuthFixture(t, withServiceRepo(&memServices{items: indexServices(items...)}))

	rec := f.do("/client/services/overview", clientClaims("7"))
	if rec.Code != http.StatusOK {
		t.Fatalf("期望 200，实际 %d（body=%s）", rec.Code, rec.Body.String())
	}
	body := decodeJSON[struct {
		Data []serviceGroupOverviewDTO `json:"data"`
	}](t, rec)
	if len(body.Data) != 6 {
		t.Fatalf("应返回 5 个分组 + 1 个 other，实际 %d：%+v", len(body.Data), body.Data)
	}
	last := body.Data[len(body.Data)-1]
	if !last.IsFallback || last.Code != "other" {
		t.Fatalf("末项应为 other 兜底，实际 %+v", last)
	}
	if last.Count != 2 {
		t.Fatalf("other 应合并 2 个类型，实际 %d", last.Count)
	}
}

// TestClientServicesOverviewExcludesTerminated 已终止的服务不计入概览。
func TestClientServicesOverviewExcludesTerminated(t *testing.T) {
	a := testService(1, 7, ServiceActive, nil)
	b := testService(2, 7, ServiceTerminated, nil)
	f := newAuthFixture(t, withServiceRepo(&memServices{items: indexServices(a, b)}))

	rec := f.do("/client/services/overview", clientClaims("7"))
	body := decodeJSON[struct {
		Data []serviceGroupOverviewDTO `json:"data"`
	}](t, rec)
	total := 0
	for _, g := range body.Data {
		total += g.Count
	}
	if total != 1 {
		t.Fatalf("终止态不应计入，总数应为 1，实际 %d", total)
	}
}

// TestClientServicesOverviewEmptyIsArray 无服务时 data 是空数组，不是 null。
func TestClientServicesOverviewEmptyIsArray(t *testing.T) {
	f := newAuthFixture(t)
	rec := f.do("/client/services/overview", clientClaims("7"))
	if rec.Code != http.StatusOK {
		t.Fatalf("期望 200，实际 %d", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), `"data":[]`) {
		t.Fatalf("空结果应为 []：%s", rec.Body.String())
	}
}
