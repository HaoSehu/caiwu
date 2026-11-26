package content

// 本文件是 content 域的 HTTP 适配层。
//
// 职责边界（《重构任务文档》第二节）：**解析请求 → 调服务 → 写响应**。
// 这里不出现发布状态机、不访问仓储、不拼 SQL；可见性判据、分类归属、
// 分页归一化都由域服务完成，本层只做传输层映射。
//
// 契约依据：docs/API-DESIGN.md §1
//   - 路由相对 `/api/v1` 挂载：`/site/*`、`/admin/content/*`
//   - 成功：直接返回数据；列表用 `{data, meta, links}`（httpx.NewPage）
//   - 错误：RFC 9457 application/problem+json（统一经 errs.WriteProblem）
//   - **不用 code=0 信封**
//   - ID 对外一律字符串（避免 JS 精度丢失），内部仍是 uint64
//   - 时间一律 RFC 3339（UTC），空值 `null`
//   - 字段名 snake_case，与库列/领域模型一致（API-DESIGN §1.1）
//
// # 鉴权边界（本文件最重要的一条）
//
// `/site/*` 是**公开路由**：官网在构建期/边缘缓存取数，访问者是匿名用户。
// 因此这三个 handler **不读 claims**——读了只会得到「匿名 → 401」，把公开
// 页面变成登录墙；`TestSiteRoutesDoNotReadClaims` 用计数替身锁住这条边界。
//
// `/admin/content/*` 由装配层套 `requireAuth(admin)`，handler 再从 ctx 取
// 已校验的 claims：缺失一律 401，令牌端不是 admin 一律 403。管理员的
// subject 同时是审计主体（created_by / updated_by / CAS 的 actor），
// 解析失败**不得回退成 0**——0 在审计里不可追溯。
//
// # 与领域服务的关系（为什么有三个消费方接口）
//
// 本批只允许新增 `internal/content/http.go` 与它的测试，不得改服务层。
// 服务层当前提供的能力恰好覆盖「公开列表 / 公开详情（按 ID）/ 分类树 /
// 创建草稿 / 发布状态机」，而路由契约还要求「按 slug 读公开详情、
// 管理端列表（含草稿与已删）、PATCH 修改」。这三项在本层以**消费方接口**
// 声明（与 catalog 域的 AdminProductLister 同一模式）：
//
//	PublicArticleBySlugReader  公开端按 slug 读取（实现必须已做可见性判定）
//	AdminArticleLister         管理端列表（含草稿/下线/已软删）
//	ArticleUpdater             管理端修改（输入校验与 slug 冲突翻译在实现侧）
//
// 适配器在 `cmd/` 落地后注入；`NewHandler` 对 nil 依赖 fail-closed，
// 漏接线会在启动阶段暴露，而不是等第一个请求才 panic。接口只声明本层
// 需要的最小能力，域内实现变化不会穿透到装配层。
//
// # 契约漂移说明（不在本批修正）
//
// `api/openapi.yaml` 的 `ContentArticle` 用的是 `pinned` / `published_at` /
// `views`，状态枚举写作 `archived`；而领域模型与迁移的真源是
// `is_pinned` / `publish_at` / `view_count` 与 `offline`（status=2）。
// 本层按**领域真源**输出（API-DESIGN §1.1 要求字段与列一致），
// OpenAPI 的这三处命名需在后续批次对齐；此处不做别名映射——同一语义
// 出现两种拼写会让前端按环境产生不同分支。

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"

	"caiwu/reconstruction/internal/platform/authz"
	"caiwu/reconstruction/internal/platform/errs"
	"caiwu/reconstruction/internal/platform/httpx"
)

const (
	// siteCacheControl 是 `/site/*` 的缓存策略（API-DESIGN §2.4 SEO 门禁：
	// 官网在构建期/边缘缓存取数，首屏不依赖客户端 JS）。
	siteCacheControl = "public, s-maxage=60, stale-while-revalidate=300"

	// 路径参数名。
	pathParamID   = "id"
	pathParamSlug = "slug"

	// 查询/字段名常量（避免同一字面量散落，goconst）。
	fieldKind           = "kind"
	fieldStatus         = "status"
	fieldSlug           = "slug"
	fieldCategoryID     = "category_id"
	fieldIncludeDeleted = "include_deleted"
	fieldKeyword        = "q"

	// siteDefaultPageSize 是公开列表的默认每页条数（API-DESIGN §1.2 上限 100）。
	siteDefaultPageSize = httpx.DefaultPageSize

	// adminArticleLocationPrefix 是创建成功时 Location 的前缀。
	// 本层不知道装配挂载点之外的前缀，按契约固定为 `/api/v1` 下的完整路径。
	adminArticleLocationPrefix = "/api/v1/admin/content/articles/"

	// maxKeywordRunes 是管理端搜索词的长度上限（与 OpenAPI 的 maxLength 一致）。
	maxKeywordRunes = 100
)

// PublicArticleBySlugReader 是公开端「按 slug 读文章」的能力。
//
// **契约（实现侧必须保证）**：只返回公众端可见的文章——状态 published、
// 未软删、publish_at 为空或已到点；其余情况返回本域的业务错误
// （CNT_ARTICLE_NOT_FOUND / 404），三种不可见原因对外必须同形，
// 否则状态码差异就是存在性探测器（见 article.go 文件头）。
type PublicArticleBySlugReader interface {
	GetPublicBySlug(ctx context.Context, slug string) (*Article, error)
}

// AdminArticleQuery 是管理端文章列表的查询条件。
//
// 与公开列表刻意不同：管理端默认**包含草稿与已下线文章**（Status 为 nil
// 表示不按状态过滤），`IncludeDeleted` 打开后连已软删行也返回——公告删除后
// notification 域的已读记录仍指向它，客诉排查需要看到。
type AdminArticleQuery struct {
	Page     int32
	PageSize int32
	// Kind 为 nil 表示同时列出公告与帮助（管理端没有「两套导航」的约束）。
	Kind *Type
	// Status 为 nil 表示全部状态。
	Status *ArticleStatus
	// CategoryID 为 nil 表示不按分类过滤。
	CategoryID *uint64
	// Keyword 是标题/slug 的模糊搜索词（已 TrimSpace，可为空）。
	// LIKE 转义由实现侧负责：把用户输入直接拼进 LIKE 是注入面。
	Keyword string
	// IncludeDeleted 为 true 时返回已软删行。
	IncludeDeleted bool
}

// AdminArticleLister 是管理端文章列表能力（含草稿 / 下线 / 已软删）。
//
// 返回的 items 可为任意页切片，但**必须已按仓储排序**（置顶 → sort_order →
// publish_at 倒序 → id 倒序）；total 的过滤条件必须与 items 完全一致，
// 否则分页会出现「最后一页为空」。
type AdminArticleLister interface {
	ListAdmin(ctx context.Context, q AdminArticleQuery) ([]Article, int64, error)
}

// AdminContentSummary 是管理端内容概览的计数（`GET /admin/content/summary`）。
//
// 五个计数都是**全量**口径（不受列表筛选影响），与旧后台
// `AdminContentSummaryResource` 逐字对应。
type AdminContentSummary struct {
	NoticesTotal   int64
	HelpsTotal     int64
	PublishedTotal int64
	DraftTotal     int64
	PinnedTotal    int64
}

// AdminContentSummarizer 是内容概览的只读能力。
//
// 与 `AdminArticleLister` 分开：summarizer 要的是**全表分组计数**，
// 走 `ListAdmin` 会把每条文章都读出来再在 Go 里数——文章量大时是纯浪费。
type AdminContentSummarizer interface {
	ContentSummary(ctx context.Context) (AdminContentSummary, error)
}

// ArticleUpdater 是管理端修改文章的能力。
//
// 输入是领域定义的 ArticleInput（**全量替换**可编辑字段）：领域模型的
// 标量字段没有「未提供」语义，PATCH 与 POST 复用同一份输入契约，
// 省略的可选标量按 false / 0 处理。校验（含 slug 唯一性、分类归属）
// 由实现侧完成，冲突时返回 ErrArticleSlugTaken 或业务错误。
// actorID 是本次修改的管理员 ID，必须写进 updated_by。
type ArticleUpdater interface {
	Update(ctx context.Context, id uint64, in *ArticleInput, actorID uint64) (*Article, error)
}

// HandlerDeps 是 HTTP 层的依赖集合。
//
// 全部字段**必须非 nil**：内容域虽然不涉及金额，但缺失任一环都意味着
// 路由无法服务，应在启动阶段失败而不是运行时降级。
type HandlerDeps struct {
	// Articles 提供创建与发布状态机（本域已实现的服务）。
	Articles *ArticleService
	// Categories 提供分类树（本域已实现的服务）。
	Categories *CategoryService
	// PublicArticles 提供公开端按 slug 读取。
	PublicArticles PublicArticleBySlugReader
	// AdminArticles 提供管理端列表。
	AdminArticles AdminArticleLister
	// AdminSummary 读内容概览计数；可为 nil（未接线时该端点降级为 503）。
	AdminSummary AdminContentSummarizer
	// ArticleUpdates 提供管理端修改。
	ArticleUpdates ArticleUpdater
	// ClaimsFrom 从 context 读取已校验的 claims（装配层注入 authz.ClaimsFrom）。
	ClaimsFrom func(ctx context.Context) (*authz.Claims, bool)
}

// Handler 是 content 域的 HTTP 处理器。
//
// 无内部可变状态，可并发共享；零值不可用，必须以 NewHandler 构造。
type Handler struct {
	articles       *ArticleService
	categories     *CategoryService
	publicArticles PublicArticleBySlugReader
	adminArticles  AdminArticleLister
	// adminSummary 为 nil 时 summary 端点返回 503 而不是编造 0。
	adminSummary   AdminContentSummarizer
	articleUpdates ArticleUpdater
	claimsFrom     func(ctx context.Context) (*authz.Claims, bool)
}

// NewHandler 构造 Handler；任一依赖为 nil 即拒绝（fail-closed）。
func NewHandler(deps HandlerDeps) (*Handler, error) {
	switch {
	case deps.Articles == nil:
		return nil, errors.New("content: HandlerDeps.Articles 不能为 nil（handler 装配缺失）")
	case deps.Categories == nil:
		return nil, errors.New("content: HandlerDeps.Categories 不能为 nil（handler 装配缺失）")
	case deps.PublicArticles == nil:
		return nil, errors.New("content: HandlerDeps.PublicArticles 不能为 nil（按 slug 读取未注入）")
	case deps.AdminArticles == nil:
		return nil, errors.New("content: HandlerDeps.AdminArticles 不能为 nil（管理端列表未注入）")
	case deps.ArticleUpdates == nil:
		return nil, errors.New("content: HandlerDeps.ArticleUpdates 不能为 nil（文章修改未注入）")
	case deps.ClaimsFrom == nil:
		return nil, errors.New("content: HandlerDeps.ClaimsFrom 不能为 nil（否则无法取审计主体）")
	}
	return &Handler{
		articles:       deps.Articles,
		categories:     deps.Categories,
		publicArticles: deps.PublicArticles,
		adminArticles:  deps.AdminArticles,
		adminSummary:   deps.AdminSummary,
		articleUpdates: deps.ArticleUpdates,
		claimsFrom:     deps.ClaimsFrom,
	}, nil
}

// MountSite 注册公开站点路由，路径相对 `/api/v1` 挂载点。
//
// **不得**在外层套鉴权中间件：官网是匿名可见的。
func (h *Handler) MountSite(r chi.Router) {
	r.Get("/site/articles", h.handleSiteListArticles)
	r.Get("/site/articles/{slug}", h.handleSiteGetArticle)
	r.Get("/site/article_categories", h.handleSiteArticleCategories)
}

// MountAdmin 注册管理端路由（装配层负责套 `requireAuth(admin)`）。
func (h *Handler) MountAdmin(r chi.Router) {
	r.Get("/admin/content/articles", h.handleAdminListArticles)
	r.Post("/admin/content/articles", h.handleAdminCreateArticle)
	r.Patch("/admin/content/articles/{id}", h.handleAdminUpdateArticle)
	r.Post("/admin/content/articles/{id}/publish", h.handleAdminPublishArticle)
	r.Get("/admin/content/summary", h.handleAdminContentSummary)
}

// handleAdminContentSummary 处理 GET /admin/content/summary。
//
// 返回全量口径的五个计数（不受列表筛选影响）。摘要器未接线时返回 500，
// **不**返回全 0：全 0 会让管理端以为「库里没有内容」。
func (h *Handler) handleAdminContentSummary(w http.ResponseWriter, r *http.Request) {
	if err := h.requireAdmin(r.Context()); err != nil {
		h.writeProblem(w, r, err)
		return
	}
	if h.adminSummary == nil {
		h.writeProblem(w, r, errs.New(errs.CodePLTInternal, "内容概览未接线"))
		return
	}
	got, err := h.adminSummary.ContentSummary(r.Context())
	if err != nil {
		h.writeProblem(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, struct {
		NoticesTotal   int64 `json:"notices_total"`
		HelpsTotal     int64 `json:"helps_total"`
		PublishedTotal int64 `json:"published_total"`
		DraftTotal     int64 `json:"draft_total"`
		PinnedTotal    int64 `json:"pinned_total"`
	}{
		NoticesTotal:   got.NoticesTotal,
		HelpsTotal:     got.HelpsTotal,
		PublishedTotal: got.PublishedTotal,
		DraftTotal:     got.DraftTotal,
		PinnedTotal:    got.PinnedTotal,
	})
}

// Routes 返回包含本域全部路由的子路由器。
//
// 生产装配应分别调用 MountSite / MountAdmin，以便只给管理端套 requireAuth；
// Routes 主要用于测试，或整域一次性挂载的场景。**不要**与 MountSite /
// MountAdmin 同时挂到同一个 router 上（chi 会因重复路径 panic）。
func (h *Handler) Routes() chi.Router {
	r := chi.NewRouter()
	h.MountSite(r)
	h.MountAdmin(r)
	return r
}

// ── /site（公开，不读 claims）────────────────────────────────────────────

// handleSiteListArticles 处理 GET /site/articles。
//
// `kind` 必填：公告与帮助是两套独立导航（见包注释不变量），把两者混进
// 一个列表既无法复用仓储的按类型索引，也会让官网把公告排进帮助页。
// 缺省值在这里**不猜**——静默选一个类型，客户端拼错参数时页面会
// 悄悄变成另一个栏目，比 422 难排查得多。
//
// 可见性（published、未软删、publish_at 已到点）由服务层保证，
// 本层不再重复判定，只做 DTO 映射。
func (h *Handler) handleSiteListArticles(w http.ResponseWriter, r *http.Request) {
	kind, err := parseRequiredKind(r)
	if err != nil {
		h.writeProblem(w, r, err)
		return
	}
	page, err := httpx.ParsePage(r, siteDefaultPageSize, nil)
	if err != nil {
		h.writeProblem(w, r, err)
		return
	}
	categoryID, err := parseOptionalCategoryID(r.URL.Query().Get(fieldCategoryID))
	if err != nil {
		h.writeProblem(w, r, err)
		return
	}

	res, err := h.articles.ListPublic(r.Context(), kind, categoryID,
		clampToInt32(page.Page), clampToInt32(page.PageSize))
	if err != nil {
		h.writeProblem(w, r, err)
		return
	}

	items := make([]publicArticleSummaryDTO, 0, len(res.Items))
	for i := range res.Items {
		items = append(items, newPublicArticleSummaryDTO(&res.Items[i]))
	}
	page.Page = int(res.Page)
	page.PageSize = int(res.PageSize)

	setSiteCacheHeaders(w)
	httpx.WriteJSON(w, http.StatusOK, httpx.NewPage(page, safeInt(res.Total), items, r))
}

// handleSiteGetArticle 处理 GET /site/articles/{slug}。
//
// slug 先按领域规则做语法校验（大写、下划线、`..` 等一律 422）：
// 不合法的 slug 不可能命中任何行，交给读取层只会多一次无效查询。
//
// 读取层负责可见性判定；这里再做一次**无时钟**的防御性检查
// （nil / 已软删 / 非 published），只挡住适配器漏判的情况；
// 定时发布的未来时刻无法在本层判断，属于读取层契约。
func (h *Handler) handleSiteGetArticle(w http.ResponseWriter, r *http.Request) {
	slug := strings.TrimSpace(chi.URLParam(r, pathParamSlug))
	if err := validateSlug(slug, maxArticleSlugLen, fieldSlug); err != nil {
		h.writeProblem(w, r, err)
		return
	}

	article, err := h.publicArticles.GetPublicBySlug(r.Context(), slug)
	if err != nil {
		h.writeProblem(w, r, err)
		return
	}
	if article == nil || article.Deleted() || !article.Status.PubliclyVisible() {
		// 三种原因对外同形（反枚举，见 article.go 文件头）。
		h.writeProblem(w, r, errs.New(errs.CodeCNTArticleNotFound, "文章不存在或不可见"))
		return
	}
	if article.Slug != slug {
		// 适配器返回了别的行：发出它等于把另一篇（可能是草稿）的内容
		// 挂在当前 URL 下，必须报实现缺陷而不是照常渲染。
		h.writeProblem(w, r, errs.Newf(errs.CodePLTInternal,
			"文章读取错位：请求 slug=%q，返回 slug=%q（仓储适配器实现缺陷）", slug, article.Slug))
		return
	}

	setSiteCacheHeaders(w)
	httpx.WriteJSON(w, http.StatusOK, newPublicArticleDetailDTO(article))
}

// handleSiteArticleCategories 处理 GET /site/article_categories。
//
// 树的结构校验（孤儿/自环/成环/重复主键）在服务层完成，坏数据会带回
// 逐节点清单的 422；本层只做「隐藏禁用分类」这一层展示裁剪。
// 裁剪责任在这里是领域注释明确交代的：「公众端是否展示由 CategoryStatus
// 决定，不由读取层过滤」（category.go 的 CategoryRepository 注释）。
//
// 禁用节点整棵子树一起隐藏：父节点不在导航里时，子节点没有任何可达路径，
// 保留它们只会让前端渲染出「无父级的孤儿项」。
func (h *Handler) handleSiteArticleCategories(w http.ResponseWriter, r *http.Request) {
	tree, err := h.categories.BuildTree(r.Context())
	if err != nil {
		h.writeProblem(w, r, err)
		return
	}

	setSiteCacheHeaders(w)
	httpx.WriteJSON(w, http.StatusOK, newArticleCategoriesDTO(tree))
}

// ── /admin（requireAuth(admin)）──────────────────────────────────────────

// handleAdminListArticles 处理 GET /admin/content/articles。
//
// 默认列出全部状态（含草稿、下线），`include_deleted=true` 时连已软删行
// 一起返回；过滤条件的语义与过滤后总数的一致性由列表实现负责。
func (h *Handler) handleAdminListArticles(w http.ResponseWriter, r *http.Request) {
	if err := h.requireAdmin(r.Context()); err != nil {
		h.writeProblem(w, r, err)
		return
	}

	page, err := httpx.ParsePage(r, httpx.DefaultPageSize, nil)
	if err != nil {
		h.writeProblem(w, r, err)
		return
	}
	q, err := parseAdminArticleQuery(r, page)
	if err != nil {
		h.writeProblem(w, r, err)
		return
	}

	rows, total, err := h.adminArticles.ListAdmin(r.Context(), q)
	if err != nil {
		h.writeProblem(w, r, err)
		return
	}

	items := make([]adminArticleSummaryDTO, 0, len(rows))
	for i := range rows {
		items = append(items, newAdminArticleSummaryDTO(&rows[i]))
	}
	page.Page = int(q.Page)
	page.PageSize = int(q.PageSize)
	httpx.WriteJSON(w, http.StatusOK, httpx.NewPage(page, safeInt(total), items, r))
}

// handleAdminCreateArticle 处理 POST /admin/content/articles。
//
// 创建**一律为草稿**：请求体里没有 status 字段（未知字段会被 DecodeJSON
// 拒绝），上线必须走 publish 端点的状态机，不存在「创建即上线」的后门。
// 审计主体取自 claims，不接受请求体里的 actor。
func (h *Handler) handleAdminCreateArticle(w http.ResponseWriter, r *http.Request) {
	actorID, err := h.adminActor(r.Context())
	if err != nil {
		h.writeProblem(w, r, err)
		return
	}

	var req articleWriteRequest
	if derr := httpx.DecodeJSON(w, r, &req, 0); derr != nil {
		h.writeProblem(w, r, derr)
		return
	}
	in, err := req.toInput(actorID)
	if err != nil {
		h.writeProblem(w, r, err)
		return
	}

	article, err := h.articles.Create(r.Context(), in)
	if err != nil {
		h.writeProblem(w, r, err)
		return
	}

	// 仓储契约只保证 Insert 回填 ID，created_at / updated_at 由 DB 默认值生成。
	// 回读一次让 201 的响应体带上真实时间戳；回读失败不改变「已创建」这一事实，
	// 因此仍返回 201（此时时间戳为零值，客户端应以详情接口为准）。
	if fresh, gerr := h.articles.GetForAdmin(r.Context(), article.ID); gerr == nil && fresh != nil {
		article = fresh
	}

	httpx.Created(w, adminArticleLocationPrefix+formatID(article.ID), newAdminArticleDetailDTO(article))
}

// handleAdminUpdateArticle 处理 PATCH /admin/content/articles/{id}。
//
// **语义是部分更新（API-DESIGN.md §4 D-3：`PATCH` 为主，仅改提供的字段）**。
//
// 实现方式：先读出当前文章，把请求体里**出现过的**字段合并进去，再整体交给
// `ArticleUpdater.Update`（它按全量替换写库）。这样：
//   - 只发 `{"title": "..."}` 不会再把置顶/摘要/定时发布静默清空
//     （审计条目 BE-CONTENT-PATCH 的直接成因）；
//   - 写库路径仍是一条全量 SET，不需要改适配器与 SQL。
//
// 为什么用 RawMessage 而不是指针承载字段：指针无法区分「未提供」与
// 「显式 null」。对可空字段（summary / cover_image / publish_at / category_id）
// 这两者语义完全不同——前者是「不动」，后者是「清空」。RawMessage 在
// 字段缺席时为 nil、显式 null 时为字面量 `null`，恰好能分开。
//
// 已知限制：读当前值走的是 `GetForAdmin`（**不加行锁**），两个管理员同时
// PATCH 同一篇文章时后写者会覆盖先写者修改的字段（lost update）。适配器
// 的 CAS 只保护 status，不保护内容字段。要彻底消除需在适配器里做逐列
// 增量 SQL；本批不扩到那里，已在 docs/DECISIONS.md ADR-013 记录。
func (h *Handler) handleAdminUpdateArticle(w http.ResponseWriter, r *http.Request) {
	actorID, err := h.adminActor(r.Context())
	if err != nil {
		h.writeProblem(w, r, err)
		return
	}
	id, err := pathID(r, pathParamID)
	if err != nil {
		h.writeProblem(w, r, err)
		return
	}

	var req articlePatchRequest
	if derr := httpx.DecodeJSON(w, r, &req, 0); derr != nil {
		h.writeProblem(w, r, derr)
		return
	}
	if req.empty() {
		h.writeProblem(w, r, invalidField("body", "至少提供一个要修改的字段"))
		return
	}

	current, err := h.articles.GetForAdmin(r.Context(), id)
	if err != nil {
		h.writeProblem(w, r, err)
		return
	}
	in, err := req.mergeInto(current, actorID)
	if err != nil {
		h.writeProblem(w, r, err)
		return
	}

	article, err := h.articleUpdates.Update(r.Context(), id, in, actorID)
	if err != nil {
		h.writeProblem(w, r, err)
		return
	}
	if article == nil {
		// 实现返回 (nil, nil) 属于契约违约：响应体无内容可写。
		h.writeProblem(w, r, errs.New(errs.CodePLTInternal,
			"content: 文章修改后未返回结果（服务实现缺陷）"))
		return
	}

	httpx.WriteJSON(w, http.StatusOK, newAdminArticleDetailDTO(article))
}

// handleAdminPublishArticle 处理 POST /admin/content/articles/{id}/publish。
//
// 状态机与 CAS 冲突翻译都在 ArticleService.ChangeStatus 里；本层把
// 「发布」翻译成目标状态 published 并把管理员 ID 作为审计主体传入。
// 重复发布会被领域拒绝（422）——它不是幂等操作，会刷新 PublishAt。
func (h *Handler) handleAdminPublishArticle(w http.ResponseWriter, r *http.Request) {
	actorID, err := h.adminActor(r.Context())
	if err != nil {
		h.writeProblem(w, r, err)
		return
	}
	id, err := pathID(r, pathParamID)
	if err != nil {
		h.writeProblem(w, r, err)
		return
	}

	article, err := h.articles.ChangeStatus(r.Context(), id, ArticlePublished, actorID)
	if err != nil {
		h.writeProblem(w, r, err)
		return
	}

	httpx.WriteJSON(w, http.StatusOK, newAdminArticleDetailDTO(article))
}

// ── 身份 ────────────────────────────────────────────────────────────────

// claims 读取中间件写入的 claims；缺失即 401（不是 500、也不是匿名放行）。
func (h *Handler) claims(ctx context.Context) (*authz.Claims, error) {
	c, ok := h.claimsFrom(ctx)
	if !ok || c == nil {
		return nil, errs.New(errs.CodeIDNUnauthenticated, "缺少认证信息")
	}
	return c, nil
}

// requireAdmin 校验管理端令牌（列表等不需要审计主体的场景）。
func (h *Handler) requireAdmin(ctx context.Context) error {
	c, err := h.claims(ctx)
	if err != nil {
		return err
	}
	return authz.RequireType(c, authz.TypAdmin)
}

// adminActor 返回当前管理员 ID：既是鉴权结果，也是审计主体。
//
// 解析失败一律 403，**不得回退到 0**——0 在 created_by / CAS actor 里
// 不可追溯，等于让「谁做的」永久丢失。
func (h *Handler) adminActor(ctx context.Context) (uint64, error) {
	c, err := h.claims(ctx)
	if err != nil {
		return 0, err
	}
	if terr := authz.RequireType(c, authz.TypAdmin); terr != nil {
		return 0, terr
	}
	id, perr := strconv.ParseUint(strings.TrimSpace(c.Subject), 10, 64)
	if perr != nil || id == 0 {
		return 0, errs.New(errs.CodeIDNForbidden, "令牌主体不是合法的管理员 ID")
	}
	return id, nil
}

// ── 请求解析 ────────────────────────────────────────────────────────────

// articleWriteRequest 是创建/修改文章的请求体。
//
// 与领域 ArticleInput 分开：领域输入不含 JSON 标签，且这里的可选字段
// 用指针区分「未提供」与零值。status 刻意不在字段里——服务端不接受
// 客户端直接设定发布状态，传了会被 DecodeJSON 当未知字段拒绝。
type articleWriteRequest struct {
	Kind            string  `json:"kind"`
	CategoryID      *string `json:"category_id"`
	Title           string  `json:"title"`
	Slug            string  `json:"slug"`
	Summary         *string `json:"summary"`
	Content         string  `json:"content"`
	Keywords        *string `json:"keywords"`
	CoverImage      *string `json:"cover_image"`
	IsPinned        *bool   `json:"is_pinned"`
	IsRecommended   *bool   `json:"is_recommended"`
	SortOrder       *int32  `json:"sort_order"`
	RequireRereadAt *string `json:"require_reread_at"`
	PublishAt       *string `json:"publish_at"`
	Operator        *string `json:"operator"`
	Remark          *string `json:"remark"`
}

// toInput 把请求体映射为领域输入。
//
// 只做语法与边界解析：枚举合法性、必填、长度上限仍由 ArticleInput.Validate
// 在服务层判定（本层提前给出字段级错误只是为了把错误定位到具体字段）。
func (req *articleWriteRequest) toInput(actorID uint64) (*ArticleInput, error) {
	kind := Type(strings.TrimSpace(req.Kind))
	if !kind.Valid() {
		return nil, invalidField(fieldKind, "只允许 notice / help")
	}
	categoryID, err := parseOptionalCategoryID(derefString(req.CategoryID))
	if err != nil {
		return nil, err
	}
	publishAt, err := parseOptionalRFC3339(req.PublishAt, "publish_at")
	if err != nil {
		return nil, err
	}
	rereadAt, err := parseOptionalRFC3339(req.RequireRereadAt, "require_reread_at")
	if err != nil {
		return nil, err
	}

	return &ArticleInput{
		Type:            kind,
		CategoryID:      categoryID,
		Title:           req.Title,
		Slug:            req.Slug,
		Summary:         req.Summary,
		Content:         req.Content,
		Keywords:        req.Keywords,
		CoverImage:      req.CoverImage,
		SortOrder:       derefInt32(req.SortOrder),
		IsPinned:        req.IsPinned != nil && *req.IsPinned,
		IsRecommended:   req.IsRecommended != nil && *req.IsRecommended,
		RequireRereadAt: rereadAt,
		PublishAt:       publishAt,
		Operator:        req.Operator,
		Remark:          req.Remark,
		ActorID:         actorID,
	}, nil
}

// articlePatchRequest 是 PATCH 的请求体。
//
// 每个字段都是 `json.RawMessage`，只为区分三种状态：
//   - **字段缺席** → nil（不修改）
//   - **显式 null** → 字面量 `null`（清空；仅可空字段允许）
//   - **提供值** → 原始 JSON（按字段类型解析）
//
// 用指针做不到这一点（指针 nil 同时代表「缺席」与「null」），而 PATCH
// 的语义要求这两者不同——这正是 BE-CONTENT-PATCH 的根因。
//
// `status` 同样不在字段里：状态只能经 publish 端点的状态机推进，
// 直接 PATCH 会被 DecodeJSON 当未知字段拒绝。
type articlePatchRequest struct {
	Kind            json.RawMessage `json:"kind"`
	CategoryID      json.RawMessage `json:"category_id"`
	Title           json.RawMessage `json:"title"`
	Slug            json.RawMessage `json:"slug"`
	Summary         json.RawMessage `json:"summary"`
	Content         json.RawMessage `json:"content"`
	Keywords        json.RawMessage `json:"keywords"`
	CoverImage      json.RawMessage `json:"cover_image"`
	IsPinned        json.RawMessage `json:"is_pinned"`
	IsRecommended   json.RawMessage `json:"is_recommended"`
	SortOrder       json.RawMessage `json:"sort_order"`
	RequireRereadAt json.RawMessage `json:"require_reread_at"`
	PublishAt       json.RawMessage `json:"publish_at"`
	Operator        json.RawMessage `json:"operator"`
	Remark          json.RawMessage `json:"remark"`
}

// empty 报告请求体是否一个字段都没有（全空 PATCH 无意义，按 422 拒绝
// 而不是假装成功——后者会让客户端以为保存生效）。
func (req *articlePatchRequest) empty() bool {
	return req.Kind == nil && req.CategoryID == nil && req.Title == nil &&
		req.Slug == nil && req.Summary == nil && req.Content == nil &&
		req.Keywords == nil && req.CoverImage == nil && req.IsPinned == nil &&
		req.IsRecommended == nil && req.SortOrder == nil && req.RequireRereadAt == nil &&
		req.PublishAt == nil && req.Operator == nil && req.Remark == nil
}

// mergeInto 以当前文章为底，应用请求体里出现过的字段，产出**全量**输入。
//
// 合并而不是「只传增量」：`ArticleUpdater` 与适配器按全量 SET 写库，
// 把合并放在 HTTP 层可以不动 SQL、不动适配器，同时让 PATCH 语义正确。
//
// 校验（必填、长度、slug 形状、分类归属）仍由 `ArticleInput.Validate`
// 与实现侧负责；本函数只做类型解析与「未提供则沿用现值」。
func (req *articlePatchRequest) mergeInto(current *Article, actorID uint64) (*ArticleInput, error) {
	if current == nil {
		return nil, errs.New(errs.CodePLTInternal, "content: 待修改文章为空（实现缺陷）")
	}

	in := &ArticleInput{
		Type:            current.Type,
		CategoryID:      current.CategoryID,
		Title:           current.Title,
		Slug:            current.Slug,
		Summary:         current.Summary,
		Content:         current.Content,
		Keywords:        current.Keywords,
		CoverImage:      current.CoverImage,
		SortOrder:       current.SortOrder,
		IsPinned:        current.IsPinned,
		IsRecommended:   current.IsRecommended,
		RequireRereadAt: current.RequireRereadAt,
		PublishAt:       current.PublishAt,
		Operator:        current.Operator,
		Remark:          current.Remark,
		ActorID:         actorID,
	}

	if req.Kind != nil {
		v, err := decodePatchString(req.Kind, fieldKind, false)
		if err != nil {
			return nil, err
		}
		in.Type = Type(strings.TrimSpace(*v))
	}
	if req.Title != nil {
		v, err := decodePatchString(req.Title, "title", false)
		if err != nil {
			return nil, err
		}
		in.Title = *v
	}
	if req.Slug != nil {
		v, err := decodePatchString(req.Slug, fieldSlug, false)
		if err != nil {
			return nil, err
		}
		in.Slug = *v
	}
	if req.Content != nil {
		// 正文刻意不 TrimSpace（排版的一部分，见 ArticleInput.Normalized）。
		v, err := decodePatchString(req.Content, "content", false)
		if err != nil {
			return nil, err
		}
		in.Content = *v
	}

	// 可空字符串：null 表示清空。
	if req.Summary != nil {
		v, err := decodePatchString(req.Summary, "summary", true)
		if err != nil {
			return nil, err
		}
		in.Summary = v
	}
	if req.Keywords != nil {
		v, err := decodePatchString(req.Keywords, "keywords", true)
		if err != nil {
			return nil, err
		}
		in.Keywords = v
	}
	if req.CoverImage != nil {
		v, err := decodePatchString(req.CoverImage, "cover_image", true)
		if err != nil {
			return nil, err
		}
		in.CoverImage = v
	}
	if req.Operator != nil {
		v, err := decodePatchString(req.Operator, "operator", true)
		if err != nil {
			return nil, err
		}
		in.Operator = v
	}
	if req.Remark != nil {
		v, err := decodePatchString(req.Remark, "remark", true)
		if err != nil {
			return nil, err
		}
		in.Remark = v
	}

	if req.CategoryID != nil {
		v, err := decodePatchString(req.CategoryID, fieldCategoryID, true)
		if err != nil {
			return nil, err
		}
		categoryID, err := parseOptionalCategoryID(derefString(v))
		if err != nil {
			return nil, err
		}
		in.CategoryID = categoryID
	}
	if req.RequireRereadAt != nil {
		v, err := decodePatchString(req.RequireRereadAt, "require_reread_at", true)
		if err != nil {
			return nil, err
		}
		t, err := parseOptionalRFC3339(v, "require_reread_at")
		if err != nil {
			return nil, err
		}
		in.RequireRereadAt = t
	}
	if req.PublishAt != nil {
		v, err := decodePatchString(req.PublishAt, "publish_at", true)
		if err != nil {
			return nil, err
		}
		t, err := parseOptionalRFC3339(v, "publish_at")
		if err != nil {
			return nil, err
		}
		in.PublishAt = t
	}
	if req.IsPinned != nil {
		v, err := decodePatchBool(req.IsPinned, "is_pinned")
		if err != nil {
			return nil, err
		}
		in.IsPinned = *v
	}
	if req.IsRecommended != nil {
		v, err := decodePatchBool(req.IsRecommended, "is_recommended")
		if err != nil {
			return nil, err
		}
		in.IsRecommended = *v
	}
	if req.SortOrder != nil {
		var v int32
		if err := json.Unmarshal(req.SortOrder, &v); err != nil {
			return nil, invalidField("sort_order", "必须是 32 位整数")
		}
		in.SortOrder = v
	}

	return in, nil
}

// decodePatchString 解析 PATCH 里的字符串字段。
//
// nullable 为 false 时拒绝 null（如 title/content/slug/kind 不可清空）；
// 为 true 时 null → nil（清空语义）。空串在可空字段上视同 null，
// 与 ArticleInput.Normalized 的口径一致。
func decodePatchString(raw json.RawMessage, field string, nullable bool) (*string, error) {
	if isJSONNull(raw) {
		if !nullable {
			return nil, invalidField(field, "不能为 null")
		}
		return nil, nil
	}
	var v string
	if err := json.Unmarshal(raw, &v); err != nil {
		return nil, invalidField(field, "必须是字符串")
	}
	return &v, nil
}

// decodePatchBool 解析 PATCH 里的布尔字段（null 不接受）。
func decodePatchBool(raw json.RawMessage, field string) (*bool, error) {
	if isJSONNull(raw) {
		return nil, invalidField(field, "不能为 null")
	}
	var v bool
	if err := json.Unmarshal(raw, &v); err != nil {
		return nil, invalidField(field, "必须是布尔值")
	}
	return &v, nil
}

// isJSONNull 报告原始 JSON 是否是字面量 null（含前后空白）。
func isJSONNull(raw json.RawMessage) bool {
	return string(bytes.TrimSpace(raw)) == "null"
}

// parseAdminArticleQuery 解析管理端列表的过滤条件。
func parseAdminArticleQuery(r *http.Request, page httpx.PageRequest) (AdminArticleQuery, error) {
	query := r.URL.Query()
	q := AdminArticleQuery{
		Page:     clampToInt32(page.Page),
		PageSize: clampToInt32(page.PageSize),
	}

	if raw := strings.TrimSpace(query.Get(fieldKind)); raw != "" {
		kind := Type(raw)
		if !kind.Valid() {
			return AdminArticleQuery{}, invalidField(fieldKind, "只允许 notice / help")
		}
		q.Kind = &kind
	}

	status, err := parseArticleStatus(query.Get(fieldStatus))
	if err != nil {
		return AdminArticleQuery{}, err
	}
	q.Status = status

	categoryID, err := parseOptionalCategoryID(query.Get(fieldCategoryID))
	if err != nil {
		return AdminArticleQuery{}, err
	}
	q.CategoryID = categoryID

	includeDeleted, err := parseOptionalBool(query.Get(fieldIncludeDeleted), fieldIncludeDeleted)
	if err != nil {
		return AdminArticleQuery{}, err
	}
	q.IncludeDeleted = includeDeleted

	keyword := strings.TrimSpace(query.Get(fieldKeyword))
	if n := utf8.RuneCountInString(keyword); n > maxKeywordRunes {
		return AdminArticleQuery{}, invalidField(fieldKeyword, "长度超出上限 100 个字符")
	}
	q.Keyword = keyword

	return q, nil
}

// parseRequiredKind 解析公开列表必填的 kind。
func parseRequiredKind(r *http.Request) (Type, error) {
	raw := strings.TrimSpace(r.URL.Query().Get(fieldKind))
	if raw == "" {
		return "", invalidField(fieldKind,
			"必须指定 notice 或 help（公告与帮助是两套独立导航，服务端不猜默认类型）")
	}
	kind := Type(raw)
	if !kind.Valid() {
		return "", invalidField(fieldKind, "只允许 notice / help")
	}
	return kind, nil
}

// parseArticleStatus 解析可选的状态过滤条件（空串表示不过滤）。
func parseArticleStatus(raw string) (*ArticleStatus, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	status := ArticleStatus(raw)
	if !status.Valid() {
		return nil, invalidField(fieldStatus, "只允许 draft / published / offline")
	}
	return &status, nil
}

// parseOptionalBool 解析可选布尔值（空串为 false）。
//
// 只接受 true/false（及 1/0）：ParseBool 还接受 t/T/TRUE/yes 之外的
// 一堆变体，会把「拼错的值恰好被识别」变成难查的线上问题。
func parseOptionalBool(raw, field string) (bool, error) {
	switch strings.TrimSpace(raw) {
	case "", "false", "0":
		return false, nil
	case "true", "1":
		return true, nil
	default:
		return false, invalidField(field, "只允许 true / false")
	}
}

// parseOptionalCategoryID 解析可选的分类 ID（空串表示不过滤/清空）。
//
// 不抽成带 field 参数的通用函数：本域只有分类这一个可空 ID，
// 参数永远取同一个常量，留着只会让读者以为它服务多个字段。
func parseOptionalCategoryID(raw string) (*uint64, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	v, err := strconv.ParseUint(raw, 10, 64)
	if err != nil || v == 0 {
		return nil, invalidField(fieldCategoryID, "必须是正整数")
	}
	return &v, nil
}

// parseOptionalRFC3339 解析可选的 RFC 3339 时间（空串/未提供表示不设置）。
func parseOptionalRFC3339(raw *string, field string) (*time.Time, error) {
	if raw == nil {
		return nil, nil
	}
	value := strings.TrimSpace(*raw)
	if value == "" {
		return nil, nil
	}
	t, err := time.Parse(time.RFC3339, value)
	if err != nil {
		return nil, invalidField(field, "必须是 RFC 3339 时间")
	}
	return &t, nil
}

// pathID 解析路径里的 `{id}`。
func pathID(r *http.Request, name string) (uint64, error) {
	raw := strings.TrimSpace(chi.URLParam(r, name))
	id, err := strconv.ParseUint(raw, 10, 64)
	if err != nil || id == 0 {
		return 0, invalidField(name, "必须是正整数")
	}
	return id, nil
}

// invalidField 构造字段级 422 错误。
func invalidField(field, msg string) error {
	return errs.Newf(errs.CodePLTValidationFailed, "%s：%s", field, msg).
		WithFields(errs.FieldError{Field: field, Message: msg})
}

// clampToInt32 把分页参数夹到 int32 正区间，避免 int→int32 回绕成负值。
func clampToInt32(n int) int32 {
	if n < 1 {
		return 1
	}
	if n > math.MaxInt32 {
		return math.MaxInt32
	}
	return int32(n)
}

// safeInt 把 int64 总数夹到 int 区间。
func safeInt(n int64) int {
	if n < 0 {
		return 0
	}
	if n > math.MaxInt {
		return math.MaxInt
	}
	return int(n)
}

// derefString 解引用可空字符串（nil → 空串）。
func derefString(v *string) string {
	if v == nil {
		return ""
	}
	return *v
}

// derefInt32 解引用可空 int32（nil → 0）。
func derefInt32(v *int32) int32 {
	if v == nil {
		return 0
	}
	return *v
}

// ── 错误映射 ────────────────────────────────────────────────────────────

// writeProblem 把错误映射为 RFC 9457 problem+json。
//
// 顺序：
//  1. 业务错误（errs.As 命中）原样输出——领域已经给出正确的码与状态；
//  2. 仓储哨兵按 API 语义翻译（不存在 → 404，slug 冲突 → 422，
//     状态 CAS 冲突 → 422）；
//  3. 其余交给 errs.From 归一为 PLT_INTERNAL（detail 不对外泄露）。
//
// 手写错误 JSON 是禁止的——所有出口都经 errs.WriteProblem。
func (h *Handler) writeProblem(w http.ResponseWriter, r *http.Request, err error) {
	if e := errs.As(err); e != nil {
		errs.WriteProblem(w, r, e)
		return
	}
	switch {
	case errors.Is(err, ErrArticleNotFound):
		errs.WriteProblem(w, r, errs.New(errs.CodeCNTArticleNotFound, "文章不存在或不可见"))
	case errors.Is(err, ErrCategoryNotFound):
		errs.WriteProblem(w, r, errs.New(errs.CodePLTNotFound, "分类不存在"))
	case errors.Is(err, ErrArticleSlugTaken):
		errs.WriteProblem(w, r, errs.New(errs.CodePLTValidationFailed,
			"文章 slug 已被占用（slug 全局唯一，且已删文章仍占用其 slug）"))
	case errors.Is(err, ErrArticleStatusConflict):
		// 本域尚未登记 CNT_ARTICLE_STATUS_CONFLICT（409），暂用 422：
		// 至少是「客户端可纠正/可重试」的语义，不会让客户端误以为服务故障。
		errs.WriteProblem(w, r, errs.New(errs.CodePLTValidationFailed,
			"文章的发布状态已被并发修改，请刷新后重试"))
	default:
		errs.WriteProblem(w, r, errs.From(err))
	}
}

// setSiteCacheHeaders 设置公开站点端点的缓存头。
func setSiteCacheHeaders(w http.ResponseWriter) {
	w.Header().Set("Cache-Control", siteCacheControl)
}

// ── 响应 DTO 与映射 ─────────────────────────────────────────────────────
//
// 与域模型分开：只暴露该暴露的字段。
//   - ID 对外是字符串（API-DESIGN §1.1：避免 JS 大整数精度问题）
//   - 时间一律 RFC 3339（UTC）
//   - 空字符串/空时间统一输出 null（API-DESIGN §1.1：空值用 null）

// publicArticleSummaryDTO 是公开列表项：不含正文（LONGTEXT 不进列表）。
type publicArticleSummaryDTO struct {
	ID            string  `json:"id"`
	Kind          string  `json:"kind"`
	CategoryID    *string `json:"category_id"`
	CategoryName  *string `json:"category_name"`
	Title         string  `json:"title"`
	Slug          string  `json:"slug"`
	Summary       *string `json:"summary"`
	CoverImage    *string `json:"cover_image"`
	IsPinned      bool    `json:"is_pinned"`
	IsRecommended bool    `json:"is_recommended"`
	SortOrder     int32   `json:"sort_order"`
	ViewCount     uint64  `json:"view_count"`
	PublishAt     *string `json:"publish_at"`
	CreatedAt     *string `json:"created_at"`
	UpdatedAt     *string `json:"updated_at"`
}

// publicArticleDetailDTO 是公开详情：在摘要之上追加正文与复读信息。
type publicArticleDetailDTO struct {
	publicArticleSummaryDTO
	Content         string  `json:"content"`
	Keywords        *string `json:"keywords"`
	RequireRereadAt *string `json:"require_reread_at"`
}

// adminArticleSummaryDTO 是管理端列表项：额外带状态与审计字段。
type adminArticleSummaryDTO struct {
	publicArticleSummaryDTO
	Status          string  `json:"status"`
	LastPublishedAt *string `json:"last_published_at"`
	CreatedBy       *string `json:"created_by"`
	UpdatedBy       *string `json:"updated_by"`
	Operator        *string `json:"operator"`
	Remark          *string `json:"remark"`
	DeletedAt       *string `json:"deleted_at"`
}

// adminArticleDetailDTO 是管理端详情/写回结果。
type adminArticleDetailDTO struct {
	adminArticleSummaryDTO
	Content         string  `json:"content"`
	Keywords        *string `json:"keywords"`
	RequireRereadAt *string `json:"require_reread_at"`
	TraceID         *string `json:"trace_id"`
}

// categoryNodeDTO 是公开分类树的节点（children 一律非 nil）。
type categoryNodeDTO struct {
	ID          string             `json:"id"`
	Kind        string             `json:"kind"`
	Name        string             `json:"name"`
	Slug        string             `json:"slug"`
	Description *string            `json:"description"`
	SortOrder   int32              `json:"sort_order"`
	ParentID    *string            `json:"parent_id"`
	Children    []*categoryNodeDTO `json:"children"`
}

// articleCategoriesDTO 按内容类型分成两棵根列表（两套独立导航）。
type articleCategoriesDTO struct {
	Notice []*categoryNodeDTO `json:"notice"`
	Help   []*categoryNodeDTO `json:"help"`
}

// newPublicArticleSummaryDTO 映射公开列表项。
func newPublicArticleSummaryDTO(a *Article) publicArticleSummaryDTO {
	return publicArticleSummaryDTO{
		ID:            formatID(a.ID),
		Kind:          string(a.Type),
		CategoryID:    formatOptID(a.CategoryID),
		CategoryName:  optString(a.CategoryName),
		Title:         a.Title,
		Slug:          a.Slug,
		Summary:       optString(a.Summary),
		CoverImage:    optString(a.CoverImage),
		IsPinned:      a.IsPinned,
		IsRecommended: a.IsRecommended,
		SortOrder:     a.SortOrder,
		ViewCount:     a.ViewCount,
		PublishAt:     formatOptTime(a.PublishAt),
		CreatedAt:     formatTimestamp(a.CreatedAt),
		UpdatedAt:     formatTimestamp(a.UpdatedAt),
	}
}

// newPublicArticleDetailDTO 映射公开详情。
func newPublicArticleDetailDTO(a *Article) publicArticleDetailDTO {
	return publicArticleDetailDTO{
		publicArticleSummaryDTO: newPublicArticleSummaryDTO(a),
		Content:                 a.Content,
		Keywords:                optString(a.Keywords),
		RequireRereadAt:         formatOptTime(a.RequireRereadAt),
	}
}

// newAdminArticleSummaryDTO 映射管理端列表项（含状态与软删标记）。
func newAdminArticleSummaryDTO(a *Article) adminArticleSummaryDTO {
	return adminArticleSummaryDTO{
		publicArticleSummaryDTO: newPublicArticleSummaryDTO(a),
		Status:                  string(a.Status),
		LastPublishedAt:         formatOptTime(a.LastPublishedAt),
		CreatedBy:               formatOptID(a.CreatedBy),
		UpdatedBy:               formatOptID(a.UpdatedBy),
		Operator:                optString(a.Operator),
		Remark:                  optString(a.Remark),
		DeletedAt:               formatOptTime(a.DeletedAt),
	}
}

// newAdminArticleDetailDTO 映射管理端详情。
func newAdminArticleDetailDTO(a *Article) adminArticleDetailDTO {
	return adminArticleDetailDTO{
		adminArticleSummaryDTO: newAdminArticleSummaryDTO(a),
		Content:                a.Content,
		Keywords:               optString(a.Keywords),
		RequireRereadAt:        formatOptTime(a.RequireRereadAt),
		TraceID:                optString(a.TraceID),
	}
}

// newArticleCategoriesDTO 组装公开分类树，并隐藏禁用节点（含其整棵子树）。
//
// 不原地改写服务返回的树：该树可能被同一进程内的其它调用方共享。
func newArticleCategoriesDTO(tree *CategoryTree) articleCategoriesDTO {
	out := articleCategoriesDTO{Notice: []*categoryNodeDTO{}, Help: []*categoryNodeDTO{}}
	if tree == nil {
		return out
	}
	out.Notice = visibleCategoryNodes(tree.Notice)
	out.Help = visibleCategoryNodes(tree.Help)
	return out
}

// visibleCategoryNodes 过滤出启用状态的节点并递归处理子节点。
func visibleCategoryNodes(nodes []*CategoryNode) []*categoryNodeDTO {
	out := make([]*categoryNodeDTO, 0, len(nodes))
	for _, node := range nodes {
		if node == nil || node.Category.Status != CategoryEnabled {
			continue
		}
		dto := newCategoryNodeDTO(&node.Category)
		dto.Children = visibleCategoryNodes(node.Children)
		out = append(out, dto)
	}
	return out
}

// newCategoryNodeDTO 映射单个分类节点。
func newCategoryNodeDTO(c *Category) *categoryNodeDTO {
	return &categoryNodeDTO{
		ID:          formatID(c.ID),
		Kind:        string(c.Type),
		Name:        c.Name,
		Slug:        c.Slug,
		Description: optString(c.Description),
		SortOrder:   c.SortOrder,
		ParentID:    formatOptID(c.ParentID),
		Children:    []*categoryNodeDTO{},
	}
}

// formatID 把自增主键渲染成字符串（API-DESIGN §1.1）。
func formatID(id uint64) string { return strconv.FormatUint(id, 10) }

// formatOptID 渲染可空 ID（nil → null）。
func formatOptID(id *uint64) *string {
	if id == nil {
		return nil
	}
	s := formatID(*id)
	return &s
}

// formatTime 以 RFC 3339（UTC）渲染时间（API-DESIGN §1.1）。
func formatTime(t time.Time) string { return t.UTC().Format(time.RFC3339) }

// formatTimestamp 渲染「必然存在」的时间列，但零值输出 null。
//
// 理由：创建/修改的响应体可能来自尚未回读 DB 时刻的内存对象（Insert 只
// 回填 ID）。把 time.Time 零值渲染成 "0001-01-01T00:00:00Z" 会让前端
// 把它当成真实时间做相对时间展示；null 明确表示「以详情接口为准」。
func formatTimestamp(t time.Time) *string {
	if t.IsZero() {
		return nil
	}
	s := formatTime(t)
	return &s
}

// formatOptTime 渲染可空时间（nil → null）。
func formatOptTime(t *time.Time) *string {
	if t == nil {
		return nil
	}
	s := formatTime(*t)
	return &s
}

// optString 把空字符串渲染为 null。
func optString(s *string) *string {
	if s == nil || strings.TrimSpace(*s) == "" {
		return nil
	}
	return s
}
