package content

// 本文件实现会员端帮助文章详情端点：
//
//	GET /api/v1/client/help_articles/{id}   clientGetHelpArticle
//
// # 为什么与站点帮助端点分开
//
// 站点侧的 `/site/help_articles/{id}` 是**匿名可读**的公开缓存端点
// （`Cache-Control: public, ...`，不读 claims）；会员端这条要求登录态
// （spec 把它挂在 client 组），且不能加公共缓存头——带 Authorization 的响应
// 一旦被边缘节点缓存，下一个用户可能拿到不属于自己的缓存命中。
//
// 因此两条端点复用同一份领域读取（`ArticleService.GetPublic`）与同一份反枚举
// 规则（不存在 / 未发布 / 已删除 / 定时未到点 一律 404），只在传输层分开：
// 缓存头、鉴权前置、响应头三处都不同。
//
// # 为什么列表在 notification 域、详情在 content 域
//
// 列表端点（`clientListHelpArticles`）已由 notification 域的 NoticeHandler 实现
// （见 notification/client_notice.go 的说明：列表只给摘要）。详情需要正文与
// 分类快照，属于 content 域的能力；硬把它塞进 notification 会让那个域去组装
// 文章正文，跨域职责反而更乱。
//
// # 类型隔离
//
// 按 ID 读取不按类型过滤，因此必须校验「拿到的确实是 help」——否则一条公告的
// ID 会以帮助文章的身份出现在会员端，两套导航串页。

import (
	"context"
	"net/http"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"

	"caiwu/reconstruction/internal/platform/authz"
	"caiwu/reconstruction/internal/platform/errs"
	"caiwu/reconstruction/internal/platform/httpx"
)

// ClientHelpDeps 是会员端帮助详情 handler 的依赖集合（全部必须非 nil）。
type ClientHelpDeps struct {
	Articles *ArticleService
	// ClaimsFrom 读取已校验的 claims（装配层注入 authz.ClaimsFrom）。
	ClaimsFrom func(ctx context.Context) (*authz.Claims, bool)
}

// ClientHelpHandler 是会员端帮助文章详情的 HTTP 处理器（零值不可用）。
type ClientHelpHandler struct {
	articles   *ArticleService
	claimsFrom func(ctx context.Context) (*authz.Claims, bool)
}

// NewClientHelpHandler 构造处理器；任一依赖为 nil 即拒绝。
func NewClientHelpHandler(deps ClientHelpDeps) (*ClientHelpHandler, error) {
	switch {
	case deps.Articles == nil:
		return nil, errs.New(errs.CodePLTInternal, "content: ClientHelpDeps.Articles 不能为 nil（handler 装配缺失）")
	case deps.ClaimsFrom == nil:
		return nil, errs.New(errs.CodePLTInternal, "content: ClientHelpDeps.ClaimsFrom 不能为 nil（无法校验登录态）")
	}
	return &ClientHelpHandler{articles: deps.Articles, claimsFrom: deps.ClaimsFrom}, nil
}

// MountClient 注册会员端路由（装配层负责套 `requireAuth(client)`）。
func (h *ClientHelpHandler) MountClient(r chi.Router) {
	r.Get("/client/help_articles/{id}", h.handleClientGetHelpArticle)
}

// handleClientGetHelpArticle 处理 GET /client/help_articles/{id}。
//
// 鉴权顺序：先 claims（401/403），再解析路径 ID（422），最后读领域（404）。
// 这个顺序很重要：未登录请求不应因为路径参数而得到 422——那等于把
// 「参数校验发生在鉴权之后」这条信息泄露给匿名调用方。
func (h *ClientHelpHandler) handleClientGetHelpArticle(w http.ResponseWriter, r *http.Request) {
	if _, err := h.requireClient(r.Context()); err != nil {
		h.writeProblem(w, r, err)
		return
	}
	id, err := pathID(r, pathParamID)
	if err != nil {
		h.writeProblem(w, r, err)
		return
	}

	article, err := h.articles.GetPublic(r.Context(), id)
	if err != nil {
		h.writeProblem(w, r, err)
		return
	}
	if article.Type != TypeHelp {
		// 公告与帮助是两套独立导航：用会员端帮助详情读到一条公告等于串页。
		h.writeProblem(w, r, errs.New(errs.CodeCNTArticleNotFound, "帮助文章不存在"))
		return
	}

	// 登录态响应不写公共缓存头：带 Authorization 的响应被中间层缓存会把
	// 内容泄露给下一位调用方。`private` 明确允许浏览器缓存但不允许共享缓存。
	w.Header().Set("Cache-Control", "private, max-age=60")
	httpx.WriteJSON(w, http.StatusOK, newHelpArticleDetailDTO(article))
}

// requireClient 校验会员端令牌（缺失 401 / 令牌端不符 403 / 主体非法 403）。
func (h *ClientHelpHandler) requireClient(ctx context.Context) (uint64, error) {
	c, ok := h.claimsFrom(ctx)
	if !ok || c == nil {
		return 0, errs.New(errs.CodeIDNUnauthenticated, "缺少认证信息")
	}
	if terr := authz.RequireType(c, authz.TypClient); terr != nil {
		return 0, terr
	}
	id, perr := strconv.ParseUint(strings.TrimSpace(c.Subject), 10, 64)
	if perr != nil || id == 0 {
		return 0, errs.New(errs.CodeIDNForbidden, "令牌主体不是合法的用户 ID")
	}
	return id, nil
}

// writeProblem 把错误映射为 problem+json（复用本包的哨兵翻译）。
func (h *ClientHelpHandler) writeProblem(w http.ResponseWriter, r *http.Request, err error) {
	if e := errs.As(err); e != nil {
		errs.WriteProblem(w, r, e)
		return
	}
	errs.WriteProblem(w, r, errs.From(err))
}
