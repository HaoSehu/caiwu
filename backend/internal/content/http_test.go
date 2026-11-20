package content

// HTTP 层单测：路由装配、公开端匿名可读、管理端鉴权与审计主体、
// 请求解析的拒绝路径、错误映射与 DTO 形状。
//
// 用 httptest + 领域替身驱动，不连数据库：
//   - 公开端（/site/*）**不得**读 claims——这里用计数替身锁住该边界；
//   - 管理端缺 claims → 401、client 令牌 → 403、主体非法 → 403（不回退 0）；
//   - 非法参数（缺 kind、slug 形状、枚举、分页、未知字段）→ 422；
//   - 成功路径断言分页信封 `{data, meta, links}` 与 ID 字符串化。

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
	"caiwu/reconstruction/internal/platform/httpx"
)

const (
	testSiteArticlesPath  = "/site/articles"
	testSiteCatsPath      = "/site/article_categories"
	testAdminArticlesPath = "/admin/content/articles"

	testProblemContentType = "application/problem+json"
	testAdminSubject       = "42"
	testCacheControlHeader = "Cache-Control"
)

// claimsCtxKey 是测试里注入 claims 的 context key。
//
// 用 context 注入而不是闭包变量：每个请求可以携带不同主体，
// 且能直接验证「handler 从 ctx 取身份」这条契约。
type claimsCtxKey struct{}

func claimsFromCtx(ctx context.Context) (*authz.Claims, bool) {
	c, ok := ctx.Value(claimsCtxKey{}).(*authz.Claims)
	return c, ok
}

func withClaims(r *http.Request, c *authz.Claims) *http.Request {
	return r.WithContext(context.WithValue(r.Context(), claimsCtxKey{}, c))
}

// ── 替身 ────────────────────────────────────────────────────────────────

// stubPublicBySlug 是公开端按 slug 读取的替身。
//
// err 与 rows 二选一：err 非 nil 时优先返回（用于驱动错误映射）。
type stubPublicBySlug struct {
	rows  map[string]Article
	err   error
	calls int
}

func (s *stubPublicBySlug) GetPublicBySlug(_ context.Context, slug string) (*Article, error) {
	s.calls++
	if s.err != nil {
		return nil, s.err
	}
	row, ok := s.rows[slug]
	if !ok {
		return nil, ErrArticleNotFound
	}
	cp := row
	return &cp, nil
}

// stubAdminLister 是管理端列表替身，记录收到的查询条件供断言。
type stubAdminLister struct {
	rows      []Article
	total     int64
	err       error
	lastQuery AdminArticleQuery
	calls     int
}

func (s *stubAdminLister) ListAdmin(_ context.Context, q AdminArticleQuery) ([]Article, int64, error) {
	s.calls++
	s.lastQuery = q
	if s.err != nil {
		return nil, 0, s.err
	}
	return s.rows, s.total, nil
}

// stubArticleUpdater 是修改文章的替身。
type stubArticleUpdater struct {
	result    *Article
	err       error
	lastID    uint64
	lastInput *ArticleInput
	lastActor uint64
	calls     int
}

func (s *stubArticleUpdater) Update(_ context.Context, id uint64, in *ArticleInput, actorID uint64) (*Article, error) {
	s.calls++
	s.lastID = id
	s.lastInput = in
	s.lastActor = actorID
	if s.err != nil {
		return nil, s.err
	}
	return s.result, nil
}

// ── 装配辅助 ────────────────────────────────────────────────────────────

// baseDeps 返回一套可用的最小依赖（空仓储 + 空替身）。
func baseDeps(t *testing.T) HandlerDeps {
	t.Helper()
	cats := &memCategories{}
	return HandlerDeps{
		Articles:       mustArticleService(t, newMemArticles(), cats),
		Categories:     mustCategoryService(t, cats),
		PublicArticles: &stubPublicBySlug{rows: map[string]Article{}},
		AdminArticles:  &stubAdminLister{},
		ArticleUpdates: &stubArticleUpdater{},
		ClaimsFrom:     claimsFromCtx,
	}
}

// newTestRouter 用生产装配方式挂载两段路由（公开段与管理端段）。
func newTestRouter(t *testing.T, deps HandlerDeps) chi.Router {
	t.Helper()
	h, err := NewHandler(deps)
	if err != nil {
		t.Fatalf("构造 Handler 失败: %v", err)
	}
	r := chi.NewRouter()
	h.MountSite(r)
	h.MountAdmin(r)
	return r
}

// serve 执行一次请求并返回响应记录器。
func serve(t *testing.T, r http.Handler, req *http.Request) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	return rec
}

func adminClaims(subject string) *authz.Claims {
	return &authz.Claims{Subject: subject, Type: authz.TypAdmin}
}

// jsonRequest 构造带 JSON 体的请求。
func jsonRequest(t *testing.T, method, target string, payload any) *http.Request {
	t.Helper()
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("序列化请求体失败: %v", err)
	}
	req := httptest.NewRequest(method, target, strings.NewReader(string(raw)))
	req.Header.Set("Content-Type", "application/json")
	return req
}

// decodeProblem 解析 RFC 9457 响应体。
func decodeProblem(t *testing.T, rec *httptest.ResponseRecorder) errs.Problem {
	t.Helper()
	if ct := rec.Header().Get("Content-Type"); ct != testProblemContentType {
		t.Fatalf("错误响应 Content-Type 应为 %s，实际 %q", testProblemContentType, ct)
	}
	var p errs.Problem
	if err := json.Unmarshal(rec.Body.Bytes(), &p); err != nil {
		t.Fatalf("解析 problem 失败: %v（body=%s）", err, rec.Body.String())
	}
	return p
}

// pageEnvelope 是列表响应的解码形状。
type pageEnvelope = httpx.PageEnvelope[map[string]any]

func decodePage(t *testing.T, rec *httptest.ResponseRecorder) pageEnvelope {
	t.Helper()
	var env pageEnvelope
	if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
		t.Fatalf("解析分页响应失败: %v（body=%s）", err, rec.Body.String())
	}
	return env
}

// requireProblem 断言状态码与业务错误码。
func requireProblem(t *testing.T, rec *httptest.ResponseRecorder, status int, code errs.Code, why string) {
	t.Helper()
	p := decodeProblem(t, rec)
	if rec.Code != status || p.Status != status {
		t.Fatalf("%s：期望 HTTP %d，实际 %d（problem.status=%d）", why, status, rec.Code, p.Status)
	}
	if p.Code != code {
		t.Fatalf("%s：期望错误码 %s，实际 %s（detail=%s）", why, code, p.Code, p.Detail)
	}
}

// ── 构造器 ──────────────────────────────────────────────────────────────

func TestNewHandlerFailClosed(t *testing.T) {
	cases := []struct {
		name string
		drop func(*HandlerDeps)
	}{
		{"Articles", func(d *HandlerDeps) { d.Articles = nil }},
		{"Categories", func(d *HandlerDeps) { d.Categories = nil }},
		{"PublicArticles", func(d *HandlerDeps) { d.PublicArticles = nil }},
		{"AdminArticles", func(d *HandlerDeps) { d.AdminArticles = nil }},
		{"ArticleUpdates", func(d *HandlerDeps) { d.ArticleUpdates = nil }},
		{"ClaimsFrom", func(d *HandlerDeps) { d.ClaimsFrom = nil }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			deps := baseDeps(t)
			tc.drop(&deps)
			if _, err := NewHandler(deps); err == nil {
				t.Fatalf("缺少 %s 时应拒绝构造（fail-closed）", tc.name)
			}
		})
	}
}

// ── /site：公开可读 ─────────────────────────────────────────────────────

func TestSiteListArticlesSuccess(t *testing.T) {
	deps := baseDeps(t)
	repo := newMemArticles(
		articleRow(1, TypeNotice, ArticlePublished),
		articleRow(2, TypeNotice, ArticleDraft),
	)
	cats := &memCategories{}
	deps.Articles = mustArticleService(t, repo, cats)
	deps.Categories = mustCategoryService(t, cats)
	r := newTestRouter(t, deps)

	rec := serve(t, r, httptest.NewRequest(http.MethodGet,
		testSiteArticlesPath+"?kind=notice", http.NoBody))
	if rec.Code != http.StatusOK {
		t.Fatalf("期望 200，实际 %d（body=%s）", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get(testCacheControlHeader); got != siteCacheControl {
		t.Fatalf("公开端应带站点缓存头，实际 %q", got)
	}

	env := decodePage(t, rec)
	if len(env.Data.List) != 1 {
		t.Fatalf("已发布文章应只有 1 条（草稿不得出现），实际 %d", len(env.Data.List))
	}
	if env.Data.List[0]["id"] != "1" {
		t.Fatalf("ID 必须序列化为字符串 \"1\"，实际 %v", env.Data.List[0]["id"])
	}
	if _, ok := env.Data.List[0]["content"]; ok {
		t.Fatal("公开列表不应返回正文（LONGTEXT 不进列表）")
	}
	if env.Data.Total != 1 || env.Data.Page != 1 || env.Data.PageSize != httpx.DefaultPageSize {
		t.Fatalf("分页元数据不符：%+v", env.Data)
	}
}

func TestSiteListArticlesRejectsMissingKind(t *testing.T) {
	r := newTestRouter(t, baseDeps(t))
	rec := serve(t, r, httptest.NewRequest(http.MethodGet, testSiteArticlesPath, http.NoBody))
	requireProblem(t, rec, http.StatusUnprocessableEntity, errs.CodePLTValidationFailed, "缺少 kind")
}

func TestSiteListArticlesRejectsBadParams(t *testing.T) {
	r := newTestRouter(t, baseDeps(t))
	cases := []struct {
		target string
		why    string
	}{
		{testSiteArticlesPath + "?kind=page", "kind 不在枚举内"},
		{testSiteArticlesPath + "?kind=notice&page_size=101", "page_size 超上限"},
		{testSiteArticlesPath + "?kind=notice&page=0", "page 非正"},
		{testSiteArticlesPath + "?kind=notice&category_id=0", "category_id 为 0"},
		{testSiteArticlesPath + "?kind=notice&category_id=abc", "category_id 非数字"},
	}
	for _, tc := range cases {
		t.Run(tc.why, func(t *testing.T) {
			rec := serve(t, r, httptest.NewRequest(http.MethodGet, tc.target, http.NoBody))
			requireProblem(t, rec, http.StatusUnprocessableEntity, errs.CodePLTValidationFailed, tc.why)
		})
	}
}

func TestSiteListArticlesEmptyDataIsArray(t *testing.T) {
	r := newTestRouter(t, baseDeps(t))
	rec := serve(t, r, httptest.NewRequest(http.MethodGet,
		testSiteArticlesPath+"?kind=help", http.NoBody))
	if rec.Code != http.StatusOK {
		t.Fatalf("空列表应返回 200，实际 %d", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), `"list":[]`) {
		t.Fatalf("空列表必须序列化为 []，实际 %s", rec.Body.String())
	}
}

func TestSiteGetArticleSuccess(t *testing.T) {
	row := articleRow(7, TypeHelp, ArticlePublished)
	stub := &stubPublicBySlug{rows: map[string]Article{row.Slug: row}}
	deps := baseDeps(t)
	deps.PublicArticles = stub
	r := newTestRouter(t, deps)

	rec := serve(t, r, httptest.NewRequest(http.MethodGet, testSiteArticlesPath+"/"+row.Slug, http.NoBody))
	if rec.Code != http.StatusOK {
		t.Fatalf("期望 200，实际 %d（body=%s）", rec.Code, rec.Body.String())
	}
	if stub.calls != 1 {
		t.Fatalf("应读取一次，实际 %d", stub.calls)
	}

	var env struct {
		Data map[string]any `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
		t.Fatalf("解析响应失败: %v", err)
	}
	body := env.Data
	if body["id"] != "7" || body["slug"] != row.Slug {
		t.Fatalf("响应主体不符：%v", body)
	}
	if _, ok := body["content"]; !ok {
		t.Fatal("详情必须返回正文")
	}
	if _, ok := body["created_by"]; ok {
		t.Fatal("公开详情不得暴露管理端审计字段")
	}
}

func TestSiteGetArticleRejectsBadSlug(t *testing.T) {
	stub := &stubPublicBySlug{rows: map[string]Article{}}
	deps := baseDeps(t)
	deps.PublicArticles = stub
	r := newTestRouter(t, deps)

	cases := []string{"Bad-Slug", "under_score", "with..dots", "trailing-"}
	for _, slug := range cases {
		t.Run(slug, func(t *testing.T) {
			rec := serve(t, r, httptest.NewRequest(http.MethodGet, testSiteArticlesPath+"/"+slug, http.NoBody))
			requireProblem(t, rec, http.StatusUnprocessableEntity, errs.CodePLTValidationFailed, "非法 slug")
		})
	}
	if stub.calls != 0 {
		t.Fatalf("非法 slug 不得进入读取层，实际调用 %d 次", stub.calls)
	}
}

func TestSiteGetArticleInvisibleRowIs404(t *testing.T) {
	// 读取层返回了草稿（适配器漏判）：本层仍必须报 404，且与不存在同形。
	draft := articleRow(9, TypeNotice, ArticleDraft)
	stub := &stubPublicBySlug{rows: map[string]Article{draft.Slug: draft}}
	deps := baseDeps(t)
	deps.PublicArticles = stub
	r := newTestRouter(t, deps)

	rec := serve(t, r, httptest.NewRequest(http.MethodGet, testSiteArticlesPath+"/"+draft.Slug, http.NoBody))
	requireProblem(t, rec, http.StatusNotFound, errs.CodeCNTArticleNotFound, "草稿不得公开可见")
}

func TestSiteGetArticleMismatchedSlugIsInternal(t *testing.T) {
	// 请求 slug-999，读取层却返回 slug-11：读取错位必须报实现缺陷，
	// 而不是把另一篇文章（可能是草稿）挂在当前 URL 下发出。
	other := articleRow(11, TypeNotice, ArticlePublished)
	stub := &stubPublicBySlug{rows: map[string]Article{"slug-999": other}}
	deps := baseDeps(t)
	deps.PublicArticles = stub
	r := newTestRouter(t, deps)

	rec := serve(t, r, httptest.NewRequest(http.MethodGet, testSiteArticlesPath+"/slug-999", http.NoBody))
	requireProblem(t, rec, http.StatusInternalServerError, errs.CodePLTInternal, "读取错位")
}

func TestSiteArticleCategoriesHidesDisabled(t *testing.T) {
	parent := categoryRow(3, TypeNotice, nil, "已禁用父类", 2)
	parent.Status = CategoryDisabled
	child := categoryRow(4, TypeNotice, ptrU64(3), "启用子类", 1)
	notice := categoryRow(1, TypeNotice, nil, "公告分类", 1)
	help := categoryRow(5, TypeHelp, nil, "帮助分类", 1)

	deps := baseDeps(t)
	deps.Categories = mustCategoryService(t, &memCategories{
		rows: []Category{notice, parent, child, help},
	})
	r := newTestRouter(t, deps)

	rec := serve(t, r, httptest.NewRequest(http.MethodGet, testSiteCatsPath, http.NoBody))
	if rec.Code != http.StatusOK {
		t.Fatalf("期望 200，实际 %d（body=%s）", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get(testCacheControlHeader); got != siteCacheControl {
		t.Fatalf("分类树应带站点缓存头，实际 %q", got)
	}

	var env struct {
		Data struct {
			Notice []categoryNodeDTO `json:"notice"`
			Help   []categoryNodeDTO `json:"help"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
		t.Fatalf("解析分类树失败: %v", err)
	}
	body := env.Data
	if len(body.Notice) != 1 || body.Notice[0].ID != "1" {
		t.Fatalf("禁用节点（含其子树）必须隐藏，实际 notice=%+v", body.Notice)
	}
	if len(body.Help) != 1 || body.Help[0].ID != "5" {
		t.Fatalf("帮助分类应单独成根，实际 help=%+v", body.Help)
	}
}

func TestSiteArticleCategoriesPropagatesTreeError(t *testing.T) {
	// 自指分类：结构校验必须把 422 与逐节点清单透传出去。
	self := categoryRow(6, TypeNotice, ptrU64(6), "自指", 1)
	deps := baseDeps(t)
	deps.Categories = mustCategoryService(t, &memCategories{rows: []Category{self}})
	r := newTestRouter(t, deps)

	rec := serve(t, r, httptest.NewRequest(http.MethodGet, testSiteCatsPath, http.NoBody))
	requireProblem(t, rec, http.StatusUnprocessableEntity, errs.CodePLTValidationFailed, "分类树结构非法")
}

// TestSiteRoutesDoNotReadClaims 锁定「公开端不读 claims」的边界。
//
// 若某个 /site handler 误读 claims，匿名请求会被判成 401，官网变成登录墙。
func TestSiteRoutesDoNotReadClaims(t *testing.T) {
	deps := baseDeps(t)
	calls := 0
	deps.ClaimsFrom = func(context.Context) (*authz.Claims, bool) {
		calls++
		return nil, false
	}
	r := newTestRouter(t, deps)

	targets := []string{
		testSiteArticlesPath + "?kind=notice",
		testSiteCatsPath,
	}
	for _, target := range targets {
		rec := serve(t, r, httptest.NewRequest(http.MethodGet, target, http.NoBody))
		if rec.Code != http.StatusOK {
			t.Fatalf("%s 匿名应可读，实际 %d（body=%s）", target, rec.Code, rec.Body.String())
		}
	}
	if calls != 0 {
		t.Fatalf("/site/* 不得读取 claims，实际调用 %d 次", calls)
	}
}

// ── /admin：鉴权 ────────────────────────────────────────────────────────

func TestAdminRoutesRequireClaims(t *testing.T) {
	r := newTestRouter(t, baseDeps(t))
	req := httptest.NewRequest(http.MethodGet, testAdminArticlesPath, http.NoBody)

	rec := serve(t, r, req)
	requireProblem(t, rec, http.StatusUnauthorized, errs.CodeIDNUnauthenticated, "缺少 claims")
}

func TestAdminRoutesRejectClientToken(t *testing.T) {
	r := newTestRouter(t, baseDeps(t))
	req := withClaims(httptest.NewRequest(http.MethodGet, testAdminArticlesPath, http.NoBody),
		&authz.Claims{Subject: testAdminSubject, Type: authz.TypClient})

	rec := serve(t, r, req)
	requireProblem(t, rec, http.StatusForbidden, errs.CodeIDNForbidden, "client 令牌不得访问管理端")
}

func TestAdminCreateRejectsBadSubject(t *testing.T) {
	deps := baseDeps(t)
	updater := &stubArticleUpdater{}
	deps.ArticleUpdates = updater
	r := newTestRouter(t, deps)

	body := articleWriteRequest{Kind: string(TypeNotice), Title: "标题", Slug: "t", Content: "正文"}
	req := withClaims(jsonRequest(t, http.MethodPost, testAdminArticlesPath, body), adminClaims("not-a-number"))
	rec := serve(t, r, req)

	requireProblem(t, rec, http.StatusForbidden, errs.CodeIDNForbidden, "主体不是合法 ID")
}

// ── /admin：列表 ────────────────────────────────────────────────────────

func TestAdminListArticlesSuccess(t *testing.T) {
	draft := articleRow(2, TypeNotice, ArticleDraft)
	lister := &stubAdminLister{rows: []Article{draft}, total: 1}
	deps := baseDeps(t)
	deps.AdminArticles = lister
	r := newTestRouter(t, deps)

	req := withClaims(httptest.NewRequest(http.MethodGet,
		testAdminArticlesPath+"?kind=notice&status=draft&category_id=5&include_deleted=true&q=%20hello%20&page=2&page_size=50", http.NoBody),
		adminClaims(testAdminSubject))
	rec := serve(t, r, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("期望 200，实际 %d（body=%s）", rec.Code, rec.Body.String())
	}
	q := lister.lastQuery
	if q.Kind == nil || *q.Kind != TypeNotice {
		t.Fatalf("kind 未透传：%+v", q.Kind)
	}
	if q.Status == nil || *q.Status != ArticleDraft {
		t.Fatalf("status 未透传：%+v", q.Status)
	}
	if q.CategoryID == nil || *q.CategoryID != 5 {
		t.Fatalf("category_id 未透传：%+v", q.CategoryID)
	}
	if !q.IncludeDeleted {
		t.Fatal("include_deleted 未透传")
	}
	if q.Keyword != "hello" {
		t.Fatalf("q 应去除首尾空白，实际 %q", q.Keyword)
	}
	if q.Page != 2 || q.PageSize != 50 {
		t.Fatalf("分页未透传：page=%d size=%d", q.Page, q.PageSize)
	}

	env := decodePage(t, rec)
	if len(env.Data.List) != 1 || env.Data.List[0]["status"] != string(ArticleDraft) {
		t.Fatalf("管理端列表必须含草稿并带 status，实际 %v", env.Data)
	}
	if env.Data.List[0]["id"] != "2" {
		t.Fatalf("ID 必须字符串化，实际 %v", env.Data.List[0]["id"])
	}
}

func TestAdminListArticlesRejectsBadParams(t *testing.T) {
	lister := &stubAdminLister{}
	deps := baseDeps(t)
	deps.AdminArticles = lister
	r := newTestRouter(t, deps)

	cases := []struct {
		target string
		why    string
	}{
		{testAdminArticlesPath + "?status=archived", "状态枚举不符（领域是 offline）"},
		{testAdminArticlesPath + "?kind=page", "kind 枚举不符"},
		{testAdminArticlesPath + "?include_deleted=yes", "布尔值只接受 true/false"},
		{testAdminArticlesPath + "?category_id=-1", "ID 必须为正整数"},
		{testAdminArticlesPath + "?q=" + strings.Repeat("字", 101), "关键字超长"},
	}
	for _, tc := range cases {
		t.Run(tc.why, func(t *testing.T) {
			req := withClaims(httptest.NewRequest(http.MethodGet, tc.target, http.NoBody),
				adminClaims(testAdminSubject))
			rec := serve(t, r, req)
			requireProblem(t, rec, http.StatusUnprocessableEntity, errs.CodePLTValidationFailed, tc.why)
		})
	}
	if lister.calls != 0 {
		t.Fatalf("参数校验失败时不得调用列表实现，实际 %d 次", lister.calls)
	}
}

// ── /admin：创建 ────────────────────────────────────────────────────────

func TestAdminCreateArticleSuccess(t *testing.T) {
	repo := newMemArticles()
	deps := baseDeps(t)
	deps.Articles = mustArticleService(t, repo, &memCategories{})
	r := newTestRouter(t, deps)

	body := articleWriteRequest{
		Kind:      string(TypeNotice),
		Title:     "  新公告  ",
		Slug:      "new-notice",
		Content:   "正文",
		IsPinned:  boolPtr(true),
		SortOrder: int32Ptr(3),
	}
	req := withClaims(jsonRequest(t, http.MethodPost, testAdminArticlesPath, body),
		adminClaims(testAdminSubject))
	rec := serve(t, r, req)

	if rec.Code != http.StatusCreated {
		t.Fatalf("期望 201，实际 %d（body=%s）", rec.Code, rec.Body.String())
	}
	loc := rec.Header().Get("Location")
	if !strings.HasPrefix(loc, adminArticleLocationPrefix) {
		t.Fatalf("201 必须带 Location，实际 %q", loc)
	}

	var gotEnv struct {
		Data map[string]any `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &gotEnv); err != nil {
		t.Fatalf("解析响应失败: %v", err)
	}
	got := gotEnv.Data
	if got["status"] != string(ArticleDraft) {
		t.Fatalf("创建一律为草稿，实际 %v", got["status"])
	}
	if got["title"] != "新公告" {
		t.Fatalf("标题应被归一（去首尾空白），实际 %v", got["title"])
	}
	if got["is_pinned"] != true {
		t.Fatalf("is_pinned 未透传：%v", got["is_pinned"])
	}
	if got["created_by"] != testAdminSubject {
		t.Fatalf("审计主体必须取自 claims，实际 %v", got["created_by"])
	}
}

func TestAdminCreateArticleRejectsBadBody(t *testing.T) {
	deps := baseDeps(t)
	r := newTestRouter(t, deps)

	cases := []struct {
		name string
		body any
		why  string
	}{
		{"未知字段", map[string]any{"kind": "notice", "title": "t", "slug": "s", "content": "c", "status": "published"},
			"客户端不得直接设定发布状态"},
		{"kind 非法", articleWriteRequest{Kind: "page", Title: "t", Slug: "s", Content: "c"}, "kind 枚举"},
		{"slug 非法", articleWriteRequest{Kind: string(TypeNotice), Title: "t", Slug: "Bad-Slug", Content: "c"}, "slug 形状"},
		{"标题为空", articleWriteRequest{Kind: string(TypeNotice), Title: "   ", Slug: "s", Content: "c"}, "必填标题"},
		{"时间非法", articleWriteRequest{Kind: string(TypeNotice), Title: "t", Slug: "s", Content: "c", PublishAt: strPtr("2026-11-17 12:00:00")}, "RFC 3339"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := withClaims(jsonRequest(t, http.MethodPost, testAdminArticlesPath, tc.body),
				adminClaims(testAdminSubject))
			rec := serve(t, r, req)
			requireProblem(t, rec, http.StatusUnprocessableEntity, errs.CodePLTValidationFailed, tc.why)
		})
	}
}

func TestAdminCreateArticleSlugConflictIs422(t *testing.T) {
	repo := newMemArticles(articleRow(1, TypeNotice, ArticleDraft))
	deps := baseDeps(t)
	deps.Articles = mustArticleService(t, repo, &memCategories{})
	r := newTestRouter(t, deps)

	body := articleWriteRequest{Kind: string(TypeNotice), Title: "标题", Slug: "slug-1", Content: "正文"}
	req := withClaims(jsonRequest(t, http.MethodPost, testAdminArticlesPath, body),
		adminClaims(testAdminSubject))
	rec := serve(t, r, req)

	requireProblem(t, rec, http.StatusUnprocessableEntity, errs.CodePLTValidationFailed, "slug 冲突")
}

// ── /admin：修改 ────────────────────────────────────────────────────────

// updateDeps 返回一套「库里已有 id=8 的文章」的依赖，用于 PATCH 用例。
//
// PATCH 现在是**部分更新**：handler 先读当前值再合并，因此替身必须能读到
// 该行；不播种会让所有用例在读取阶段就 404（掩盖真正的断言目标）。
func updateDeps(t *testing.T, updater ArticleUpdater) HandlerDeps {
	t.Helper()
	deps := baseDeps(t)
	deps.Articles = mustArticleService(t, newMemArticles(articleRow(8, TypeNotice, ArticleDraft)), &memCategories{})
	deps.ArticleUpdates = updater
	return deps
}

func TestAdminUpdateArticleSuccess(t *testing.T) {
	updated := articleRow(8, TypeNotice, ArticleDraft)
	updated.Title = "改后标题"
	updater := &stubArticleUpdater{result: &updated}
	deps := updateDeps(t, updater)
	r := newTestRouter(t, deps)

	body := map[string]any{"title": "改后标题"}
	req := withClaims(jsonRequest(t, http.MethodPatch, testAdminArticlesPath+"/8", body),
		adminClaims(testAdminSubject))
	rec := serve(t, r, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("期望 200，实际 %d（body=%s）", rec.Code, rec.Body.String())
	}
	if updater.lastID != 8 {
		t.Fatalf("路径 ID 未透传，实际 %d", updater.lastID)
	}
	if updater.lastActor != 42 {
		t.Fatalf("审计主体应取自 claims(42)，实际 %d", updater.lastActor)
	}
	if updater.lastInput == nil || updater.lastInput.Title != "改后标题" {
		t.Fatalf("输入未透传：%+v", updater.lastInput)
	}

	var gotEnv struct {
		Data map[string]any `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &gotEnv); err != nil {
		t.Fatalf("解析响应失败: %v", err)
	}
	got := gotEnv.Data
	if got["title"] != "改后标题" || got["id"] != "8" {
		t.Fatalf("响应主体不符：%v", got)
	}
}

// TestAdminUpdateArticleIsPartial 是 BE-CONTENT-PATCH 的回归用例。
//
// 只发 `{"title": ...}` 时：置顶、推荐、摘要、定时发布必须原样保留，
// 而不是被 toInput 的零值静默清空。
func TestAdminUpdateArticleIsPartial(t *testing.T) {
	row := articleRow(8, TypeNotice, ArticleDraft)
	row.IsPinned = true
	row.IsRecommended = true
	row.Summary = strPtr("摘要原文")
	row.Keywords = strPtr("k1,k2")
	row.CoverImage = strPtr("https://cdn.example.com/a.png")
	when := fixedNow().Add(48 * time.Hour)
	row.PublishAt = &when

	updater := &stubArticleUpdater{result: &row}
	deps := baseDeps(t)
	deps.Articles = mustArticleService(t, newMemArticles(row), &memCategories{})
	deps.ArticleUpdates = updater
	r := newTestRouter(t, deps)

	req := withClaims(jsonRequest(t, http.MethodPatch, testAdminArticlesPath+"/8",
		map[string]any{"title": "只改标题"}), adminClaims(testAdminSubject))
	rec := serve(t, r, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("只改标题应 200，实际 %d（body=%s）", rec.Code, rec.Body.String())
	}
	in := updater.lastInput
	if in == nil {
		t.Fatal("输入未透传")
	}
	if in.Title != "只改标题" {
		t.Fatalf("title 应被更新，实际 %q", in.Title)
	}
	if !in.IsPinned || !in.IsRecommended {
		t.Fatalf("未提供的 is_pinned/is_recommended 必须保留原值：pinned=%v rec=%v",
			in.IsPinned, in.IsRecommended)
	}
	if in.Summary == nil || *in.Summary != "摘要原文" {
		t.Fatalf("摘要被清空：%v", in.Summary)
	}
	if in.Keywords == nil || *in.Keywords != "k1,k2" {
		t.Fatalf("keywords 被清空：%v", in.Keywords)
	}
	if in.CoverImage == nil || *in.CoverImage != "https://cdn.example.com/a.png" {
		t.Fatalf("cover_image 被清空：%v", in.CoverImage)
	}
	if in.PublishAt == nil || !in.PublishAt.Equal(when) {
		t.Fatalf("publish_at 被清空：%v", in.PublishAt)
	}
	if in.Slug != row.Slug || in.Type != row.Type || in.Content != row.Content {
		t.Fatalf("未提供字段应沿用现值：%+v", in)
	}
}

// TestAdminUpdateArticleExplicitNullClears 显式 null 与「未提供」必须区分。
func TestAdminUpdateArticleExplicitNullClears(t *testing.T) {
	row := articleRow(8, TypeNotice, ArticleDraft)
	row.Summary = strPtr("摘要原文")

	updater := &stubArticleUpdater{result: &row}
	deps := baseDeps(t)
	deps.Articles = mustArticleService(t, newMemArticles(row), &memCategories{})
	deps.ArticleUpdates = updater
	r := newTestRouter(t, deps)

	req := withClaims(jsonRequest(t, http.MethodPatch, testAdminArticlesPath+"/8",
		map[string]any{"summary": nil}), adminClaims(testAdminSubject))
	rec := serve(t, r, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("显式 null 清空可空字段应 200，实际 %d（body=%s）", rec.Code, rec.Body.String())
	}
	if updater.lastInput == nil || updater.lastInput.Summary != nil {
		t.Fatalf("显式 null 应清空 summary，实际 %+v", updater.lastInput)
	}
}

// TestAdminUpdateArticleRejectsEmptyPatch 空 PATCH 是 422，不是「假装成功」。
func TestAdminUpdateArticleRejectsEmptyPatch(t *testing.T) {
	deps := baseDeps(t)
	deps.Articles = mustArticleService(t, newMemArticles(articleRow(8, TypeNotice, ArticleDraft)), &memCategories{})
	deps.ArticleUpdates = &stubArticleUpdater{}
	r := newTestRouter(t, deps)

	req := withClaims(jsonRequest(t, http.MethodPatch, testAdminArticlesPath+"/8", map[string]any{}),
		adminClaims(testAdminSubject))
	rec := serve(t, r, req)
	requireProblem(t, rec, http.StatusUnprocessableEntity, errs.CodePLTValidationFailed, "空 PATCH")
}

// TestAdminUpdateArticleRejectsNullTitle 不可空字段显式 null → 422。
func TestAdminUpdateArticleRejectsNullTitle(t *testing.T) {
	deps := baseDeps(t)
	deps.Articles = mustArticleService(t, newMemArticles(articleRow(8, TypeNotice, ArticleDraft)), &memCategories{})
	deps.ArticleUpdates = &stubArticleUpdater{}
	r := newTestRouter(t, deps)

	req := withClaims(jsonRequest(t, http.MethodPatch, testAdminArticlesPath+"/8",
		map[string]any{"title": nil}), adminClaims(testAdminSubject))
	rec := serve(t, r, req)
	requireProblem(t, rec, http.StatusUnprocessableEntity, errs.CodePLTValidationFailed, "title 不可为 null")
}

func TestAdminUpdateArticleErrorPaths(t *testing.T) {
	updater := &stubArticleUpdater{err: ErrArticleSlugTaken}
	deps := updateDeps(t, updater)
	r := newTestRouter(t, deps)

	body := map[string]any{
		"kind": string(TypeNotice), "title": "标题", "slug": "taken", "content": "正文",
	}
	req := withClaims(jsonRequest(t, http.MethodPatch, testAdminArticlesPath+"/8", body),
		adminClaims(testAdminSubject))
	rec := serve(t, r, req)
	requireProblem(t, rec, http.StatusUnprocessableEntity, errs.CodePLTValidationFailed, "slug 冲突（哨兵翻译）")

	// 路径 ID 非法：必须在调服务之前拒绝。
	badID := withClaims(jsonRequest(t, http.MethodPatch, testAdminArticlesPath+"/abc", body),
		adminClaims(testAdminSubject))
	rec = serve(t, r, badID)
	requireProblem(t, rec, http.StatusUnprocessableEntity, errs.CodePLTValidationFailed, "路径 ID 非法")
}

func TestAdminUpdateArticleNilResultIsInternal(t *testing.T) {
	deps := updateDeps(t, &stubArticleUpdater{result: nil})
	r := newTestRouter(t, deps)

	body := map[string]any{
		"kind": string(TypeNotice), "title": "标题", "slug": "s", "content": "正文",
	}
	req := withClaims(jsonRequest(t, http.MethodPatch, testAdminArticlesPath+"/8", body),
		adminClaims(testAdminSubject))
	rec := serve(t, r, req)
	requireProblem(t, rec, http.StatusInternalServerError, errs.CodePLTInternal, "实现返回 (nil,nil)")
}

// ── /admin：发布 ────────────────────────────────────────────────────────

func TestAdminPublishArticleSuccess(t *testing.T) {
	repo := newMemArticles(articleRow(1, TypeNotice, ArticleDraft))
	deps := baseDeps(t)
	deps.Articles = mustArticleService(t, repo, &memCategories{})
	r := newTestRouter(t, deps)

	req := withClaims(httptest.NewRequest(http.MethodPost,
		testAdminArticlesPath+"/1/publish", http.NoBody), adminClaims(testAdminSubject))
	rec := serve(t, r, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("期望 200，实际 %d（body=%s）", rec.Code, rec.Body.String())
	}
	var gotEnv struct {
		Data map[string]any `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &gotEnv); err != nil {
		t.Fatalf("解析响应失败: %v", err)
	}
	got := gotEnv.Data
	if got["status"] != string(ArticlePublished) {
		t.Fatalf("发布后状态应为 published，实际 %v", got["status"])
	}
	if got["publish_at"] == nil {
		t.Fatal("发布必须补写 publish_at")
	}
	if got["updated_by"] != testAdminSubject {
		t.Fatalf("发布审计主体应取自 claims，实际 %v", got["updated_by"])
	}
}

func TestAdminPublishArticleRejections(t *testing.T) {
	deps := baseDeps(t)
	deps.Articles = mustArticleService(t, newMemArticles(), &memCategories{})
	r := newTestRouter(t, deps)

	// 不存在 → 404（CNT_ARTICLE_NOT_FOUND）。
	req := withClaims(httptest.NewRequest(http.MethodPost,
		testAdminArticlesPath+"/999/publish", http.NoBody), adminClaims(testAdminSubject))
	rec := serve(t, r, req)
	requireProblem(t, rec, http.StatusNotFound, errs.CodeCNTArticleNotFound, "文章不存在")

	// ID 非数字 → 422。
	bad := withClaims(httptest.NewRequest(http.MethodPost,
		testAdminArticlesPath+"/x/publish", http.NoBody), adminClaims(testAdminSubject))
	rec = serve(t, r, bad)
	requireProblem(t, rec, http.StatusUnprocessableEntity, errs.CodePLTValidationFailed, "路径 ID 非法")

	// 主体为 0 → 403（审计必须可追溯，不得回退）。
	zero := withClaims(httptest.NewRequest(http.MethodPost,
		testAdminArticlesPath+"/1/publish", http.NoBody), adminClaims("0"))
	rec = serve(t, r, zero)
	requireProblem(t, rec, http.StatusForbidden, errs.CodeIDNForbidden, "主体为 0")
}

// ── 错误映射与 DTO ──────────────────────────────────────────────────────

func TestWriteProblemMapsSentinels(t *testing.T) {
	cases := []struct {
		name   string
		err    error
		status int
		code   errs.Code
	}{
		{"文章不存在", ErrArticleNotFound, http.StatusNotFound, errs.CodeCNTArticleNotFound},
		{"分类不存在", ErrCategoryNotFound, http.StatusNotFound, errs.CodePLTNotFound},
		{"slug 冲突", ErrArticleSlugTaken, http.StatusUnprocessableEntity, errs.CodePLTValidationFailed},
		{"状态冲突", ErrArticleStatusConflict, http.StatusUnprocessableEntity, errs.CodePLTValidationFailed},
		{"未知错误", errors.New("boom"), http.StatusInternalServerError, errs.CodePLTInternal},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := &Handler{}
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodGet, testAdminArticlesPath, http.NoBody)
			h.writeProblem(rec, req, tc.err)
			requireProblem(t, rec, tc.status, tc.code, tc.name)
		})
	}
}

func TestWriteProblemKeepsBusinessError(t *testing.T) {
	h := &Handler{}
	rec := httptest.NewRecorder()
	biz := errs.New(errs.CodeCNTArticleNotFound, "文章 1 不存在或不可见")
	h.writeProblem(rec, httptest.NewRequest(http.MethodGet, "/x", http.NoBody), biz)
	requireProblem(t, rec, http.StatusNotFound, errs.CodeCNTArticleNotFound, "业务错误原样输出")
}

func TestDTOOmitsEmptyOptionals(t *testing.T) {
	row := articleRow(1, TypeNotice, ArticlePublished)
	row.Summary = strPtr("   ") // 全空白 → null
	dto := newPublicArticleSummaryDTO(&row)

	raw, err := json.Marshal(dto)
	if err != nil {
		t.Fatalf("序列化失败: %v", err)
	}
	var got map[string]any
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("解析失败: %v", err)
	}
	for _, key := range []string{"summary", "category_id", "category_name", "cover_image", "publish_at"} {
		if got[key] != nil {
			t.Fatalf("%s 为空时应输出 null，实际 %v", key, got[key])
		}
	}
}

// 小工具：指针构造。
func boolPtr(v bool) *bool    { return &v }
func int32Ptr(v int32) *int32 { return &v }
func strPtr(v string) *string { return &v }
