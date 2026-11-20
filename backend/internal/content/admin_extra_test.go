package content

// 补全只读端点的 HTTP 层单测（覆盖 admin_extra.go）。
//
// 重点覆盖四类边界：
//
//  1. **管理端鉴权**：缺 claims → 401、client 令牌 → 403。
//  2. **站点端点不读 claims**：`/site/help_articles*` 用「一读就 panic」的
//     ClaimsFrom 证明匿名可读。
//  3. **帮助端点的类型隔离**：按 ID 读取不按类型过滤，若不校验「拿到的确实是
//     help」，一个公告的 ID 会以帮助文章的身份出现（两套导航串页）。
//  4. **kind / group 过滤的合法性**：非法值必须 422，不能静默当成「不过滤」
//     ——后者会让运营以为筛选生效了，实际拿到了全量列表。
//
// 复用 article_test.go / category_test.go / media_test.go 的替身与
// http_test.go 的 claims 助手（同包测试共享标识符）。

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"caiwu/reconstruction/internal/platform/authz"
	"caiwu/reconstruction/internal/platform/errs"
)

// ── 替身 ────────────────────────────────────────────────────────────────

// stubCategoryLister 是 AdminCategoryLister 的内存替身。
type stubCategoryLister struct {
	rows []AdminCategorySummary
	err  error
}

func (s *stubCategoryLister) ListAdminCategories(context.Context) ([]AdminCategorySummary, error) {
	if s.err != nil {
		return nil, s.err
	}
	return s.rows, nil
}

// stubMediaLister 是 AdminMediaLister 的内存替身。
type stubMediaLister struct {
	rows  []MediaFile
	total int64
	err   error
	last  AdminMediaQuery
	calls int
}

func (s *stubMediaLister) ListAdminMedia(_ context.Context, q AdminMediaQuery) ([]MediaFile, int64, error) {
	s.calls++
	s.last = q
	if s.err != nil {
		return nil, 0, s.err
	}
	return s.rows, s.total, nil
}

// 编译期断言：新增替身必须实现对应的消费方契约。
var (
	_ AdminCategoryLister = (*stubCategoryLister)(nil)
	_ AdminMediaLister    = (*stubMediaLister)(nil)
)

// ── 装配 ────────────────────────────────────────────────────────────────

// extraDeps 返回一套可用的最小依赖（空仓储 + 真实服务）。
func extraDeps(t *testing.T) AdminExtraDeps {
	t.Helper()
	cats := &memCategories{}
	return AdminExtraDeps{
		Articles:   mustArticleService(t, newMemArticles(), cats),
		Media:      &stubMediaLister{},
		Categories: &stubCategoryLister{},
		ClaimsFrom: claimsFromCtx,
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

// adminRequest 构造一个带管理端 claims 的请求。
func adminRequest(method, target string) *http.Request {
	return withClaims(httptest.NewRequest(method, target, nil), adminClaims(testAdminSubject))
}

// decodeExtraData 解析成功信封里的 data 载荷。
func decodeExtraData[T any](t *testing.T, rec *httptest.ResponseRecorder) T {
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

// decodeExtraPage 解析分页信封里的 data.list。
func decodeExtraPage[T any](t *testing.T, rec *httptest.ResponseRecorder) []T {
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

// ── 构造器 ──

// TestNewAdminExtraHandlerFailClosed 逐个依赖置 nil，必须全部拒绝。
func TestNewAdminExtraHandlerFailClosed(t *testing.T) {
	base := func() AdminExtraDeps {
		return AdminExtraDeps{
			Articles:   mustArticleService(t, newMemArticles(), &memCategories{}),
			Media:      &stubMediaLister{},
			Categories: &stubCategoryLister{},
			ClaimsFrom: claimsFromCtx,
		}
	}
	cases := []struct {
		name    string
		breakIt func(*AdminExtraDeps)
	}{
		{"Articles", func(d *AdminExtraDeps) { d.Articles = nil }},
		{"Media", func(d *AdminExtraDeps) { d.Media = nil }},
		{"Categories", func(d *AdminExtraDeps) { d.Categories = nil }},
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

// TestAdminExtraContentRoutesRequireAdmin 逐条管理端路由验证 401 / 403。
func TestAdminExtraContentRoutesRequireAdmin(t *testing.T) {
	r := newExtraRouter(t, extraDeps(t))
	routes := []string{
		"/admin/content/categories",
		"/admin/content/articles/1",
		"/admin/media_files",
	}
	for _, path := range routes {
		t.Run(path, func(t *testing.T) {
			rec := serve(t, r, httptest.NewRequest(http.MethodGet, path, nil))
			if rec.Code != http.StatusUnauthorized {
				t.Fatalf("缺 claims 应 401，实际 %d", rec.Code)
			}
			clientReq := withClaims(httptest.NewRequest(http.MethodGet, path, nil),
				&authz.Claims{Subject: "7", Type: authz.TypClient})
			rec = serve(t, r, clientReq)
			if rec.Code != http.StatusForbidden {
				t.Fatalf("client 令牌应 403，实际 %d", rec.Code)
			}
		})
	}
}

// ── 站点端点不读 claims ──

// TestSiteHelpRoutesDoNotReadClaims 用 panic 替身证明站点端点匿名可读。
func TestSiteHelpRoutesDoNotReadClaims(t *testing.T) {
	cats := &memCategories{rows: []Category{categoryRow(5, TypeHelp, nil, "安装", 1)}}
	articles := newMemArticles(articleRow(9, TypeHelp, ArticlePublished))
	articles.rows[9].PublishAt = nil
	deps := AdminExtraDeps{
		Articles:   mustArticleService(t, articles, cats),
		Media:      &stubMediaLister{},
		Categories: &stubCategoryLister{},
		ClaimsFrom: func(context.Context) (*authz.Claims, bool) {
			panic("公开 /site 路由读取了 claims（匿名请求没有 claims）")
		},
	}
	r := newExtraRouter(t, deps)

	for _, path := range []string{"/site/help_articles", "/site/help_articles/9"} {
		t.Run(path, func(t *testing.T) {
			rec := serve(t, r, httptest.NewRequest(http.MethodGet, path, nil))
			if rec.Code != http.StatusOK {
				t.Fatalf("匿名请求应 200，实际 %d；body=%s", rec.Code, rec.Body.String())
			}
			if got := rec.Header().Get(testCacheControlHeader); !strings.Contains(got, "s-maxage") {
				t.Fatalf("站点响应应带边缘缓存头，实际 %q", got)
			}
		})
	}
}

// ── 分类 ──

// TestAdminListCategoriesHappy 成功路径：状态、文章数、字段映射。
func TestAdminListCategoriesHappy(t *testing.T) {
	lister := &stubCategoryLister{rows: []AdminCategorySummary{
		{
			Category: Category{
				ID: 5, Type: TypeHelp, Name: "安装", Slug: "install",
				Status: CategoryEnabled, SortOrder: 2,
			},
			ArticleCount: 3,
		},
		{
			Category: Category{
				ID: 6, Type: TypeNotice, Name: "维护", Slug: "maintenance",
				Status: CategoryDisabled, SortOrder: 1,
			},
			ArticleCount: 0,
		},
	}}
	deps := extraDeps(t)
	deps.Categories = lister
	r := newExtraRouter(t, deps)

	rec := serve(t, r, adminRequest(http.MethodGet, "/admin/content/categories"))
	if rec.Code != http.StatusOK {
		t.Fatalf("期望 200，实际 %d；body=%s", rec.Code, rec.Body.String())
	}
	body := decodeExtraData[adminCategoryListResponse](t, rec)
	if len(body.Data) != 2 {
		t.Fatalf("应返回 2 个分类，实际 %d", len(body.Data))
	}
	if body.Data[0].ID != "5" || body.Data[0].Kind != "help" || body.Data[0].ArticleCount != 3 {
		t.Fatalf("字段映射错误: %+v", body.Data[0])
	}
	if !body.Data[0].Enabled {
		t.Fatal("启用分类的 enabled 应为 true")
	}
	if body.Data[1].Enabled {
		t.Fatal("禁用分类的 enabled 应为 false（管理端必须能看到禁用分类）")
	}
	if body.Data[1].Kind != "notice" {
		t.Fatalf("kind 应为 notice，实际 %q", body.Data[1].Kind)
	}
}

// TestAdminListCategoriesRepoFailure 仓储故障归一为 500。
func TestAdminListCategoriesRepoFailure(t *testing.T) {
	deps := extraDeps(t)
	deps.Categories = &stubCategoryLister{err: errors.New("db down")}
	r := newExtraRouter(t, deps)

	rec := serve(t, r, adminRequest(http.MethodGet, "/admin/content/categories"))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("仓储故障应 500，实际 %d", rec.Code)
	}
}

// ── 管理端文章详情 ──

// TestAdminGetArticleAllowsDeleted 已软删文章管理端必须能打开。
func TestAdminGetArticleAllowsDeleted(t *testing.T) {
	deletedAt := fixedNow()
	articles := newMemArticles(articleRow(9, TypeNotice, ArticlePublished))
	articles.rows[9].DeletedAt = &deletedAt
	deps := extraDeps(t)
	deps.Articles = mustArticleService(t, articles, &memCategories{})
	r := newExtraRouter(t, deps)

	rec := serve(t, r, adminRequest(http.MethodGet, "/admin/content/articles/9"))
	if rec.Code != http.StatusOK {
		t.Fatalf("已软删文章应 200，实际 %d；body=%s", rec.Code, rec.Body.String())
	}
	body := decodeExtraData[adminArticleDetailDTO](t, rec)
	if body.ID != "9" {
		t.Fatalf("ID 应为 \"9\"，实际 %q", body.ID)
	}
	if body.DeletedAt == nil {
		t.Fatal("deleted_at 应非 null")
	}
}

// TestAdminGetArticleNotFound 不存在返回 404。
func TestAdminGetArticleNotFound(t *testing.T) {
	r := newExtraRouter(t, extraDeps(t))
	rec := serve(t, r, adminRequest(http.MethodGet, "/admin/content/articles/404"))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("不存在应 404，实际 %d", rec.Code)
	}
	if code := problemCodeFromBody(t, rec); code != errs.CodeCNTArticleNotFound {
		t.Fatalf("错误码应为 CNT_ARTICLE_NOT_FOUND，实际 %s", code)
	}
}

// TestAdminGetArticleRejectsBadID 非正整数 ID → 422。
func TestAdminGetArticleRejectsBadID(t *testing.T) {
	r := newExtraRouter(t, extraDeps(t))
	for _, raw := range []string{"0", "abc", "-1"} {
		rec := serve(t, r, adminRequest(http.MethodGet, "/admin/content/articles/"+raw))
		if rec.Code != http.StatusUnprocessableEntity {
			t.Fatalf("ID=%s 应 422，实际 %d", raw, rec.Code)
		}
	}
}

// ── 媒体库 ──

// TestAdminListMediaFilesHappy 成功路径：kind 派生、过滤下推、分页。
func TestAdminListMediaFilesHappy(t *testing.T) {
	imageMime := "image/png"
	lister := &stubMediaLister{
		total: 1,
		rows: []MediaFile{{
			ID: 1, Filename: "cover.png", Path: "/uploads/cover.png", URL: "/uploads/cover.png",
			MimeType: &imageMime, SizeBytes: 2048, Group: MediaGroupContent,
			Disk: MediaDiskLocal, CreatedAt: fixedNow(),
		}},
	}
	deps := extraDeps(t)
	deps.Media = lister
	r := newExtraRouter(t, deps)

	rec := serve(t, r, adminRequest(http.MethodGet, "/admin/media_files?group=content&kind=image&page=2&page_size=10"))
	if rec.Code != http.StatusOK {
		t.Fatalf("期望 200，实际 %d；body=%s", rec.Code, rec.Body.String())
	}
	if lister.last.Group != MediaGroupContent {
		t.Fatalf("group 过滤未透传: %+v", lister.last)
	}
	if lister.last.Kind == nil || *lister.last.Kind != MediaKindImage {
		t.Fatalf("kind 过滤未透传: %+v", lister.last)
	}
	if lister.last.Page != 2 || lister.last.PageSize != 10 {
		t.Fatalf("分页未透传: %+v", lister.last)
	}

	items := decodeExtraPage[adminMediaResponse](t, rec)
	if len(items) != 1 {
		t.Fatalf("应返回 1 条，实际 %d", len(items))
	}
	if items[0].ID != "1" || items[0].Kind != "image" || items[0].SizeBytes != 2048 {
		t.Fatalf("字段映射错误: %+v", items[0])
	}
	if items[0].Driver != string(MediaDiskLocal) {
		t.Fatalf("driver 应为 local，实际 %q", items[0].Driver)
	}
}

// TestAdminListMediaFilesUnknownMime 无 mime 的记录 kind=other 且 content_type 用占位值。
func TestAdminListMediaFilesUnknownMime(t *testing.T) {
	lister := &stubMediaLister{
		total: 1,
		rows: []MediaFile{{
			ID: 2, Filename: "blob.bin", Path: "/uploads/blob.bin", URL: "/uploads/blob.bin",
			Group: MediaGroupContent, Disk: MediaDiskLocal, CreatedAt: fixedNow(),
		}},
	}
	deps := extraDeps(t)
	deps.Media = lister
	r := newExtraRouter(t, deps)

	rec := serve(t, r, adminRequest(http.MethodGet, "/admin/media_files"))
	if rec.Code != http.StatusOK {
		t.Fatalf("期望 200，实际 %d", rec.Code)
	}
	items := decodeExtraPage[adminMediaResponse](t, rec)
	if len(items) != 1 {
		t.Fatalf("应返回 1 条，实际 %d", len(items))
	}
	if items[0].Kind != "other" {
		t.Fatalf("未知 mime 的 kind 应为 other，实际 %q", items[0].Kind)
	}
	if items[0].ContentType != "application/octet-stream" {
		t.Fatalf("未知 mime 的 content_type 应为占位值，实际 %q", items[0].ContentType)
	}
}

// TestAdminListMediaFilesRejectsBadKind 非法 kind → 422（不能静默当不过滤）。
func TestAdminListMediaFilesRejectsBadKind(t *testing.T) {
	lister := &stubMediaLister{}
	deps := extraDeps(t)
	deps.Media = lister
	r := newExtraRouter(t, deps)

	rec := serve(t, r, adminRequest(http.MethodGet, "/admin/media_files?kind=audio"))
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("非法 kind 应 422，实际 %d", rec.Code)
	}
	if lister.calls != 0 {
		t.Fatal("参数非法时不应触达仓储")
	}
}

// TestAdminListMediaFilesRejectsBadGroup 带空白的分组 → 422。
func TestAdminListMediaFilesRejectsBadGroup(t *testing.T) {
	r := newExtraRouter(t, extraDeps(t))
	rec := serve(t, r, adminRequest(http.MethodGet, "/admin/media_files?group=brand%20assets"))
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("含空白的分组应 422，实际 %d", rec.Code)
	}
}

// TestAdminListMediaFilesPaging 越界 page 返回空页；page_size 越界 422。
func TestAdminListMediaFilesPaging(t *testing.T) {
	lister := &stubMediaLister{rows: []MediaFile{}, total: 0}
	deps := extraDeps(t)
	deps.Media = lister
	r := newExtraRouter(t, deps)

	rec := serve(t, r, adminRequest(http.MethodGet, "/admin/media_files?page=99999"))
	if rec.Code != http.StatusOK {
		t.Fatalf("越界 page 应 200 空页，实际 %d", rec.Code)
	}
	if items := decodeExtraPage[adminMediaResponse](t, rec); len(items) != 0 {
		t.Fatalf("应返回空列表，实际 %d", len(items))
	}

	rec = serve(t, r, adminRequest(http.MethodGet, "/admin/media_files?page_size=101"))
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("page_size=101 应 422，实际 %d", rec.Code)
	}
}

// TestAdminListMediaFilesRepoFailure 仓储故障归一为 500。
func TestAdminListMediaFilesRepoFailure(t *testing.T) {
	deps := extraDeps(t)
	deps.Media = &stubMediaLister{err: errors.New("db down")}
	r := newExtraRouter(t, deps)

	rec := serve(t, r, adminRequest(http.MethodGet, "/admin/media_files"))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("仓储故障应 500，实际 %d", rec.Code)
	}
}

// ── 站点帮助文章 ──

// TestSiteListHelpArticlesOnlyHelp 只列出已发布帮助文章，不混入公告。
func TestSiteListHelpArticlesOnlyHelp(t *testing.T) {
	articles := newMemArticles(
		articleRow(1, TypeHelp, ArticlePublished),
		articleRow(2, TypeNotice, ArticlePublished),
		articleRow(3, TypeHelp, ArticleDraft),
	)
	for id := range articles.rows {
		articles.rows[id].PublishAt = nil
	}
	deps := extraDeps(t)
	deps.Articles = mustArticleService(t, articles, &memCategories{})
	r := newExtraRouter(t, deps)

	rec := serve(t, r, httptest.NewRequest(http.MethodGet, "/site/help_articles", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("期望 200，实际 %d；body=%s", rec.Code, rec.Body.String())
	}
	items := decodeExtraPage[helpArticleSummaryDTO](t, rec)
	if len(items) != 1 {
		t.Fatalf("只应列出 1 篇已发布帮助文章，实际 %d", len(items))
	}
	if items[0].ID != "1" {
		t.Fatalf("应返回 ID 1，实际 %q", items[0].ID)
	}
}

// TestSiteListHelpArticlesRejectsBadCategoryID 非法 category_id → 422。
func TestSiteListHelpArticlesRejectsBadCategoryID(t *testing.T) {
	r := newExtraRouter(t, extraDeps(t))
	rec := serve(t, r, httptest.NewRequest(http.MethodGet, "/site/help_articles?category_id=0", nil))
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("category_id=0 应 422，实际 %d", rec.Code)
	}
}

// TestSiteListHelpArticlesCategoryTypeMismatch 用公告分类筛帮助 → 422。
func TestSiteListHelpArticlesCategoryTypeMismatch(t *testing.T) {
	cats := &memCategories{rows: []Category{categoryRow(5, TypeNotice, nil, "公告分类", 1)}}
	deps := extraDeps(t)
	deps.Articles = mustArticleService(t, newMemArticles(), cats)
	r := newExtraRouter(t, deps)

	rec := serve(t, r, httptest.NewRequest(http.MethodGet, "/site/help_articles?category_id=5", nil))
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("跨类型分类应 422，实际 %d；body=%s", rec.Code, rec.Body.String())
	}
}

// TestSiteGetHelpArticleRejectsNotice 公告 ID 经帮助端点必须 404（两套导航不串页）。
func TestSiteGetHelpArticleRejectsNotice(t *testing.T) {
	articles := newMemArticles(articleRow(2, TypeNotice, ArticlePublished))
	articles.rows[2].PublishAt = nil
	deps := extraDeps(t)
	deps.Articles = mustArticleService(t, articles, &memCategories{})
	r := newExtraRouter(t, deps)

	rec := serve(t, r, httptest.NewRequest(http.MethodGet, "/site/help_articles/2", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("公告经帮助端点应 404，实际 %d；body=%s", rec.Code, rec.Body.String())
	}
}

// TestSiteGetHelpArticleDraft404 草稿帮助文章必须 404（反枚举）。
func TestSiteGetHelpArticleDraft404(t *testing.T) {
	articles := newMemArticles(articleRow(3, TypeHelp, ArticleDraft))
	deps := extraDeps(t)
	deps.Articles = mustArticleService(t, articles, &memCategories{})
	r := newExtraRouter(t, deps)

	rec := serve(t, r, httptest.NewRequest(http.MethodGet, "/site/help_articles/3", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("草稿应 404，实际 %d", rec.Code)
	}
}

// TestSiteGetHelpArticleRejectsBadID 非正整数 ID → 422。
func TestSiteGetHelpArticleRejectsBadID(t *testing.T) {
	r := newExtraRouter(t, extraDeps(t))
	rec := serve(t, r, httptest.NewRequest(http.MethodGet, "/site/help_articles/abc", nil))
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("非法 ID 应 422，实际 %d", rec.Code)
	}
}

// ── 站点公告与概览 ──

// TestSiteListNoticesOnlyPublished 只列出已发布公告，is_read 恒 false。
func TestSiteListNoticesOnlyPublished(t *testing.T) {
	articles := newMemArticles(
		articleRow(1, TypeNotice, ArticlePublished),
		articleRow(2, TypeHelp, ArticlePublished),
		articleRow(3, TypeNotice, ArticleDraft),
		articleRow(4, TypeNotice, ArticleOffline),
	)
	for id := range articles.rows {
		articles.rows[id].PublishAt = nil
	}
	deps := extraDeps(t)
	deps.Articles = mustArticleService(t, articles, &memCategories{})
	r := newExtraRouter(t, deps)

	rec := serve(t, r, httptest.NewRequest(http.MethodGet, "/site/notices", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("期望 200，实际 %d；body=%s", rec.Code, rec.Body.String())
	}
	items := decodeExtraPage[siteNoticeSummaryDTO](t, rec)
	if len(items) != 1 || items[0].ID != "1" {
		t.Fatalf("只应列出 1 条已发布公告，实际 %+v", items)
	}
	if items[0].Kind != "notice" {
		t.Fatalf("kind 应为 notice，实际 %q", items[0].Kind)
	}
	if items[0].IsRead {
		t.Fatal("匿名端点 is_read 必须为 false（不读 claims）")
	}
	if items[0].ReadAt != nil {
		t.Fatal("匿名端点 read_at 必须为 null")
	}
}

// TestSiteGetNoticeRejectsHelp 帮助文章 ID 经公告端点必须 404。
func TestSiteGetNoticeRejectsHelp(t *testing.T) {
	articles := newMemArticles(articleRow(2, TypeHelp, ArticlePublished))
	articles.rows[2].PublishAt = nil
	deps := extraDeps(t)
	deps.Articles = mustArticleService(t, articles, &memCategories{})
	r := newExtraRouter(t, deps)

	rec := serve(t, r, httptest.NewRequest(http.MethodGet, "/site/notices/2", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("帮助文章经公告端点应 404，实际 %d；body=%s", rec.Code, rec.Body.String())
	}
	if code := problemCodeFromBody(t, rec); code != errs.CodeCNTArticleNotFound {
		t.Fatalf("错误码应为 CNT_ARTICLE_NOT_FOUND，实际 %s", code)
	}
}

// TestSiteGetNoticeHappy 已发布公告详情返回正文。
func TestSiteGetNoticeHappy(t *testing.T) {
	articles := newMemArticles(articleRow(1, TypeNotice, ArticlePublished))
	articles.rows[1].PublishAt = nil
	deps := extraDeps(t)
	deps.Articles = mustArticleService(t, articles, &memCategories{})
	r := newExtraRouter(t, deps)

	rec := serve(t, r, httptest.NewRequest(http.MethodGet, "/site/notices/1", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("期望 200，实际 %d；body=%s", rec.Code, rec.Body.String())
	}
	body := decodeExtraData[siteNoticeDetailDTO](t, rec)
	if body.ID != "1" || body.Content == "" {
		t.Fatalf("字段映射错误: %+v", body)
	}
}

// TestSiteContentOverview 概览同时返回公告、帮助与启用分类。
func TestSiteContentOverview(t *testing.T) {
	articles := newMemArticles(
		articleRow(1, TypeNotice, ArticlePublished),
		articleRow(2, TypeHelp, ArticlePublished),
	)
	for id := range articles.rows {
		articles.rows[id].PublishAt = nil
	}
	deps := extraDeps(t)
	deps.Articles = mustArticleService(t, articles, &memCategories{})
	deps.Categories = &stubCategoryLister{rows: []AdminCategorySummary{
		{Category: Category{ID: 5, Type: TypeHelp, Name: "安装", Status: CategoryEnabled}},
		{Category: Category{ID: 6, Type: TypeNotice, Name: "旧分类", Status: CategoryDisabled}},
	}}
	r := newExtraRouter(t, deps)

	rec := serve(t, r, httptest.NewRequest(http.MethodGet, "/site/content/overview", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("期望 200，实际 %d；body=%s", rec.Code, rec.Body.String())
	}
	body := decodeExtraData[siteContentOverviewDTO](t, rec)
	if len(body.Notices) != 1 || len(body.HelpArticles) != 1 {
		t.Fatalf("公告/帮助各应有 1 条，实际 %d/%d", len(body.Notices), len(body.HelpArticles))
	}
	// 禁用分类不得出现在公开概览里。
	if len(body.Categories) != 1 || body.Categories[0].ID != "5" {
		t.Fatalf("只应下发 1 个启用分类，实际 %+v", body.Categories)
	}
}

// TestSiteContentOverviewRepoFailure 分类读取失败归一为 500。
func TestSiteContentOverviewRepoFailure(t *testing.T) {
	deps := extraDeps(t)
	deps.Categories = &stubCategoryLister{err: errors.New("db down")}
	r := newExtraRouter(t, deps)

	rec := serve(t, r, httptest.NewRequest(http.MethodGet, "/site/content/overview", nil))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("仓储故障应 500，实际 %d", rec.Code)
	}
}

// ── kind 派生 ──

// TestMediaKindOf 覆盖每类 mime 的派生结果（Go 侧必须与 SQL 谓词同口径）。
func TestMediaKindOf(t *testing.T) {
	cases := []struct {
		mime string
		want MediaKind
	}{
		{"image/png", MediaKindImage},
		{"IMAGE/JPEG", MediaKindImage},
		{"video/mp4", MediaKindVideo},
		{"text/plain", MediaKindDocument},
		{"application/pdf", MediaKindDocument},
		{"application/msword", MediaKindDocument},
		{"application/vnd.ms-excel", MediaKindDocument},
		{"application/vnd.openxmlformats-officedocument.wordprocessingml.document", MediaKindDocument},
		{"application/json", MediaKindDocument},
		{"application/xml", MediaKindDocument},
		{"application/octet-stream", MediaKindOther},
		{"", MediaKindOther},
		{"bogus", MediaKindOther},
	}
	for _, tc := range cases {
		t.Run(tc.mime, func(t *testing.T) {
			value := tc.mime
			if got := mediaKindOf(&value); got != tc.want {
				t.Fatalf("%q 应派生为 %s，实际 %s", tc.mime, tc.want, got)
			}
		})
	}
	if got := mediaKindOf(nil); got != MediaKindOther {
		t.Fatalf("nil mime 应派生为 other，实际 %s", got)
	}
	if MediaKind("audio").Valid() {
		t.Fatal("非法 kind 不应 Valid")
	}
}

// ── 辅助 ──

// problemCodeFromBody 从 problem+json 响应体里取出业务错误码。
func problemCodeFromBody(t *testing.T, rec *httptest.ResponseRecorder) errs.Code {
	t.Helper()
	var p errs.Problem
	if err := json.Unmarshal(rec.Body.Bytes(), &p); err != nil {
		t.Fatalf("解析 problem 响应失败: %v；body=%s", err, rec.Body.String())
	}
	return p.Code
}
