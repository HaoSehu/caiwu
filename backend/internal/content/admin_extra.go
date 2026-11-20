package content

// 本文件补齐管理端内容（content）与站点帮助中心的**只读**端点。
//
// # 为什么单独一个文件 / 单独一个 Handler
//
// 本批任务边界限定只能新增本文件，`internal/content/http.go` 不能改，
// 其 `HandlerDeps` 也因此不能扩字段。这里用独立的 `AdminExtraHandler`：
// 它复用同包已实现的服务（`*ArticleService` / `*CategoryService`），
// 只把「分类列表带文章数」与「媒体按 kind 过滤」这两件服务层没有的能力
// 声明为**消费方接口**，由 `cmd/adapter` 实现。装配层把 `Mount*Extra`
// 与既有 `Mount*` 并列挂载，不重复注册任何路径。
//
// # 路由（相对 `/api/v1`）
//
//	GET /admin/content/categories    文章分类（含禁用 + 文章数）
//	GET /admin/content/articles/{id} 文章详情（含已软删）
//	GET /admin/media_files           媒体库分页（可按 group / kind 过滤）
//	GET /site/help_articles          帮助文章分页（仅已发布）
//	GET /site/help_articles/{id}     帮助文章详情（仅已发布）
//
// # 帮助文章为什么复用 ArticleService 而不是另写查询
//
// 可见性（published + 未软删 + publish_at 已到点）与「不存在 / 未发布 / 已软删
// 一律同形 404」的反枚举规则都在 `article.go` 与 `ArticleRepository` 契约里。
// 另写一条 SQL 只会让同一判定出现第二个版本——而两个版本里只要有一处漏了
// `deleted_at IS NULL`，站点就会泄漏已删内容。
//
// # 媒体 kind 是派生值
//
// `content_media_files` 没有 kind 列：kind 由 mime_type 前缀推出
// （见 `mediaKindOf`）。管理端过滤必须下推到 SQL（`ListAdminMedia` 契约），
// 不能在 Go 里「先取一页再过滤」——那样每页条数会随 kind 分布抖动，分页也错。

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"

	"caiwu/reconstruction/internal/platform/authz"
	"caiwu/reconstruction/internal/platform/errs"
	"caiwu/reconstruction/internal/platform/httpx"
)

// ─────────────────────────────────────────────────────────────
// 媒体类型（kind）
// ─────────────────────────────────────────────────────────────

// MediaKind 是媒体文件的派生子类型（契约闭集）。
type MediaKind string

const (
	// MediaKindImage 图片（mime image/*）
	MediaKindImage MediaKind = "image"
	// MediaKindVideo 视频（mime video/*）
	MediaKindVideo MediaKind = "video"
	// MediaKindDocument 文档（文本 / PDF / Office / JSON / XML）
	MediaKindDocument MediaKind = "document"
	// MediaKindOther 其它（含 mime 未知）
	MediaKindOther MediaKind = "other"
)

// Valid 报告 kind 是否落在契约闭集内。
func (k MediaKind) Valid() bool {
	switch k {
	case MediaKindImage, MediaKindVideo, MediaKindDocument, MediaKindOther:
		return true
	default:
		return false
	}
}

// mediaDocumentMimePrefixes 是判定「文档」的 mime 前缀。
//
// 必须与 `db/queries/content/admin_extra.sql` 的 SQL 条件**逐条一致**：
// Go 侧用于单行展示，SQL 侧用于过滤与计数；两处漂移会让「筛选 document」
// 出来的行在响应里标成 other。
var mediaDocumentMimePrefixes = []string{
	"text/",
	"application/pdf",
	"application/msword",
	"application/vnd.ms-",
	"application/vnd.openxmlformats-officedocument.",
	"application/rtf",
	"application/json",
	"application/xml",
}

// mediaKindOf 由 mime_type 派生 kind。
//
// mime 统一小写后按前缀判定（`MediaInput.Normalized` 已保证落库为小写，
// 但历史行可能来自旧系统，这里再兜一次小写）。
func mediaKindOf(mime *string) MediaKind {
	if mime == nil {
		return MediaKindOther
	}
	value := strings.ToLower(strings.TrimSpace(*mime))
	switch {
	case strings.HasPrefix(value, "image/"):
		return MediaKindImage
	case strings.HasPrefix(value, "video/"):
		return MediaKindVideo
	}
	for _, prefix := range mediaDocumentMimePrefixes {
		if strings.HasPrefix(value, prefix) {
			return MediaKindDocument
		}
	}
	return MediaKindOther
}

// ─────────────────────────────────────────────────────────────
// 消费方契约
// ─────────────────────────────────────────────────────────────

// AdminCategorySummary 是管理端分类列表的一行（含文章数）。
type AdminCategorySummary struct {
	Category Category
	// ArticleCount 是该分类下**未软删**文章数（含草稿与下线：
	// 删除分类前运营需要看到「这个分类下还有几篇草稿」）。
	ArticleCount int64
}

// AdminCategoryLister 是管理端分类列表能力（由 `cmd/adapter` 实现）。
//
// 返回顺序必须是 `(content_type, sort_order, id)`；`ArticleCount` 的过滤条件
// 必须是 `deleted_at IS NULL`，否则分类页显示的文章数会包含已删文章。
type AdminCategoryLister interface {
	ListAdminCategories(ctx context.Context) ([]AdminCategorySummary, error)
}

// AdminMediaQuery 是管理端媒体列表的查询条件。
//
// `Group` 为空表示不按分组过滤（管理端默认看全部素材）；
// `Kind` 为 nil 表示不按派生类型过滤。两者都必须**下推到 SQL**：
// 在 Go 里过滤会让分页条数与总数自相矛盾。
type AdminMediaQuery struct {
	Page     int32
	PageSize int32
	Group    MediaGroup
	Kind     *MediaKind
}

// AdminMediaLister 是管理端媒体列表能力（由 `cmd/adapter` 实现）。
//
// 返回顺序必须是 `created_at DESC, id DESC`；total 的过滤条件必须与 items
// 完全一致（含 group 与 kind），否则分页会出现「最后一页为空」。
type AdminMediaLister interface {
	ListAdminMedia(ctx context.Context, q AdminMediaQuery) ([]MediaFile, int64, error)
}

// ─────────────────────────────────────────────────────────────
// Handler
// ─────────────────────────────────────────────────────────────

// AdminExtraDeps 是补全端点的依赖集合（全部必须非 nil，fail-closed）。
type AdminExtraDeps struct {
	Articles   *ArticleService
	Media      AdminMediaLister
	Categories AdminCategoryLister
	ClaimsFrom func(ctx context.Context) (*authz.Claims, bool)
}

// AdminExtraHandler 是补全只读端点的 HTTP 处理器（零值不可用）。
type AdminExtraHandler struct {
	articles   *ArticleService
	media      AdminMediaLister
	categories AdminCategoryLister
	claimsFrom func(ctx context.Context) (*authz.Claims, bool)
}

// NewAdminExtraHandler 构造处理器；任一依赖为 nil 即拒绝。
func NewAdminExtraHandler(deps AdminExtraDeps) (*AdminExtraHandler, error) {
	switch {
	case deps.Articles == nil:
		return nil, errs.New(errs.CodePLTInternal, "content: AdminExtraDeps.Articles 不能为 nil（handler 装配缺失）")
	case deps.Media == nil:
		return nil, errs.New(errs.CodePLTInternal, "content: AdminExtraDeps.Media 不能为 nil（handler 装配缺失）")
	case deps.Categories == nil:
		return nil, errs.New(errs.CodePLTInternal, "content: AdminExtraDeps.Categories 不能为 nil（handler 装配缺失）")
	case deps.ClaimsFrom == nil:
		return nil, errs.New(errs.CodePLTInternal, "content: AdminExtraDeps.ClaimsFrom 不能为 nil（handler 装配缺失）")
	}
	return &AdminExtraHandler{
		articles:   deps.Articles,
		media:      deps.Media,
		categories: deps.Categories,
		claimsFrom: deps.ClaimsFrom,
	}, nil
}

// MountAdminExtra 注册管理端补全路由（装配层负责套 `requireAuth(admin)`）。
func (h *AdminExtraHandler) MountAdminExtra(r chi.Router) {
	r.Get("/admin/content/categories", h.handleAdminListCategories)
	r.Get("/admin/content/articles/{id}", h.handleAdminGetArticle)
	r.Get("/admin/media_files", h.handleAdminListMediaFiles)
}

// MountSiteExtra 注册站点补全路由（**不得**套鉴权中间件：官网匿名可读）。
func (h *AdminExtraHandler) MountSiteExtra(r chi.Router) {
	r.Get("/site/help_articles", h.handleSiteListHelpArticles)
	r.Get("/site/help_articles/{id}", h.handleSiteGetHelpArticle)
	r.Get("/site/notices", h.handleSiteListNotices)
	r.Get("/site/notices/{id}", h.handleSiteGetNotice)
	r.Get("/site/content/overview", h.handleSiteContentOverview)
}

// ── 管理端 ──

// handleAdminListCategories 返回全部分类（含禁用）及其文章数。
func (h *AdminExtraHandler) handleAdminListCategories(w http.ResponseWriter, r *http.Request) {
	if err := h.requireAdmin(r.Context()); err != nil {
		errs.WriteProblem(w, r, err)
		return
	}

	rows, err := h.categories.ListAdminCategories(r.Context())
	if err != nil {
		errs.WriteProblem(w, r, errs.Newf(errs.CodePLTInternal, "读取文章分类失败: %v", err))
		return
	}
	out := make([]adminCategoryResponse, 0, len(rows))
	for i := range rows {
		out = append(out, newAdminCategoryResponse(&rows[i]))
	}
	httpx.WriteJSON(w, http.StatusOK, adminCategoryListResponse{Data: out})
}

// handleAdminGetArticle 返回文章详情（**允许已软删**）。
//
// 管理端要能回看已删文章：公告删除后 notification 域的已读记录仍指向它，
// 客诉排查需要一个能打开详情的入口。服务层 `GetForAdmin` 已实现该语义。
func (h *AdminExtraHandler) handleAdminGetArticle(w http.ResponseWriter, r *http.Request) {
	if err := h.requireAdmin(r.Context()); err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	id, err := pathID(r, pathParamID)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	article, err := h.articles.GetForAdmin(r.Context(), id)
	if err != nil {
		h.writeProblem(w, r, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, newAdminArticleDetailDTO(article))
}

// handleAdminListMediaFiles 分页列出媒体库。
func (h *AdminExtraHandler) handleAdminListMediaFiles(w http.ResponseWriter, r *http.Request) {
	if err := h.requireAdmin(r.Context()); err != nil {
		errs.WriteProblem(w, r, err)
		return
	}

	page, err := httpx.ParsePage(r, httpx.DefaultPageSize, nil)
	if err != nil {
		h.writeProblem(w, r, err)
		return
	}
	group, err := parseMediaGroupFilter(r.URL.Query().Get("group"))
	if err != nil {
		h.writeProblem(w, r, err)
		return
	}
	kind, err := parseMediaKind(r.URL.Query().Get(fieldKind))
	if err != nil {
		h.writeProblem(w, r, err)
		return
	}

	items, total, err := h.media.ListAdminMedia(r.Context(), AdminMediaQuery{
		Page:     clampToInt32(page.Page),
		PageSize: clampToInt32(page.PageSize),
		Group:    group,
		Kind:     kind,
	})
	if err != nil {
		h.writeProblem(w, r, errs.Newf(errs.CodePLTInternal, "查询媒体库失败: %v", err))
		return
	}

	out := make([]adminMediaResponse, 0, len(items))
	for i := range items {
		out = append(out, newAdminMediaResponse(&items[i]))
	}
	httpx.WriteJSON(w, http.StatusOK, httpx.NewPage(page, safeInt(total), out, r))
}

// ── 站点 ──

// handleSiteListHelpArticles 分页列出已发布帮助文章（公开，匿名可读）。
//
// 可见性由 ArticleService.ListPublic 判定（published + 未软删 + publish_at 到点）；
// category_id 存在但属于 notice 时服务层返回 422——用错分类 ID 与「该分类下
// 没有文章」是两件事。
func (h *AdminExtraHandler) handleSiteListHelpArticles(w http.ResponseWriter, r *http.Request) {
	page, err := httpx.ParsePage(r, httpx.DefaultPageSize, nil)
	if err != nil {
		h.writeProblem(w, r, err)
		return
	}
	categoryID, err := parseOptionalCategoryID(r.URL.Query().Get(fieldCategoryID))
	if err != nil {
		h.writeProblem(w, r, err)
		return
	}

	res, err := h.articles.ListPublic(r.Context(), TypeHelp, categoryID,
		clampToInt32(page.Page), clampToInt32(page.PageSize))
	if err != nil {
		h.writeProblem(w, r, err)
		return
	}

	items := make([]helpArticleSummaryDTO, 0, len(res.Items))
	for i := range res.Items {
		items = append(items, newHelpArticleSummaryDTO(&res.Items[i]))
	}
	page.Page = int(res.Page)
	page.PageSize = int(res.PageSize)

	setSiteCacheHeaders(w)
	httpx.WriteJSON(w, http.StatusOK, httpx.NewPage(page, safeInt(res.Total), items, r))
}

// handleSiteGetHelpArticle 返回已发布帮助文章详情（公开，匿名可读）。
//
// 已删 / 草稿 / 下线 / 定时未到点 / 不存在一律 404（反枚举）。
// 另外校验「拿到的确实是帮助文章」：按 ID 读取不按类型过滤，若不校验，
// 一个公告的 ID 会在这里以帮助文章的身份出现。
func (h *AdminExtraHandler) handleSiteGetHelpArticle(w http.ResponseWriter, r *http.Request) {
	article, ok := h.loadPublishedArticle(w, r, TypeHelp, "帮助文章不存在")
	if !ok {
		return
	}
	setSiteCacheHeaders(w)
	httpx.WriteJSON(w, http.StatusOK, newHelpArticleDetailDTO(article))
}

// handleSiteListNotices 分页列出已发布公告（公开，匿名可读）。
//
// 公告的可见性同样走 `ArticleService.ListPublic`：published + 未软删 +
// publish_at 已到点。`is_read` / `read_at` 是**登录态字段**，本端点不读 claims
// （匿名用户没有已读记录），恒输出 false / null——需要已读态的端点是
// `/client/notices`，由 notification 域按用户查 notification_notice_reads。
func (h *AdminExtraHandler) handleSiteListNotices(w http.ResponseWriter, r *http.Request) {
	page, err := httpx.ParsePage(r, httpx.DefaultPageSize, nil)
	if err != nil {
		h.writeProblem(w, r, err)
		return
	}

	res, err := h.articles.ListPublic(r.Context(), TypeNotice, nil,
		clampToInt32(page.Page), clampToInt32(page.PageSize))
	if err != nil {
		h.writeProblem(w, r, err)
		return
	}

	items := make([]siteNoticeSummaryDTO, 0, len(res.Items))
	for i := range res.Items {
		items = append(items, newSiteNoticeSummaryDTO(&res.Items[i]))
	}
	page.Page = int(res.Page)
	page.PageSize = int(res.PageSize)

	setSiteCacheHeaders(w)
	httpx.WriteJSON(w, http.StatusOK, httpx.NewPage(page, safeInt(res.Total), items, r))
}

// handleSiteGetNotice 返回已发布公告详情（公开，匿名可读）。
func (h *AdminExtraHandler) handleSiteGetNotice(w http.ResponseWriter, r *http.Request) {
	article, ok := h.loadPublishedArticle(w, r, TypeNotice, "公告不存在")
	if !ok {
		return
	}
	setSiteCacheHeaders(w)
	httpx.WriteJSON(w, http.StatusOK, newSiteNoticeDetailDTO(article))
}

// handleSiteContentOverview 返回站点内容概览（公开，匿名可读）。
//
// 形状按 spec 的 `SiteContentOverview`：notices / help_articles / categories。
// 条数上限沿用旧系统（公告 5、帮助 6）：概览是首屏摘要，取多了只是把
// 「查看更多」挤到屏幕外；categories 是**启用分类的扁平列表**（两套导航
// 由 `kind` 区分），不是树——当前 schema 没有 parent_id，树退化为一层。
func (h *AdminExtraHandler) handleSiteContentOverview(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	notices, err := h.articles.ListPublic(ctx, TypeNotice, nil, 1, overviewNoticeLimit)
	if err != nil {
		h.writeProblem(w, r, err)
		return
	}
	helps, err := h.articles.ListPublic(ctx, TypeHelp, nil, 1, overviewHelpLimit)
	if err != nil {
		h.writeProblem(w, r, err)
		return
	}
	categories, err := h.categories.ListAdminCategories(ctx)
	if err != nil {
		h.writeProblem(w, r, errs.Newf(errs.CodePLTInternal, "读取文章分类失败: %v", err))
		return
	}

	out := siteContentOverviewDTO{
		Notices:      make([]siteNoticeSummaryDTO, 0, len(notices.Items)),
		HelpArticles: make([]helpArticleSummaryDTO, 0, len(helps.Items)),
		Categories:   make([]overviewCategoryDTO, 0, len(categories)),
	}
	for i := range notices.Items {
		out.Notices = append(out.Notices, newSiteNoticeSummaryDTO(&notices.Items[i]))
	}
	for i := range helps.Items {
		out.HelpArticles = append(out.HelpArticles, newHelpArticleSummaryDTO(&helps.Items[i]))
	}
	for i := range categories {
		// 概览只下发启用分类：禁用分类在站点上没有可达路径。
		if categories[i].Category.Status != CategoryEnabled {
			continue
		}
		out.Categories = append(out.Categories, overviewCategoryDTO{
			ID:   formatID(categories[i].Category.ID),
			Name: categories[i].Category.Name,
			Kind: string(categories[i].Category.Type),
		})
	}

	setSiteCacheHeaders(w)
	httpx.WriteJSON(w, http.StatusOK, out)
}

// loadPublishedArticle 按 ID 读取一篇**已发布且类型匹配**的文章。
//
// 失败时已写好响应（非 404 一律反枚举同形）。成功返回 (article, true)。
func (h *AdminExtraHandler) loadPublishedArticle(w http.ResponseWriter, r *http.Request,
	want Type, notFoundDetail string) (*Article, bool) {
	id, err := pathID(r, pathParamID)
	if err != nil {
		h.writeProblem(w, r, err)
		return nil, false
	}
	article, err := h.articles.GetPublic(r.Context(), id)
	if err != nil {
		h.writeProblem(w, r, err)
		return nil, false
	}
	if article.Type != want {
		// 公告与帮助是两套独立导航：用其中一端读到另一端等于把两块内容串页。
		h.writeProblem(w, r, errs.New(errs.CodeCNTArticleNotFound, notFoundDetail))
		return nil, false
	}
	return article, true
}

// overviewNoticeLimit / overviewHelpLimit 是概览两段内容的条数上限。
//
// 沿用旧系统 `ContentV2QueryService::overview`（公告 5、帮助 6）：两段长度
// 不同是刻意的——首屏留给公告的空间比帮助多一行。
const (
	overviewNoticeLimit int32 = 5
	overviewHelpLimit   int32 = 6
)

// ── 鉴权与错误 ──

// requireAdmin 校验管理端令牌。
func (h *AdminExtraHandler) requireAdmin(ctx context.Context) error {
	c, ok := h.claimsFrom(ctx)
	if !ok || c == nil {
		return errs.New(errs.CodeIDNUnauthenticated, "缺少认证信息")
	}
	return authz.RequireType(c, authz.TypAdmin)
}

// writeProblem 复用本包的错误映射（哨兵 → 业务码）。
func (h *AdminExtraHandler) writeProblem(w http.ResponseWriter, r *http.Request, err error) {
	if e := errs.As(err); e != nil {
		errs.WriteProblem(w, r, e)
		return
	}
	switch {
	case errors.Is(err, ErrArticleNotFound):
		errs.WriteProblem(w, r, errs.New(errs.CodeCNTArticleNotFound, "文章不存在或不可见"))
	case errors.Is(err, ErrCategoryNotFound):
		errs.WriteProblem(w, r, errs.New(errs.CodePLTNotFound, "分类不存在"))
	default:
		errs.WriteProblem(w, r, errs.From(err))
	}
}

// ── 请求解析 ──

// parseMediaKind 解析可选的媒体类型过滤（空串表示不过滤）。
func parseMediaKind(raw string) (*MediaKind, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	kind := MediaKind(raw)
	if !kind.Valid() {
		return nil, invalidField(fieldKind, "只允许 image / video / document / other")
	}
	return &kind, nil
}

// parseMediaGroupFilter 解析可选的分组过滤（空串表示全部）。
//
// 非空时走 `validateMediaGroup` 的同一套形状校验：带空白或控制字符的分组
// 不可能命中任何行，提前拒绝比多一次空查询更准确。
func parseMediaGroupFilter(raw string) (MediaGroup, error) {
	group := MediaGroup(strings.ToLower(strings.TrimSpace(raw)))
	if group == "" {
		return "", nil
	}
	if err := validateMediaGroup(group); err != nil {
		return "", err
	}
	return group, nil
}

// ── 响应映射 ──

// adminCategoryListResponse 是管理端分类列表的响应体。
type adminCategoryListResponse struct {
	Data []adminCategoryResponse `json:"data"`
}

// adminCategoryResponse 是管理端分类（spec 的 `ContentCategory` 形状 + 状态）。
type adminCategoryResponse struct {
	ID           string  `json:"id"`
	Name         string  `json:"name"`
	Kind         string  `json:"kind"`
	Slug         string  `json:"slug"`
	Description  *string `json:"description"`
	ParentID     *string `json:"parent_id"`
	Sort         int32   `json:"sort"`
	ArticleCount int64   `json:"article_count"`
	// Enabled 是附加字段（spec 未声明）：管理端要能区分禁用分类。
	Enabled bool `json:"enabled"`
}

// newAdminCategoryResponse 映射一条分类。
//
// ParentID 恒为 null：当前迁移的 content_categories 没有 parent_id 列
// （与 `toCategory` 的说明一致），树退化为一层。
func newAdminCategoryResponse(row *AdminCategorySummary) adminCategoryResponse {
	return adminCategoryResponse{
		ID:           formatID(row.Category.ID),
		Name:         row.Category.Name,
		Kind:         string(row.Category.Type),
		Slug:         row.Category.Slug,
		Description:  optString(row.Category.Description),
		ParentID:     formatOptID(row.Category.ParentID),
		Sort:         row.Category.SortOrder,
		ArticleCount: row.ArticleCount,
		Enabled:      row.Category.Status == CategoryEnabled,
	}
}

// adminMediaResponse 是媒体库列表项（spec 的 `MediaFile` 形状）。
type adminMediaResponse struct {
	ID          string  `json:"id"`
	URL         string  `json:"url"`
	Filename    string  `json:"filename"`
	SizeBytes   int64   `json:"size_bytes"`
	ContentType string  `json:"content_type"`
	Kind        string  `json:"kind"`
	Group       *string `json:"group"`
	Driver      string  `json:"driver"`
	CreatedAt   *string `json:"created_at"`
}

// newAdminMediaResponse 映射一条媒体记录。
//
// `content_type` 在库里可空（历史行 mime 未知）；spec 把它列为必填字符串，
// 缺失时输出 `application/octet-stream`——这是「未知二进制」的标准占位，
// 比空串更能让下载端做正确处理。
func newAdminMediaResponse(f *MediaFile) adminMediaResponse {
	contentType := "application/octet-stream"
	if f.MimeType != nil && strings.TrimSpace(*f.MimeType) != "" {
		contentType = *f.MimeType
	}
	return adminMediaResponse{
		ID:          formatID(f.ID),
		URL:         f.URL,
		Filename:    f.Filename,
		SizeBytes:   f.SizeBytes,
		ContentType: contentType,
		Kind:        string(mediaKindOf(f.MimeType)),
		Group:       optString(ptrMediaGroup(f.Group)),
		Driver:      string(f.Disk),
		CreatedAt:   formatTimestamp(f.CreatedAt),
	}
}

// ptrMediaGroup 把分组转成可空字符串（空分组按「未设置」呈现）。
func ptrMediaGroup(g MediaGroup) *string {
	if g == "" {
		return nil
	}
	s := string(g)
	return &s
}

// helpArticleSummaryDTO 是帮助文章列表项（spec 的 `HelpArticle`，不含正文）。
type helpArticleSummaryDTO struct {
	ID           string  `json:"id"`
	Title        string  `json:"title"`
	Slug         string  `json:"slug"`
	CategoryID   *string `json:"category_id"`
	CategoryName *string `json:"category_name"`
	Summary      *string `json:"summary"`
	ViewCount    uint64  `json:"view_count"`
	UpdatedAt    *string `json:"updated_at"`
}

// helpArticleDetailDTO 是帮助文章详情（在摘要之上追加正文）。
type helpArticleDetailDTO struct {
	helpArticleSummaryDTO
	Content string `json:"content"`
}

// newHelpArticleSummaryDTO 映射帮助文章列表项。
func newHelpArticleSummaryDTO(a *Article) helpArticleSummaryDTO {
	return helpArticleSummaryDTO{
		ID:           formatID(a.ID),
		Title:        a.Title,
		Slug:         a.Slug,
		CategoryID:   formatOptID(a.CategoryID),
		CategoryName: optString(a.CategoryName),
		Summary:      optString(a.Summary),
		ViewCount:    a.ViewCount,
		UpdatedAt:    formatTimestamp(a.UpdatedAt),
	}
}

// newHelpArticleDetailDTO 映射帮助文章详情。
func newHelpArticleDetailDTO(a *Article) helpArticleDetailDTO {
	return helpArticleDetailDTO{
		helpArticleSummaryDTO: newHelpArticleSummaryDTO(a),
		Content:               a.Content,
	}
}

// siteNoticeSummaryDTO 是站点公告列表项（spec 的 `Notice`，不含正文）。
//
// `is_read` / `read_at` 恒为 false / null：本端点是匿名可读的，不读 claims。
type siteNoticeSummaryDTO struct {
	ID        string  `json:"id"`
	Title     string  `json:"title"`
	Summary   *string `json:"summary"`
	Kind      string  `json:"kind"`
	IsPinned  bool    `json:"is_pinned"`
	IsRead    bool    `json:"is_read"`
	PublishAt *string `json:"publish_at"`
	ReadAt    *string `json:"read_at"`
}

// siteNoticeDetailDTO 是站点公告详情（在摘要之上追加正文）。
type siteNoticeDetailDTO struct {
	siteNoticeSummaryDTO
	Content string `json:"content"`
}

// newSiteNoticeSummaryDTO 映射站点公告列表项。
//
// `kind` 固定为 `notice`：spec 的枚举是 notice/announcement/maintenance，
// 而库里 `content_type` 只区分「公告 / 帮助」，没有公告子类型列。
// 猜一个子类型（如按标题关键字）会让同一份数据在不同版本里分类不同。
func newSiteNoticeSummaryDTO(a *Article) siteNoticeSummaryDTO {
	return siteNoticeSummaryDTO{
		ID:        formatID(a.ID),
		Title:     a.Title,
		Summary:   optString(a.Summary),
		Kind:      string(TypeNotice),
		IsPinned:  a.IsPinned,
		IsRead:    false,
		PublishAt: formatOptTime(a.PublishAt),
		ReadAt:    nil,
	}
}

// newSiteNoticeDetailDTO 映射站点公告详情。
func newSiteNoticeDetailDTO(a *Article) siteNoticeDetailDTO {
	return siteNoticeDetailDTO{
		siteNoticeSummaryDTO: newSiteNoticeSummaryDTO(a),
		Content:              a.Content,
	}
}

// siteContentOverviewDTO 是站点内容概览（spec 的 `SiteContentOverview`）。
type siteContentOverviewDTO struct {
	Notices      []siteNoticeSummaryDTO  `json:"notices"`
	HelpArticles []helpArticleSummaryDTO `json:"help_articles"`
	Categories   []overviewCategoryDTO   `json:"categories"`
}

// overviewCategoryDTO 是概览里的分类条目（spec 的 `ContentCategory` 子集）。
type overviewCategoryDTO struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Kind string `json:"kind"`
}
