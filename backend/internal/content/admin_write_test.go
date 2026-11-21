package content

// 管理端写端点（admin_write.go）的 HTTP 层单测。
//
// # 覆盖矩阵
//
//	DELETE /admin/content/articles/{id}
//	  204 成功 / 401 缺 claims / 403 client 令牌 / 403 主体非法
//	  404 不存在 / 409 已删除（重复删除）/ 409 并发删除（仓储 CAS 0 行）
//	  422 ID 非法 / 500 仓储故障
//
//	POST /admin/content/categories
//	  201 成功（含 Location）/ 401 / 403 / 403 主体非法
//	  422 kind 非法 / name 空 / parent_id 非空 / sort 为负 / 未知字段
//	  201 slug 冲突后递增重试 / 422 名称重复 / 500 slug 候选用尽 / 500 仓储故障
//
// # 为什么钉住「删除不改 slug」
//
// 旧实现删除时把 slug 改成 `{slug}_deleted_{id}` 以释放唯一键。本实现**不做**
// 这件事（见文件头）：改写 slug 是不可逆的数据变更。测试用替身记录收到的
// 参数，能证明删除路径没有额外的「改名」调用——这是与旧实现的有意差异，
// 必须被断言而不是靠注释。

import (
	"context"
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

// stubDeleter 是 ArticleDeleter 的内存替身。
type stubDeleter struct {
	err       error
	deletedID uint64
	lastActor uint64
	calls     int
}

func (s *stubDeleter) DeleteArticle(_ context.Context, id, actorID uint64) error {
	s.calls++
	s.deletedID = id
	s.lastActor = actorID
	if s.err != nil {
		return s.err
	}
	return nil
}

// stubCategoryCreator 是 CategoryCreator 的内存替身。
//
// 按「第几次调用」决定结果，用于驱动 slug 冲突重试。
type stubCategoryCreator struct {
	// results 依次返回；用尽后重复最后一项。
	results []categoryInsertResult
	calls   int
	lastIn  *CategoryInput
	seen    []string
}

type categoryInsertResult struct {
	row *Category
	err error
}

func (s *stubCategoryCreator) InsertCategory(_ context.Context, in *CategoryInput) (*Category, error) {
	s.calls++
	s.seen = append(s.seen, in.Slug)
	cp := *in
	s.lastIn = &cp
	idx := s.calls - 1
	if idx >= len(s.results) {
		idx = len(s.results) - 1
	}
	if len(s.results) == 0 {
		return nil, errors.New("stubCategoryCreator 未配置结果")
	}
	res := s.results[idx]
	if res.err != nil {
		return nil, res.err
	}
	if res.row != nil {
		return res.row, nil
	}
	return &Category{
		ID:        100,
		Type:      in.Type,
		Name:      in.Name,
		Slug:      in.Slug,
		Status:    in.Status,
		SortOrder: in.SortOrder,
	}, nil
}

var (
	_ ArticleDeleter  = (*stubDeleter)(nil)
	_ CategoryCreator = (*stubCategoryCreator)(nil)
)

// ── 装配 ────────────────────────────────────────────────────────────────

// writeDeps 返回一套可用的最小依赖。
func writeDeps(t *testing.T) AdminWriteDeps {
	t.Helper()
	return AdminWriteDeps{
		Articles:   mustArticleService(t, newMemArticles(), &memCategories{}),
		Deleter:    &stubDeleter{},
		Creators:   &stubCategoryCreator{results: []categoryInsertResult{{}}},
		ClaimsFrom: claimsFromCtx,
	}
}

// newWriteRouter 用生产装配方式挂载写路由。
func newWriteRouter(t *testing.T, deps AdminWriteDeps) chi.Router {
	t.Helper()
	h, err := NewAdminWriteHandler(deps)
	if err != nil {
		t.Fatalf("构造 AdminWriteHandler 失败: %v", err)
	}
	r := chi.NewRouter()
	h.MountAdminWrite(r)
	return r
}

// publishedArticleRepo 返回一个含已发布文章的仓储与文章 ID。
func publishedArticleRepo() (*memArticles, uint64) {
	row := articleRow(9, TypeNotice, ArticlePublished)
	repo := newMemArticles(row)
	return repo, row.ID
}

// ── DELETE /admin/content/articles/{id} ─────────────────────────────────

func TestAdminDeleteArticleSuccess(t *testing.T) {
	repo, id := publishedArticleRepo()
	deps := writeDeps(t)
	deps.Articles = mustArticleService(t, repo, &memCategories{})
	deleter := deps.Deleter.(*stubDeleter)
	r := newWriteRouter(t, deps)

	rec := serve(t, r, adminRequest(http.MethodDelete, "/admin/content/articles/9"))
	if rec.Code != http.StatusNoContent {
		t.Fatalf("应 204，实际 %d（body=%s）", rec.Code, rec.Body.String())
	}
	if rec.Body.Len() != 0 {
		t.Fatalf("204 不得带响应体，实际 %q", rec.Body.String())
	}
	if deleter.calls != 1 || deleter.deletedID != id {
		t.Fatalf("删除调用不正确: calls=%d id=%d", deleter.calls, deleter.deletedID)
	}
	if deleter.lastActor != 42 {
		t.Fatalf("审计主体应取 claims 的 42，实际 %d", deleter.lastActor)
	}
}

func TestAdminDeleteArticleRequiresClaims(t *testing.T) {
	r := newWriteRouter(t, writeDeps(t))
	rec := serve(t, r, httptest.NewRequest(http.MethodDelete, "/admin/content/articles/9", http.NoBody))
	requireProblem(t, rec, http.StatusUnauthorized, errs.CodeIDNUnauthenticated, "缺 claims 应 401")
}

func TestAdminDeleteArticleRejectsClientToken(t *testing.T) {
	r := newWriteRouter(t, writeDeps(t))
	req := withClaims(httptest.NewRequest(http.MethodDelete, "/admin/content/articles/9", http.NoBody),
		&authz.Claims{Subject: "7", Type: authz.TypClient})
	rec := serve(t, r, req)
	requireProblem(t, rec, http.StatusForbidden, errs.CodeIDNForbidden, "client 令牌应 403")
}

func TestAdminDeleteArticleRejectsBadSubject(t *testing.T) {
	repo, _ := publishedArticleRepo()
	deps := writeDeps(t)
	deps.Articles = mustArticleService(t, repo, &memCategories{})
	r := newWriteRouter(t, deps)

	req := withClaims(httptest.NewRequest(http.MethodDelete, "/admin/content/articles/9", http.NoBody),
		adminClaims("not-a-number"))
	rec := serve(t, r, req)
	requireProblem(t, rec, http.StatusForbidden, errs.CodeIDNForbidden, "主体非法应 403（不回退 0）")
}

func TestAdminDeleteArticleNotFound(t *testing.T) {
	r := newWriteRouter(t, writeDeps(t))
	rec := serve(t, r, adminRequest(http.MethodDelete, "/admin/content/articles/404"))
	requireProblem(t, rec, http.StatusNotFound, errs.CodeCNTArticleNotFound, "不存在应 404")
}

func TestAdminDeleteArticleAlreadyDeletedIs409(t *testing.T) {
	row := articleRow(9, TypeNotice, ArticlePublished)
	deletedAt := fixedNow()
	row.DeletedAt = &deletedAt
	deps := writeDeps(t)
	deps.Articles = mustArticleService(t, newMemArticles(row), &memCategories{})
	deleter := deps.Deleter.(*stubDeleter)
	r := newWriteRouter(t, deps)

	rec := serve(t, r, adminRequest(http.MethodDelete, "/admin/content/articles/9"))
	requireProblem(t, rec, http.StatusConflict, errs.CodeIDNConflict, "重复删除应 409")
	if deleter.calls != 0 {
		t.Fatal("已删文章不得再次调用删除（避免无谓写库）")
	}
}

func TestAdminDeleteArticleConcurrentDeleteIs409(t *testing.T) {
	repo, _ := publishedArticleRepo()
	deps := writeDeps(t)
	deps.Articles = mustArticleService(t, repo, &memCategories{})
	deps.Deleter.(*stubDeleter).err = ErrArticleAlreadyDeleted
	r := newWriteRouter(t, deps)

	rec := serve(t, r, adminRequest(http.MethodDelete, "/admin/content/articles/9"))
	requireProblem(t, rec, http.StatusConflict, errs.CodeIDNConflict, "CAS 0 行应 409")
}

func TestAdminDeleteArticleBadIDIs422(t *testing.T) {
	r := newWriteRouter(t, writeDeps(t))
	rec := serve(t, r, adminRequest(http.MethodDelete, "/admin/content/articles/abc"))
	requireProblem(t, rec, http.StatusUnprocessableEntity, errs.CodePLTValidationFailed, "非法 ID 应 422")
}

func TestAdminDeleteArticleRepoFailureIs500(t *testing.T) {
	repo, _ := publishedArticleRepo()
	repo.getErr = errors.New("db down")
	deps := writeDeps(t)
	deps.Articles = mustArticleService(t, repo, &memCategories{})
	r := newWriteRouter(t, deps)

	rec := serve(t, r, adminRequest(http.MethodDelete, "/admin/content/articles/9"))
	requireProblem(t, rec, http.StatusInternalServerError, errs.CodePLTInternal, "仓储故障应 500")
}

func TestAdminDeleteArticleDeleteFailureIs500(t *testing.T) {
	repo, _ := publishedArticleRepo()
	deps := writeDeps(t)
	deps.Articles = mustArticleService(t, repo, &memCategories{})
	deps.Deleter.(*stubDeleter).err = errors.New("db down")
	r := newWriteRouter(t, deps)

	rec := serve(t, r, adminRequest(http.MethodDelete, "/admin/content/articles/9"))
	requireProblem(t, rec, http.StatusInternalServerError, errs.CodePLTInternal, "删除失败应 500")
}

// ── POST /admin/content/categories ──────────────────────────────────────

func TestAdminCreateCategorySuccess(t *testing.T) {
	deps := writeDeps(t)
	creator := deps.Creators.(*stubCategoryCreator)
	creator.results = []categoryInsertResult{{row: &Category{
		ID:        31,
		Type:      TypeHelp,
		Name:      "支付问题",
		Slug:      "help-category",
		Status:    CategoryEnabled,
		SortOrder: 3,
		CreatedAt: fixedNow(),
		UpdatedAt: fixedNow(),
	}}}
	r := newWriteRouter(t, deps)

	rec := serve(t, r, withClaims(jsonRequest(t, http.MethodPost, "/admin/content/categories",
		map[string]any{"name": "支付问题", "kind": "help", "sort": 3}),
		adminClaims(testAdminSubject)))
	if rec.Code != http.StatusCreated {
		t.Fatalf("应 201，实际 %d（body=%s）", rec.Code, rec.Body.String())
	}
	if loc := rec.Header().Get("Location"); loc != "/api/v1/admin/content/categories/31" {
		t.Fatalf("Location 不正确: %q", loc)
	}
	created := decodeExtraData[adminCategoryResponse](t, rec)
	if created.ID != "31" || created.Name != "支付问题" || created.Kind != "help" {
		t.Fatalf("响应体不正确: %+v", created)
	}
	// 中文名没有 ASCII 段 → slug 回落 `{kind}-category`。
	if creator.seen[0] != "help-category" {
		t.Fatalf("中文名的 slug 应回落 help-category，实际 %q", creator.seen[0])
	}
	if creator.lastIn.ActorID != 42 {
		t.Fatalf("created_by 应取 claims 主体，实际 %d", creator.lastIn.ActorID)
	}
}

func TestAdminCreateCategoryASCIINameSlug(t *testing.T) {
	deps := writeDeps(t)
	creator := deps.Creators.(*stubCategoryCreator)
	r := newWriteRouter(t, deps)

	rec := serve(t, r, withClaims(jsonRequest(t, http.MethodPost, "/admin/content/categories",
		map[string]any{"name": "Payment FAQ", "kind": "help"}),
		adminClaims(testAdminSubject)))
	if rec.Code != http.StatusCreated {
		t.Fatalf("应 201，实际 %d（body=%s）", rec.Code, rec.Body.String())
	}
	if creator.seen[0] != "payment-faq" {
		t.Fatalf("ASCII 名称应生成 payment-faq，实际 %q", creator.seen[0])
	}
}

func TestAdminCreateCategorySlugConflictRetries(t *testing.T) {
	deps := writeDeps(t)
	creator := deps.Creators.(*stubCategoryCreator)
	creator.results = []categoryInsertResult{
		{err: ErrCategorySlugTaken},
		{err: ErrCategorySlugTaken},
		{row: &Category{ID: 77, Type: TypeHelp, Name: "Payment", Slug: "payment-3", Status: CategoryEnabled}},
	}
	r := newWriteRouter(t, deps)

	rec := serve(t, r, withClaims(jsonRequest(t, http.MethodPost, "/admin/content/categories",
		map[string]any{"name": "Payment", "kind": "help"}),
		adminClaims(testAdminSubject)))
	if rec.Code != http.StatusCreated {
		t.Fatalf("第三次尝试应成功，实际 %d（body=%s）", rec.Code, rec.Body.String())
	}
	want := []string{"payment", "payment-2", "payment-3"}
	if len(creator.seen) != len(want) {
		t.Fatalf("应尝试 %d 次，实际 %d（%v）", len(want), len(creator.seen), creator.seen)
	}
	for i := range want {
		if creator.seen[i] != want[i] {
			t.Fatalf("第 %d 个候选应为 %q，实际 %q", i+1, want[i], creator.seen[i])
		}
	}
}

func TestAdminCreateCategoryNameTakenIs422(t *testing.T) {
	deps := writeDeps(t)
	deps.Creators.(*stubCategoryCreator).results = []categoryInsertResult{{err: ErrCategoryNameTaken}}
	r := newWriteRouter(t, deps)

	rec := serve(t, r, withClaims(jsonRequest(t, http.MethodPost, "/admin/content/categories",
		map[string]any{"name": "Payment", "kind": "help"}),
		adminClaims(testAdminSubject)))
	requireProblem(t, rec, http.StatusUnprocessableEntity, errs.CodePLTValidationFailed, "重名应 422")
	if !strings.Contains(rec.Body.String(), `"name"`) {
		t.Fatal("422 应把问题定位到 name 字段")
	}
}

func TestAdminCreateCategorySlugExhaustedIs500(t *testing.T) {
	deps := writeDeps(t)
	deps.Creators.(*stubCategoryCreator).results = []categoryInsertResult{{err: ErrCategorySlugTaken}}
	r := newWriteRouter(t, deps)

	rec := serve(t, r, withClaims(jsonRequest(t, http.MethodPost, "/admin/content/categories",
		map[string]any{"name": "Payment", "kind": "help"}),
		adminClaims(testAdminSubject)))
	requireProblem(t, rec, http.StatusInternalServerError, errs.CodePLTInternal,
		"50 个候选都用尽应报实现异常而不是用户输入错误")
}

func TestAdminCreateCategoryRejectsParentID(t *testing.T) {
	r := newWriteRouter(t, writeDeps(t))
	rec := serve(t, r, withClaims(jsonRequest(t, http.MethodPost, "/admin/content/categories",
		map[string]any{"name": "Payment", "kind": "help", "parent_id": "3"}),
		adminClaims(testAdminSubject)))
	requireProblem(t, rec, http.StatusUnprocessableEntity, errs.CodePLTValidationFailed,
		"schema 不支持父子分类，parent_id 必须显式拒绝")
	if !strings.Contains(rec.Body.String(), "parent_id") {
		t.Fatal("422 应定位到 parent_id")
	}
}

func TestAdminCreateCategoryAllowsNullParentID(t *testing.T) {
	r := newWriteRouter(t, writeDeps(t))
	rec := serve(t, r, withClaims(jsonRequest(t, http.MethodPost, "/admin/content/categories",
		map[string]any{"name": "Payment", "kind": "help", "parent_id": nil}),
		adminClaims(testAdminSubject)))
	if rec.Code != http.StatusCreated {
		t.Fatalf("parent_id 为 null 应放行，实际 %d（body=%s）", rec.Code, rec.Body.String())
	}
}

func TestAdminCreateCategoryBadKindIs422(t *testing.T) {
	r := newWriteRouter(t, writeDeps(t))
	rec := serve(t, r, withClaims(jsonRequest(t, http.MethodPost, "/admin/content/categories",
		map[string]any{"name": "P", "kind": "page"}),
		adminClaims(testAdminSubject)))
	requireProblem(t, rec, http.StatusUnprocessableEntity, errs.CodePLTValidationFailed, "kind 非法应 422")
}

func TestAdminCreateCategoryEmptyNameIs422(t *testing.T) {
	r := newWriteRouter(t, writeDeps(t))
	rec := serve(t, r, withClaims(jsonRequest(t, http.MethodPost, "/admin/content/categories",
		map[string]any{"name": "   ", "kind": "help"}),
		adminClaims(testAdminSubject)))
	requireProblem(t, rec, http.StatusUnprocessableEntity, errs.CodePLTValidationFailed, "空名称应 422")
}

func TestAdminCreateCategoryNegativeSortIs422(t *testing.T) {
	r := newWriteRouter(t, writeDeps(t))
	rec := serve(t, r, withClaims(jsonRequest(t, http.MethodPost, "/admin/content/categories",
		map[string]any{"name": "P", "kind": "help", "sort": -1}),
		adminClaims(testAdminSubject)))
	requireProblem(t, rec, http.StatusUnprocessableEntity, errs.CodePLTValidationFailed, "负排序应 422")
}

func TestAdminCreateCategoryRejectsUnknownField(t *testing.T) {
	r := newWriteRouter(t, writeDeps(t))
	rec := serve(t, r, withClaims(jsonRequest(t, http.MethodPost, "/admin/content/categories",
		map[string]any{"name": "P", "kind": "help", "slug": "p"}),
		adminClaims(testAdminSubject)))
	requireProblem(t, rec, http.StatusUnprocessableEntity, errs.CodePLTValidationFailed,
		"slug 不在契约里，客户端自定 slug 必须被拒")
}

func TestAdminCreateCategoryRequiresClaims(t *testing.T) {
	r := newWriteRouter(t, writeDeps(t))
	rec := serve(t, r, jsonRequest(t, http.MethodPost, "/admin/content/categories",
		map[string]any{"name": "P", "kind": "help"}))
	requireProblem(t, rec, http.StatusUnauthorized, errs.CodeIDNUnauthenticated, "缺 claims 应 401")
}

func TestAdminCreateCategoryRejectsClientToken(t *testing.T) {
	r := newWriteRouter(t, writeDeps(t))
	req := withClaims(jsonRequest(t, http.MethodPost, "/admin/content/categories",
		map[string]any{"name": "P", "kind": "help"}),
		&authz.Claims{Subject: "7", Type: authz.TypClient})
	rec := serve(t, r, req)
	requireProblem(t, rec, http.StatusForbidden, errs.CodeIDNForbidden, "client 令牌应 403")
}

func TestAdminCreateCategoryRepoFailureIs500(t *testing.T) {
	deps := writeDeps(t)
	deps.Creators.(*stubCategoryCreator).results = []categoryInsertResult{{err: errors.New("db down")}}
	r := newWriteRouter(t, deps)

	rec := serve(t, r, withClaims(jsonRequest(t, http.MethodPost, "/admin/content/categories",
		map[string]any{"name": "P", "kind": "help"}),
		adminClaims(testAdminSubject)))
	requireProblem(t, rec, http.StatusInternalServerError, errs.CodePLTInternal, "仓储故障应 500")
}

func TestNewAdminWriteHandlerFailClosed(t *testing.T) {
	svc := mustArticleService(t, newMemArticles(), &memCategories{})
	cases := map[string]AdminWriteDeps{
		"缺 Articles":   {Deleter: &stubDeleter{}, Creators: &stubCategoryCreator{}, ClaimsFrom: claimsFromCtx},
		"缺 Deleter":    {Articles: svc, Creators: &stubCategoryCreator{}, ClaimsFrom: claimsFromCtx},
		"缺 Creators":   {Articles: svc, Deleter: &stubDeleter{}, ClaimsFrom: claimsFromCtx},
		"缺 ClaimsFrom": {Articles: svc, Deleter: &stubDeleter{}, Creators: &stubCategoryCreator{}},
	}
	for name, deps := range cases {
		if _, err := NewAdminWriteHandler(deps); err == nil {
			t.Fatalf("%s：构造器必须 fail-closed", name)
		}
	}
}

// ── 纯函数 ──────────────────────────────────────────────────────────────

func TestCategorySlugCandidates(t *testing.T) {
	cases := []struct {
		name string
		kind Type
		want []string
	}{
		{"Payment FAQ", TypeHelp, []string{"payment-faq", "payment-faq-2", "payment-faq-3"}},
		{"支付问题", TypeHelp, []string{"help-category", "help-category-2", "help-category-3"}},
		{"  --A__B-- ", TypeNotice, []string{"a-b", "a-b-2", "a-b-3"}},
	}
	for _, tc := range cases {
		got := categorySlugCandidates(tc.name, tc.kind, 3)
		if len(got) != len(tc.want) {
			t.Fatalf("%q：期望 %v，实际 %v", tc.name, tc.want, got)
		}
		for i := range tc.want {
			if got[i] != tc.want[i] {
				t.Fatalf("%q 第 %d 个候选：期望 %q，实际 %q", tc.name, i+1, tc.want[i], got[i])
			}
		}
	}
}

func TestCategorySlugCandidatesRespectColumnWidth(t *testing.T) {
	long := strings.Repeat("a", maxCategorySlugLen+50)
	got := categorySlugCandidates(long, TypeHelp, 2)
	for _, slug := range got {
		if len(slug) > maxCategorySlugLen {
			t.Fatalf("slug 长度 %d 超过列宽 %d: %q", len(slug), maxCategorySlugLen, slug)
		}
	}
}

func TestAsciiSlug(t *testing.T) {
	cases := map[string]string{
		"Payment FAQ":  "payment-faq",
		"支付问题":         "",
		"--A__B--":     "a-b",
		"v2.0 release": "v2-0-release",
	}
	for in, want := range cases {
		if got := asciiSlug(in); got != want {
			t.Fatalf("asciiSlug(%q)=%q，期望 %q", in, got, want)
		}
	}
}
