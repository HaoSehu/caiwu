package catalog

// 本文件补齐管理端目录（catalog）与站点目录（site）的**只读**端点。
//
// # 为什么单独一个文件 / 单独一个 Handler
//
// 本批任务边界限定只能新增本文件，`internal/catalog/http.go` 不能改。
// 已挂载的 `Handler` 的依赖集合（`Deps`）也因此不能扩字段，于是这里用独立的
// `AdminExtraHandler`：它在装配层由 `MountAdminExtra` / `MountSiteExtra` 挂到
// 同一个 chi 路由树上（与 `Handler` 的 Mount* 并列，不重复注册任何路径）。
// 后续批次可把它们并回 `Handler`，届时只需搬移方法、不改行为。
//
// # 与既有文件的分工
//
//   - `model.go`：域模型与不变量（未改动）
//   - `product.go` / `group.go` / `release.go`：既有用例层（未改动）
//   - 本文件：新增端点的**消费方契约**（由 `cmd/adapter` 实现）+ 传输层
//
// 树组装直接复用同包的纯函数 `buildGroupTree`：它已实现孤儿 / 越级 / 成环 /
// 重复主键的全量校验，管理端与站点端必须看到同一棵被校验过的树。
//
// # 路由（相对 `/api/v1`）
//
//	GET /admin/product_groups              商品分组树（可选 level=1..3）
//	GET /admin/product_types               产品类型（含停用）
//	GET /admin/product_releases            发布包分页
//	GET /admin/catalog/products/{id}       商品详情（含已软删）
//	GET /site/product_types                产品类型（仅启用）
//	GET /site/product_groups/{id}/children 二级分组的可见三级子分组
//	GET /site/product_groups/{id}/products 分组下的上架商品分页
//
// # 契约漂移（显式记录，不静默改）
//
// spec 里 `ProductGroupNode` 的字段是 `sort` / `enabled`，而域模型是
// `SortOrder` / `Visible`；本文件按 **spec 的名字**输出（`sort` / `enabled`），
// 并附加 `slug`（前端拼路由需要，spec 未声明，属附加字段）。
// 站点的 `SiteProductGroup.slug` 在库里可为 NULL，此时输出空串并在注释里说明
// （spec 把它列为必填字符串，没有 minLength）。

import (
	"context"
	"encoding/json"
	"math"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"caiwu/reconstruction/internal/platform/authz"
	"caiwu/reconstruction/internal/platform/errs"
	"caiwu/reconstruction/internal/platform/httpx"
)

// ─────────────────────────────────────────────────────────────
// 发布包：对外状态与查询
// ─────────────────────────────────────────────────────────────

// ProductReleaseStatus 是发布包在 **API 契约**里的状态。
//
// 与落库状态（draft/reviewing/approved/scheduled/published/offline/superseded）
// 不是一一对应：契约把「待审」叫 pending_approval、把「下线」与「被替代」
// 合并成 rolled_back。映射只在适配器边界做一次（`ProductReleaseStatusFromDB`
// 与 `DBLabels`），域内与传输层都只见本枚举——两套枚举各自散落会让
// 「按状态过滤」与「展示状态」悄悄用不同的口径。
type ProductReleaseStatus string

const (
	// ReleaseStatusDraft 草稿：可编辑，尚未提交审批
	ReleaseStatusDraft ProductReleaseStatus = "draft"
	// ReleaseStatusPendingApproval 待审批（落库 reviewing）
	ReleaseStatusPendingApproval ProductReleaseStatus = "pending_approval"
	// ReleaseStatusApproved 审批通过（含已排期的 scheduled）
	ReleaseStatusApproved ProductReleaseStatus = "approved"
	// ReleaseStatusPublished 已发布并生效
	ReleaseStatusPublished ProductReleaseStatus = "published"
	// ReleaseStatusRolledBack 已失效：主动下线（offline）或被新版本替代（superseded）
	ReleaseStatusRolledBack ProductReleaseStatus = "rolled_back"
)

// Valid 报告状态是否落在契约闭集内。
func (s ProductReleaseStatus) Valid() bool {
	switch s {
	case ReleaseStatusDraft, ReleaseStatusPendingApproval, ReleaseStatusApproved,
		ReleaseStatusPublished, ReleaseStatusRolledBack:
		return true
	default:
		return false
	}
}

// DBLabels 返回该对外状态覆盖的全部落库状态。
//
// 返回切片而不是单值：一个契约状态可能对应多个落库状态
// （approved 覆盖 scheduled，rolled_back 覆盖 offline 与 superseded）。
// 过滤查询必须展开成集合，否则「筛已批准」会漏掉已排期版本。
func (s ProductReleaseStatus) DBLabels() []string {
	switch s {
	case ReleaseStatusDraft:
		return []string{"draft"}
	case ReleaseStatusPendingApproval:
		return []string{"reviewing"}
	case ReleaseStatusApproved:
		return []string{"approved", "scheduled"}
	case ReleaseStatusPublished:
		return []string{"published"}
	case ReleaseStatusRolledBack:
		return []string{"offline", "superseded"}
	default:
		return nil
	}
}

// ProductReleaseStatusFromDB 把落库状态映射到契约状态。
//
// 未知值显式报错而不是落到某个默认值：发布包状态决定「能否发布 / 能否回滚」，
// 猜错会让一个未审批版本看起来已批准。
func ProductReleaseStatusFromDB(dbStatus string) (ProductReleaseStatus, error) {
	switch dbStatus {
	case "draft":
		return ReleaseStatusDraft, nil
	case "reviewing":
		return ReleaseStatusPendingApproval, nil
	case "approved", "scheduled":
		return ReleaseStatusApproved, nil
	case "published":
		return ReleaseStatusPublished, nil
	case "offline", "superseded":
		return ReleaseStatusRolledBack, nil
	default:
		return "", errs.Newf(errs.CodePLTInternal,
			"catalog_product_releases.status 出现非法值 %q（只允许 draft/reviewing/approved/scheduled/published/offline/superseded），数据需要人工核查",
			dbStatus)
	}
}

// ProductReleaseSummary 是管理端发布包列表/详情的一行。
//
// 只暴露审阅与回放需要的字段。`Snapshot` 是 manifest 原文（不可变快照）：
// 金额键在 ETL 阶段已转成整数分，本域不解析、不改写。
type ProductReleaseSummary struct {
	ID        uint64
	ProductID uint64
	Version   uint32
	Status    ProductReleaseStatus
	// Snapshot 是 manifest_json 原文；nil 表示库里是 SQL NULL（迁移不允许，
	// 出现即为数据异常，但读取方不应因此崩溃）。
	Snapshot json.RawMessage
	// ApprovalID 是最近一条审批记录（catalog_approval_requests）的 ID。
	// nil 表示该版本从未进入审批队列（草稿）。
	ApprovalID  *uint64
	PublishedAt *time.Time
	CreatedAt   *time.Time
	Reason      string
	Checksum    string
}

// AdminProductReleaseQuery 是管理端发布包列表的查询条件。
//
// 全部字段可空/零值表示不过滤：管理端默认要看全状态历史。
// `ProductID` 为 nil 表示跨商品。
type AdminProductReleaseQuery struct {
	Page      int32
	PageSize  int32
	ProductID *uint64
	Status    *ProductReleaseStatus
}

// AdminProductReleaseLister 是管理端发布包列表能力（由 `cmd/adapter` 实现）。
//
// 返回的 items 顺序必须是 `version DESC, id DESC`；total 的过滤条件必须与
// items 完全一致，否则分页会出现「最后一页为空」。
type AdminProductReleaseLister interface {
	ListAdminReleases(ctx context.Context, q AdminProductReleaseQuery) ([]ProductReleaseSummary, int64, error)
}

// ProductTypeLister 是产品类型读取能力。
//
// `onlyEnabled` 为 true 时只返回启用项（站点路径）。管理端取 false：
// 运营需要看到停用类型并重新启用，否则停用一个类型后它会在后台消失。
type ProductTypeLister interface {
	ListProductTypes(ctx context.Context, onlyEnabled bool) ([]ProductType, error)
}

// AdminProductGetter 是管理端商品详情读取能力。
//
// **含已软删商品**：与 `AdminProductLister` 同口径——运营要能打开已删除商品
// 核对历史订单引用；`ProductService.Get` 会把软删商品报 404，因此不能复用它。
type AdminProductGetter interface {
	GetAdminProduct(ctx context.Context, id uint64) (*Product, error)
}

// ProductGroupTreeReader 读取**全量**三级分组扁平行，由用例层组装成树。
//
// 与 `GroupRepository` 同名同签名是刻意的：`cmd/adapter` 的同一个方法可以
// 同时满足两者，装配层不必为管理端再包一层。
type ProductGroupTreeReader interface {
	ListTree(ctx context.Context) ([]ProductGroup, error)
}

// SiteGroupReader 是站点分组导航的读取能力。
//
// 可见性口径（与旧系统 `SiteProductGroupQuery` 一致）：
// **二级分组与它的一级父分组都必须 is_visible=1**；三级分组自身 is_visible=1
// 且其二级父分组可见。不可见一律按「不存在」对外，避免用状态码枚举隐藏分组。
type SiteGroupReader interface {
	// VisibleSecondGroup 返回该 ID 的可见二级分组；不存在或不可见返回 (nil, nil)。
	VisibleSecondGroup(ctx context.Context, id uint64) (*ProductGroup, error)
	// VisibleThirdGroup 返回该 ID 的可见三级分组；不存在或不可见返回 (nil, nil)。
	VisibleThirdGroup(ctx context.Context, id uint64) (*ProductGroup, error)
	// VisibleThirdGroupsBySecond 返回某二级分组下的可见三级分组。
	VisibleThirdGroupsBySecond(ctx context.Context, secondID uint64) ([]ProductGroup, error)
	// ListVisibleProductsByGroups 分页列出这些三级分组下的**上架且未软删**商品。
	// groupIDs 为空时返回空页（调用方应自行短路，不应发起全表查询）。
	ListVisibleProductsByGroups(ctx context.Context, groupIDs []uint64, limit, offset int32) ([]Product, int64, error)
}

// ─────────────────────────────────────────────────────────────
// Handler
// ─────────────────────────────────────────────────────────────

// AdminExtraDeps 是补全端点的依赖集合。
//
// 全部字段**必须非 nil**：缺任一环都意味着对应路由无法服务，应在启动阶段
// 失败而不是运行时降级（与本包 `NewHandler` 的 fail-closed 口径一致）。
type AdminExtraDeps struct {
	Groups     ProductGroupTreeReader
	Types      ProductTypeLister
	Releases   AdminProductReleaseLister
	Products   AdminProductGetter
	SiteGroups SiteGroupReader
	ClaimsFrom func(ctx context.Context) (*authz.Claims, bool)
}

// AdminExtraHandler 是补全只读端点的 HTTP 处理器。
//
// 零值不可用，必须以 `NewAdminExtraHandler` 构造。
type AdminExtraHandler struct {
	groups     ProductGroupTreeReader
	types      ProductTypeLister
	releases   AdminProductReleaseLister
	products   AdminProductGetter
	siteGroups SiteGroupReader
	claimsFrom func(ctx context.Context) (*authz.Claims, bool)
}

// NewAdminExtraHandler 构造处理器；任一依赖为 nil 即拒绝。
func NewAdminExtraHandler(deps AdminExtraDeps) (*AdminExtraHandler, error) {
	switch {
	case deps.Groups == nil:
		return nil, errs.New(errs.CodePLTInternal, "catalog: AdminExtraDeps.Groups 不能为 nil（handler 装配缺失）")
	case deps.Types == nil:
		return nil, errs.New(errs.CodePLTInternal, "catalog: AdminExtraDeps.Types 不能为 nil（handler 装配缺失）")
	case deps.Releases == nil:
		return nil, errs.New(errs.CodePLTInternal, "catalog: AdminExtraDeps.Releases 不能为 nil（handler 装配缺失）")
	case deps.Products == nil:
		return nil, errs.New(errs.CodePLTInternal, "catalog: AdminExtraDeps.Products 不能为 nil（handler 装配缺失）")
	case deps.SiteGroups == nil:
		return nil, errs.New(errs.CodePLTInternal, "catalog: AdminExtraDeps.SiteGroups 不能为 nil（handler 装配缺失）")
	case deps.ClaimsFrom == nil:
		return nil, errs.New(errs.CodePLTInternal, "catalog: AdminExtraDeps.ClaimsFrom 不能为 nil（handler 装配缺失）")
	}
	return &AdminExtraHandler{
		groups:     deps.Groups,
		types:      deps.Types,
		releases:   deps.Releases,
		products:   deps.Products,
		siteGroups: deps.SiteGroups,
		claimsFrom: deps.ClaimsFrom,
	}, nil
}

// MountAdminExtra 注册管理端补全路由（装配层负责套 `requireAuth(admin)`）。
func (h *AdminExtraHandler) MountAdminExtra(r chi.Router) {
	r.Get("/admin/product_groups", h.handleAdminListProductGroups)
	r.Get("/admin/product_types", h.handleAdminListProductTypes)
	r.Get("/admin/product_releases", h.handleAdminListProductReleases)
	r.Get("/admin/catalog/products/{id}", h.handleAdminGetProduct)
}

// MountSiteExtra 注册站点补全路由（**不得**套鉴权中间件：官网匿名可读）。
func (h *AdminExtraHandler) MountSiteExtra(r chi.Router) {
	r.Get("/site/product_types", h.handleSiteListProductTypes)
	r.Get("/site/product_groups/{id}/children", h.handleSiteGroupChildren)
	r.Get("/site/product_groups/{id}/products", h.handleSiteGroupProducts)
}

// ── 管理端 ──

// handleAdminListProductGroups 返回三级分组树（可选 level 截取根层级）。
//
// `level` 的语义是「以第 N 级为根输出」：level=2 返回全部二级节点（各自带
// 三级子节点），而不是把树截断到两层——后者会让「二级分组的兄弟」消失，
// 前端无法在同一屏里切换分组。
func (h *AdminExtraHandler) handleAdminListProductGroups(w http.ResponseWriter, r *http.Request) {
	if err := h.requireAdmin(r.Context()); err != nil {
		errs.WriteProblem(w, r, err)
		return
	}

	level, err := parseGroupLevel(r.URL.Query().Get("level"))
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}

	rows, err := h.groups.ListTree(r.Context())
	if err != nil {
		errs.WriteProblem(w, r, errs.Newf(errs.CodePLTInternal, "读取商品分组失败: %v", err))
		return
	}
	// 结构校验与组装由纯函数完成：坏数据（孤儿/越级/成环）会带回逐节点清单的 422。
	tree, err := buildGroupTree(rows)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}

	httpx.WriteJSON(w, http.StatusOK, adminGroupListResponse{
		Data: adminGroupNodesAtLevel(tree, level),
	})
}

// handleAdminListProductTypes 列出全部产品类型（含停用）。
func (h *AdminExtraHandler) handleAdminListProductTypes(w http.ResponseWriter, r *http.Request) {
	if err := h.requireAdmin(r.Context()); err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	h.writeProductTypes(w, r, false)
}

// handleAdminListProductReleases 分页列出发布包。
func (h *AdminExtraHandler) handleAdminListProductReleases(w http.ResponseWriter, r *http.Request) {
	if err := h.requireAdmin(r.Context()); err != nil {
		errs.WriteProblem(w, r, err)
		return
	}

	preq, err := httpx.ParsePage(r, httpx.DefaultPageSize, nil)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	productID, err := parseOptionalIDField(r.URL.Query().Get("product_id"), "product_id")
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	status, err := parseReleaseStatus(r.URL.Query().Get("status"))
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}

	items, total, err := h.releases.ListAdminReleases(r.Context(), AdminProductReleaseQuery{
		Page:      clampToInt32(preq.Page),
		PageSize:  clampToInt32(preq.PageSize),
		ProductID: productID,
		Status:    status,
	})
	if err != nil {
		errs.WriteProblem(w, r, errs.Newf(errs.CodePLTInternal, "查询发布包失败: %v", err))
		return
	}

	out := make([]adminReleaseResponse, 0, len(items))
	for i := range items {
		dto, convErr := newAdminReleaseResponse(&items[i])
		if convErr != nil {
			errs.WriteProblem(w, r, convErr)
			return
		}
		out = append(out, dto)
	}
	httpx.WriteJSON(w, http.StatusOK, httpx.NewPage(preq, safeInt(total), out, r))
}

// handleAdminGetProduct 返回商品详情（**含已软删**）。
func (h *AdminExtraHandler) handleAdminGetProduct(w http.ResponseWriter, r *http.Request) {
	if err := h.requireAdmin(r.Context()); err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	id, err := pathID(r)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	p, err := h.products.GetAdminProduct(r.Context(), id)
	if err != nil {
		errs.WriteProblem(w, r, classifyProductError(err))
		return
	}
	httpx.WriteJSON(w, http.StatusOK, newAdminProductResponse(p))
}

// ── 站点 ──

// handleSiteListProductTypes 列出启用中的产品类型（公开，匿名可读）。
func (h *AdminExtraHandler) handleSiteListProductTypes(w http.ResponseWriter, r *http.Request) {
	h.writeProductTypes(w, r, true)
}

// handleSiteGroupChildren 返回某二级分组下的可见三级分组（公开，匿名可读）。
func (h *AdminExtraHandler) handleSiteGroupChildren(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}

	second, err := h.siteGroups.VisibleSecondGroup(r.Context(), id)
	if err != nil {
		errs.WriteProblem(w, r, errs.Newf(errs.CodePLTInternal, "读取商品分组失败: %v", err))
		return
	}
	if second == nil {
		// 不存在与不可见同形：状态码差异本身就是隐藏分组的存在性探测器。
		errs.WriteProblem(w, r, errs.New(errs.CodePLTNotFound, "商品分组不存在"))
		return
	}

	children, err := h.siteGroups.VisibleThirdGroupsBySecond(r.Context(), second.ID)
	if err != nil {
		errs.WriteProblem(w, r, errs.Newf(errs.CodePLTInternal, "读取子分组失败: %v", err))
		return
	}

	out := make([]siteGroupResponse, 0, len(children))
	for i := range children {
		out = append(out, newSiteGroupResponse(&children[i], 0))
	}
	setSiteCacheHeaders(w)
	httpx.WriteJSON(w, http.StatusOK, siteGroupListResponse{Data: out})
}

// handleSiteGroupProducts 分页列出分组下的上架商品（公开，匿名可读）。
//
// # 为什么 {id} 允许是二级或三级分组
//
// 契约里该端点没有 `level` 参数（旧系统的 `/v2/site/product-groups/{group}/products`
// 有，且必填），而三张分组表各自 AUTO_INCREMENT，同一个数字 ID 完全可能在二级
// 与三级同时存在。两种「猜」都不可接受：按二级处理会把三级分组的商品列表
// 变成「整个二级分类的商品」，反之亦然。因此：
//
//   - 只有一边命中 → 按那一边处理；
//   - 两边都命中 → 422 并说明歧义（配置问题，需运营改 ID 或补 level 参数）；
//   - 都不命中 → 404。
func (h *AdminExtraHandler) handleSiteGroupProducts(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}
	preq, err := httpx.ParsePage(r, httpx.DefaultPageSize, nil)
	if err != nil {
		errs.WriteProblem(w, r, err)
		return
	}

	third, err := h.siteGroups.VisibleThirdGroup(r.Context(), id)
	if err != nil {
		errs.WriteProblem(w, r, errs.Newf(errs.CodePLTInternal, "读取商品分组失败: %v", err))
		return
	}
	second, err := h.siteGroups.VisibleSecondGroup(r.Context(), id)
	if err != nil {
		errs.WriteProblem(w, r, errs.Newf(errs.CodePLTInternal, "读取商品分组失败: %v", err))
		return
	}

	var groupIDs []uint64
	switch {
	case third != nil && second != nil:
		errs.WriteProblem(w, r, errs.Newf(errs.CodePLTValidationFailed,
			"分组 ID %d 在二级与三级分组中同时存在，无法判定商品归属；请改用带层级的查询端点", id))
		return
	case third != nil:
		groupIDs = []uint64{third.ID}
	case second != nil:
		children, cerr := h.siteGroups.VisibleThirdGroupsBySecond(r.Context(), second.ID)
		if cerr != nil {
			errs.WriteProblem(w, r, errs.Newf(errs.CodePLTInternal, "读取子分组失败: %v", cerr))
			return
		}
		groupIDs = make([]uint64, 0, len(children))
		for i := range children {
			groupIDs = append(groupIDs, children[i].ID)
		}
	default:
		errs.WriteProblem(w, r, errs.New(errs.CodePLTNotFound, "商品分组不存在"))
		return
	}

	// 二级分组下没有任何可见三级分组：空页而不是 404——分组本身存在，只是没商品。
	page := clampToInt32(preq.Page)
	pageSize := clampToInt32(preq.PageSize)
	var items []Product
	var total int64
	if len(groupIDs) > 0 {
		items, total, err = h.siteGroups.ListVisibleProductsByGroups(r.Context(), groupIDs,
			pageSize, pageOffset(page, pageSize))
		if err != nil {
			errs.WriteProblem(w, r, errs.Newf(errs.CodePLTInternal, "查询分组商品失败: %v", err))
			return
		}
	}

	out := make([]productResponse, 0, len(items))
	for i := range items {
		out = append(out, newProductResponse(&items[i]))
	}

	// 回写归一化后的分页参数：links 必须基于真实生效的 page/page_size 生成，
	// 否则「page=9999999999」的翻页链接会指回一个不可能的页码。
	preq.Page = int(page)
	preq.PageSize = int(pageSize)
	setSiteCacheHeaders(w)
	httpx.WriteJSON(w, http.StatusOK, httpx.NewPage(preq, safeInt(total), out, r))
}

// writeProductTypes 是两个产品类型端点的共用实现（差别只在是否含停用）。
func (h *AdminExtraHandler) writeProductTypes(w http.ResponseWriter, r *http.Request, onlyEnabled bool) {
	types, err := h.types.ListProductTypes(r.Context(), onlyEnabled)
	if err != nil {
		errs.WriteProblem(w, r, errs.Newf(errs.CodePLTInternal, "读取产品类型失败: %v", err))
		return
	}
	out := make([]productTypeResponse, 0, len(types))
	for i := range types {
		out = append(out, newProductTypeResponse(&types[i]))
	}
	if onlyEnabled {
		setSiteCacheHeaders(w)
	}
	httpx.WriteJSON(w, http.StatusOK, productTypeListResponse{Data: out})
}

// ── 鉴权 ──

// requireAdmin 校验管理端令牌（只读端点不需要审计主体）。
func (h *AdminExtraHandler) requireAdmin(ctx context.Context) error {
	c, ok := h.claimsFrom(ctx)
	if !ok || c == nil {
		return errs.New(errs.CodeIDNUnauthenticated, "缺少认证信息")
	}
	return authz.RequireType(c, authz.TypAdmin)
}

// ─────────────────────────────────────────────────────────────
// 请求解析
// ─────────────────────────────────────────────────────────────

// parseGroupLevel 解析可选的分组层级（空串 → 1，即返回完整树）。
func parseGroupLevel(raw string) (uint8, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 1, nil
	}
	switch raw {
	case "1":
		return 1, nil
	case "2":
		return 2, nil
	case "3":
		return 3, nil
	default:
		return 0, errs.Newf(errs.CodePLTValidationFailed, "level 非法：%q（只允许 1/2/3）", raw).
			WithFields(errs.FieldError{Field: "level", Message: "只允许 1/2/3"})
	}
}

// parseReleaseStatus 解析可选的发布包状态过滤（空串表示不过滤）。
func parseReleaseStatus(raw string) (*ProductReleaseStatus, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	s := ProductReleaseStatus(raw)
	if !s.Valid() {
		return nil, errs.Newf(errs.CodePLTValidationFailed, "status 非法：%q", raw).
			WithFields(errs.FieldError{
				Field:   "status",
				Message: "只允许 draft / pending_approval / approved / published / rolled_back",
			})
	}
	return &s, nil
}

// parseOptionalIDField 解析可选的查询参数 ID（空串表示不过滤）。
//
// 独立于 `parseOptionalID`（那个把字段名写死为 group_id、只服务商品列表的
// group 过滤）：错误信息必须指向真实字段，否则运营看到「group_id 非法」
// 而实际传的是 product_id。两者共用 `parseRequiredID` 的同一套判定。
func parseOptionalIDField(raw, field string) (*uint64, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	id, err := parseRequiredID(raw, field)
	if err != nil {
		return nil, err
	}
	return &id, nil
}

// pageOffset 计算 SQL OFFSET，并饱和到 int32 上限。
//
// 在 int64 里相乘：`(page-1)*pageSize` 用 int32 算会在 page 很大时回绕成负值，
// 负 OFFSET 会让 MySQL 报错或从头返回（前端看到「翻到很后面又回到第一页」）。
// 饱和而不是报错：翻过头应看到空页，而不是参数错误页。
func pageOffset(page, pageSize int32) int32 {
	offset := int64(page-1) * int64(pageSize)
	if offset > math.MaxInt32 {
		return math.MaxInt32
	}
	if offset < 0 {
		return 0
	}
	return int32(offset)
}

// ─────────────────────────────────────────────────────────────
// 响应映射
// ─────────────────────────────────────────────────────────────

// adminGroupListResponse 是分组树的响应体（`{data:[...]}`，spec 形状）。
type adminGroupListResponse struct {
	Data []adminGroupNodeResponse `json:"data"`
}

// adminGroupNodeResponse 是管理端分组树节点。
//
// 字段名按 spec（`sort` / `enabled`）；`slug` 是附加字段（spec 未声明），
// 前端拼分组路由需要它。
type adminGroupNodeResponse struct {
	ID       string                   `json:"id"`
	Level    int                      `json:"level"`
	Name     string                   `json:"name"`
	ParentID *string                  `json:"parent_id"`
	Sort     int32                    `json:"sort"`
	Enabled  bool                     `json:"enabled"`
	Slug     *string                  `json:"slug"`
	Children []adminGroupNodeResponse `json:"children"`
}

// adminGroupNodesAtLevel 取树的第 level 层作为根节点输出。
//
// level 越界（树比请求浅）返回空列表而不是报错：空树与「该层没有节点」
// 在运维眼里是同一件事。
func adminGroupNodesAtLevel(tree *GroupTree, level uint8) []adminGroupNodeResponse {
	out := make([]adminGroupNodeResponse, 0)
	if tree == nil {
		return out
	}
	switch level {
	case 1:
		for _, n1 := range tree.Level1 {
			node := newAdminGroupNode(&n1.Group, 1)
			node.Children = make([]adminGroupNodeResponse, 0, len(n1.Children))
			for _, n2 := range n1.Children {
				child := newAdminGroupNode(&n2.Group, 2)
				child.Children = make([]adminGroupNodeResponse, 0, len(n2.Children))
				for _, n3 := range n2.Children {
					child.Children = append(child.Children, newAdminGroupNode(&n3.Group, 3))
				}
				node.Children = append(node.Children, child)
			}
			out = append(out, node)
		}
	case 2:
		for _, n1 := range tree.Level1 {
			for _, n2 := range n1.Children {
				node := newAdminGroupNode(&n2.Group, 2)
				node.Children = make([]adminGroupNodeResponse, 0, len(n2.Children))
				for _, n3 := range n2.Children {
					node.Children = append(node.Children, newAdminGroupNode(&n3.Group, 3))
				}
				out = append(out, node)
			}
		}
	case 3:
		for _, n1 := range tree.Level1 {
			for _, n2 := range n1.Children {
				for _, n3 := range n2.Children {
					out = append(out, newAdminGroupNode(&n3.Group, 3))
				}
			}
		}
	}
	return out
}

// newAdminGroupNode 映射单个管理端分组节点。
func newAdminGroupNode(g *ProductGroup, level int) adminGroupNodeResponse {
	return adminGroupNodeResponse{
		ID:       formatID(g.ID),
		Level:    level,
		Name:     g.Name,
		ParentID: formatOptionalID(g.ParentID),
		Sort:     g.SortOrder,
		Enabled:  g.Visible,
		Slug:     g.Slug,
		Children: []adminGroupNodeResponse{},
	}
}

// productTypeListResponse 是产品类型列表的响应体。
type productTypeListResponse struct {
	Data []productTypeResponse `json:"data"`
}

// productTypeResponse 是产品类型的对外表示。
//
// 比 spec 的 `ProductType` **多出** icon / purchase_template_key /
// billing_mode / fulfillment_mode / plugin_driven / sort_order / enabled：
// 管理端必须能看出哪些类型已停用、以什么形态计费与交付；缺了这些字段，
// 列表页只能展示 code 与名称，无法完成运营。附加字段是纯增量，不影响既有消费方。
//
// `description` 在库中没有对应列（catalog_product_types 无 description），
// 恒为 null——保留字段是为了 spec 形状完整，不是待办。
type productTypeResponse struct {
	ID                  string  `json:"id"`
	Code                string  `json:"code"`
	Name                string  `json:"name"`
	Description         *string `json:"description"`
	ConsoleTemplateCode *string `json:"console_template_code"`
	Icon                string  `json:"icon"`
	PurchaseTemplateKey *string `json:"purchase_template_key"`
	BillingMode         string  `json:"billing_mode"`
	FulfillmentMode     string  `json:"fulfillment_mode"`
	PluginDriven        bool    `json:"plugin_driven"`
	SortOrder           uint16  `json:"sort_order"`
	Enabled             bool    `json:"enabled"`
}

// newProductTypeResponse 把域模型映射为响应 DTO。
func newProductTypeResponse(t *ProductType) productTypeResponse {
	return productTypeResponse{
		ID:                  formatID(t.ID),
		Code:                t.Code,
		Name:                t.Label,
		Description:         nil,
		ConsoleTemplateCode: t.ConsoleTemplateKey,
		Icon:                t.Icon,
		PurchaseTemplateKey: t.PurchaseTemplateKey,
		BillingMode:         string(t.BillingMode),
		FulfillmentMode:     string(t.FulfillmentMode),
		PluginDriven:        t.PluginDriven,
		SortOrder:           t.SortOrder,
		Enabled:             t.Enabled,
	}
}

// adminReleaseResponse 是发布包列表项。
type adminReleaseResponse struct {
	ID          string          `json:"id"`
	ProductID   string          `json:"product_id"`
	Status      string          `json:"status"`
	Version     uint32          `json:"version"`
	Snapshot    json.RawMessage `json:"snapshot,omitempty"`
	ApprovalID  *string         `json:"approval_id"`
	PublishedAt *string         `json:"published_at"`
	CreatedAt   *string         `json:"created_at"`
	Reason      string          `json:"reason"`
	Checksum    string          `json:"checksum"`
}

// newAdminReleaseResponse 把发布包映射为响应 DTO。
//
// `snapshot` 必须是合法 JSON 才能输出：非法 JSON 会让 encoding/json 在写响应
// 时失败（此时状态码已发出，客户端只会拿到半截 body），因此宁可不给该字段。
func newAdminReleaseResponse(rel *ProductReleaseSummary) (adminReleaseResponse, error) {
	if rel == nil {
		return adminReleaseResponse{}, errs.New(errs.CodePLTInternal, "catalog: 发布包行为 nil（实现缺陷）")
	}
	if !rel.Status.Valid() {
		return adminReleaseResponse{}, errs.Newf(errs.CodePLTInternal,
			"发布包 %d 的状态 %q 不在契约闭集内（适配器状态映射实现缺陷）", rel.ID, string(rel.Status))
	}
	return adminReleaseResponse{
		ID:          formatID(rel.ID),
		ProductID:   formatID(rel.ProductID),
		Status:      string(rel.Status),
		Version:     rel.Version,
		Snapshot:    safeRawJSON(rel.Snapshot),
		ApprovalID:  formatOptionalID(rel.ApprovalID),
		PublishedAt: formatTime(rel.PublishedAt),
		CreatedAt:   formatTime(rel.CreatedAt),
		Reason:      rel.Reason,
		Checksum:    rel.Checksum,
	}, nil
}

// adminProductResponse 是管理端商品详情（在公开 DTO 之上补审计时间与软删标记）。
type adminProductResponse struct {
	productResponse
	CreatedAt *string `json:"created_at"`
	UpdatedAt *string `json:"updated_at"`
	// DeletedAt 非 null 表示该商品已软删；管理端据此显示「已删除」标记。
	DeletedAt *string `json:"deleted_at"`
}

// newAdminProductResponse 映射管理端商品详情。
func newAdminProductResponse(p *Product) adminProductResponse {
	return adminProductResponse{
		productResponse: newProductResponse(p),
		CreatedAt:       formatTime(p.CreatedAt),
		UpdatedAt:       formatTime(p.UpdatedAt),
		DeletedAt:       formatTime(p.DeletedAt),
	}
}

// siteGroupListResponse 是站点子分组列表的响应体。
type siteGroupListResponse struct {
	Data []siteGroupResponse `json:"data"`
}

// siteGroupResponse 是站点分组节点（spec 的 `SiteProductGroup`）。
//
// `Slug` 在库里可空；空串表示未配置（spec 把它列为必填字符串但没有 minLength，
// 用空串而不是 null 以保持类型稳定，前端应按「无 slug」处理）。
type siteGroupResponse struct {
	ID         string              `json:"id"`
	Name       string              `json:"name"`
	Slug       string              `json:"slug"`
	ParentID   *string             `json:"parent_id"`
	ChildCount int                 `json:"child_count"`
	IconURL    *string             `json:"icon_url"`
	Children   []siteGroupResponse `json:"children"`
}

// newSiteGroupResponse 映射站点分组节点。
//
// childCount 由调用方给出（本端点返回的都是叶子层级，恒为 0）；
// IconURL 取自分组的 Icon 列——二级/三级分组没有 icon 列，因此为 null。
func newSiteGroupResponse(g *ProductGroup, childCount int) siteGroupResponse {
	slug := ""
	if g.Slug != nil {
		slug = *g.Slug
	}
	return siteGroupResponse{
		ID:         formatID(g.ID),
		Name:       g.Name,
		Slug:       slug,
		ParentID:   formatOptionalID(g.ParentID),
		ChildCount: childCount,
		IconURL:    g.Icon,
		Children:   []siteGroupResponse{},
	}
}
