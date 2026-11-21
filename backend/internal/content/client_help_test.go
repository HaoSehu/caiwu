package content

// 会员端帮助文章详情（client_help.go）的 HTTP 层单测。
//
// # 覆盖矩阵
//
//	成功     已发布 help 文章 → 200 + content + private 缓存头
//	401      缺 claims
//	403      client 令牌端不符（admin 令牌）/ 主体非数字
//	404      不存在 / 草稿 / 已下线 / 已软删 / 类型是 notice（串页）
//	422      路径 ID 非法
//	500      仓储故障
//
// # 为什么单独断言「类型是 notice → 404」
//
// 按 ID 读取不按类型过滤。若漏掉这层校验，一条公告的 ID 会在会员端以
// 帮助文章的身份出现——两套导航串页，而且公告正文里可能有不适合放在
// 帮助中心的结构（置顶、已读标记等）。

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"caiwu/reconstruction/internal/platform/authz"
	"caiwu/reconstruction/internal/platform/errs"
)

// newClientHelpRouter 用生产装配方式挂载会员端帮助路由。
func newClientHelpRouter(t *testing.T, repo *memArticles) chi.Router {
	t.Helper()
	h, err := NewClientHelpHandler(ClientHelpDeps{
		Articles:   mustArticleService(t, repo, &memCategories{}),
		ClaimsFrom: claimsFromCtx,
	})
	if err != nil {
		t.Fatalf("构造 ClientHelpHandler 失败: %v", err)
	}
	r := chi.NewRouter()
	h.MountClient(r)
	return r
}

// publishedHelp 构造一篇已发布且未定时的帮助文章。
func publishedHelp(id uint64) Article {
	row := articleRow(id, TypeHelp, ArticlePublished)
	row.PublishAt = ptrTime(fixedNow().Add(-time.Hour))
	return row
}

// clientRequestWithClaims 构造带 client claims 的请求。
func clientRequestWithClaims(method, target string) *http.Request {
	return withClaims(httptest.NewRequest(method, target, http.NoBody),
		&authz.Claims{Subject: "7", Type: authz.TypClient})
}

func TestClientGetHelpArticleSuccess(t *testing.T) {
	repo := newMemArticles(publishedHelp(11))
	r := newClientHelpRouter(t, repo)

	rec := serve(t, r, clientRequestWithClaims(http.MethodGet, "/client/help_articles/11"))
	if rec.Code != http.StatusOK {
		t.Fatalf("应 200，实际 %d（body=%s）", rec.Code, rec.Body.String())
	}
	dto := decodeExtraData[helpArticleDetailDTO](t, rec)
	if dto.ID != "11" || dto.Content == "" {
		t.Fatalf("详情应含正文: %+v", dto)
	}
	if cc := rec.Header().Get("Cache-Control"); cc != "private, max-age=60" {
		t.Fatalf("登录态响应必须 private 缓存，实际 %q", cc)
	}
}

func TestClientGetHelpArticleRequiresClaims(t *testing.T) {
	r := newClientHelpRouter(t, newMemArticles(publishedHelp(11)))
	rec := serve(t, r, httptest.NewRequest(http.MethodGet, "/client/help_articles/11", http.NoBody))
	requireProblem(t, rec, http.StatusUnauthorized, errs.CodeIDNUnauthenticated, "缺 claims 应 401")
}

func TestClientGetHelpArticleRejectsAdminToken(t *testing.T) {
	r := newClientHelpRouter(t, newMemArticles(publishedHelp(11)))
	req := withClaims(httptest.NewRequest(http.MethodGet, "/client/help_articles/11", http.NoBody),
		&authz.Claims{Subject: "42", Type: authz.TypAdmin})
	rec := serve(t, r, req)
	requireProblem(t, rec, http.StatusForbidden, errs.CodeIDNForbidden, "admin 令牌不得访问会员端")
}

func TestClientGetHelpArticleRejectsBadSubject(t *testing.T) {
	r := newClientHelpRouter(t, newMemArticles(publishedHelp(11)))
	req := withClaims(httptest.NewRequest(http.MethodGet, "/client/help_articles/11", http.NoBody),
		&authz.Claims{Subject: "not-a-number", Type: authz.TypClient})
	rec := serve(t, r, req)
	requireProblem(t, rec, http.StatusForbidden, errs.CodeIDNForbidden, "主体非法应 403（不回退 0）")
}

func TestClientGetHelpArticleNotFound(t *testing.T) {
	r := newClientHelpRouter(t, newMemArticles())
	rec := serve(t, r, clientRequestWithClaims(http.MethodGet, "/client/help_articles/404"))
	requireProblem(t, rec, http.StatusNotFound, errs.CodeCNTArticleNotFound, "不存在应 404")
}

func TestClientGetHelpArticleHiddenStatesAre404(t *testing.T) {
	deletedAt := fixedNow()
	cases := map[string]Article{
		"草稿": func() Article {
			row := articleRow(12, TypeHelp, ArticleDraft)
			return row
		}(),
		"已下线": func() Article {
			row := articleRow(13, TypeHelp, ArticleOffline)
			return row
		}(),
		"已软删": func() Article {
			row := publishedHelp(14)
			row.DeletedAt = &deletedAt
			return row
		}(),
		"定时未到点": func() Article {
			row := articleRow(15, TypeHelp, ArticlePublished)
			row.PublishAt = ptrTime(fixedNow().Add(24 * time.Hour))
			return row
		}(),
	}
	for name, row := range cases {
		r := newClientHelpRouter(t, newMemArticles(row))
		rec := serve(t, r, clientRequestWithClaims(
			http.MethodGet, "/client/help_articles/"+itoaU64(row.ID)))
		requireProblem(t, rec, http.StatusNotFound, errs.CodeCNTArticleNotFound,
			name+"：不可见状态必须与不存在同形 404（反枚举）")
	}
}

func TestClientGetHelpArticleTypeMismatchIs404(t *testing.T) {
	notice := articleRow(16, TypeNotice, ArticlePublished)
	notice.PublishAt = ptrTime(fixedNow().Add(-time.Hour))
	r := newClientHelpRouter(t, newMemArticles(notice))

	rec := serve(t, r, clientRequestWithClaims(http.MethodGet, "/client/help_articles/16"))
	requireProblem(t, rec, http.StatusNotFound, errs.CodeCNTArticleNotFound,
		"公告 ID 不得以帮助文章身份出现（两套导航串页）")
}

func TestClientGetHelpArticleBadIDIs422(t *testing.T) {
	r := newClientHelpRouter(t, newMemArticles())
	rec := serve(t, r, clientRequestWithClaims(http.MethodGet, "/client/help_articles/abc"))
	requireProblem(t, rec, http.StatusUnprocessableEntity, errs.CodePLTValidationFailed, "非法 ID 应 422")
}

func TestClientGetHelpArticleRepoFailureIs500(t *testing.T) {
	repo := newMemArticles()
	repo.getErr = errors.New("db down")
	r := newClientHelpRouter(t, repo)

	rec := serve(t, r, clientRequestWithClaims(http.MethodGet, "/client/help_articles/11"))
	requireProblem(t, rec, http.StatusInternalServerError, errs.CodePLTInternal, "仓储故障应 500")
}

func TestNewClientHelpHandlerFailClosed(t *testing.T) {
	svc := mustArticleService(t, newMemArticles(), &memCategories{})
	if _, err := NewClientHelpHandler(ClientHelpDeps{ClaimsFrom: claimsFromCtx}); err == nil {
		t.Fatal("缺 Articles 必须拒绝")
	}
	if _, err := NewClientHelpHandler(ClientHelpDeps{Articles: svc}); err == nil {
		t.Fatal("缺 ClaimsFrom 必须拒绝")
	}
}
