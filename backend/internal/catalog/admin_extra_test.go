package catalog

// 补全只读端点的 HTTP 层单测（覆盖 admin_extra.go）。
//
// 重点不在「能不能返回 200」，而在四条最容易出事的边界：
//
//  1. **管理端鉴权**：缺 claims → 401、client 令牌 → 403；不允许把
//     「没有令牌」当成匿名放行（那会让运营数据对全网可见）。
//  2. **站点端点不读 claims**：用「一读就 panic」的 ClaimsFrom 证明
//     `/site/*` 从不读身份——官网是匿名访问的，读 claims 只会换来 401。
//  3. **分页只归一化、不因越界报错**：page_size 越界在 httpx.ParsePage 就被
//     拒绝（422），而 page 任意大应钳到 int32 正区间并返回空页。
//  4. **分组 ID 的二义性**：`/site/product_groups/{id}/products` 在二级与三级
//     同时命中时必须 422——静默挑一边会让用户看到另一个分组的商品。
//
// 复用 group_test.go / http_test.go 的内存替身与 claims 助手（同包测试共享
// 标识符；再造一套会让「同一语义两个版本」的保证漂移）。

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"caiwu/reconstruction/internal/platform/errs"
)

// ── 替身 ────────────────────────────────────────────────────────────────

// stubProductTypes 是 ProductTypeLister 的内存替身，记录 onlyEnabled 供断言。
type stubProductTypes struct {
	items    []ProductType
	err      error
	lastOnly bool
	calls    int
}

func (s *stubProductTypes) ListProductTypes(_ context.Context, onlyEnabled bool) ([]ProductType, error) {
	s.calls++
	s.lastOnly = onlyEnabled
	if s.err != nil {
		return nil, s.err
	}
	return s.items, nil
}

// stubReleases 是 AdminProductReleaseLister 的内存替身。
type stubReleases struct {
	items []ProductReleaseSummary
	total int64
	err   error
	last  AdminProductReleaseQuery
	calls int
}

func (s *stubReleases) ListAdminReleases(_ context.Context, q AdminProductReleaseQuery) ([]ProductReleaseSummary, int64, error) {
	s.calls++
	s.last = q
	if s.err != nil {
		return nil, 0, s.err
	}
	return s.items, s.total, nil
}

// stubAdminProductGetter 是 AdminProductGetter 的内存替身。
type stubAdminProductGetter struct {
	byID map[uint64]*Product
	err  error
}

func (s *stubAdminProductGetter) GetAdminProduct(_ context.Context, id uint64) (*Product, error) {
	if s.err != nil {
		return nil, s.err
	}
	p, ok := s.byID[id]
	if !ok {
		return nil, ErrProductNotFound
	}
	c := *p
	return &c, nil
}

// stubSiteGroups 是 SiteGroupReader 的内存替身。
type stubSiteGroups struct {
	second    map[uint64]*ProductGroup
	third     map[uint64]*ProductGroup
	children  map[uint64][]ProductGroup
	products  map[uint64][]Product
	total     int64
	err       error
	lastLimit int32
	lastOff   int32
	listCalls int
}

func (s *stubSiteGroups) VisibleSecondGroup(_ context.Context, id uint64) (*ProductGroup, error) {
	if s.err != nil {
		return nil, s.err
	}
	return s.second[id], nil
}

func (s *stubSiteGroups) VisibleThirdGroup(_ context.Context, id uint64) (*ProductGroup, error) {
	if s.err != nil {
		return nil, s.err
	}
	return s.third[id], nil
}

func (s *stubSiteGroups) VisibleThirdGroupsBySecond(_ context.Context, secondID uint64) ([]ProductGroup, error) {
	if s.err != nil {
		return nil, s.err
	}
	return s.children[secondID], nil
}

func (s *stubSiteGroups) ListVisibleProductsByGroups(_ context.Context, groupIDs []uint64, limit, offset int32) ([]Product, int64, error) {
	s.listCalls++
	s.lastLimit, s.lastOff = limit, offset
	if s.err != nil {
		return nil, 0, s.err
	}
	out := make([]Product, 0)
	for _, id := range groupIDs {
		out = append(out, s.products[id]...)
	}
	return out, s.total, nil
}

// stubTreeReader 是 ProductGroupTreeReader 的内存替身。
type stubTreeReader struct {
	rows []ProductGroup
	err  error
}

func (s *stubTreeReader) ListTree(context.Context) ([]ProductGroup, error) {
	if s.err != nil {
		return nil, s.err
	}
	return append([]ProductGroup(nil), s.rows...), nil
}

// 编译期断言：新增替身必须实现对应的消费方契约。
var (
	_ ProductTypeLister         = (*stubProductTypes)(nil)
	_ AdminProductReleaseLister = (*stubReleases)(nil)
	_ AdminProductGetter        = (*stubAdminProductGetter)(nil)
	_ SiteGroupReader           = (*stubSiteGroups)(nil)
	_ ProductGroupTreeReader    = (*stubTreeReader)(nil)
)

// ── 装配 ────────────────────────────────────────────────────────────────

// extraDeps 返回一套可用的最小依赖。
func extraDeps(t *testing.T) AdminExtraDeps {
	t.Helper()
	return AdminExtraDeps{
		Groups:     &stubTreeReader{},
		Types:      &stubProductTypes{},
		Releases:   &stubReleases{},
		Products:   &stubAdminProductGetter{byID: map[uint64]*Product{}},
		SiteGroups: &stubSiteGroups{},
		ClaimsFrom: stubClaimsFrom,
	}
}

// newExtraRouter 用生产装配方式挂载两段路由。
func newExtraRouter(t *testing.T, deps AdminExtraDeps) chi.Router {
	t.Helper()
	h, err := NewAdminExtraHandler(deps)
	if err != nil {
		t.Fatalf("构造 AdminExtraHandler 失败: %v", err)
	}
	r := chi.NewRouter()
	h.MountSiteExtra(r)
	h.MountAdminExtra(r)
	return r
}

// serveExtra 执行一次请求并返回响应记录器。
func serveExtra(t *testing.T, r http.Handler, req *http.Request) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	return rec
}

// adminRequest 构造一个带管理端 claims 的请求。
func adminRequest(method, target string) *http.Request {
	req := httptest.NewRequest(method, target, nil)
	return req.WithContext(ctxWithClaims(req.Context(), adminClaims()))
}

// decodePageList 解析分页信封里的 data.list。
func decodePageList[T any](t *testing.T, rec *httptest.ResponseRecorder) []T {
	t.Helper()
	var body struct {
		Data struct {
			List []T `json:"list"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("解析分页响应失败: %v；body=%s", err, rec.Body.String())
	}
	return body.Data.List
}

// decodeData 解析成功信封里的 data 载荷。
//
// 所有 2xx 响应都套 `{code, message, data}`（httpx.WriteJSON 的唯一出口），
// 因此断言 data 的形状必须经这一层，直接把响应体反序列化成 DTO 只会拿到零值。
func decodeData[T any](t *testing.T, rec *httptest.ResponseRecorder) T {
	t.Helper()
	var env struct {
		Code int `json:"code"`
		Data T   `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
		t.Fatalf("解析成功响应失败: %v；body=%s", err, rec.Body.String())
	}
	if env.Code != 0 {
		t.Fatalf("成功响应的 code 应为 0，实际 %d；body=%s", env.Code, rec.Body.String())
	}
	return env.Data
}

// problemCode 从 problem+json 响应体里取出业务错误码。
func problemCode(t *testing.T, rec *httptest.ResponseRecorder) errs.Code {
	t.Helper()
	var p errs.Problem
	if err := json.Unmarshal(rec.Body.Bytes(), &p); err != nil {
		t.Fatalf("解析 problem 响应失败: %v；body=%s", err, rec.Body.String())
	}
	return p.Code
}

// ── 构造器 ──

// TestNewAdminExtraHandlerFailClosed 逐个依赖置 nil，必须全部拒绝。
func TestNewAdminExtraHandlerFailClosed(t *testing.T) {
	base := func() AdminExtraDeps {
		return AdminExtraDeps{
			Groups:     &stubTreeReader{},
			Types:      &stubProductTypes{},
			Releases:   &stubReleases{},
			Products:   &stubAdminProductGetter{byID: map[uint64]*Product{}},
			SiteGroups: &stubSiteGroups{},
			ClaimsFrom: stubClaimsFrom,
		}
	}
	cases := []struct {
		name    string
		breakIt func(*AdminExtraDeps)
	}{
		{"Groups", func(d *AdminExtraDeps) { d.Groups = nil }},
		{"Types", func(d *AdminExtraDeps) { d.Types = nil }},
		{"Releases", func(d *AdminExtraDeps) { d.Releases = nil }},
		{"Products", func(d *AdminExtraDeps) { d.Products = nil }},
		{"SiteGroups", func(d *AdminExtraDeps) { d.SiteGroups = nil }},
		{"ClaimsFrom", func(d *AdminExtraDeps) { d.ClaimsFrom = nil }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			deps := base()
			tc.breakIt(&deps)
			if _, err := NewAdminExtraHandler(deps); err == nil {
				t.Fatalf("%s 为 nil 时应拒绝构造", tc.name)
			}
		})
	}
}

// ── 管理端鉴权 ──

// TestAdminExtraRoutesRequireAdmin 逐条管理端路由验证 401 / 403。
func TestAdminExtraRoutesRequireAdmin(t *testing.T) {
	r := newExtraRouter(t, extraDeps(t))
	routes := []string{
		"/admin/product_groups",
		"/admin/product_types",
		"/admin/product_releases",
		"/admin/catalog/products/1",
	}
	for _, path := range routes {
		t.Run(path, func(t *testing.T) {
			rec := serveExtra(t, r, httptest.NewRequest(http.MethodGet, path, nil))
			if rec.Code != http.StatusUnauthorized {
				t.Fatalf("缺 claims 应 401，实际 %d", rec.Code)
			}

			req := httptest.NewRequest(http.MethodGet, path, nil)
			req = req.WithContext(ctxWithClaims(req.Context(), clientClaims("7")))
			rec = serveExtra(t, r, req)
			if rec.Code != http.StatusForbidden {
				t.Fatalf("client 令牌应 403，实际 %d", rec.Code)
			}
		})
	}
}

// ── 站点端点不读 claims ──

// TestSiteExtraRoutesDoNotReadClaims 用 panicClaimsFrom 证明站点端点匿名可读。
func TestSiteExtraRoutesDoNotReadClaims(t *testing.T) {
	deps := extraDeps(t)
	deps.ClaimsFrom = panicClaimsFrom
	// 站点端点要 200 必须真有数据：分组/商品不存在的 404 也会掩盖「是否读了 claims」。
	deps.SiteGroups = &stubSiteGroups{
		second: map[uint64]*ProductGroup{2: {ID: 2, Level: 2, Name: "云服务器"}},
		children: map[uint64][]ProductGroup{
			2: {{ID: 30, Level: 3, ParentID: ptrGroupID(2), Name: "轻量云", Visible: true}},
		},
		products: map[uint64][]Product{30: {{ID: 1, Name: "轻量", Status: ProductOnSale}}},
		total:    1,
	}
	r := newExtraRouter(t, deps)

	for _, path := range []string{
		"/site/product_types",
		"/site/product_groups/2/children",
		"/site/product_groups/2/products",
	} {
		t.Run(path, func(t *testing.T) {
			// 不注入任何 claims；若 handler 读了 ClaimsFrom 会 panic。
			rec := serveExtra(t, r, httptest.NewRequest(http.MethodGet, path, nil))
			if rec.Code != http.StatusOK {
				t.Fatalf("匿名请求应 200，实际 %d；body=%s", rec.Code, rec.Body.String())
			}
			if got := rec.Header().Get("Cache-Control"); !strings.Contains(got, "s-maxage") {
				t.Fatalf("站点响应应带边缘缓存头，实际 %q", got)
			}
		})
	}
}

// ── 分组树 ──

// TestAdminProductGroupsTree 返回完整三级树，并校验节点字段映射。
func TestAdminProductGroupsTree(t *testing.T) {
	slug := "cloud"
	code := "cloud_server"
	rows := []ProductGroup{
		{ID: 1, Level: 1, Code: &code, Name: "云产品", Slug: &slug, SortOrder: 1, Visible: true},
		{ID: 2, Level: 2, ParentID: ptrGroupID(1), Name: "云服务器", SortOrder: 1, Visible: true},
		{ID: 3, Level: 3, ParentID: ptrGroupID(2), Name: "轻量云", SortOrder: 2, Visible: false},
	}
	deps := extraDeps(t)
	deps.Groups = &stubTreeReader{rows: rows}
	r := newExtraRouter(t, deps)

	rec := serveExtra(t, r, adminRequest(http.MethodGet, "/admin/product_groups"))
	if rec.Code != http.StatusOK {
		t.Fatalf("期望 200，实际 %d；body=%s", rec.Code, rec.Body.String())
	}

	body := decodeData[adminGroupListResponse](t, rec)
	if len(body.Data) != 1 {
		t.Fatalf("一级分组应有 1 个，实际 %d", len(body.Data))
	}
	node := body.Data[0]
	if node.ID != "1" || node.Level != 1 || node.Name != "云产品" || !node.Enabled {
		t.Fatalf("一级节点映射错误: %+v", node)
	}
	if node.Slug == nil || *node.Slug != slug {
		t.Fatalf("slug 应透传，实际 %v", node.Slug)
	}
	if len(node.Children) != 1 || len(node.Children[0].Children) != 1 {
		t.Fatalf("应有三层节点，实际 %+v", node.Children)
	}
	leaf := node.Children[0].Children[0]
	if leaf.Enabled {
		t.Fatal("隐藏分组的 enabled 应为 false")
	}
	if leaf.ParentID == nil || *leaf.ParentID != "2" {
		t.Fatalf("三级节点父 ID 应为 \"2\"，实际 %v", leaf.ParentID)
	}
}

// TestAdminProductGroupsLevelFilter 验证 level=2 以二级为根输出。
func TestAdminProductGroupsLevelFilter(t *testing.T) {
	rows := []ProductGroup{
		{ID: 1, Level: 1, Name: "A", Visible: true},
		{ID: 2, Level: 1, Name: "B", Visible: true},
		{ID: 10, Level: 2, ParentID: ptrGroupID(1), Name: "A-1", Visible: true},
		{ID: 11, Level: 2, ParentID: ptrGroupID(2), Name: "B-1", Visible: true},
		{ID: 20, Level: 3, ParentID: ptrGroupID(10), Name: "A-1-a", Visible: true},
	}
	deps := extraDeps(t)
	deps.Groups = &stubTreeReader{rows: rows}
	r := newExtraRouter(t, deps)

	rec := serveExtra(t, r, adminRequest(http.MethodGet, "/admin/product_groups?level=2"))
	if rec.Code != http.StatusOK {
		t.Fatalf("期望 200，实际 %d；body=%s", rec.Code, rec.Body.String())
	}
	body := decodeData[adminGroupListResponse](t, rec)
	if len(body.Data) != 2 {
		t.Fatalf("level=2 应返回 2 个根节点，实际 %d", len(body.Data))
	}
	for _, node := range body.Data {
		if node.Level != 2 {
			t.Fatalf("level=2 的根节点层级应为 2，实际 %d", node.Level)
		}
	}
	// A-1 下有一个三级子节点，B-1 没有。
	if len(body.Data[0].Children) != 1 {
		t.Fatalf("A-1 应有 1 个三级子节点，实际 %d", len(body.Data[0].Children))
	}
	if len(body.Data[1].Children) != 0 {
		t.Fatalf("B-1 不应有子节点，实际 %d", len(body.Data[1].Children))
	}
}

// TestAdminProductGroupsRejectsBadLevel 验证 level 非法值返回 422。
func TestAdminProductGroupsRejectsBadLevel(t *testing.T) {
	r := newExtraRouter(t, extraDeps(t))
	for _, raw := range []string{"0", "4", "abc", "-1"} {
		t.Run(raw, func(t *testing.T) {
			rec := serveExtra(t, r, adminRequest(http.MethodGet, "/admin/product_groups?level="+raw))
			if rec.Code != http.StatusUnprocessableEntity {
				t.Fatalf("level=%s 应 422，实际 %d", raw, rec.Code)
			}
		})
	}
}

// TestAdminProductGroupsBrokenData 坏结构（孤儿）必须 422 并带问题清单。
func TestAdminProductGroupsBrokenData(t *testing.T) {
	rows := []ProductGroup{
		{ID: 9, Level: 2, ParentID: ptrGroupID(404), Name: "孤儿", Visible: true},
	}
	deps := extraDeps(t)
	deps.Groups = &stubTreeReader{rows: rows}
	r := newExtraRouter(t, deps)

	rec := serveExtra(t, r, adminRequest(http.MethodGet, "/admin/product_groups"))
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("孤儿分组应 422，实际 %d；body=%s", rec.Code, rec.Body.String())
	}
	if code := problemCode(t, rec); code != errs.CodeCATGroupTreeInvalid {
		t.Fatalf("错误码应为 CAT_GROUP_TREE_INVALID，实际 %s", code)
	}
}

// TestAdminProductGroupsRepoFailure 仓储故障归一为 500。
func TestAdminProductGroupsRepoFailure(t *testing.T) {
	deps := extraDeps(t)
	deps.Groups = &stubTreeReader{err: errors.New("db down")}
	r := newExtraRouter(t, deps)

	rec := serveExtra(t, r, adminRequest(http.MethodGet, "/admin/product_groups"))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("仓储故障应 500，实际 %d", rec.Code)
	}
}

// ── 产品类型 ──

// TestAdminProductTypesIncludeDisabled 管理端必须看到停用类型。
func TestAdminProductTypesIncludeDisabled(t *testing.T) {
	consoleKey := "compute"
	types := &stubProductTypes{items: []ProductType{
		{ID: 1, Code: "cloud_server", Label: "云服务器", Icon: "Platform",
			ConsoleTemplateKey: &consoleKey, BillingMode: BillingRecurring,
			FulfillmentMode: FulfillProvisioning, SortOrder: 1, Enabled: true},
		{ID: 2, Code: "domain", Label: "域名", BillingMode: BillingOneTime,
			FulfillmentMode: FulfillManual, SortOrder: 2, Enabled: false},
	}}
	deps := extraDeps(t)
	deps.Types = types
	r := newExtraRouter(t, deps)

	rec := serveExtra(t, r, adminRequest(http.MethodGet, "/admin/product_types"))
	if rec.Code != http.StatusOK {
		t.Fatalf("期望 200，实际 %d；body=%s", rec.Code, rec.Body.String())
	}
	if types.lastOnly {
		t.Fatal("管理端应请求 onlyEnabled=false（需要看到停用类型）")
	}
	body := decodeData[productTypeListResponse](t, rec)
	if len(body.Data) != 2 {
		t.Fatalf("应返回 2 个类型，实际 %d", len(body.Data))
	}
	if body.Data[0].ConsoleTemplateCode == nil || *body.Data[0].ConsoleTemplateCode != consoleKey {
		t.Fatalf("console_template_code 应透传，实际 %v", body.Data[0].ConsoleTemplateCode)
	}
	if body.Data[1].Enabled {
		t.Fatal("停用类型的 enabled 应为 false")
	}
	if body.Data[0].Name != "云服务器" {
		t.Fatalf("label 应映射为 name，实际 %q", body.Data[0].Name)
	}
}

// TestSiteProductTypesOnlyEnabled 站点只下发启用类型，并带缓存头。
func TestSiteProductTypesOnlyEnabled(t *testing.T) {
	types := &stubProductTypes{items: []ProductType{
		{ID: 1, Code: "cloud_server", Label: "云服务器", Enabled: true},
	}}
	deps := extraDeps(t)
	deps.Types = types
	r := newExtraRouter(t, deps)

	rec := serveExtra(t, r, httptest.NewRequest(http.MethodGet, "/site/product_types", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("期望 200，实际 %d", rec.Code)
	}
	if !types.lastOnly {
		t.Fatal("站点应请求 onlyEnabled=true")
	}
}

// TestProductTypesRepoFailure 仓储故障归一为 500（两个端点同口径）。
func TestProductTypesRepoFailure(t *testing.T) {
	deps := extraDeps(t)
	deps.Types = &stubProductTypes{err: errors.New("db down")}
	r := newExtraRouter(t, deps)

	for _, path := range []string{"/admin/product_types", "/site/product_types"} {
		if path == "/admin/product_types" {
			rec := serveExtra(t, r, adminRequest(http.MethodGet, path))
			if rec.Code != http.StatusInternalServerError {
				t.Fatalf("%s 仓储故障应 500，实际 %d", path, rec.Code)
			}
			continue
		}
		rec := serveExtra(t, r, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("%s 仓储故障应 500，实际 %d", path, rec.Code)
		}
	}
}

// ── 发布包 ──

// TestAdminProductReleasesHappy 成功路径：状态映射、快照透传、分页信封。
func TestAdminProductReleasesHappy(t *testing.T) {
	publishedAt := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	createdAt := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	approvalID := uint64(88)
	releases := &stubReleases{
		total: 1,
		items: []ProductReleaseSummary{{
			ID: 7, ProductID: 3, Version: 4, Status: ReleaseStatusPublished,
			Snapshot:    json.RawMessage(`{"price_cents":1000}`),
			ApprovalID:  &approvalID,
			PublishedAt: &publishedAt,
			CreatedAt:   &createdAt,
			Reason:      "首发",
			Checksum:    "abc123",
		}},
	}
	deps := extraDeps(t)
	deps.Releases = releases
	r := newExtraRouter(t, deps)

	rec := serveExtra(t, r, adminRequest(http.MethodGet, "/admin/product_releases?product_id=3&status=published&page=2&page_size=10"))
	if rec.Code != http.StatusOK {
		t.Fatalf("期望 200，实际 %d；body=%s", rec.Code, rec.Body.String())
	}
	if releases.last.ProductID == nil || *releases.last.ProductID != 3 {
		t.Fatalf("product_id 过滤未透传: %+v", releases.last)
	}
	if releases.last.Status == nil || *releases.last.Status != ReleaseStatusPublished {
		t.Fatalf("status 过滤未透传: %+v", releases.last)
	}
	if releases.last.Page != 2 || releases.last.PageSize != 10 {
		t.Fatalf("分页未透传: %+v", releases.last)
	}

	items := decodePageList[adminReleaseResponse](t, rec)
	if len(items) != 1 {
		t.Fatalf("应返回 1 条，实际 %d", len(items))
	}
	item := items[0]
	if item.ID != "7" || item.ProductID != "3" || item.Status != "published" || item.Version != 4 {
		t.Fatalf("字段映射错误: %+v", item)
	}
	if item.ApprovalID == nil || *item.ApprovalID != "88" {
		t.Fatalf("approval_id 应为 \"88\"，实际 %v", item.ApprovalID)
	}
	if string(item.Snapshot) != `{"price_cents":1000}` {
		t.Fatalf("snapshot 应原样透传，实际 %s", item.Snapshot)
	}
}

// TestAdminProductReleasesDropsInvalidSnapshot 非法 JSON 快照必须被丢弃而不是让写响应失败。
func TestAdminProductReleasesDropsInvalidSnapshot(t *testing.T) {
	releases := &stubReleases{
		total: 1,
		items: []ProductReleaseSummary{{
			ID: 7, ProductID: 3, Version: 1, Status: ReleaseStatusDraft,
			Snapshot: json.RawMessage(`{not json`),
		}},
	}
	deps := extraDeps(t)
	deps.Releases = releases
	r := newExtraRouter(t, deps)

	rec := serveExtra(t, r, adminRequest(http.MethodGet, "/admin/product_releases"))
	if rec.Code != http.StatusOK {
		t.Fatalf("非法快照不应让请求失败，实际 %d；body=%s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "not json") {
		t.Fatalf("非法快照不应出现在响应里: %s", rec.Body.String())
	}
}

// TestAdminProductReleasesRejectsBadStatus status 不在闭集内必须 422。
func TestAdminProductReleasesRejectsBadStatus(t *testing.T) {
	r := newExtraRouter(t, extraDeps(t))
	rec := serveExtra(t, r, adminRequest(http.MethodGet, "/admin/product_releases?status=reviewing"))
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("非法 status 应 422，实际 %d", rec.Code)
	}
}

// TestAdminProductReleasesRejectsBadProductID product_id 非正整数必须 422。
func TestAdminProductReleasesRejectsBadProductID(t *testing.T) {
	r := newExtraRouter(t, extraDeps(t))
	for _, raw := range []string{"0", "-1", "abc"} {
		rec := serveExtra(t, r, adminRequest(http.MethodGet, "/admin/product_releases?product_id="+raw))
		if rec.Code != http.StatusUnprocessableEntity {
			t.Fatalf("product_id=%s 应 422，实际 %d", raw, rec.Code)
		}
	}
}

// TestAdminProductReleasesPaging 越界 page 返回空页而不是报错。
func TestAdminProductReleasesPaging(t *testing.T) {
	releases := &stubReleases{items: []ProductReleaseSummary{}, total: 0}
	deps := extraDeps(t)
	deps.Releases = releases
	r := newExtraRouter(t, deps)

	rec := serveExtra(t, r, adminRequest(http.MethodGet, "/admin/product_releases?page=999999"))
	if rec.Code != http.StatusOK {
		t.Fatalf("越界 page 应 200 空页，实际 %d", rec.Code)
	}
	items := decodePageList[adminReleaseResponse](t, rec)
	if len(items) != 0 {
		t.Fatalf("应返回空列表，实际 %d", len(items))
	}

	// page_size 越界是 422（httpx.ParsePage 的约束，不是归一化）。
	rec = serveExtra(t, r, adminRequest(http.MethodGet, "/admin/product_releases?page_size=101"))
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("page_size=101 应 422，实际 %d", rec.Code)
	}
}

// TestAdminProductReleasesRepoFailure 仓储故障归一为 500。
func TestAdminProductReleasesRepoFailure(t *testing.T) {
	deps := extraDeps(t)
	deps.Releases = &stubReleases{err: errors.New("db down")}
	r := newExtraRouter(t, deps)

	rec := serveExtra(t, r, adminRequest(http.MethodGet, "/admin/product_releases"))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("仓储故障应 500，实际 %d", rec.Code)
	}
}

// TestProductReleaseStatusMapping 契约状态与落库状态的映射必须双向自洽。
func TestProductReleaseStatusMapping(t *testing.T) {
	cases := []struct {
		dbStatus string
		want     ProductReleaseStatus
	}{
		{"draft", ReleaseStatusDraft},
		{"reviewing", ReleaseStatusPendingApproval},
		{"approved", ReleaseStatusApproved},
		{"scheduled", ReleaseStatusApproved},
		{"published", ReleaseStatusPublished},
		{"offline", ReleaseStatusRolledBack},
		{"superseded", ReleaseStatusRolledBack},
	}
	for _, tc := range cases {
		t.Run(tc.dbStatus, func(t *testing.T) {
			got, err := ProductReleaseStatusFromDB(tc.dbStatus)
			if err != nil {
				t.Fatalf("合法落库状态不应报错: %v", err)
			}
			if got != tc.want {
				t.Fatalf("%s 应映射为 %s，实际 %s", tc.dbStatus, tc.want, got)
			}
			// DBLabels 必须能反查回原落库状态（过滤集合的完备性）。
			found := false
			for _, label := range got.DBLabels() {
				if label == tc.dbStatus {
					found = true
				}
			}
			if !found {
				t.Fatalf("%s 的 DBLabels 未覆盖 %s：%v", got, tc.dbStatus, got.DBLabels())
			}
		})
	}

	if _, err := ProductReleaseStatusFromDB("bogus"); err == nil {
		t.Fatal("非法落库状态必须报错")
	}
	if ProductReleaseStatus("bogus").Valid() {
		t.Fatal("非法契约状态不应 Valid")
	}
}

// ── 商品详情 ──

// TestAdminGetProductIncludesDeleted 已软删商品管理端必须能打开。
func TestAdminGetProductIncludesDeleted(t *testing.T) {
	deletedAt := time.Date(2026, 11, 2, 0, 0, 0, 0, time.UTC)
	getter := &stubAdminProductGetter{byID: map[uint64]*Product{
		5: {ID: 5, Name: "下架商品", ProductTypeCode: "cloud_server",
			PricingCents:  map[BillingCycle]int64{CycleMonthly: 9900},
			SetupFeeCents: 100, Stock: -1, Status: ProductOffSale, DeletedAt: &deletedAt},
	}}
	deps := extraDeps(t)
	deps.Products = getter
	r := newExtraRouter(t, deps)

	rec := serveExtra(t, r, adminRequest(http.MethodGet, "/admin/catalog/products/5"))
	if rec.Code != http.StatusOK {
		t.Fatalf("已软删商品应 200，实际 %d；body=%s", rec.Code, rec.Body.String())
	}
	body := decodeData[adminProductResponse](t, rec)
	if body.DeletedAt == nil {
		t.Fatal("deleted_at 应非 null")
	}
	if body.PricingCents["monthly"] != 9900 {
		t.Fatalf("金额必须保持整数分，实际 %v", body.PricingCents)
	}
	if body.Status != string(ProductOffSale) {
		t.Fatalf("状态应为 off_sale，实际 %q", body.Status)
	}
}

// TestAdminGetProductNotFound 不存在返回 404 + CAT_PRODUCT_NOT_FOUND。
func TestAdminGetProductNotFound(t *testing.T) {
	r := newExtraRouter(t, extraDeps(t))
	rec := serveExtra(t, r, adminRequest(http.MethodGet, "/admin/catalog/products/404"))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("不存在应 404，实际 %d", rec.Code)
	}
	if code := problemCode(t, rec); code != errs.CodeCATProductNotFound {
		t.Fatalf("错误码应为 CAT_PRODUCT_NOT_FOUND，实际 %s", code)
	}
}

// TestAdminGetProductRejectsBadID 非正整数 ID → 422。
func TestAdminGetProductRejectsBadID(t *testing.T) {
	r := newExtraRouter(t, extraDeps(t))
	for _, raw := range []string{"0", "abc", "-5"} {
		rec := serveExtra(t, r, adminRequest(http.MethodGet, "/admin/catalog/products/"+raw))
		if rec.Code != http.StatusUnprocessableEntity {
			t.Fatalf("ID=%s 应 422，实际 %d", raw, rec.Code)
		}
	}
}

// TestAdminGetProductRepoFailure 仓储故障归一为 500。
func TestAdminGetProductRepoFailure(t *testing.T) {
	deps := extraDeps(t)
	deps.Products = &stubAdminProductGetter{err: errors.New("db down")}
	r := newExtraRouter(t, deps)

	rec := serveExtra(t, r, adminRequest(http.MethodGet, "/admin/catalog/products/1"))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("仓储故障应 500，实际 %d", rec.Code)
	}
}

// ── 站点子分组 ──

// TestSiteGroupChildrenHappy 返回可见三级子分组。
func TestSiteGroupChildrenHappy(t *testing.T) {
	slug := "light"
	groups := &stubSiteGroups{
		second: map[uint64]*ProductGroup{2: {ID: 2, Level: 2, Name: "云服务器"}},
		children: map[uint64][]ProductGroup{
			2: {{ID: 30, Level: 3, ParentID: ptrGroupID(2), Name: "轻量云", Slug: &slug, SortOrder: 1, Visible: true}},
		},
	}
	deps := extraDeps(t)
	deps.SiteGroups = groups
	r := newExtraRouter(t, deps)

	rec := serveExtra(t, r, httptest.NewRequest(http.MethodGet, "/site/product_groups/2/children", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("期望 200，实际 %d；body=%s", rec.Code, rec.Body.String())
	}
	body := decodeData[siteGroupListResponse](t, rec)
	if len(body.Data) != 1 {
		t.Fatalf("应有 1 个子分组，实际 %d", len(body.Data))
	}
	if body.Data[0].ID != "30" || body.Data[0].Slug != slug {
		t.Fatalf("字段映射错误: %+v", body.Data[0])
	}
	if body.Data[0].ParentID == nil || *body.Data[0].ParentID != "2" {
		t.Fatalf("parent_id 应为 \"2\"，实际 %v", body.Data[0].ParentID)
	}
}

// TestSiteGroupChildrenInvisible404 不可见（或不存在）的分组对外 404。
func TestSiteGroupChildrenInvisible404(t *testing.T) {
	r := newExtraRouter(t, extraDeps(t))
	rec := serveExtra(t, r, httptest.NewRequest(http.MethodGet, "/site/product_groups/99/children", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("不可见分组应 404，实际 %d", rec.Code)
	}
	if code := problemCode(t, rec); code != errs.CodePLTNotFound {
		t.Fatalf("错误码应为 PLT_NOT_FOUND，实际 %s", code)
	}
}

// TestSiteGroupChildrenEmptyIs200 可见分组下没有子分组 → 200 空列表（不是 404）。
func TestSiteGroupChildrenEmptyIs200(t *testing.T) {
	groups := &stubSiteGroups{
		second:   map[uint64]*ProductGroup{2: {ID: 2, Level: 2, Name: "空分组"}},
		children: map[uint64][]ProductGroup{},
	}
	deps := extraDeps(t)
	deps.SiteGroups = groups
	r := newExtraRouter(t, deps)

	rec := serveExtra(t, r, httptest.NewRequest(http.MethodGet, "/site/product_groups/2/children", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("空分组应 200，实际 %d", rec.Code)
	}
	body := decodeData[siteGroupListResponse](t, rec)
	// `[]` 而不是 `null`：前端 .map 对 null 会崩。
	if body.Data == nil {
		t.Fatal("空列表必须序列化为 []，不能是 null")
	}
	if len(body.Data) != 0 {
		t.Fatalf("应返回空列表，实际 %d", len(body.Data))
	}
}

// TestSiteGroupChildrenRepoFailure 仓储故障归一为 500。
func TestSiteGroupChildrenRepoFailure(t *testing.T) {
	deps := extraDeps(t)
	deps.SiteGroups = &stubSiteGroups{err: errors.New("db down")}
	r := newExtraRouter(t, deps)

	rec := serveExtra(t, r, httptest.NewRequest(http.MethodGet, "/site/product_groups/2/children", nil))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("仓储故障应 500，实际 %d", rec.Code)
	}
}

// ── 分组商品 ──

// TestSiteGroupProductsThirdLevel 三级分组：只查该分组本身。
func TestSiteGroupProductsThirdLevel(t *testing.T) {
	groups := &stubSiteGroups{
		third: map[uint64]*ProductGroup{30: {ID: 30, Level: 3, Name: "轻量云"}},
		products: map[uint64][]Product{
			30: {{ID: 1, Name: "轻量 1H1G", ProductTypeCode: "cloud_server",
				PricingCents: map[BillingCycle]int64{CycleMonthly: 3000},
				Stock:        5, Status: ProductOnSale}},
		},
		total: 1,
	}
	deps := extraDeps(t)
	deps.SiteGroups = groups
	r := newExtraRouter(t, deps)

	rec := serveExtra(t, r, httptest.NewRequest(http.MethodGet, "/site/product_groups/30/products?page=2&page_size=5", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("期望 200，实际 %d；body=%s", rec.Code, rec.Body.String())
	}
	if groups.listCalls != 1 {
		t.Fatalf("应查询 1 次，实际 %d", groups.listCalls)
	}
	if groups.lastLimit != 5 || groups.lastOff != 5 {
		t.Fatalf("分页应透传 limit=5 offset=5，实际 limit=%d offset=%d", groups.lastLimit, groups.lastOff)
	}
	items := decodePageList[productResponse](t, rec)
	if len(items) != 1 || items[0].ID != "1" {
		t.Fatalf("应返回 1 条商品，实际 %+v", items)
	}
	if items[0].Status != string(ProductOnSale) {
		t.Fatalf("状态应为 on_sale，实际 %q", items[0].Status)
	}
}

// TestSiteGroupProductsSecondLevel 二级分组：汇总其下全部可见三级分组的商品。
func TestSiteGroupProductsSecondLevel(t *testing.T) {
	groups := &stubSiteGroups{
		second: map[uint64]*ProductGroup{2: {ID: 2, Level: 2, Name: "云服务器"}},
		children: map[uint64][]ProductGroup{
			2: {
				{ID: 30, Level: 3, Name: "轻量云", Visible: true},
				{ID: 31, Level: 3, Name: "标准云", Visible: true},
			},
		},
		products: map[uint64][]Product{
			30: {{ID: 1, Name: "轻量", Status: ProductOnSale}},
			31: {{ID: 2, Name: "标准", Status: ProductOnSale}},
		},
		total: 2,
	}
	deps := extraDeps(t)
	deps.SiteGroups = groups
	r := newExtraRouter(t, deps)

	rec := serveExtra(t, r, httptest.NewRequest(http.MethodGet, "/site/product_groups/2/products", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("期望 200，实际 %d；body=%s", rec.Code, rec.Body.String())
	}
	items := decodePageList[productResponse](t, rec)
	if len(items) != 2 {
		t.Fatalf("应汇总两个三级分组的商品，实际 %d", len(items))
	}
}

// TestSiteGroupProductsAmbiguousID 二级与三级同号 → 422（不静默挑一边）。
func TestSiteGroupProductsAmbiguousID(t *testing.T) {
	groups := &stubSiteGroups{
		second: map[uint64]*ProductGroup{7: {ID: 7, Level: 2, Name: "二级 7"}},
		third:  map[uint64]*ProductGroup{7: {ID: 7, Level: 3, Name: "三级 7"}},
	}
	deps := extraDeps(t)
	deps.SiteGroups = groups
	r := newExtraRouter(t, deps)

	rec := serveExtra(t, r, httptest.NewRequest(http.MethodGet, "/site/product_groups/7/products", nil))
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("二义性 ID 应 422，实际 %d；body=%s", rec.Code, rec.Body.String())
	}
	if groups.listCalls != 0 {
		t.Fatal("二义性 ID 不应发起商品查询")
	}
}

// TestSiteGroupProductsNotFound 都不命中 → 404。
func TestSiteGroupProductsNotFound(t *testing.T) {
	r := newExtraRouter(t, extraDeps(t))
	rec := serveExtra(t, r, httptest.NewRequest(http.MethodGet, "/site/product_groups/99/products", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("不存在应 404，实际 %d", rec.Code)
	}
}

// TestSiteGroupProductsSecondWithoutChildren 二级分组无可见三级 → 空页且不查商品。
func TestSiteGroupProductsSecondWithoutChildren(t *testing.T) {
	groups := &stubSiteGroups{
		second:   map[uint64]*ProductGroup{2: {ID: 2, Level: 2, Name: "空分组"}},
		children: map[uint64][]ProductGroup{},
	}
	deps := extraDeps(t)
	deps.SiteGroups = groups
	r := newExtraRouter(t, deps)

	rec := serveExtra(t, r, httptest.NewRequest(http.MethodGet, "/site/product_groups/2/products", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("期望 200，实际 %d", rec.Code)
	}
	if groups.listCalls != 0 {
		t.Fatal("没有可见子分组时不应发起商品查询")
	}
	items := decodePageList[productResponse](t, rec)
	if len(items) != 0 {
		t.Fatalf("应返回空列表，实际 %d", len(items))
	}
}

// TestSiteGroupProductsRejectsBadID 非正整数 ID → 422。
func TestSiteGroupProductsRejectsBadID(t *testing.T) {
	r := newExtraRouter(t, extraDeps(t))
	rec := serveExtra(t, r, httptest.NewRequest(http.MethodGet, "/site/product_groups/0/products", nil))
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("ID=0 应 422，实际 %d", rec.Code)
	}
}

// TestSiteGroupProductsRepoFailure 仓储故障归一为 500。
func TestSiteGroupProductsRepoFailure(t *testing.T) {
	deps := extraDeps(t)
	deps.SiteGroups = &stubSiteGroups{
		third: map[uint64]*ProductGroup{30: {ID: 30, Level: 3, Name: "轻量云"}},
		err:   errors.New("db down"),
	}
	r := newExtraRouter(t, deps)

	rec := serveExtra(t, r, httptest.NewRequest(http.MethodGet, "/site/product_groups/30/products", nil))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("仓储故障应 500，实际 %d", rec.Code)
	}
}

// ── 辅助 ──

// assertProblem 断言 problem+json 的 Content-Type。
func TestExtraProblemContentType(t *testing.T) {
	r := newExtraRouter(t, extraDeps(t))
	rec := serveExtra(t, r, httptest.NewRequest(http.MethodGet, "/admin/product_groups", nil))
	if got := rec.Header().Get("Content-Type"); got != "application/problem+json" {
		t.Fatalf("错误响应 Content-Type 应为 problem+json，实际 %q", got)
	}
	_ = fmt.Sprintf // 保留 fmt 供将来断言文案使用
}
